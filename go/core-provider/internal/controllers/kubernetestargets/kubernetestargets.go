// Package kubernetestargets reconciles KubernetesTarget objects into a first-class, status-bearing
// registration of a remote spoke (Phase 2). It periodically probes each target's API and records
// reachability (Healthy/Down), the reported Kubernetes version, and the kubeconfig Secret
// resourceVersion the probe used — turning the passive reference into an observable spoke.
package kubernetestargets

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/targetreason"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/secretreference"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"github.com/krateo-platformops/provider-runtime/pkg/controller"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	connHealthy = targetreason.ConnectionHealthy
	connDown    = targetreason.ConnectionDown

	// defaultPollInterval is how often a target is re-probed when its status was last observed.
	defaultPollInterval = 2 * time.Minute
	// downRetryInterval re-probes an unreachable target more eagerly so recovery surfaces quickly.
	downRetryInterval = 30 * time.Second
)

// ProbeRequestedAtAnnotation on a KubernetesTarget requests a probe now: set it to a new value. The
// value is an opaque token (an RFC3339 timestamp is recommended). The reconcile that probes records it
// in status.lastProbeRequest, in the same write as status.lastProbeTime (#921). It lives here, not
// beside AbandonProjectedCredentialsAnnotation in the deploy package, because only this controller
// reads it: deploy has no use for it. The trigger is the controller's unfiltered watch on
// KubernetesTarget (Setup); a test pins that an annotation-only update still probes.
const ProbeRequestedAtAnnotation = "core.krateo.io/probe-requested-at"

// Options configures the KubernetesTarget reachability reconciler.
type Options struct {
	ControllerOptions controller.Options
	// PollInterval overrides how often a reachable target is re-probed (default 2m).
	PollInterval time.Duration
	// ChartInspector resolves where the projected chart-inspector lives (the SeedOwnership scan lists
	// its objects). Production sets it; nil scans without the chart-inspector set.
	ChartInspector func() (deploy.ChartInspectorCoords, error)
}

// Setup wires the reconciler into the manager.
func Setup(mgr ctrl.Manager, o Options) error {
	poll := o.PollInterval
	if poll <= 0 {
		poll = defaultPollInterval
	}
	r := &Reconciler{
		client:    mgr.GetClient(),
		hub:       mgr.GetAPIReader(),
		log:       o.ControllerOptions.Logger.WithValues("controller", "kubernetestarget"),
		poll:      poll,
		inspector: o.ChartInspector,
		rec:       mgr.GetEventRecorderFor("kubernetestarget"),
		notices:   secretreference.NewNotices(),
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&compositiondefinitionsv1alpha1.KubernetesTarget{}).
		// status.usedBy must follow a CompositionDefinition being created, deleted or retargeted, not
		// only the 2m poll (docs/design/placement-status.md, section 4.3).
		Watches(&compositiondefinitionsv1alpha1.CompositionDefinition{}, definitionHandler(),
			builder.WithPredicates(predicate.Funcs{UpdateFunc: retargeted})).
		Named("kubernetestarget").
		Complete(r)
}

// targetOf returns the name of the KubernetesTarget a CompositionDefinition references, or "" when
// its deployment is local.
func targetOf(cd *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	if cd == nil || cd.Spec.Deploy == nil || cd.Spec.Deploy.TargetRef == nil {
		return ""
	}
	return cd.Spec.Deploy.TargetRef.Name
}

// retargeted passes an update only when the referenced target changed. The count depends on nothing
// else in a CompositionDefinition, and a definition is updated on every reconcile of its status.
func retargeted(e event.UpdateEvent) bool {
	oldCD, ok1 := e.ObjectOld.(*compositiondefinitionsv1alpha1.CompositionDefinition)
	newCD, ok2 := e.ObjectNew.(*compositiondefinitionsv1alpha1.CompositionDefinition)
	if !ok1 || !ok2 {
		return false
	}
	return targetOf(oldCD) != targetOf(newCD)
}

// definitionHandler enqueues the target a CompositionDefinition references. On an update it enqueues
// the OLD target as well as the new one: a retarget must drop the count on the cluster it left.
func definitionHandler() handler.EventHandler {
	add := func(q workqueue.TypedRateLimitingInterface[reconcile.Request], o client.Object) {
		cd, ok := o.(*compositiondefinitionsv1alpha1.CompositionDefinition)
		if !ok {
			return
		}
		if name := targetOf(cd); name != "" {
			q.Add(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: cd.Namespace, Name: name}})
		}
	}
	return handler.Funcs{
		CreateFunc: func(_ context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			add(q, e.Object)
		},
		DeleteFunc: func(_ context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			add(q, e.Object)
		},
		UpdateFunc: func(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			add(q, e.ObjectOld)
			add(q, e.ObjectNew)
		},
	}
}

// computeUsedBy lists the CompositionDefinitions in the target's namespace that reference it, from
// the manager's cached client (no API call). The error is returned, never folded into a count of 0:
// 0 means "nothing uses this target", and a failed list must not read as that.
func (r *Reconciler) computeUsedBy(ctx context.Context, kt *compositiondefinitionsv1alpha1.KubernetesTarget, now metav1.Time) (*compositiondefinitionsv1alpha1.KubernetesTargetUsage, error) {
	list := &compositiondefinitionsv1alpha1.CompositionDefinitionList{}
	if err := r.client.List(ctx, list, client.InNamespace(kt.Namespace)); err != nil {
		return nil, err
	}
	var names []string
	for i := range list.Items {
		if targetOf(&list.Items[i]) == kt.Name {
			names = append(names, list.Items[i].Name)
		}
	}
	sort.Strings(names)
	u := &compositiondefinitionsv1alpha1.KubernetesTargetUsage{DefinitionCount: len(names), ObservedAt: now}
	if len(names) > compositiondefinitionsv1alpha1.MaxUsedByDefinitions {
		names = names[:compositiondefinitionsv1alpha1.MaxUsedByDefinitions]
		u.Truncated = true
	}
	for _, n := range names {
		u.Definitions = append(u.Definitions, compositiondefinitionsv1alpha1.UsedByDefinition{Name: n})
	}
	return u, nil
}

// Reconciler probes a KubernetesTarget's reachability and records it in status.
type Reconciler struct {
	client client.Client
	// hub reads the hub's own kube-system Namespace, uncached: the hub's id (deploy.HubClusterID) is
	// compared with the target's to refuse a target that is the hub (#766).
	hub  client.Reader
	log  logging.Logger
	poll time.Duration
	// rec records the event of an abandoned deletion and of a reference that would be refused; nil in tests
	// that do not look at events.
	rec record.EventRecorder
	// notices is what was said about the references that would be refused; nil says nothing.
	notices *secretreference.Notices
	// inspector resolves the chart-inspector's coordinates for the SeedOwnership scan; nil scans the CRD
	// and the shadow definitions only.
	inspector func() (deploy.ChartInspectorCoords, error)
	// listCopies lists the credential copies on the target; nil is deploy.ListProjectedCopies.
	listCopies func(ctx context.Context, spoke dynamic.Interface) ([]deploy.ProjectedCopy, error)
}

// Reconcile probes the target cluster's API and records reachability, version and the credential
// resourceVersion. It always requeues so status tracks the target over time (poll cadence for
// healthy targets, a shorter retry for down ones).
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{}
	if err := r.client.Get(ctx, req.NamespacedName, kt); err != nil {
		if apierrors.IsNotFound(err) {
			r.notices.Forget(req.NamespacedName)
		}
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if kt.DeletionTimestamp != nil {
		return r.finalize(ctx, kt)
	}

	// status.clusterID is the identity of the cluster this probe reached. It is cleared first, so a probe
	// that cannot read it (a kubeconfig repointed at another cluster, an outage) never leaves the previous
	// cluster's id on the object: absent means unknown (#769).
	kt.Status.ClusterID = ""

	// Probe: build remote clients from the target's kubeconfig Secret and query its discovery API.
	// The KubernetesTarget is namespaced, so it resolves in its own namespace.
	dt := &compositiondefinitionsv1alpha1.DeploymentTarget{
		TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: kt.Name},
	}
	r.reportReference(kt, pullsecret.NamespaceRule, pullsecret.RefKubeconfig, pullsecret.KubeconfigNamespace(kt.Spec.KubeconfigRef.Namespace, kt.Namespace))
	clients, err := clusterkube.Remote(ctx, r.client, kt.Namespace, dt)
	if err != nil {
		// Every error Remote returns is a failure to obtain usable credentials or a client for them
		// (KubernetesTarget or Secret unreadable, key missing, kubeconfig unparseable, neither Secret
		// shape present, client construction refused); none involves a call to the target.
		reason, detail := targetreason.CredentialsUnreadable, fmt.Sprintf("cannot build target clients: %v", err)
		if errors.Is(err, clusterkube.ErrCredentialsNotExplicit) {
			reason = targetreason.CredentialsNotExplicit
		}
		if refusal := pullsecret.AsRefusal(err); refusal != nil {
			// The refusal alone: a page that shows only the start of a message must show the condition.
			reason, detail = targetreason.SecretReferenceRefused, refusal.Error()
		}
		r.credentialsUnknown(kt, detail)
		r.ownershipUnknown(kt, detail, nil)
		return r.record(ctx, kt, reason, detail, nil, "")
	}
	r.reportReference(kt, pullsecret.ServerRule, pullsecret.RefAuthnURL, clients.AuthnURLRefusal)
	ver, err := clients.Clientset.Discovery().ServerVersion()
	if err != nil {
		// A non-2xx answer surfaces as a *apierrors.StatusError, possibly wrapped; IsUnauthorized and
		// IsForbidden look through wrapping (errors.As). Anything else (dial, DNS, timeout, TLS, 5xx) is
		// Unreachable.
		reason := targetreason.Unreachable
		if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
			reason = targetreason.AuthFailed
		}
		r.credentialsUnknown(kt, fmt.Sprintf("target discovery failed: %v", err))
		r.ownershipUnknown(kt, "target discovery failed", err)
		return r.record(ctx, kt, reason, fmt.Sprintf("target discovery failed: %v", err), nil, clients.SecretResourceVersion)
	}
	// #766 — a target whose server is the hub cluster itself. The answer is read from the target's own
	// kube-system Namespace UID and the hub's; neither read failing is read as "not the hub".
	hubID, err := deploy.HubClusterID(ctx, r.hub)
	if err != nil {
		// About the hub, not the target: nothing is recorded as the target's state, and the reconcile
		// retries. The SeedOwnership verdict of an earlier probe is not kept: it is written now.
		r.ownershipUnknown(kt, "cannot identify the hub", err)
		if uerr := r.client.Status().Update(ctx, kt); uerr != nil {
			return reconcile.Result{}, uerr
		}
		return reconcile.Result{}, err
	}
	ns, err := clients.Clientset.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
	if err != nil {
		reason := targetreason.Unreachable
		if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
			reason = targetreason.AuthFailed
		}
		r.credentialsUnknown(kt, "cannot read the target's kube-system Namespace")
		r.ownershipUnknown(kt, "cannot read the target's kube-system Namespace", err)
		return r.record(ctx, kt, reason, fmt.Sprintf("cannot read the target's kube-system Namespace to tell it from the hub: %v", err), ver, clients.SecretResourceVersion)
	}
	if string(ns.UID) == "" {
		r.ownershipUnknown(kt, "the target's kube-system Namespace has no UID", nil)
		return r.record(ctx, kt, targetreason.Unreachable, "the target's kube-system Namespace has no UID, so it cannot be told from the hub", ver, clients.SecretResourceVersion)
	}
	kt.Status.ClusterID = string(ns.UID)
	if string(ns.UID) == hubID {
		r.ownershipUnknown(kt, "the target is the hub cluster, so nothing is seeded on it and ownership is not assessed", nil)
		return r.record(ctx, kt, targetreason.TargetIsHub,
			"the target's server is this hub cluster (same kube-system Namespace UID); remote deploy to the hub is not supported, use a local definition (no spec.deploy.targetRef)",
			ver, clients.SecretResourceVersion)
	}
	r.recordCredentials(ctx, kt, clients.Dynamic)
	r.recordSeedOwnership(ctx, kt, clients.Dynamic, hubID)
	if targetreason.TooOld(*ver) {
		return r.record(ctx, kt, targetreason.VersionTooOld,
			fmt.Sprintf("target runs Kubernetes %s; a target needs %d.%d or newer", ver.GitVersion, targetreason.MinMajor, targetreason.MinMinor),
			ver, clients.SecretResourceVersion)
	}
	if clients.AuthnURLRefusal.IfOn() != nil {
		// The target answered, and its clusterID and copies are recorded above: only the URL is not used.
		refused := targetreason.SecretReferenceRefused
		refused.Connection = targetreason.ConnectionHealthy
		return r.record(ctx, kt, refused, clients.AuthnURLRefusal.Error()+"; the controllers on the target use the authn there", ver, clients.SecretResourceVersion)
	}
	return r.record(ctx, kt, targetreason.Available, "", ver, clients.SecretResourceVersion)
}

// reportReference says, while rule is in pullsecret.ModeReport, that it would refuse a reference of the target: a
// Warning event and a log line when that changes.
func (r *Reconciler) reportReference(kt *compositiondefinitionsv1alpha1.KubernetesTarget, rule *pullsecret.Rule, field string, refusal *pullsecret.Refusal) {
	if !rule.Reporting() {
		return
	}
	r.notices.Say(client.ObjectKeyFromObject(kt), rule, field, refusal,
		func(text string) {
			if r.rec != nil {
				r.rec.Event(kt, corev1.EventTypeWarning, secretreference.EventReason, text)
			}
			r.log.Warn("A Secret reference would be refused", "namespace", kt.Namespace, "name", kt.Name, "reference", field, "setting", rule.Setting, "detail", text)
		},
		func() {
			r.log.Info("A Secret reference would no longer be refused", "namespace", kt.Namespace, "name", kt.Name, "reference", field, "setting", rule.Setting)
		})
}

// record writes the probe's verdict. The requeue follows the connection, not the reason: a Down
// target is re-probed every downRetryInterval so recovery surfaces quickly; a Healthy one every poll,
// VersionTooOld included. A target below the floor is connected, and what fixes it is upgrading the
// cluster, which takes far longer than 30s, so a tighter loop would only add API calls to a state
// that cannot change on that timescale.
func (r *Reconciler) record(ctx context.Context, kt *compositiondefinitionsv1alpha1.KubernetesTarget, reason targetreason.Reason, msg string, ver *version.Info, secretRV string) (reconcile.Result, error) {
	now := metav1.Now()
	kt.Status.ConnectionStatus = reason.Connection
	kt.Status.LastProbeTime = &now
	// The echo is read from kt, the object this reconcile fetched and probed for, never a re-read: a
	// request written after the fetch is echoed by the pass that fetched it, so the echo describes
	// exactly the pass whose result is being written. Absent annotation clears the field (#921).
	kt.Status.LastProbeRequest = kt.GetAnnotations()[ProbeRequestedAtAnnotation]
	if ver != nil {
		kt.Status.Version = ver.GitVersion
	}
	if secretRV != "" {
		kt.Status.KubeconfigSecretResourceVersion = secretRV
	}
	kt.Status.SetConditions(reason.Condition(msg))
	// usedBy is computed here, before the one Status().Update both branches share, so this controller
	// stays the only writer of the target's status. A failed list errors the reconcile (retried with
	// backoff) rather than writing a count of 0.
	usedBy, err := r.computeUsedBy(ctx, kt, now)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("cannot compute status.usedBy: %w", err)
	}
	kt.Status.UsedBy = usedBy
	if err := r.client.Status().Update(ctx, kt); err != nil {
		return reconcile.Result{}, err
	}
	r.log.Debug("target probed", "name", kt.Name, "reason", reason.Name, "message", msg)
	if reason.Connection == targetreason.ConnectionDown {
		return reconcile.Result{RequeueAfter: downRetryInterval}, nil
	}
	return reconcile.Result{RequeueAfter: r.poll}, nil
}
