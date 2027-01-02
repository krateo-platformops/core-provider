package compositiondefinitions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/controllers/inspectorkinds"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	"github.com/krateo-platformops/core-provider/internal/tools/writtenby"
	"io/fs"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/plumbing/kubeutil/eventrecorder"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/status"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/core-provider/internal/tools/chart/chartfs"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	contexttools "github.com/krateo-platformops/core-provider/internal/tools/context"
	crdclient "github.com/krateo-platformops/core-provider/internal/tools/crd"
	"github.com/krateo-platformops/core-provider/internal/tools/crd/fieldloss"
	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	"github.com/krateo-platformops/core-provider/internal/tools/crd/releaseref"
	"github.com/krateo-platformops/core-provider/internal/tools/secretreference"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/kube"
	pluralizerlib "github.com/krateo-platformops/core-provider/internal/tools/pluralizer"
	"github.com/krateo-platformops/core-provider/internal/tools/policy"
	coretelemetry "github.com/krateo-platformops/core-provider/internal/tools/telemetry"
	"github.com/krateo-platformops/plumbing/managementpolicy"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/controller"

	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	"github.com/krateo-platformops/provider-runtime/pkg/ratelimiter"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/krateo-platformops/provider-runtime/pkg/resource"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	record "k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	errNotCR         = "managed resource is not a Definition custom resource"
	reconcileTimeout = 4 * time.Minute
)

var (
	CDCtemplateDeploymentPath = filepath.Join(os.TempDir(), "assets/cdc-deployment/deployment.yaml")
	CDCtemplateConfigmapPath  = filepath.Join(os.TempDir(), "assets/cdc-configmap/configmap.yaml")
	// Pool assets (docs/design/cdc-pooling.md §5c), mounted beside the dedicated controller's.
	PoolConfigmapTemplatePath       = filepath.Join(os.TempDir(), "assets/cdc-configmap/pool-configmap.yaml")
	PoolDeploymentTemplatePath      = filepath.Join(os.TempDir(), "assets/cdc-deployment/pool-deployment.yaml")
	PoolSizingPath                  = filepath.Join(os.TempDir(), "assets/cdc-deployment/pool-sizing.json")
	CDCrbacConfigFolder             = filepath.Join(os.TempDir(), "assets/cdc-rbac/")
	JSONSchemaTemplateConfigmapPath = filepath.Join(os.TempDir(), "assets/json-schema-configmap/configmap.yaml")
	ServiceTemplatePath             = filepath.Join(os.TempDir(), "assets/cdc-service/service.yaml")

	// AuthnNamespace is the authn operator namespace where the per-composition ServiceAccount
	// allowlist mapping is created (when a CompositionDefinition declares an apiRef). Override
	// via COMPOSITION_AUTHN_NAMESPACE; defaults to "krateo-system".
	AuthnNamespace = envOr("COMPOSITION_AUTHN_NAMESPACE", "krateo-system")

	// ManagementNamespace is where every LOCAL composition controller lives (#313): core-provider's
	// own namespace, from the downward API (CDC_NAMESPACE, set by the chart). There is no default.
	// Falling back to the definition's namespace would silently keep the deadlock #313 removes, and
	// assuming "krateo-system" would be wrong for any install elsewhere. Setup refuses to start
	// without it.
	ManagementNamespace = envOr("CDC_NAMESPACE", "")

	// SnowplowURL is snowplow's base URL. When a CompositionDefinition declares an apiRef,
	// core-provider calls snowplow's dispatch-free GET /rbac to enumerate the RESTAction's
	// read-set and grant it to the per-composition group. Override via CORE_PROVIDER_SNOWPLOW_URL;
	// required when apiRef is used (an empty value fails the reconcile with a clear message).
	SnowplowURL = envOr("CORE_PROVIDER_SNOWPLOW_URL", "")

	// AuthnURL is the authn service base URL. snowplow's /rbac is gated by the same JWT middleware
	// as /call, so core-provider exchanges its projected SA token for an authn-issued service JWT
	// to authenticate. Override via CORE_PROVIDER_AUTHN_URL.
	AuthnURL = envOr("CORE_PROVIDER_AUTHN_URL", "")

	// SelfSAName / SelfSANamespace / SelfGroup identify core-provider's OWN ServiceAccount for its
	// apiRefRBAC authn allowlist mapping. It is ensured at runtime, on every reconcile of a definition
	// with an apiRef (ensureSelfAuthnMapping), rather than declaratively at bootstrap, where the authn
	// CRD does not yet exist. The chart sets these when apiRefRBAC is enabled; empty SelfSAName
	// disables self-provisioning.
	SelfSAName      = envOr("CORE_PROVIDER_APIREF_SELF_SA_NAME", "")
	SelfSANamespace = envOr("CORE_PROVIDER_APIREF_SELF_SA_NAMESPACE", "")
	SelfGroup       = envOr("CORE_PROVIDER_APIREF_GROUP", "krateo:core-provider")
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

type Options struct {
	ControllerOptions controller.Options
	// Metrics records reconcile telemetry for the CompositionDefinition controller.
	Metrics    reconciler.MetricsRecorder
	Pluralizer pluralizerlib.PluralizerInterface
	// RemoveDanglingRBAC lets a definition's Update DELETE the bindings that name only a retired
	// controller's absent ServiceAccount (#414). False (the default) is a dry run: they are found and
	// logged, and nothing is deleted.
	RemoveDanglingRBAC bool
	// Audit records the controller's writes (core-provider#423); nil records nothing.
	Audit *auditrec.Recorder
	// WrittenBy is this binary's stamp (core-provider#669), put on every definition status this
	// controller writes. Zero leaves status.writtenBy as it is.
	WrittenBy compositiondefinitionsv1alpha1.WrittenBy
	// LeaseTimings are the composition controllers' ownership Lease timings (#660), from the same chart
	// value the controllers read (deploy.OwnershipLeaseTimingsFromEnv). Every wait on those Leases is
	// measured by them: a pool member's freshness (#653) and a controller leaving a pool (#652).
	// Required: an invalid set, zero included, is refused by Setup.
	LeaseTimings deploy.OwnershipLeaseTimings
	// InspectorKinds keeps the role with the kinds chart-inspector may read (chartInspector.kinds.mode); nil with off.
	InspectorKinds *inspectorkinds.Keeper
}

// newEventRecorders builds the controller's two events.k8s.io recorders (the throttled one and the plain
// one). Split out of Setup so a test reaches the real constructors: plumbing's Create and
// CreateWithThrottle cap a note at 1024 bytes (plumbing#259, core-provider#793); a recorder built any
// other way would lose a longer note to the apiserver.
func newEventRecorders(ctx context.Context, cfg *rest.Config, name string) (throttled, plain record.EventRecorder, err error) {
	throttled, err = eventrecorder.CreateWithThrottle(ctx, cfg, name, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("error creating event recorder: %w", err)
	}
	plain, err = eventrecorder.Create(ctx, cfg, name, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("error creating event recorder: %w", err)
	}
	return throttled, plain, nil
}

func Setup(mgr ctrl.Manager, o Options) error {
	if ManagementNamespace == "" {
		return errNoManagementNamespace
	}
	if err := o.LeaseTimings.Validate(); err != nil {
		return err
	}
	name := reconciler.ControllerName(compositiondefinitionsv1alpha1.CompositionDefinitionGroupKind)

	l := o.ControllerOptions.Logger.WithValues("controller", name)

	throttledRecorder, recorder, err := newEventRecorders(context.Background(), mgr.GetConfig(), name)
	if err != nil {
		return err
	}

	cli := mgr.GetClient()

	// Cleanup: Remove obsolete label for backward compatibility on startup
	// This handles CompositionDefinitions created before the removal of the still-exist-compositions-finalizer
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cleanupCancel()
	if err := cleanupObsoleteFinalizerLabels(cleanupCtx, cli, l); err != nil {
		l.Debug("Failed to cleanup obsolete finalizer labels on startup", "error", err)
	}

	// core-provider hosts no admission webhooks: generated CRDs use None conversion, and
	// the composition-version label is stamped by a MutatingAdmissionPolicy that must exist
	// in every cluster a composition CRD lives in (requires Kubernetes >= 1.36). On the
	// management cluster the chart ships it; for remote targets core-provider projects it
	// into the target during bootstrap (see external.ensureCompositionVersionPolicy).

	// #653: every pool member's state is its ownership Lease, seen through this clock, which the Lease
	// watch below feeds. The watch is limited to the management namespace by the manager's cache (main.go).
	leases, requeue := newLeaseClock(nil, o.LeaseTimings), &memberRequeue{}
	leaseInformer, err := mgr.GetCache().GetInformer(context.Background(), &coordinationv1.Lease{})
	if err != nil {
		return fmt.Errorf("error getting the Lease informer: %w", err)
	}
	leases.synced = leaseInformer.HasSynced
	dyn := dynamic.NewForConfigOrDie(mgr.GetConfig())
	r := reconciler.NewReconciler(mgr,
		resource.ManagedKind(compositiondefinitionsv1alpha1.CompositionDefinitionGroupVersionKind),
		reconciler.WithExternalConnecter(&connector{
			client:       kubernetes.NewForConfigOrDie(mgr.GetConfig()),
			capabilities: chart.NewCapabilitiesCache(),
			dynamic:      dyn,
			planner:      plannerFor(dyn),
			watches:      watchesFor(mgr.GetCache()),
			kube:         cli,
			apiReader:    mgr.GetAPIReader(),
			log:          l,
			recorder:     recorder,
			pluralizer:   o.Pluralizer,

			removeDanglingRBAC: o.RemoveDanglingRBAC,
			audit:              o.Audit,
			leases:             leases,
			requeue:            requeue,
			writtenBy:          o.WrittenBy,
			leaseTimings:       o.LeaseTimings,
			notices:            secretreference.NewNotices(),
			inspectorKinds:     o.InspectorKinds,
		}),
		reconciler.WithPollIntervalHook(memberPollHook(requeue)),
		// The "definition refused" line (refusallog.go). l, not a logger carrying name and namespace: the
		// line sets those keys itself.
		refusalHookOption(l),
		reconciler.WithTimeout(reconcileTimeout),
		reconciler.WithPollInterval(o.ControllerOptions.PollInterval),
		reconciler.WithLogger(l),
		reconciler.WithMetrics(o.Metrics),
		reconciler.WithRecorder(event.NewAPIRecorder(recorder)),
		reconciler.WithThrottledRecorder(event.NewAPIRecorder(throttledRecorder)),
	)

	if err := IndexControllerProfiles(context.Background(), mgr); err != nil {
		return err
	}
	disc, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		return err
	}
	metadataOnly, err := metadata.NewForConfig(mgr.GetConfig())
	if err != nil {
		return err
	}
	if err := mgr.Add(&ownerReferenceRepair{dyn: dyn, meta: metadataOnly, disc: disc, rec: recorder, log: l}); err != nil {
		return err
	}
	return definitionControllerBuilder(mgr, name, o, cli, leases).
		Complete(ratelimiter.New(name, r, o.ControllerOptions.GlobalRateLimiter))
}

// definitionControllerBuilder is the CompositionDefinition controller's sources: the definition itself and
// every object whose change wakes one. Split from Setup so a test can run these exact watches against a
// recording reconciler.
func definitionControllerBuilder(mgr ctrl.Manager, name string, o Options, cli client.Client, leases *leaseClock) *builder.Builder {
	return ctrl.NewControllerManagedBy(mgr).
		Named(name).
		WithOptions(o.ControllerOptions.ForControllerRuntime()).
		For(&compositiondefinitionsv1alpha1.CompositionDefinition{}).
		// Re-reconcile a CompositionDefinition when a Secret it references changes (its
		// chart credentials, or a kubeconfig Secret behind its KubernetesTarget), so
		// credentials rotated out-of-band (e.g. by External Secrets Operator) are picked
		// up promptly instead of waiting for the next poll.
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(enqueueForReferencedSecret(cli))).
		// Re-reconcile CompositionDefinitions when the KubernetesTarget they reference
		// changes (e.g. its kubeconfigRef is repointed).
		Watches(&compositiondefinitionsv1alpha1.KubernetesTarget{}, handler.EnqueueRequestsFromMapFunc(enqueueForKubernetesTarget(cli))).
		// Wake the other definitions on the same Kind when one is deleted or changes version, so the
		// next owner of a shared per-version controller takes it over at once (controllerowner.go).
		Watches(&compositiondefinitionsv1alpha1.CompositionDefinition{},
			handler.EnqueueRequestsFromMapFunc(enqueueSiblingDefinitions(cli)),
			builder.WithPredicates(siblingHandoverPredicate())).
		// Wake a definition when its composition controller's rollout changes state, so Ready turns
		// Available (or Unavailable) when the Deployment does, not at the next poll (controllerwatch.go).
		Watches(&appsv1.Deployment{},
			handler.EnqueueRequestsFromMapFunc(enqueueForControllerDeployment(cli)),
			builder.WithPredicates(controllerDeploymentPredicate())).
		// #653: a pool member's state is its Lease. A holder that changes, a Lease created or deleted,
		// and a renewal after a silence wake the definitions it is for; a renewal does not.
		Watches(&coordinationv1.Lease{}, leaseHandler(leases, cli)).
		// #885 b: ApiRefRBACComplete reads the apiRef Roles that exist, so a Role or RoleBinding written,
		// re-stamped or pruned by the Roles reconciler wakes its definition: the condition follows the
		// Roles instead of waiting for the next poll (apirefrolescheck.go). The manager's cache holds only
		// the apiRef-labelled ones (main.go).
		Watches(&rbacv1.Role{}, handler.EnqueueRequestsFromMapFunc(enqueueForApiRefRole), builder.WithPredicates(apiRefRolePredicate())).
		Watches(&rbacv1.RoleBinding{}, handler.EnqueueRequestsFromMapFunc(enqueueForApiRefRole), builder.WithPredicates(apiRefRolePredicate())).
		// #901: a ControllerProfile created, changed or deleted wakes every definition that references it
		// (the index IndexControllerProfiles registers, which the manager needs before this runs): a change
		// rolls their controllers, a deletion reports NotFound, and a profile created AFTER its definition
		// clears NotFound and renders, with no edit of the definition.
		Watches(&compositiondefinitionsv1alpha1.ControllerProfile{}, handler.EnqueueRequestsFromMapFunc(enqueueForControllerProfile(cli)))
}

// IndexControllerProfiles registers the cache index on spec.controller.profile that
// enqueueForControllerProfile lists definitions by. Setup calls it; a test that builds the controller's
// sources with definitionControllerBuilder must too.
func IndexControllerProfiles(ctx context.Context, mgr ctrl.Manager) error {
	return mgr.GetFieldIndexer().IndexField(ctx, &compositiondefinitionsv1alpha1.CompositionDefinition{}, ControllerProfileIndex, controllerProfileIndexFunc)
}

// enqueueForReferencedSecret maps a Secret event to reconcile requests for every
// CompositionDefinition that references it - directly as chart credentials, or
// transitively via a KubernetesTarget whose kubeconfigRef points at the Secret.
func enqueueForReferencedSecret(cli client.Client) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		secret, ok := obj.(*corev1.Secret)
		if !ok {
			return nil
		}

		// Namespaced keys (target-namespace/target-name) of KubernetesTargets whose kubeconfig
		// lives in this Secret. A CompositionDefinition resolves its targetRef in its OWN
		// namespace, so the match must be on (namespace, name), not name alone.
		targets := map[targetKey]bool{}
		var targetList compositiondefinitionsv1alpha1.KubernetesTargetList
		if err := cli.List(ctx, &targetList); err == nil {
			for i := range targetList.Items {
				ref := targetList.Items[i].Spec.KubeconfigRef
				if ref.Namespace == secret.Namespace && ref.Name == secret.Name {
					targets[targetKey{namespace: targetList.Items[i].Namespace, name: targetList.Items[i].Name}] = true
				}
			}
		}

		var list compositiondefinitionsv1alpha1.CompositionDefinitionList
		if err := cli.List(ctx, &list); err != nil {
			return nil
		}

		var reqs []reconcile.Request
		for i := range list.Items {
			cd := &list.Items[i]
			if compositionReferencesChartSecret(cd, secret.Namespace, secret.Name) ||
				compositionReferencesTargetIn(cd, targets) {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cd)})
			}
		}
		return reqs
	}
}

// enqueueForKubernetesTarget maps a KubernetesTarget event to reconcile requests for
// every CompositionDefinition referencing it.
func enqueueForKubernetesTarget(cli client.Client) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		kt, ok := obj.(*compositiondefinitionsv1alpha1.KubernetesTarget)
		if !ok {
			return nil
		}

		var list compositiondefinitionsv1alpha1.CompositionDefinitionList
		if err := cli.List(ctx, &list); err != nil {
			return nil
		}

		var reqs []reconcile.Request
		for i := range list.Items {
			cd := &list.Items[i]
			if compositionReferencesTargetIn(cd, map[targetKey]bool{{namespace: kt.Namespace, name: kt.Name}: true}) {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cd)})
			}
		}
		return reqs
	}
}

// compositionReferencesChartSecret reports whether cd uses the Secret ns/name as its
// chart repository credentials.
func compositionReferencesChartSecret(cd *compositiondefinitionsv1alpha1.CompositionDefinition, ns, name string) bool {
	credNS, credName, ok := cd.Spec.Chart.CredentialSecret()
	return ok && credNS == ns && credName == name
}

// targetKey identifies a KubernetesTarget by its namespace and name. targetRefs resolve
// same-namespace, so a CompositionDefinition maps to a KubernetesTarget only when their
// namespaces match.
type targetKey struct {
	namespace string
	name      string
}

// compositionReferencesTargetIn reports whether cd's deploy.targetRef names one of the
// given KubernetesTargets. The match is on (namespace, name): cd's targetRef resolves in
// cd's OWN namespace, so a same-named target in a different namespace is not a match.
func compositionReferencesTargetIn(cd *compositiondefinitionsv1alpha1.CompositionDefinition, targets map[targetKey]bool) bool {
	d := cd.Spec.Deploy
	if d == nil || d.TargetRef == nil {
		return false
	}
	return targets[targetKey{namespace: cd.Namespace, name: d.TargetRef.Name}]
}

// cleanupObsoleteFinalizerLabels removes the obsolete "composition.krateo.io/still-exist-compositions-finalizer" label
// from all CompositionDefinitions for backward compatibility. This handles resources created before the label was removed.
func cleanupObsoleteFinalizerLabels(ctx context.Context, kube client.Client, log logging.Logger) error {
	const obsoleteLabel = "composition.krateo.io/still-exist-compositions-finalizer"

	list := &compositiondefinitionsv1alpha1.CompositionDefinitionList{}
	if err := kube.List(ctx, list); err != nil {
		return fmt.Errorf("error listing CompositionDefinitions: %w", err)
	}

	if len(list.Items) == 0 {
		log.Debug("No CompositionDefinitions found for cleanup")
		return nil
	}

	cleaned := 0
	for i := range list.Items {
		cr := &list.Items[i]
		if cr.Labels != nil {
			if _, exists := cr.Labels[obsoleteLabel]; exists {
				delete(cr.Labels, obsoleteLabel)
				if err := kube.Update(ctx, cr); err != nil {
					log.Debug("Failed to remove obsolete finalizer label", "name", cr.Name, "namespace", cr.Namespace, "error", err)
					continue
				}
				cleaned++
				log.Debug("Removed obsolete finalizer label", "name", cr.Name, "namespace", cr.Namespace)
			}
		}
	}

	if cleaned > 0 {
		log.Info("Cleanup completed", "removed_labels", cleaned)
	}
	return nil
}

type connector struct {
	dynamic dynamic.Interface
	client  kubernetes.Interface
	// capabilities caches, per target cluster, the served API versions a chart render sees (#909);
	// shared by every pass.
	capabilities *chart.CapabilitiesCache
	kube         client.Client
	// apiReader reads directly from the API server (bypassing the controller-runtime cache) so
	// Observe can re-read the CompositionDefinition fresh — see external.apiReader / D3.
	apiReader  client.Reader
	log        logging.Logger
	recorder   record.EventRecorder
	pluralizer pluralizerlib.PluralizerInterface

	removeDanglingRBAC bool
	audit              *auditrec.Recorder
	// inspectorKinds: see Options.InspectorKinds.
	inspectorKinds *inspectorkinds.Keeper

	// leases and requeue: a pool member's state, by its ownership Lease (#653, memberlease.go).
	leases  *leaseClock
	requeue *memberRequeue

	// writtenBy is this binary's stamp (#669, Options.WrittenBy).
	writtenBy compositiondefinitionsv1alpha1.WrittenBy

	// leaseTimings: see Options.LeaseTimings.
	leaseTimings deploy.OwnershipLeaseTimings

	// planner resolves each composition's apiRef read-set (#691), shared with the Roles reconciler.
	planner *apiRefPlanner
	// watches owns the per-version composition metadata watches (#885 d), shared with the three
	// reconcilers that start them.
	watches *compositionWatches
	// notices is what was said about the Secret references that would be refused (secretreference.go).
	notices *secretreference.Notices
}

func (c *connector) Connect(ctx context.Context, mg resource.Managed) (reconciler.ExternalClient, error) {
	cr, ok := mg.(*compositiondefinitionsv1alpha1.CompositionDefinition)
	if !ok {
		return nil, fmt.Errorf(errNotCR)
	}

	log := c.log.WithValues("name", cr.Name, "namespace", cr.Namespace)

	// #669. Connect is the first of core-provider's code in a pass, and provider-runtime writes the
	// status at the end of every pass that reaches it, including one whose Connect fails (a remote
	// target that cannot be reached). Stamped here so that write names this binary too. Observe
	// stamps again after its live re-read, which replaces the status this one was put on.
	storedStamp := cr.Status.WrittenBy.DeepCopy()
	writtenby.Set(cr, c.writtenBy)

	ext := &external{
		writtenBy:   c.writtenBy,
		storedStamp: storedStamp,

		audit:        c.audit,
		planner:      c.planner,
		watches:      c.watches,
		mgmt:         c.kube,
		mgmtDynamic:  c.dynamic,
		apiReader:    c.apiReader,
		kube:         c.kube,
		dynamic:      c.dynamic,
		client:       c.client,
		capabilities: c.capabilities,
		log:          log,
		rec:          c.recorder,
		pluralizer:   c.pluralizer,

		removeDanglingRBAC: c.removeDanglingRBAC,
		inspectorKinds:     c.inspectorKinds,
		leases:             c.leases,
		requeue:            c.requeue,
		leaseTimings:       c.leaseTimings,
		notices:            c.notices,
	}

	// When the CompositionDefinition targets a remote cluster, the generated CRD, its
	// RBAC and the composition-dynamic-controller are deployed there. The
	// CompositionDefinition resource and its referenced secrets stay in the management
	// cluster, so mgmt keeps pointing at the local cluster.
	if clusterkube.IsRemote(cr.Spec.Deploy) {
		// The KubernetesTarget is namespaced and resolved in the CompositionDefinition's
		// own namespace.
		tc, err := clusterkube.Remote(ctx, c.kube, cr.Namespace, cr.Spec.Deploy)
		if err != nil {
			// #779: a definition being deleted whose target cannot be resolved (the KubernetesTarget or
			// its kubeconfig Secret is gone or unreadable) is held, or released under
			// core.krateo.io/abandon-remote-seed, by remoteDeleteGate in Observe. An error here would
			// make the runtime report Deleting for ever with no override.
			//
			// A kubeconfigRef that is refused goes to Observe too, which says so on Ready before it touches a
			// cluster: the clients of ext are still the management cluster's.
			if meta.WasDeleted(cr) || pullsecret.AsRefusal(err) != nil {
				ext.remote = true
				ext.targetErr = err
				return ext, nil
			}
			return nil, err
		}
		ext.kube = tc.Kube
		ext.dynamic = tc.Dynamic
		ext.client = tc.Clientset
		ext.remote = true
		ext.secretResourceVersion = tc.SecretResourceVersion
		ext.targetAuthnURL = tc.AuthnURL
		ext.authnURLRefusal = tc.AuthnURLRefusal.IfOn()
		log.Debug("Deploying to remote target cluster", "host", tc.Config.Host)
	}

	return ext, nil
}

type external struct {
	// clock is the time source for the chart-fetch grace (#773); nil is time.Now.
	clock func() time.Time
	// chartReplicas is the replica count a released controller is restored to (the chart's
	// cdc.replicaCount); nil reads it from the shipped Deployment template (wakeReplicas).
	chartReplicas func(schema.GroupVersionResource) (int32, error)
	// planner: see connector.planner.
	planner *apiRefPlanner
	// watches: see connector.watches; nil retires nothing.
	watches *compositionWatches
	// roles is what planApiRef read of the apiRef Roles that exist, for this pass (#885 b); nil when
	// the pass did not read them.
	roles *rolesState
	// audit records this reconcile's writes (core-provider#423); nil records nothing.
	audit *auditrec.Recorder
	// mgmt is the management-cluster client: it holds the CompositionDefinition
	// resource, the chart/credentials secrets, and is where status is persisted.
	mgmt client.Client
	// mgmtDynamic is the hub (management-cluster) dynamic client. Unlike dynamic (below), which
	// Connect swaps to the spoke for a remote CD, mgmtDynamic always points at the hub. It lets the
	// remote branch apply the generated composition CRD onto the hub as well as the spoke, so the
	// desired Composition can be authored/validated on the hub
	// (docs/design/remote-composition-mirror.md).
	mgmtDynamic dynamic.Interface
	// apiReader reads the CompositionDefinition straight from the API server, bypassing the
	// controller-runtime cache. Observe re-reads the CR through it so a lagging informer cache
	// cannot make the engine reconcile a stale spec.chart.version (D3).
	apiReader client.Reader
	// kube, dynamic and client target the cluster where the generated CRD, RBAC and the
	// composition-dynamic-controller are deployed (local == mgmt, or a remote target).
	dynamic dynamic.Interface
	kube    client.Client
	client  kubernetes.Interface
	// capabilities: see connector.capabilities; nil renders with chart.DefaultCapabilities, which
	// records Source "default".
	capabilities *chart.CapabilitiesCache
	log          logging.Logger
	rec          record.EventRecorder
	pluralizer   pluralizerlib.PluralizerInterface

	// remote is true when the target is a remote cluster; secretResourceVersion is the
	// resourceVersion of the kubeconfig Secret used to reach it.
	remote                bool
	secretResourceVersion string
	// targetAuthnURL is the remote KubernetesTarget's spec.authnUrl (#251 item 4); empty for a local
	// definition or when unset. Read through controllerAuthnURL, never directly.
	targetAuthnURL string

	// removeDanglingRBAC: see Options.RemoveDanglingRBAC.
	removeDanglingRBAC bool
	// inspectorKinds: see Options.InspectorKinds.
	inspectorKinds *inspectorkinds.Keeper

	// remoteHooks replaces the steps of the remote seed and teardown that need a registry, the chart
	// getter or the cdc ConfigMap template, so a test can drive seedRemoteTargetIfNeeded and
	// teardownRemoteSeedIfNeeded. Production leaves it zero (every field then defaults to the real step).
	remoteHooks remoteSeedHooks

	// targetErr is why Connect could not build the target's clients, for a remote definition being
	// deleted (#779; remoteDeleteGate reads it) and for one whose target's kubeconfigRef is refused. Nil
	// otherwise. While it is set, kube, dynamic and client are NOT the target's.
	targetErr error
	// authnURLRefusal is why the target's spec.authnUrl is not used (secretreference.go); nil otherwise.
	authnURLRefusal *pullsecret.Refusal
	// notices: see connector.notices.
	notices *secretreference.Notices

	leases  *leaseClock
	requeue *memberRequeue
	// leaseTimings: see Options.LeaseTimings. A controller leaving a pool is waited for by them.
	leaseTimings deploy.OwnershipLeaseTimings

	// specJudged is set by markSpecJudged: this pass reached a place that decides Ready from the current
	// spec. The external is built per pass (Connect), so it starts false. See generationNotObserved.
	specJudged bool

	// writtenBy is this binary's stamp (#669, Options.WrittenBy).
	writtenBy compositiondefinitionsv1alpha1.WrittenBy

	// storedStamp is status.writtenBy as Connect read it, before it stamped: what Observe puts back when
	// its pass does not re-assert Ready (see Observe).
	storedStamp *compositiondefinitionsv1alpha1.WrittenBy
}

// setTargetStatus records where the controller is deployed and whether that cluster is
// reachable, by probing the target cluster's discovery endpoint.
func (e *external) setTargetStatus(cr *compositiondefinitionsv1alpha1.CompositionDefinition) {
	mode := compositiondefinitionsv1alpha1.DeploymentModeLocal
	if clusterkube.IsRemote(cr.Spec.Deploy) {
		mode = compositiondefinitionsv1alpha1.DeploymentModeRemote
	}

	ts := &compositiondefinitionsv1alpha1.TargetStatus{Mode: string(mode)}
	if e.client == nil || e.targetErr != nil { // Connect could not resolve the target (#779)
		ts.ConnectionStatus = "Down"
	} else if v, err := e.client.Discovery().ServerVersion(); err == nil {
		ts.ConnectionStatus = "Healthy"
		ts.Version = v.GitVersion
	} else {
		ts.ConnectionStatus = "Down"
	}
	if e.remote {
		ts.KubeconfigSecretResourceVersion = e.secretResourceVersion
	}

	cr.Status.Target = ts
}

// renderCapabilities is the .Capabilities of the chart render: the discovery of the cluster the
// definition deploys to. e.client is that cluster's client (Connect swaps in the remote target's
// clientset for a remote definition), so a remote definition is rendered against the TARGET's served
// APIs, never the management cluster's. The cache is keyed per cluster.
func (e *external) renderCapabilities(cr *compositiondefinitionsv1alpha1.CompositionDefinition) (chart.Capabilities, error) {
	if e.capabilities == nil || e.client == nil {
		return chart.DefaultCapabilities(), nil
	}
	key := "local"
	if e.remote && cr.Spec.Deploy != nil && cr.Spec.Deploy.TargetRef != nil {
		key = "remote/" + cr.Namespace + "/" + cr.Spec.Deploy.TargetRef.Name
	}
	return e.capabilities.Get(key, e.client.Discovery())
}

// ensureCompositionVersionPolicy makes sure the cluster-wide composition-version
// MutatingAdmissionPolicy is present and current in the cluster the compositions live in. The
// label it stamps is what per-version listing/migration and safe deletion rely on.
//
// The two targets get different treatment, and the difference is the point.
//
// REMOTE: project it. Create-if-absent, so it never fights a chart- or operator-managed policy
// already present in the target, then migrate a pre-#66 one. Fatal on error: without the policy
// nothing in the target stamps the label, and every composition there is invisible to its cdc.
//
// LOCAL: migrate only, never create. The chart owns this object on the management cluster (on
// krateo-057 it is helm release `installer` in `krateo-system`, via the core-provider subchart),
// so creating it from here would produce an object without helm's ownership metadata and the next
// `helm upgrade` would fail with "invalid ownership metadata" — wedging the umbrella over an
// object the chart installs anyway.
//
// The local migration is deliberately NOT fatal. It is a stopgap for clusters still carrying the
// pre-#66 ApplyConfiguration mutation (#173); the real repair is the corrected chart, which lands
// on the next roll. Failing the reconcile because a best-effort migration failed would trade a
// latent admission bug for a certain reconcile wedge, which is the wrong direction — the same
// reasoning as Delete's non-fatal RBAC refresh in #167.
func (e *external) ensureCompositionVersionPolicy(ctx context.Context) error {
	if !e.remote {
		if err := policy.UpgradeLegacyCompositionVersionPolicy(ctx, e.kube); err != nil {
			e.log.Info("Skipped composition-version policy migration",
				"reason", err.Error(),
				"effect", "a pre-#66 ApplyConfiguration mutation may still be in place; see core-provider#173")
		}
		return nil
	}
	if err := policy.EnsureCompositionVersionPolicy(ctx, e.kube); err != nil {
		return fmt.Errorf("error projecting composition-version policy into target: %w", err)
	}
	return nil
}

// deleteUndeployOptions are the options of the teardown of a definition (Delete): the Undeploy of each
// version it ran and of the current one. KeepApiRefRoles is NOT set: this is the one path that removes
// a version's apiRef Roles itself, because there is no successor version for the Roles reconciler to
// wait for (#885 b). The version-retire path is retiredUndeployOptions, which keeps them.
func (e *external) deleteUndeployOptions(cr *compositiondefinitionsv1alpha1.CompositionDefinition,
	spec *compositiondefinitionsv1alpha1.ChartInfo, gvr schema.GroupVersionResource, skipCRD, remote bool) deploy.UndeployOptions {
	return deploy.UndeployOptions{
		DiscoveryClient:        memory.NewMemCacheClient(e.client.Discovery()),
		Spec:                   spec,
		KubeClient:             e.kube,
		GVR:                    gvr,
		Namespace:              cr.Namespace,
		DefinitionName:         cr.Name,
		ControllerNamespace:    controllerNamespace(cr),
		SkipCRD:                skipCRD,
		DynamicClient:          e.dynamic,
		HubDynamicClient:       e.mgmtDynamic,
		RBACFolderPath:         CDCrbacConfigFolder,
		DeploymentTemplatePath: CDCtemplateDeploymentPath,
		ServiceTemplatePath:    ServiceTemplatePath,
		ConfigmapTemplatePath:  CDCtemplateConfigmapPath,
		JsonSchemaTemplatePath: JSONSchemaTemplateConfigmapPath,
		AuthnNamespace:         AuthnNamespace,
		LocalPools:             !remote,
		ApiRefPerNamespace:     !remote,
		LeaseTimings:           e.leaseTimings,
	}
}

// versionReferencedByAnotherDefinition reports whether any CompositionDefinition OTHER than
// (selfName/selfNamespace) currently targets the given generated GVK (group+kind+version). It
// is the reference count behind safe version retirement: a per-(CRD,version) dynamic controller
// is shared by every definition on that version, so it may only be torn down once no other
// definition still needs it.
func (e *external) versionReferencedByAnotherDefinition(ctx context.Context, gvk schema.GroupVersionKind, selfName, selfNamespace string) (bool, error) {
	cds, err := getters.GetCompositionDefinitionsWithVersion(ctx, e.mgmt, gvk)
	if err != nil {
		return false, err
	}
	for i := range cds {
		if cds[i].Name == selfName && cds[i].Namespace == selfNamespace {
			continue
		}
		return true, nil
	}
	return false, nil
}

// prunedFieldsDetail says where the discarded values went. When they did not fit, the honest answer
// is nowhere (#377): spec values stay out of the controller log, which reaches further than the
// object does. This sentence used to name that log as their home, so an operator went looking for
// values that were never written.
func prunedFieldsDetail(stashed bool) string {
	if stashed {
		return "the dropped values are recorded in the " + getters.PrunedFieldsAnnotation + " annotation"
	}
	return "the dropped values were too large to record and are not kept anywhere in the cluster: restore them from your source manifest"
}

// migrationLossOptions arms the #188 field-loss detection for one transition.
//
// The version migration can only move an instance's krateo.io/composition-version label by
// WRITING the instance through that version's endpoint — the admission policy stamps the
// request's version on every write, so there is no other way to set it. When the target
// version's schema is narrower than the one the instance was authored at, that write discards
// every spec field the target does not declare. The transition is allowed to proceed (a
// rollback must not be blocked, and the discarded fields usually mean nothing to the version
// being rolled back to), but it is no longer silent: the dropped subtree is recorded on the
// object itself and surfaced as an Event.
//
// Returns options without a target schema — detection off, migration unchanged — when that schema cannot
// be read. This is a diagnostic; it must never be the reason a migration fails.
func (e *external) migrationLossOptions(ctx context.Context, gvr schema.GroupVersionResource, log logging.Logger) getters.MigrationOptions {
	live, err := crdclient.Get(ctx, e.kube, gvr.GroupResource())
	if err != nil || live == nil {
		log.Debug("Field-loss detection disabled: CRD unreadable", "gvr", gvr.String())
		return getters.MigrationOptions{}
	}

	var target *apiextensionsv1.JSONSchemaProps
	var known []string
	for _, v := range live.Spec.Versions {
		known = append(known, v.Name)
		if v.Name == gvr.Version && v.Schema != nil {
			target = v.Schema.OpenAPIV3Schema
		}
	}
	st, err := fieldloss.Structural(target)
	if err != nil {
		log.Debug("Field-loss detection disabled: target schema unusable",
			"gvr", gvr.String(), "error", err.Error())
		return getters.MigrationOptions{KnownVersions: known}
	}

	return getters.MigrationOptions{
		KnownVersions: known,
		TargetSchema:  st,
		OnLoss: func(obj *unstructured.Unstructured, rep fieldloss.Report, stashed bool) {
			if e.rec == nil {
				return
			}
			e.rec.Eventf(obj, nil, corev1.EventTypeWarning, "CompositionFieldsPruned", "VersionMigration",
				"Migration to %s discarded spec fields the target version does not declare: %s — %s",
				gvr.Version, strings.Join(rep.Paths, ", "), prunedFieldsDetail(stashed))
		},
	}
}

// prunableServedVersions inspects the live CRD and returns the served versions that are safe to
// prune: not the current version (gvk.Version), not "vacuum" (the storage version), not referenced
// by any OTHER CompositionDefinition, and with no Composition carrying their
// krateo.io/composition-version label. SHARED by Observe (to report not-up-to-date so Update
// re-runs the prune to completion) and pruneStaleServedVersions — using the SAME predicate for the
// drive condition and the actual prune is what prevents an Observe<->Update ping-pong. `kept` is the
// per-version keep reasons (logging only).
func (e *external) prunableServedVersions(ctx context.Context, gvk schema.GroupVersionKind, gvr schema.GroupVersionResource, selfName, selfNamespace string) (prunable, kept []string, err error) {
	crd, err := crdclient.Get(ctx, e.kube, gvr.GroupResource())
	if err != nil {
		return nil, nil, fmt.Errorf("fetching CRD: %w", err)
	}
	if crd == nil {
		return nil, nil, nil
	}

	// #189: every check below selects instances BY LABEL, and so does the migration that is
	// supposed to have rewritten them. An instance whose krateo.io/composition-version label is
	// absent — the policy-absence gap — or names a version the CRD no longer carries is invisible
	// to both: never rewritten, and never counted as a reason to keep the version it may still be
	// ENCODED at.
	//
	// Pruning a version that still has objects encoded at it is not recoverable by the apiserver:
	// the prune first trims status.storedVersions, which is the very interlock that would
	// otherwise refuse the removal ("must remain in spec.versions until a storage migration
	// ensures no data remains persisted"), and every read of the Kind then fails with
	// "request to convert CR from an invalid group/version". So when ANY instance is unaccounted
	// for, prune nothing — a CRD carrying a stale served version is harmless next to a Kind that
	// cannot be read.
	var knownVersions []string
	for _, v := range crd.Spec.Versions {
		knownVersions = append(knownVersions, v.Name)
	}
	unaccounted, err := getters.GetUnaccountedCompositions(ctx, e.dynamic, gvr, knownVersions)
	if err != nil {
		return nil, nil, fmt.Errorf("checking for compositions with no usable version label: %w", err)
	}
	if unaccounted != nil && len(unaccounted.Items) > 0 {
		names := make([]string, 0, len(unaccounted.Items))
		for i := range unaccounted.Items {
			if i == 3 {
				names = append(names, fmt.Sprintf("...and %d more", len(unaccounted.Items)-3))
				break
			}
			names = append(names, unaccounted.Items[i].GetNamespace()+"/"+unaccounted.Items[i].GetName())
		}
		return nil, []string{fmt.Sprintf("ALL:unaccounted-instances=%d:%v", len(unaccounted.Items), names)}, nil
	}

	for _, v := range crd.Spec.Versions {
		if v.Name == "vacuum" || v.Name == gvk.Version {
			continue // never the storage version or the current served version
		}
		referenced, refErr := e.versionReferencedByAnotherDefinition(ctx, schema.GroupVersionKind{
			Group: gvk.Group, Kind: gvk.Kind, Version: v.Name,
		}, selfName, selfNamespace)
		if refErr != nil {
			return nil, nil, fmt.Errorf("checking references for version %s: %w", v.Name, refErr)
		}
		if referenced {
			kept = append(kept, v.Name+":referenced")
			continue // another definition is still on this version
		}
		insts, listErr := getters.GetCompositionsByVersionLabel(ctx, e.dynamic,
			schema.GroupVersionResource{Group: gvr.Group, Version: v.Name, Resource: gvr.Resource}, v.Name)
		if listErr != nil {
			return nil, nil, fmt.Errorf("listing instances for version %s: %w", v.Name, listErr)
		}
		if insts != nil && len(insts.Items) > 0 {
			kept = append(kept, fmt.Sprintf("%s:instances=%d", v.Name, len(insts.Items)))
			continue // an instance still carries this version's label
		}
		// A HELM RELEASE REVISION may still NAME this version in its stored manifest (#305), and
		// neither term above can see that. Only a revision helm will read counts: each release's
		// latest and last deployed revision (#471, Diego 2026-11-13); a superseded older one is read
		// only by a manual `helm rollback`, and counting it held every old version until history
		// rotated. See package releaseref.
		//
		// A PARENT composition's chart renders CHILD composition CRs, so the parent's stored
		// manifest names the child's served version. helm must read that manifest back to compute a
		// diff, so pruning the version wedges the parent indefinitely:
		//
		//	reconciling helm chart: reconcile: building current resource list: [resource mapping
		//	not found for ... no matches for kind "BaremetalHost" in version
		//	"composition.krateo.io/v0-6-1" ... ensure CRDs are installed first]
		//
		// A controller restart does not clear it, and nothing the chart author can do avoids it —
		// the stale reference is inside helm's own stored manifest. The other two terms ask who
		// DECLARES the version and who is LABELLED with it; this one asks what is STORED against
		// it, which is the question helm will actually ask later.
		//
		// WHY NOT LEAVE THIS TO plumbing's dropUnservedFromStoredManifest: that repair exists for
		// exactly this case and did not fire (#305). It runs AFTER the prune, so it is racing the
		// thing it exists to survive, and it decides what to drop using a RESTMapper that may still
		// know the pruned version — so it can report "nothing to repair" about a version that is
		// already gone. Refusing to prune does not race.
		//
		// The trade is deliberate and asymmetric: a lingering served version costs a little schema
		// surface, a stranded revision costs the composition entirely. So an error here keeps the
		// version rather than pruning it.
		//
		// The Kind is part of the question (#486): helm maps a stored document by its own Kind, so a
		// revision declaring ANOTHER composition Kind at this apiVersion (they all share the group, and
		// versions are chart versions) cannot be stranded by pruning this Kind's version.
		refs, relErr := releaseref.ReferencingReleases(ctx, e.kube,
			schema.GroupVersionKind{Group: gvk.Group, Version: v.Name, Kind: gvk.Kind})
		if relErr != nil {
			return nil, nil, fmt.Errorf("checking helm releases referencing version %s: %w", v.Name, relErr)
		}
		if len(refs) > 0 {
			names := make([]string, 0, len(refs))
			for i := range refs {
				if i == 3 {
					names = append(names, fmt.Sprintf("...and %d more", len(refs)-3))
					break
				}
				names = append(names, refs[i].String())
			}
			kept = append(kept, fmt.Sprintf("%s:release-revisions=%d:%v", v.Name, len(refs), names))
			continue // a stored manifest still names this version
		}
		// #1052: a Role or RoleBinding that belongs to a composition names a version too. Those whose
		// composition exists are moved right before the version goes; any other holds it.
		stuck, ownErr := e.heldByOwnerReferences(ctx, schema.GroupVersionKind{Group: gvk.Group, Version: v.Name, Kind: gvk.Kind}, gvr)
		if ownErr != nil {
			return nil, nil, fmt.Errorf("checking owner references to version %s: %w", v.Name, ownErr)
		}
		if len(stuck) > 0 {
			kept = append(kept, fmt.Sprintf("%s:owner-references=%d:%s", v.Name, len(stuck), someOf(stuck)))
			continue
		}
		prunable = append(prunable, v.Name)
	}
	return prunable, kept, nil
}

// pruneStaleServedVersions removes the prune-eligible served versions (per prunableServedVersions)
// from the generated CRD, so a CRD does not accumulate every version hop's served version forever
// (#103) — dead weight, and a stale served endpoint a client can pick that silently prunes fields
// written through it. The current version and vacuum (storage) are always kept. Applied via
// kube.Apply (get-fresh-resourceVersion + retry-on-conflict), not a bare client Update, because
// right after a new version is appended the apiserver churns the CRD status (acceptedNames /
// per-version established conditions) and a non-retrying Update would lose the resourceVersion race.
// Driven to completion by the matching check in Observe. Returns the versions it removed from the CRD
// (none when nothing was due, or nothing was left to remove).
func (e *external) pruneStaleServedVersions(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind, gvr schema.GroupVersionResource) (pruned []string, err error) {
	prunable, kept, err := e.prunableServedVersions(ctx, gvk, gvr, cr.Name, cr.Namespace)
	if err != nil {
		return nil, err
	}
	cr.Status.ServedVersionsHeld = heldVersions(kept) // #471, as Observe records it
	// #454: only a version that has stayed eligible for the grace window is pruned; the rest wait in
	// status.servedVersionsPendingPrune, each on its own clock (prunesDue).
	due := applyPruneGrace(cr, prunable, time.Now())
	// INFO (not Debug) so the prune decision is visible in the engine's default log level (#103).
	e.log.Info("served-version prune evaluation", "gvr", gvr.String(), "current", gvk.Version,
		"prunable", prunable, "due", due, "grace", servedVersionPruneGrace.String(), "kept", kept)
	if len(due) == 0 {
		return nil, nil
	}
	prunable = due
	crd, err := crdclient.Get(ctx, e.kube, gvr.GroupResource())
	if err != nil {
		return nil, fmt.Errorf("fetching CRD for prune: %w", err)
	}
	pruneSet := map[string]bool{}
	for _, v := range prunable {
		pruneSet[v] = true
	}
	if err := e.moveOwnerReferences(ctx, gvk, gvr, crd, pruneSet); err != nil {
		return nil, fmt.Errorf("prune: %w", err)
	}
	// storedVersions first, then spec.versions: the one removal shared with the add (#484).
	removed, err := crdclient.DropVersions(ctx, e.kube, crd, pruneSet)
	if err != nil {
		return nil, fmt.Errorf("prune: %w", err)
	}
	if !removed {
		return nil, nil
	}
	// #633: the prune is applied to the CRD as the apiserver holds it on this attempt, not to the
	// (possibly cached) copy read above, so another writer's change made in between survives.
	if err := crdclient.ApplyProjected(ctx, e.dynamic, crd, func(current *apiextensionsv1.CustomResourceDefinition) (*apiextensionsv1.CustomResourceDefinition, error) {
		crdutils.RemoveStaleVersions(current, pruneSet)
		return current, nil
	}); err != nil {
		return nil, fmt.Errorf("applying pruned CRD: %w", err)
	}
	e.log.Info("Pruned stale served versions from CRD", "gvr", gvr.String(), "pruned", prunable)
	e.moveLateOwnerReferences(ctx, gvk, gvr, crd, pruneSet)
	// #885 d: a version that left the CRD has nothing to watch. The retirement of its controller ran
	// while it was still served, so this is where its composition watches go.
	for _, v := range prunable {
		e.retireCompositionWatches(ctx, gvk.Kind, schema.GroupVersionResource{Group: gvr.Group, Version: v, Resource: gvr.Resource}, cr.Name, cr.Namespace)
	}
	// #885 b: a version that left the CRD is "gone" for the apiRef Roles too: the Roles reconciler
	// removes its Roles once the current version's are confirmed, and nothing else wakes it for this.
	if e.planner != nil && e.planner.kick != nil && !e.remote {
		e.planner.kick(client.ObjectKeyFromObject(cr))
	}
	// #776: the policy of a version that is gone matches nothing and must not outlive it. Best effort:
	// the sweep in ensureNumberOrStringPolicy removes what this leaves.
	for _, v := range prunable {
		if err := policy.DeleteNumberOrStringVersion(ctx, e.kube, gvr.Resource+"."+gvr.Group, v); err != nil {
			e.log.Info("Could not delete the number|string admission policy of a pruned version", "version", v, "error", err.Error())
		}
	}
	return prunable, nil
}

// encodeStatusDataTemplate serializes the CompositionDefinition's statusDataTemplate to the
// engine's JSON wire format ([{forPath,expression}]) for delivery to the CDC via its
// ConfigMap (COMPOSITION_CONTROLLER_STATUS_DATA_TEMPLATE). Empty when nothing is declared.
func encodeStatusDataTemplate(cr *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	if len(cr.Spec.StatusDataTemplate) == 0 {
		return ""
	}
	type wire struct {
		ForPath    string `json:"forPath"`
		Expression string `json:"expression"`
	}
	ws := make([]wire, 0, len(cr.Spec.StatusDataTemplate))
	for i := range cr.Spec.StatusDataTemplate {
		m := &cr.Spec.StatusDataTemplate[i]
		ws = append(ws, wire{ForPath: m.ForPath, Expression: m.Expression})
	}
	b, err := json.Marshal(ws)
	if err != nil {
		return ""
	}
	return string(b)
}

// encodeApiRefExtras serializes the CompositionDefinition's apiRef.extras (the inline,
// author-declared static map, snowplow spec.apiRef.extras) to a compact JSON object for
// delivery to the CDC via COMPOSITION_CONTROLLER_API_REF_EXTRAS. Empty when no apiRef or no
// extras are declared.
func encodeApiRefExtras(cr *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	if cr.Spec.ApiRef == nil || cr.Spec.ApiRef.Extras == nil {
		return ""
	}
	// Extras is an apiextensionsv1.JSON; its Raw is already the JSON encoding.
	return string(cr.Spec.ApiRef.Extras.Raw)
}

// apiRefName / apiRefNamespace return the referenced RESTAction coordinates, or "" when no
// apiRef is declared (which disables ".api" resolution in the CDC).
func apiRefName(cr *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	if cr.Spec.ApiRef == nil {
		return ""
	}
	return cr.Spec.ApiRef.Name
}

// apiRefDelegation is the definition's declared spec.apiRef.delegation (#405), or nil.
func apiRefDelegation(cr *compositiondefinitionsv1alpha1.CompositionDefinition) *compositiondefinitionsv1alpha1.ApiRefDelegation {
	if cr.Spec.ApiRef == nil {
		return nil
	}
	return cr.Spec.ApiRef.Delegation
}

func apiRefNamespace(cr *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	if cr.Spec.ApiRef == nil {
		return ""
	}
	return cr.Spec.ApiRef.Namespace
}

// statusFieldsFromSpec maps the CompositionDefinition's statusDataTemplate declarations to
// the generation package's decoupled StatusField list (used to validate and to inject the
// declared properties into the generated CRD's status schema).
func statusFieldsFromSpec(cr *compositiondefinitionsv1alpha1.CompositionDefinition) []crdutils.StatusField {
	return crdutils.StatusFieldsFromSpec(cr)
}

// seedReadyIfAbsent gives a CompositionDefinition a Ready condition before any work that can fail.
//
// Observe's error paths return bare, so a definition that fails before anything sets Ready ends up
// carrying Synced=False and NO Ready condition at all. That is worse than Ready=False: a sweep
// filtering `Ready != True` catches it, but one filtering `Ready == False` reports a clean fleet,
// and to a human an absent condition reads as "still starting" rather than "broken". On 057 a
// definition sat failing its chart fetch for FIVE DAYS in exactly this shape without surfacing.
//
// Nor is it self-correcting: the first failure decides. Every later reconcile takes the same early
// return, so the field is never backfilled.
//
// This survives that first failure because the reconciler persists conditions even when Observe
// returns an error — it sets ReconcileError and calls Status().Update before propagating.
//
// Only seeds when genuinely absent. GetCondition returns a zero-Reason placeholder for a condition
// that is not there, while every condition this controller sets carries a Reason, so an existing
// verdict — including Ready=True — is never disturbed.
func seedReadyIfAbsent(cr *compositiondefinitionsv1alpha1.CompositionDefinition) {
	if cr.GetCondition(rtv1.TypeReady).Reason == "" {
		cr.SetConditions(cdreason.Creating.Condition())
	}
}

// markUpdatePending is what an Observe that found drift, and hands the reconcile to Update, says about
// Ready (#395, Diego 2026-11-10). provider-runtime >= v1.8.0 requires every successful Observe to set
// Ready and resets it to Unknown/NotObserved on an Observe error, so the six drift returns, which set
// nothing, would leave NotObserved in place after an error and report a contract breach.
//
// The rule: KEEP the definition's last real Ready. Its controller keeps serving the current version
// while the update runs, so a chart bump or digest change must not flap it to False. Only when Ready is
// absent or NotObserved (a first pass, or after an Observe error), when there is no real verdict to
// keep, does it say Ready=False/Creating "update pending: <why>".
func markUpdatePending(cr *compositiondefinitionsv1alpha1.CompositionDefinition, why string) {
	cur := cr.GetCondition(rtv1.TypeReady)
	switch {
	case cur.Reason == "", cur.Reason == rtv1.ReasonNotObserved,
		// Already this function's own verdict: refresh it, so the message names the CURRENT drift
		// rather than whichever drift was first seen (review of #434, nit). Any other Creating, and
		// every real verdict, is left alone.
		cur.Reason == rtv1.ReasonCreating && strings.HasPrefix(cur.Message, updatePendingPrefix):
		cr.SetConditions(cdreason.Creating.WithMessage(updatePendingPrefix + why))
	}
}

// updatePendingPrefix starts every message markUpdatePending writes, which is how it recognises its own.
const updatePendingPrefix = "update pending: "

func (e *external) Observe(ctx context.Context, mg resource.Managed) (obs reconciler.ExternalObservation, obsErr error) {
	cr, ok := mg.(*compositiondefinitionsv1alpha1.CompositionDefinition)
	if !ok {
		return reconciler.ExternalObservation{}, fmt.Errorf(errNotCR)
	}
	// core-provider#423: every write this reconcile makes is recorded with the definition as its cause.
	ctx = auditrec.WithScope(ctx, e.audit, auditrec.CauseOfDefinition(cr))
	// core-provider's own observe span, a child of provider-runtime's reconcile/observe spans since
	// v1.14 (#395): the runtime opens the Server-kind root (linked to any krateo.io/traceparent), so
	// this one is Internal. The log handler bridges the active span's trace_id/span_id onto records
	// logged through a ctx-bound Logger (logging.WithContext). No-op tracer until OTEL_TRACING_ENABLED.
	ctx, span := coretelemetry.Tracer().Start(ctx, "compositiondefinition.observe",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("k8s.object.name", cr.GetName()),
			attribute.String("k8s.object.namespace", cr.GetNamespace()),
		),
	)
	defer span.End()
	// #855: the one place Observe says whether its verdict describes the spec; provider-runtime records
	// status.observedGeneration from it (on an error wrapped in ReadyAssessed too, v1.34.0).
	// The generation the runtime records is cr's own, the pass-start one: the live re-read below keeps
	// cr's metadata (provider-runtime#192), so a pass whose cache lags the live spec it judged ends in a
	// 409 on the status write instead of recording a generation that does not match the verdict.
	defer func() { obs.GenerationNotObserved = e.generationNotObserved(cr) }()
	// Bound to ctx so each record carries the reconcile's trace_id/span_id (review of #434, L1).
	log := logging.WithContext(e.log, ctx).WithValues("operation", "observe")
	ctx = contexttools.CtxWithLogger(ctx, log)

	// D3 (2026-07-08): the managed reconciler hands us the CompositionDefinition from the
	// controller-runtime cache. If that cache lags a spec.chart.version bump (a missed/late watch),
	// every input below — the chart fetch (chartfs.ForSpec reads cr.Spec.Chart), the derived GVK/GVR,
	// the generated-CRD version — is computed from the STALE version, so the engine keeps regenerating
	// the OLD CRD version and only self-heals at the next full re-list (SyncPeriod) or a manual engine
	// restart. Re-read the CR straight from the API server so the version decision always uses the
	// current spec. Best-effort: on error we keep the cached copy rather than fail the reconcile.
	// A field the live object no longer has does not survive in the copy: the typed client zeroes its
	// target before decoding (TestEnvtest_644_LiveReadHoldsNoRemovedField).
	// storedStamp is status.writtenBy as stored, before Connect's stamp: what an unstamped pass leaves.
	storedStamp := e.storedStamp
	//
	// OBSERVE ACTS ONLY ON THE OBJECT THE RUNTIME HOLDS (provider-runtime#192, Decision 2026-12-07:
	// Observe may read the live object, but must not change `managed`'s resourceVersion or generation).
	// The live read is therefore a CHECK, not a source: when its resourceVersion is not the pass-start
	// one, the pass returns a Conflict below and judges nothing. (This used to copy the live spec and
	// status over cr, `fresh.DeepCopyInto(cr)` through 2.13.x and then Spec and Status only; the
	// annotations, policies and finalizers Create and Update act on stayed the pass-start ones, so a
	// pause or policy seen only live did not stop their external writes.) Where the resourceVersions
	// match the live spec IS cr's spec, so only the stored status is taken, which drops what Connect put
	// on it in memory (the stamp, below).
	if e.apiReader != nil {
		fresh := &compositiondefinitionsv1alpha1.CompositionDefinition{}
		if err := e.apiReader.Get(ctx, client.ObjectKeyFromObject(cr), fresh); err != nil {
			// #871: NO JUDGMENT WITHOUT A VERIFIED-FRESH OBJECT. A read that failed cannot say the pass-start
			// object is the live one, and Create and Update would act (the CRD, the Deployment, the RBAC, the
			// authn mapping) on a cached object that may be stale, before the status write conflicts. So the
			// pass ends here, with no external write.
			if apierrors.IsNotFound(err) {
				// Deleted between the cache read and this one (a definition with a finalizer is still readable,
				// so this is a fully gone object): the same "the runtime's object is not the live one" answer as
				// the resourceVersion mismatch below. The runtime requeues silently (reconciler.go:1405-1408)
				// and the next pass finds the object gone from the cache. A plain error would write
				// Ready=NotObserved and a Warning event, and a status write to an object that no longer exists.
				log.Debug("the CompositionDefinition is gone from the API server; requeueing without judging", "error", err)
				return reconciler.ExternalObservation{}, apierrors.NewConflict(
					schema.GroupResource{Group: compositiondefinitionsv1alpha1.Group, Resource: "compositiondefinitions"}, cr.GetName(),
					errors.New("the live object is gone"))
			}
			// Any other failure is a plain Observe error: the runtime marks Ready Unknown/NotObserved, Synced
			// False/ReconcileError, emits the CannotObserve Warning and writes the status (reconciler.go:1409-1437,
			// markNotObserved ready.go:74-83), runs no Create, Update or Delete, and requeues with backoff.
			return reconciler.ExternalObservation{}, fmt.Errorf("re-reading the CompositionDefinition to check the pass started from the live object: %w", err)
		} else if fresh.GetResourceVersion() != cr.GetResourceVersion() {
			// The runtime's object is not the live one: its cache lags (or another writer moved the object
			// since the pass began). Observe acts only on the object the runtime holds, so this pass makes no
			// judgment and no external write (Create, Update and Delete would act on annotations, policies and
			// a spec the live object may no longer carry). A Conflict from Observe is the runtime's own
			// "requeue, nothing recorded": provider-runtime v1.34.0 reconciler.go:1405-1408 returns a
			// rate-limited requeue with no error, condition, Warning event or status write. The next pass
			// starts from a caught-up cache (provider-runtime#192; TestEnvtest_855_StaleCacheMakesNoJudgment).
			log.Debug("the runtime's CompositionDefinition is not the live one; requeueing without judging",
				"passResourceVersion", cr.GetResourceVersion(), "liveResourceVersion", fresh.GetResourceVersion())
			return reconciler.ExternalObservation{}, apierrors.NewConflict(
				schema.GroupResource{Group: compositiondefinitionsv1alpha1.Group, Resource: "compositiondefinitions"}, cr.GetName(),
				errors.New("the pass started from a resourceVersion the live object has moved past"))
		} else {
			storedStamp = fresh.Status.WrittenBy.DeepCopy()
			cr.Status = fresh.Status
		}
	}
	// #669: on the object the rest of the pass builds its status on, so whatever status this pass
	// writes names this binary. The re-read above replaced the stamp Connect put on.
	//
	// THE STAMP IS KEPT ONLY ON A WRITE THAT RE-ASSERTS READY (the Unavailable split): a reader tells the
	// two meanings of Ready=False/Unavailable apart by status.writtenBy.version, so an object that
	// carries this binary's stamp must carry a Ready this binary decided in the same write, or an older
	// binary's permanent Unavailable would sit under a new stamp and read as transient. Ready is decided
	// when a Ready condition is set on this pass (cr.ReadyAsserted), or when the runtime writes it
	// itself after an Observe error it was not told was assessed (NotObserved, or Deleting). The
	// other passes, which keep the stored Ready (a held chart fetch, an update pending with no earlier
	// verdict), put the stored stamp back. A paused definition never reaches here: the runtime does not
	// call Connect for it, so it keeps both as they were.
	cr.ResetReadyAsserted()
	writtenby.Set(cr, e.writtenBy)
	defer func() {
		if obsErr != nil && !reconciler.IsReadyAssessed(obsErr) {
			return // the runtime writes Ready (NotObserved, or Deleting) in the same status write
		}
		if !cr.ReadyAsserted() {
			cr.Status.WrittenBy = storedStamp
		}
	}()
	deleted := meta.WasDeleted(cr)
	if deleted {
		e.notices.Forget(client.ObjectKeyFromObject(cr))
	}
	if e.authnURLRefusal != nil && !deleted {
		before := cr.GetCondition(rtv1.TypeReady)
		// After every return of the pass, and before the two defers above read what it decided.
		defer func() {
			if obsErr == nil {
				e.refuseAuthnURL(cr, before)
			}
		}()
	}

	log.Info("Observing CompositionDefinition")

	// Record where the controller is deployed and whether that cluster is reachable.
	e.setTargetStatus(cr)

	// A refused kubeconfigRef: said before anything below uses the clients, which are not the target's.
	if e.targetErr != nil && !deleted {
		return reconciler.ExternalObservation{}, e.refuseReference(cr, e.targetErr.Error())
	}

	// #901: the definition's ControllerProfile, on EVERY pass (the condition follows the profile and the
	// definition, not only their changes). A definition being deleted renders nothing, so it neither
	// reads nor reports one. It does not feed Ready.
	var profile profileResolution
	if !deleted {
		var perr error
		if profile, perr = resolveControllerProfile(ctx, e.kube, cr); perr != nil {
			return reconciler.ExternalObservation{}, perr
		}
		recordControllerProfile(cr, profile)
	}

	// Seed Ready=False before any of the work that can fail. Every error path below returns bare,
	// so a definition that fails before anything sets Ready ends up carrying Synced=False and NO
	// Ready condition at all. That is a far worse state than Ready=False: a sweep filtering
	// `Ready != True` catches it, but one filtering `Ready == False` reports a clean fleet, and to
	// a human a missing condition reads as "still starting" rather than "broken". On 057 a
	// definition sat failing its chart fetch for FIVE DAYS in exactly this shape without surfacing.
	//
	// It is not self-correcting either: the first failure decides. Every later reconcile takes the
	// same early return, so the field is never backfilled.
	//
	// This survives the first failure because the reconciler persists conditions even when Observe
	// returns an error — it sets ReconcileError and calls Status().Update before propagating.
	//
	seedReadyIfAbsent(cr)

	// #779: a remote definition being deleted whose target cannot be identified is held, or released
	// under core.krateo.io/abandon-remote-seed, before any teardown step reaches the target.
	if proceed, obs, err := e.remoteDeleteGate(ctx, cr); !proceed {
		return obs, err
	}
	if !deleted {
		e.reportReferences(ctx, cr, log)
	}

	// Every chart-read failure below answers from status instead of returning bare, so an
	// unresolved create handshake can still be resolved by the runtime (#235). See
	// observeWithoutChart.
	fetched, err := chart.ChartFromSpec(ctx, e.mgmtDynamic, cr.Spec.Chart, cr.Namespace)
	if err != nil {
		// #846: a chart pinned by digest that is not the pinned one is refused on its own reason, not
		// read as an unreadable chart. Not on a definition being deleted: its teardown must not depend on
		// its chart.
		if !deleted {
			if obs, perr, handled := e.refusePin(cr, err); handled {
				return obs, perr
			}
			if obs, rerr, handled := e.refuseChartReference(ctx, cr, err, log); handled {
				return obs, rerr
			}
		}
		return e.observeWithoutChart(ctx, cr, fmt.Errorf("getting chart info: %w", err), log)
	}
	pkgInfo, dir := fetched.FS, fetched.RootDir

	pkg, err := chartfs.ForSpec(ctx, e.mgmtDynamic, cr.Spec.Chart, cr.Namespace)
	if err != nil {
		if !deleted {
			if obs, perr, handled := e.refusePin(cr, err); handled {
				return obs, perr
			}
			if obs, rerr, handled := e.refuseChartReference(ctx, cr, err, log); handled {
				return obs, rerr
			}
		}
		return e.observeWithoutChart(ctx, cr, fmt.Errorf("reading chart: %w", err), log)
	}

	// #773: both fetches succeeded, so a run of retryable failures is over.
	e.clearChartFetch(cr)

	chartGVK, err := chartfs.GroupVersionKind(pkg)
	if err != nil {
		return e.observeWithoutChart(ctx, cr, fmt.Errorf("deriving GVK from chart: %w", err), log)
	}
	// #599: what the chart renders at its default values, for display. Written only from a chart
	// that was read here, so on a chart version change the previous contents stay (with their own
	// chartVersion) until the new chart is readable and its render replaces them; an unreadable
	// chart returns above and leaves them as they were. Never for a definition being deleted, and
	// never a factor in Ready.
	if !deleted {
		// #534: the images the same render runs, with the manifest digest of the fetch it came from.
		// One render serves both (it is memoised by the chart's files), so there is no second fetch
		// and no second render, and nothing is written when the chart is unchanged.
		//
		// #909: rendered with the served API versions of the cluster the definition deploys to, so an
		// object gated on .Capabilities.APIVersions is not silently absent. Where that cannot be read
		// the pass fails BEFORE anything is recorded: status.contents and status.chartImages stay as
		// the last good pass left them. Falling back to the default capabilities here would record a
		// confident list that lacks every CRD-gated object, and the record is durable: nothing else
		// would correct it until the chart or the cluster's APIs next changed.
		caps, err := e.renderCapabilities(cr)
		if err != nil {
			return reconciler.ExternalObservation{}, fmt.Errorf("reading the target cluster's API versions for the chart render: %w", err)
		}
		rendered := chart.RenderWith(pkgInfo, dir, caps)
		recordChartContents(cr, rendered.Contents)
		recordChartImages(cr, rendered.Images, fetched.ManifestDigest)
		// #671: the chart's own maintainers and version, from the same chart. A Chart.yaml that cannot
		// be read leaves status.chart as it was; it is never a reason to fail the pass.
		if info, err := chart.Info(pkgInfo, dir); err != nil {
			log.Debug("reading the chart's Chart.yaml for status.chart", "error", err)
			clearChartDigests(cr) // #984: digests of a chart this pass could not describe would be stale
		} else {
			// #984: the digests of the files this pass read, from the same loaded chart. Never a reason to
			// fail the pass, and never computed here without a successful fetch (both fetches returned above).
			stampChartDigests(info, pkgInfo, dir, cr.Spec.Chart, log)
			recordChartInfo(cr, info)
		}
		// #984: whether this definition's Kind is produced by one chart. A condition and nothing else: it is
		// not an input to Ready, to the up-to-date answer or to Update.
		e.observeKindFromOneChart(ctx, cr, chartGVK.Kind, chartGVK.GroupKind(), log)
	}
	// #568 child 6: the one seam for the spec schema. An authored values.schema.json wins; without
	// one, it is inferred only when the definition opted in (krateo.io/values-schema: infer), and
	// never for a definition being deleted, whose teardown must not depend on inference.
	inferOptIn, invalidOptIn := chart.OptIn(cr.GetAnnotations())
	specSchema, err := chart.SpecSchema(pkgInfo, dir, inferOptIn && !deleted)
	specSchemaBytes := specSchema.Bytes
	if err != nil {
		// #566: a chart with NO root values.schema.json can never become a typed CRD, and core-provider
		// requires one (Diego, 2026-11-17: refuse it explicitly, no permissive fallback). Said on
		// Ready as its own failed reason, a new definition included. Before, a new definition took
		// observeWithoutChart, which answers "absent", so the runtime called Create; Create failed on
		// the same missing file and the runtime reported Ready=False/Creating, converging for ever
		// (keycloak-provider-kog measured it on kyverno). Only an ABSENT file: one that exists but
		// cannot be read keeps the unreadable-chart path. Not on a definition being deleted: its
		// teardown must not depend on its chart.
		if !deleted && errors.Is(err, fs.ErrNotExist) {
			e.markSpecJudged() // #644: ValuesSchemaMissing is about this spec's chart
			return valuesSchemaMissing(cr, cr.Spec.Chart, invalidOptIn, err)
		}
		return e.observeWithoutChart(ctx, cr, fmt.Errorf("getting spec schema: %w", err), log)
	}
	// A schema no CRD can be generated from is a config error in the chart, and says so on Ready
	// before anything else runs, a new definition included: without this the CRD-not-found return
	// below hands it to Create, whose failure the runtime reports as Ready=False/Creating, converging
	// for ever. Not on a definition being deleted: its teardown must not depend on its chart.
	if !deleted {
		if obs, err, stop := schemaContradiction(cr, specSchema, chartGVK); stop {
			e.markSpecJudged() // #644: SchemaDefaultContradiction is about this spec's chart
			return obs, err
		}
	}

	gvr, err := e.pluralizer.GVKtoGVR(chartGVK)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return reconciler.ExternalObservation{}, fmt.Errorf("error converting GVK to GVR: %w - GVK: %s", err, chartGVK.String())
		}
		// The pluralizer resolves against the MANAGEMENT cluster. A remote target's generated CRD
		// lives on the spoke, so discovery misses it here — derive the GVR from the generated-CRD
		// schema and let the CRD lookup below (against e.kube, which is the spoke for remote targets)
		// decide whether the external resource actually exists. Previously a CD *being deleted* took
		// a shortcut to ResourceExists=false whenever the hub pluralizer missed, which for a remote
		// target skipped external.Delete entirely and orphaned the spoke's cdc, generated CRD and
		// composition instances.
		gvr, err = crdutils.GetGVRFromGeneratedCRD(specSchemaBytes, chartGVK)
		if err != nil {
			return reconciler.ExternalObservation{}, fmt.Errorf("error getting GVR from generated CRD for GVR fallback: %w", err)
		}
	} else if deleted {
		log.Debug("CompositionDefinition was deleted, CRD still resolves; continuing observation", "gvr", gvr.String())
	}

	// #588: names derived from the GVR that Kubernetes would refuse, or the controller templates
	// would silently truncate, are Ready=False/DerivedNameTooLong before any write. Not on a
	// definition being deleted: its teardown must not depend on its chart.
	if !deleted {
		if obs, err, stop := e.derivedNameRefusal(ctx, cr, chartGVK, gvr); stop {
			return obs, err
		}
	}

	// A definition being deleted while another live definition takes its Kind+version over owns
	// nothing that outlives the hand-over: the CRD, the instances and the shared RBAC are the
	// successor's. Once its own controller is gone from its namespace, its external resource is
	// gone, and reporting that is what lets the reconciler remove the finalizer; reporting the
	// surviving CRD as "exists" would re-run Delete forever.
	if deleted {
		gone, err := e.handedOver(ctx, cr, chartGVK, gvr)
		if err != nil {
			return reconciler.ExternalObservation{}, err
		}
		if gone {
			log.Debug("Composition controller handed over; nothing of this definition remains", "gvr", gvr.String())
			return reconciler.ExternalObservation{ResourceExists: false}, nil
		}
	}

	crd, err := crdclient.Get(ctx, e.kube, gvr.GroupResource())
	if err != nil {
		return reconciler.ExternalObservation{}, fmt.Errorf("error getting CRD: %w", err)
	}
	if crd == nil {
		log.Debug("CRD not found", "gvr", gvr.String())
		// Creating, not Unavailable: the runtime's Create follows in this same pass and creates it, so
		// this is converging, and Unavailable on a definition means failed (cdreason, Diego 2026-11-16).
		cr.SetConditions(cdreason.Creating.
			WithMessage(fmt.Sprintf("crd for '%s' does not exists yet", gvr.String())))
		// #649/#644: Creating is a verdict about this spec only when no Create follows (it is persisted as
		// it stands). When Create follows, Ready after the pass is Create's outcome: a Create that refuses
		// (the remote seed, an unreachable chart) never judged the spec, and the runtime would otherwise
		// record the generation beside a Creating that says nothing about it.
		if !deleted {
			// #880: the CRD this create would write, measured before Create is called. Over the budget the
			// create is refused here, as an assessed error (Create is not called, and the runtime would
			// replace any Ready Create set with Creating): Ready=False/CompositionCRDTooLarge and no write.
			generated, gerr := generatedCRDToWrite(cr, specSchema, chartGVK)
			if gerr != nil {
				return reconciler.ExternalObservation{}, fmt.Errorf("generating the CRD to measure the create: %w", gerr)
			}
			plan, perr := e.planServedVersionAdd(ctx, cr, chartGVK, generated)
			if perr != nil {
				return reconciler.ExternalObservation{}, perr
			}
			if plan.crdTooLarge != nil {
				servedVersionAddReady(cr, plan, gvr)
				e.markSpecJudged()
				return reconciler.ExternalObservation{}, reconciler.ReadyAssessed(plan.crdTooLarge)
			}
		}
		if !createFollows(cr) {
			e.markSpecJudged()
		}
		return reconciler.ExternalObservation{
			ResourceExists:   false,
			ResourceUpToDate: false,
		}, nil
	}

	existVersion, err := crdclient.Lookup(ctx, e.kube, gvr)
	if err != nil {
		return reconciler.ExternalObservation{}, fmt.Errorf("error looking up existing CRD version: %w", err)
	}
	if !existVersion {
		log.Debug("CRD version not found", "gvr", gvr.String())
		// #484: say WHY when the add is waiting for a vacated version's grace, from the same plan
		// Update acts on, so the message and the behaviour cannot disagree.
		// #494 likewise: a held version and no room. The plan measures the write Update would make, so
		// it needs the generated CRD Update would add.
		generated, gerr := generatedCRDToWrite(cr, specSchema, chartGVK)
		if gerr != nil {
			return reconciler.ExternalObservation{}, fmt.Errorf("generating the CRD to plan the served-version add: %w", gerr)
		}
		// #872: a bump to a chart the target cannot reach is refused here, in Observe, before the pass is handed
		// to Update: the first refused pass is judged and recorded, not one pass late.
		// No owner check, on purpose: a remote definition never follows (controllerowner.go, "Remote definitions
		// are out of this"; electControllerOwner returns nil for it), so every definition refused here is one
		// that seeds itself in Create and Update. TestRemoteDefinitionNeverFollows pins that invariant: if
		// remote followers are ever introduced, it fails and this site must ask controllerOwner.
		if !deleted {
			if rerr := e.remoteSeedRefusal(cr, pkg.PackageURL()); rerr != nil {
				return reconciler.ExternalObservation{}, fmt.Errorf("error seeding remote target: %w", rerr)
			}
		}
		plan, perr := e.planServedVersionAdd(ctx, cr, chartGVK, generated)
		if perr != nil {
			return reconciler.ExternalObservation{}, perr
		}
		servedVersionAddReady(cr, plan, gvr)
		if plan.refused() {
			e.markSpecJudged() // #644: a refused add is about this version; a pending one keeps Ready
		}
		return reconciler.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}

	// A DELETING DEFINITION STOPS HERE, and this is not an optimisation.
	//
	// Everything below computes DRIFT — the dry-run deploy, the two digest comparisons, the
	// migration and prune checks — and none of it is read on the deletion path: provider-runtime
	// routes a deleted object straight to Delete and consults only ResourceExists
	// (reconciler.go:991-996).
	//
	// Continuing was SELF-DEADLOCKING. The drift check dry-run-deploys the per-version controller
	// and its RBAC, and a server-side dry-run Apply is still an admission request — which the
	// apiserver REFUSES in a terminating namespace:
	//
	//	observe failed: error deploying dynamic controller in dry-run mode:
	//	roles.rbac.authorization.k8s.io "keystones-v0-3-30" is forbidden: unable to create new
	//	content in namespace openstack because it is being terminated
	//
	// So Observe errored, Delete never ran, the runtime's finalizer (managedresource.krateo.io/finalizer) was never removed,
	// and the namespace could never finish terminating — which is what kept the dry-run failing.
	// A loop whose own diagnostic step prevents the exit.
	//
	// Measured on a0-openstack-d4 by the installer session: 35 CompositionDefinitions stuck for
	// over twenty minutes with exactly that message, after the composition instances had already
	// been cleared. Clearing them was necessary and could never have been sufficient.
	//
	// WHY THIS FIXES IT RATHER THAN ONLY AVOIDING IT: Undeploy performs no creates. Every operation
	// in it is a delete (the ConfigMaps, the Deployment, the RBAC) plus a pod LIST for the drain
	// wait, and a terminating namespace permits deletes — it refuses only NEW CONTENT. So once
	// Observe stops erroring, the teardown completes on its own and the namespace finishes.
	//
	// ResourceExists is TRUE because the CRD and its version were just confirmed above, and that is
	// the field Delete is gated on. ResourceUpToDate is meaningless for an object being deleted and
	// is reported true so that nothing routes to Update if the deletion is somehow abandoned.
	// THE INVARIANT, which is stronger than this one guard and is the thing to preserve:
	//
	//	NOTHING ON THE PATH FROM HERE TO Delete MAY CREATE OR DRY-RUN CONTENT.
	//
	// A deletionTimestamp check on one call site holds only until someone adds a second call site
	// above it. The invariant survives that, and it is the form the oasgen-provider session
	// proposed after auditing their own Observe for this same wedge — theirs is safe only because
	// its dry-run sits 239 lines after its deletion return, which is protection by line ordering
	// that nothing would catch the removal of.
	//
	// A terminating namespace refuses NEW CONTENT and permits DELETES. So anything that reads, or
	// deletes, is fine here; anything that creates or dry-run-applies reintroduces the deadlock.
	if deleted {
		log.Debug("CompositionDefinition is being deleted; skipping drift detection so Delete can run",
			"gvr", gvr.String())
		return reconciler.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
	}

	// A follower defers the CRD, the controller and the migrations of this Kind+version to the
	// definition that owns them (controllerowner.go). A definition being deleted returned above, so
	// this check is now unconditional in practice; the guard is kept for clarity.
	if !deleted {
		owner, err := e.controllerOwner(ctx, cr, chartGVK)
		if err != nil {
			return reconciler.ExternalObservation{}, err
		}
		// #616: status.owner records this election in structure, beside the conditions' messages.
		cr.Status.Owner = ownerReference(owner)
		if owner != nil {
			// #362: the owner generates the CRD and reports on it; a follower has no verdict of its own.
			markSchemaOwnedElsewhere(cr, owner.Namespace, owner.Name)
			return e.observeFollower(ctx, cr, crd, gvr, chartGVK, pkg.PackageURL(), owner, specSchemaBytes)
		}
		// #387: the owner now, so a follower's Ready message no longer describes this definition.
		if c, ok := readyOnBecomingOwner(cr.GetCondition(rtv1.TypeReady), gvr); ok {
			cr.SetConditions(c)
		}
	}

	generated, defaultsNotUsed, err := generatedFromChart(specSchema, chartGVK)
	if err != nil {
		return reconciler.ExternalObservation{}, fmt.Errorf("error generating CRD: %w", err)
	}
	genCRD := generated.CRD
	// #362: what crdgen could not carry faithfully. The condition is recomputed on every pass from
	// the current render (the cache returns the warnings with the CRD); Events fire only when the
	// render actually ran.
	cr.SetConditions(schemaSourceConditions(specSchema, generated.Warnings)...)
	// #919: the complete list, from the same warnings and the same normalization as the condition and the
	// Events. Published for an inferred schema too: the condition says Unknown there because the schema
	// has no authored constraints, but crdgen's report of the render is a fact either way.
	cr.Status.SchemaWarnings = schemaWarningsStatus(generated.Warnings)
	// #686: the condition and status.schemaDefaults come from one computation.
	schemaDefaultsCond, schemaDefaults := schemaDefaultsCondition(specSchema, defaultsNotUsed)
	cr.SetConditions(schemaDefaultsCond)
	cr.Status.SchemaDefaults = schemaDefaults
	emitSchemaEvents(e.rec, cr, generated.Warnings, generated.Fresh)
	// #784: a narrowing (the CRD refuses what the schema accepts) is logged when the render ran, so
	// a union crdgen cannot carry is never silent.
	if narrowed := narrowedWarnings(generated.Warnings); generated.Fresh && len(narrowed) > 0 {
		log.Info("The generated CRD refuses values the chart's values schema accepts", "crd", cr.Name, "narrowed", capJoin(narrowed, maxWarningsInConditionMessage))
	}
	// #614: while instances are reported holding values the served version refuses (or unchecked),
	// re-validate them, so the condition clears once they are fixed or gone.
	e.recheckMigratedValues(ctx, cr, gvr, log)

	if err := crdutils.ApplyDeclaredStatusFields(genCRD, statusFieldsFromSpec(cr)); err != nil {
		return reconciler.ExternalObservation{}, err
	}

	statusChanged, err := crdutils.StatusEqual(crd, genCRD)
	if err != nil {
		return reconciler.ExternalObservation{}, fmt.Errorf("error comparing CRD status: %w", err)
	}

	// #872: the remote seed's refusal comes before every return that hands the pass to Update (the drift
	// returns below keep Ready and judge nothing), so the first refused pass is ReadyAssessed and recorded.
	//
	// A refused pass writes the same conditions every refused pass writes, whichever return it would
	// otherwise have taken: the spec-schema and number|string policy conditions are computed from the
	// current render before the refusal, as the passes that reached the seed below always did. Without them
	// a refused pass would report the values it last recorded, not what exists.
	if remoteChartRefused(cr, pkg.PackageURL()) {
		specCond, _, _, err := specDriftDecision(crd, genCRD)
		if err != nil {
			return reconciler.ExternalObservation{}, err
		}
		cr.SetConditions(specCond)
		if _, err := e.observeNumberOrStringPolicy(ctx, cr, specSchemaBytes, gvr); err != nil {
			return reconciler.ExternalObservation{}, fmt.Errorf("observing the number|string admission policy: %w", err)
		}
		return reconciler.ExternalObservation{}, fmt.Errorf("error seeding remote target: %w", e.remoteSeedRefusal(cr, pkg.PackageURL()))
	}

	if !statusChanged {
		log.Debug("CRD status changed", "gvr", gvr.String())
		markUpdatePending(cr, "the generated CRD differs from the served one")
		return reconciler.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}

	// #534: the spec schema of the served version, against today's render. A provably looser render
	// routes to Update, whose ProjectWrite writes it; anything else keeps the served schema and is
	// reported on SpecSchemaCurrent.
	specCond, refresh, drift, err := specDriftDecision(crd, genCRD)
	if err != nil {
		return reconciler.ExternalObservation{}, err
	}
	cr.SetConditions(specCond)
	if refresh {
		log.Info("The generated spec schema is looser than the served one; refreshing it", "gvr", gvr.String(), "version", drift.Version)
		markUpdatePending(cr, "the generated spec schema is looser than the served one")
		return reconciler.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}

	// #776: the admission policy of the number|string fields. The condition is set on every pass; a
	// missing or stale policy routes to Update, which writes it.
	if needs, err := e.observeNumberOrStringPolicy(ctx, cr, specSchemaBytes, gvr); err != nil {
		return reconciler.ExternalObservation{}, fmt.Errorf("observing the number|string admission policy: %w", err)
	} else if needs {
		markUpdatePending(cr, "the number|string admission policy is missing or out of date")
		return reconciler.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}

	// Certificate management is now handled by a separate CertificateReconciler
	// that runs independently on a periodic schedule.

	ul, err := getters.GetCompositions(ctx, e.dynamic, gvr)
	if err != nil {
		return reconciler.ExternalObservation{}, fmt.Errorf("error getting compositions: %w", err)
	}
	if len(ul.Items) > 0 {
		log.Debug("Compositions exist for this definition", "count", len(ul.Items))
	}

	log.Debug("Searching for Dynamic Controller", "gvr", gvr)

	// Seed the remote target before the dry-run deploy below: it projects the cdc into cr.Namespace
	// on the spoke, so that namespace must exist there, and the shadow CompositionDefinition must be
	// present for the projected cdc to resolve its package. Idempotent; no-op for local deployments.
	if err := e.seedRemoteTargetIfNeeded(ctx, cr, gvr, chartGVK); err != nil {
		return reconciler.ExternalObservation{}, fmt.Errorf("error seeding remote target: %w", err)
	}

	// core-provider's own authn mapping, with a REAL write, before the dry run below: the dry run needs
	// the token the mapping authorizes and persists nothing, so a mapping only Deploy wrote could never
	// come to exist here (#642). Not a write to the definition's external resource, like the remote seed
	// above; a definition whose policy or a pause forbids acting writes nothing.
	selfMapping := e.ensureSelfAuthnMapping(ctx, cr, observeMayWriteSelfMapping(cr))
	authnSupport, aerr := e.authnSupport(ctx, cr)
	if aerr != nil {
		recordAuthnMappingApplied(cr, mappingRead{err: aerr}, selfMapping)
		return reconciler.ExternalObservation{}, aerr
	}
	if selfMapping.err != nil {
		recordAuthnMappingApplied(cr, mappingRead{err: errMappingNotRead}, selfMapping)
		return reconciler.ExternalObservation{}, selfMapping.err
	}
	opts := deploy.DeployOptions{
		RBACFolderPath:                 CDCrbacConfigFolder,
		DiscoveryClient:                memory.NewMemCacheClient(e.client.Discovery()),
		KubeClient:                     e.kube,
		Namespace:                      cr.Namespace,
		ControllerNamespace:            controllerNamespace(cr),
		GVR:                            gvr,
		Spec:                           cr.Spec.Chart.DeepCopy(),
		Controller:                     cr.Spec.Controller.DeepCopy(),
		Profile:                        profile.settings,
		Pool:                           poolOf(cr),
		Pools:                          e.poolOptions(cr),
		DeploymentTemplatePath:         CDCtemplateDeploymentPath,
		ConfigmapTemplatePath:          CDCtemplateConfigmapPath,
		JsonSchemaTemplatePath:         JSONSchemaTemplateConfigmapPath,
		JsonSchemaBytes:                specSchemaBytes,
		ServiceTemplatePath:            ServiceTemplatePath,
		DynClient:                      e.dynamic,
		HubDynClient:                   e.mgmtDynamic,
		StatusDataTemplate:             encodeStatusDataTemplate(cr),
		ApiRefName:                     apiRefName(cr),
		ApiRefDelegation:               apiRefDelegation(cr),
		AuthnSupport:                   authnSupport,
		ApiRefNamespace:                apiRefNamespace(cr),
		ApiRefExtras:                   encodeApiRefExtras(cr),
		AuthnNamespace:                 AuthnNamespace,
		SnowplowURL:                    SnowplowURL,
		AuthnURL:                       AuthnURL,
		ControllerAuthnURL:             controllerAuthnURL(e.remote, e.targetAuthnURL, AuthnURL, AuthnNamespace),
		KeepLiveReplicas:               scaleToZeroOptedIn(cr),
		KeepDigestHold:                 pinsChartDigest(cr),
		CredentialGrantNeededElsewhere: e.credentialGrantNeededElsewhere(cr, chartGVK),
		CredentialGrantCleanupDeferred: e.credentialGrantCleanupDeferred(cr),
		DefinitionName:                 cr.Name,
		DryRunServer:                   true,
	}
	if perr := e.planApiRef(ctx, cr, gvr, &opts); perr != nil {
		return reconciler.ExternalObservation{}, perr
	}
	dig, err := deploy.Deploy(ctx, e.kube, opts)
	e.recordApiRef(cr, err)
	recordAuthnDelegation(cr, authnSupport)
	controllerMapping := recordLiveAuthnMappings(ctx, cr, opts, selfMapping)
	if err != nil {
		return reconciler.ExternalObservation{}, fmt.Errorf("error deploying dynamic controller in dry-run mode: %w", err)
	}
	if controllerMapping.err != nil {
		return reconciler.ExternalObservation{}, controllerMapping.err
	}

	if cr.Status.Digest != dig {
		log.Debug("Rendered resources digest changed", "status", cr.Status.Digest, "rendered", dig)
		markUpdatePending(cr, "the rendered controller resources changed")
		return reconciler.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}

	dig, err = deploy.Lookup(ctx, e.kube, opts)
	if err != nil {
		return reconciler.ExternalObservation{}, fmt.Errorf("error looking up deployed resources digest: %w", err)
	}
	if cr.Status.Digest != dig {
		log.Debug("Deployed resources digest changed", "status", cr.Status.Digest, "deployed", dig)
		markUpdatePending(cr, "the deployed controller resources drifted")
		return reconciler.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}

	// The pool is in no definition's digest, so it is compared here (#652): this controller's own index
	// entry, its env ConfigMap's mark, and the pool's objects. Update repairs all of them.
	if p := poolOf(cr); p != "" && opts.Pools != nil {
		why, err := deploy.PoolDrift(ctx, *opts.Pools, p, gvr)
		if err != nil {
			return reconciler.ExternalObservation{}, err
		}
		if why != "" {
			log.Debug("The controller's pool is not current", "gvr", gvr.String(), "why", why)
			markUpdatePending(cr, why)
			return reconciler.ExternalObservation{
				ResourceExists:   true,
				ResourceUpToDate: false,
			}, nil
		}
	}

	// The owner checks the CONTENT of the schema ConfigMap too (#991), when it is the one that publishes it
	// in its namespace: the controller's digest hashes the object's name and namespace only, so a ConfigMap
	// holding another definition's schema, as an earlier version left it, was never put right.
	if current, why, err := e.schemaCurrentForPublisher(ctx, cr, false, chartGVK, gvr, opts.JsonSchemaBytes); err != nil {
		return reconciler.ExternalObservation{}, err
	} else if !current {
		log.Debug("The JSON schema ConfigMap is not current", "gvr", gvr.String(), "why", why)
		markUpdatePending(cr, why)
		return reconciler.ExternalObservation{ResourceExists: true, ResourceUpToDate: false}, nil
	}

	// The digest covers what is RENDERED for the controller's authn mapping, not the live object (#251,
	// #405), so a mapping deleted or re-pointed behind it is seen only here (#642). Update writes it.
	if controllerMapping.state == deploy.MappingMissing {
		log.Debug("The controller's authn mapping is missing", "gvr", gvr.String())
		markUpdatePending(cr, "the controller's authn mapping is missing")
		return reconciler.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}

	// Instances whose definition-ref labels name a definition that no longer exists are invisible
	// to the owner-scoped migration check below, so it would report up to date over them (#215).
	// Adopting them is Update's job; report not up to date until it has (adoption.go).
	orphans, err := e.adoptableOrphans(ctx, cr, chartGVK, gvr)
	if err != nil {
		return reconciler.ExternalObservation{}, fmt.Errorf("error checking for orphaned compositions: %w", err)
	}
	if len(orphans) > 0 {
		log.Info("Orphaned compositions pending adoption", "gvr", gvr.String(), "count", len(orphans))
		markUpdatePending(cr, fmt.Sprintf("%d orphaned compositions pending adoption", len(orphans)))
		return reconciler.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}

	// Drive version migration to completion: if any composition still carries a previous
	// served version's label, report not-up-to-date so Update re-runs and re-stamps it.
	// The composition-version policy keys off the write endpoint, so a straggler can
	// survive a prior transition; without this the migration would be one-shot and the
	// straggler stays orphaned (the new label-scoped controller never selects it).
	// Only demand migration when UpgradePolicy approves it (4.1). Under Manual (without the
	// upgrade-to-version annotation) or Paused, existing instances legitimately coexist on their old
	// version, so their still-present label must NOT drive not-up-to-date — otherwise Observe would
	// forever re-drive an Update that deliberately declines to migrate (Observe<->Update ping-pong)
	// and the CompositionDefinition would never reach Available. This mirrors the Update-side gate.
	if cr.MigrationApproved(gvr.Version) {
		observeOwner := getters.DefinitionRef{Name: cr.Name, Namespace: cr.Namespace}
		for _, vi := range cr.Status.Managed.VersionInfo {
			if vi.Version == gvr.Version {
				continue
			}
			// List THROUGH the current served endpoint, selecting by the old version LABEL
			// (the label, not the served apiVersion, identifies the owning controller) and scoped
			// to THIS definition — another definition's instances on this version are not ours.
			stale, err := getters.GetOwnedCompositionsByVersionLabel(ctx, e.dynamic, gvr, vi.Version, observeOwner)
			if err != nil {
				return reconciler.ExternalObservation{}, fmt.Errorf("error checking compositions on version %s: %w", vi.Version, err)
			}
			if len(stale.Items) > 0 {
				log.Debug("Compositions pending version migration", "fromVersion", vi.Version, "toVersion", gvr.Version, "count", len(stale.Items))
				markUpdatePending(cr, fmt.Sprintf("%d compositions pending migration from %s", len(stale.Items), vi.Version))
				return reconciler.ExternalObservation{
					ResourceExists:   true,
					ResourceUpToDate: false,
				}, nil
			}
		}
	}

	// Drive served-version pruning to completion: if the live CRD still carries a prune-eligible
	// served version (the SAME predicate pruneStaleServedVersions uses), report not-up-to-date so
	// Update re-runs and removes it. Without this the prune is one-shot — Observe goes up-to-date
	// after migration completes (its gates key off stale COMPOSITIONS, status hash and digest, never
	// the set of stale served VERSIONS) before Update ever prunes, so stale served versions would
	// accumulate forever (#103). Same predicate on both sides => no Observe<->Update ping-pong.
	//
	// #454: and only once a version has stayed eligible for the grace window. Observe is where each
	// version's clock starts (it runs every poll, and the runtime persists status on the up-to-date
	// path too), so a young version leaves the definition up to date and is pruned on a later pass.
	// Update applies the SAME prunesDue, so the two sides still agree.
	prunable, kept, perr := e.prunableServedVersions(ctx, chartGVK, gvr, cr.Name, cr.Namespace)
	if perr != nil {
		return reconciler.ExternalObservation{}, fmt.Errorf("error checking prunable served versions: %w", perr)
	}
	// #471: what is held, and why, on the definition itself, beside the versions waiting out the grace.
	cr.Status.ServedVersionsHeld = heldVersions(kept)
	if pending, pruneDue, msg := observePruneDecision(cr, prunable, time.Now()); pending {
		log.Debug("Stale served versions due for prune", "versions", pruneDue,
			"waiting", len(cr.Status.ServedVersionsPendingPrune)-len(pruneDue))
		markUpdatePending(cr, msg)
		return reconciler.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}

	if err := status.RefreshCompositionDefinitionStatus(cr, crd, gvr, chartGVK, pkg.PackageURL()); err != nil {
		return reconciler.ExternalObservation{}, fmt.Errorf("error refreshing CompositionDefinition status: %w", err)
	}

	// #269. Available must mean "the API answers", not "I wrote a CRD". Everything above this point
	// is satisfied by a CRD the apiserver has merely ACCEPTED: RefreshCompositionDefinitionStatus
	// reads crd.Spec.Group and crd.Spec.Names.Kind, which exist from the moment the object is
	// admitted, so nothing already on this path can tell an accepted CRD from a served one.
	//
	// That matters because docs/api.md tells consumers to read status.apiVersion / status.kind /
	// status.resource rather than derive them. Those fields were correct before this change and the
	// API they name could still 404 — correct fields pointing at an endpoint that does not answer
	// yet, which is the worst shape for a consumer gating on readiness.
	//
	// Creating, NOT Unavailable: an accepted CRD becomes Established on its own within
	// milliseconds, so this is converging rather than failed. It matches the vocabulary the
	// Composition rollup already uses, where workloadReady deliberately caps an unready workload at
	// converging and never returns failed because it self-progresses.
	//
	// The window is normally very short, which is the argument FOR gating rather than against: a
	// defect that fires rarely and silently gets diagnosed as something else. It widens with a
	// conversion webhook, a slow apiserver, or names that fail NamesAccepted — where Established may
	// never arrive at all and the old code would have reported Available indefinitely.
	//
	// crdclient.Get above reads through e.kube, which for a local definition is the manager's CACHE, not the
	// apiserver (#977; it was described here as a live read). Status.Conditions is populated all the same,
	// because the cache holds the whole object, and that is all this gate needs: it asks whether the CRD
	// was Established, and a copy a moment behind says "not yet", which this path treats as converging.
	// Gating on a GENERATED crd would wedge every definition at Creating forever.
	if !crdclient.IsReady(crd) {
		log.Debug("CRD accepted but not yet Established", "gvr", gvr.String())
		cr.SetConditions(cdreason.Creating.
			WithMessage(fmt.Sprintf("crd for '%s' is accepted but not yet Established", gvr.String())))
		e.markSpecJudged() // #644
		// Still up-to-date: there is nothing to DO about this, and returning false would dispatch an
		// Update that cannot help and would run again on every resync until the apiserver catches up.
		return reconciler.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: true,
		}, nil
	}

	// Ready and ControllerActive from the controller Deployment (#393, and Diego 2026-11-16): a declared
	// zero is Ready=True/ScaledToZero, an undeclared one is Ready=False/Unavailable, and a running
	// controller is Available only once its rollout is complete (controllerReadiness). An unreadable
	// Deployment is returned as an error, so the runtime reports NotObserved rather than a Ready this
	// pass could not establish. A remote definition keeps plain Available.
	// The digests above agree, so the controller runs what was rendered with these settings: they are what
	// a missing or invalid profile holds (#901).
	recordAppliedControllerProfile(cr, profile)
	placement := controllerPlacement(cr, gvr)
	cr.Status.Controller = &placement // #580: recorded where the deployment is observed up to date
	return e.observeControllerAndLeftover(ctx, cr, chartGVK, gvr, crd, placement)
}

// observeControllerAndLeftover is observeController, plus the drive of the leaked-controller reclaim (#977):
// a definition whose Ready this pass judged up to date is still not up to date while Update would retire a
// controller (observeLeftoverController). It only ever turns an up-to-date answer into a not-up-to-date
// one. Ready, its reason and its message are observeController's, untouched: a leftover controller is debris
// to remove, not a failure of what the definition serves.
func (e *external) observeControllerAndLeftover(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvk schema.GroupVersionKind, gvr schema.GroupVersionResource, crd *apiextensionsv1.CustomResourceDefinition,
	placement compositiondefinitionsv1alpha1.ControllerStatus) (reconciler.ExternalObservation, error) {
	obs, err := e.observeController(ctx, cr, gvr, placement)
	if err != nil || !obs.ResourceUpToDate {
		return obs, err
	}
	if e.observeLeftoverController(ctx, cr, gvk, gvr, crd) {
		obs.ResourceUpToDate = false
	}
	return obs, nil
}

// observeLeftoverController drives the leaked-controller reclaim to completion (#977), as the served-version
// prune is (Observe, above): it reports true when, and only when, findLeakedControllers, the predicate
// Update's reclaim runs, returns something to retire. Update's reclaim runs once, right after the prune; a
// pass that missed (a read that was late, an error) otherwise waits for an unrelated Update of the definition.
//
// SAME GATES AS UPDATE, so the two cannot ping-pong. Observe reaches here only as an owner (a follower
// returns earlier, observeFollower), not deleted, and with the CRD version served; Update's reclaim, which
// no upgradePolicy gates (only the migration and the old-version retirement before it are), runs for every
// pass the runtime hands it. What stops the runtime handing it one is a pause and a management policy that
// withholds update: both are checked here, with the one helper the self-mapping uses (observeMayWriteSelfMapping).
// A remote definition is not driven: its Deployment list is a call to the target, not a cache read, and its
// leftovers wait for the next Update, as before. The predicate is the same function with the same arguments
// (chart gvk, gvr, name, namespace, controllerPlacements), so what Observe sees as retirable Update retires.
//
// CHEAP FIRST. Without a candidate (leftoverControllerCandidate: cache only) this makes no API call. Only
// then does the predicate run, with its live CRD read and instance list. A refusal (an unaccounted instance,
// a version still on the CRD, another definition's, a foreign Deployment) returns nothing to retire, so the
// definition stays up to date and nothing is re-driven.
//
// A check that fails changes nothing: it is logged, the answer is "up to date", and the next pass asks
// again. It never fails the pass, as Update's reclaim never fails the Update.
func (e *external) observeLeftoverController(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvk schema.GroupVersionKind, gvr schema.GroupVersionResource, crd *apiextensionsv1.CustomResourceDefinition) bool {
	if e.remote || !observeMayWriteSelfMapping(cr) {
		return false
	}
	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())
	placements := controllerPlacements(cr)
	candidate, err := e.leftoverControllerCandidate(ctx, gvk, gvr, crd, placements)
	if err != nil {
		log.Info("could not look for a leaked controller", "error", err.Error())
		return false
	}
	if !candidate {
		return false
	}
	leaked, kept, err := e.findLeakedControllers(ctx, gvk, gvr, cr.Name, cr.Namespace, placements)
	if err != nil {
		log.Info("could not check for leaked controllers", "error", err.Error())
		return false
	}
	if len(leaked) == 0 {
		log.Debug("a controller for a version the CRD does not carry is kept", "reasons", kept)
		return false
	}
	log.Info("Leaked per-version controllers pending retirement (#977)", "leaked", leaked)
	return true
}

// observeController is Observe's last step: Ready and ControllerActive from the controller (including the
// chart-digest gate, #846), judged for this spec. A pass that cannot read the controller returns the error
// and judges nothing. Every other pass is a judgment of this spec (markSpecJudged, #644/#855): a digest
// refusal, a converging pass inside the grace and a rollout's Creating all say Ready is this spec's
// controller's, so the runtime records the generation beside it. Whether Update has a stop or a release to
// perform (#846) is ResourceUpToDate=false; Observe itself only reads, and this runs after the stale-cache
// Conflict, which returns before any of it.
func (e *external) observeController(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvr schema.GroupVersionResource, placement compositiondefinitionsv1alpha1.ControllerStatus) (reconciler.ExternalObservation, error) {
	stopPending, err := e.applyControllerVerdict(ctx, cr, gvr, placement)
	if err != nil {
		return reconciler.ExternalObservation{}, err
	}
	e.markSpecJudged() // #644: status names this spec's version and Ready is its controller's
	return reconciler.ExternalObservation{
		ResourceExists:   true,
		ResourceUpToDate: !stopPending,
	}, nil
}

// applyHubCompositionCRD ensures the generated composition CRD also exists on the hub (mgmt) for a
// remote CompositionDefinition, so the desired Composition can be authored and validated on the hub
// — the hub-side reflector then mirrors it onto the spoke. For a local CD the CRD already lives on
// the provisioning cluster (which is the hub), so this is a no-op.
//
// A copy of crd is applied so the hub apply never mutates the caller's object; the hub's own
// ApplyOrUpdateCRD adds the composition-version printer column and waits for the CRD to become
// established, independently of the spoke apply. Cross-cluster CRD-version skew (hub vs spoke) is
// tracked in docs/design/remote-composition-mirror.md §7.
func (e *external) applyHubCompositionCRD(ctx context.Context, crd *apiextensionsv1.CustomResourceDefinition, drop map[string]bool) error {
	if !e.remote {
		return nil
	}
	if _, err := crdclient.ApplyOrUpdateCRDDropping(ctx, e.mgmt, e.mgmtDynamic, crd.DeepCopy(), drop); err != nil {
		return fmt.Errorf("error applying composition CRD to hub: %w", err)
	}
	return nil
}

// syncHubCompositionCRDVersions converges the hub (mgmt) composition CRD's served/stored version set
// onto the finalized spoke CRD's, closing the hub↔spoke version skew (docs/design/remote-composition-mirror.md §7).
// The hub apply (applyHubCompositionCRD -> ApplyOrUpdateCRD) only ever APPENDS versions, while the
// spoke's version set is PRUNED over chart-version bumps (pruneStaleServedVersions). Without this the
// hub CRD keeps every version hop's served endpoint forever, drifting from the spoke — dead weight,
// and a stale served endpoint a hub client could pick. No-op for local CDs (the composition CRD lives
// only on the provisioning cluster, which is the hub).
//
// spokeCRD is the LIVE, post-prune spoke CRD whose Spec.Versions is the source of truth; its
// per-version schemas already carry the composition-version printer column, and its Spec.Conversion is
// None — mirroring them preserves both. This never touches the spoke, pruneSet, or Status.Managed: it
// reads the hub CRD, reconciles its Spec.Versions to the spoke's (adds missing, drops versions the
// spoke no longer serves — never "vacuum"), and applies.
func (e *external) syncHubCompositionCRDVersions(ctx context.Context, spokeCRD *apiextensionsv1.CustomResourceDefinition) error {
	if !e.remote || spokeCRD == nil {
		return nil
	}
	gr := schema.GroupResource{Group: spokeCRD.Spec.Group, Resource: spokeCRD.Spec.Names.Plural}
	hubCRD, err := crdclient.Get(ctx, e.mgmt, gr)
	if err != nil {
		return fmt.Errorf("error getting hub composition CRD for version sync: %w", err)
	}
	if hubCRD == nil {
		// applyHubCompositionCRD runs earlier in this reconcile; if the hub CRD is somehow absent
		// there is nothing to converge here.
		return nil
	}

	// Desired served-version set = the spoke's (vacuum + the current served version + any coexisting
	// served version the spoke still keeps).
	want := map[string]bool{}
	for i := range spokeCRD.Spec.Versions {
		want[spokeCRD.Spec.Versions[i].Name] = true
	}
	// Versions the hub carries that the spoke has pruned are stale (never "vacuum", the hub storage
	// version). Also track whether the hub is missing any version the spoke serves.
	pruneSet := map[string]bool{}
	var pruned []string
	have := map[string]bool{}
	for i := range hubCRD.Spec.Versions {
		name := hubCRD.Spec.Versions[i].Name
		have[name] = true
		if name != "vacuum" && !want[name] {
			pruneSet[name] = true
			pruned = append(pruned, name)
		}
	}
	missing := false
	for name := range want {
		if !have[name] {
			missing = true
			break
		}
	}
	if len(pruneSet) == 0 && !missing {
		return nil // hub already matches the spoke's version set
	}

	// The apiserver forbids removing a version from spec.versions while it is still listed in
	// status.storedVersions (a version that was, at some point, the hub's storage version — e.g. the
	// first served version before "vacuum" took over). Trim the pruned versions out of storedVersions
	// FIRST via the status subresource, then rewrite spec.versions — mirroring the spoke prune. Safe:
	// the hub's storage version is "vacuum" (never pruned), so no live data is lost.
	if len(pruneSet) > 0 {
		var keptStored []string
		for _, sv := range hubCRD.Status.StoredVersions {
			if !pruneSet[sv] {
				keptStored = append(keptStored, sv)
			}
		}
		if len(keptStored) != len(hubCRD.Status.StoredVersions) {
			hubCRD.Status.StoredVersions = keptStored
			if err := e.mgmt.Status().Update(ctx, hubCRD); err != nil {
				return fmt.Errorf("trimming hub storedVersions before version sync: %w", err)
			}
		}
	}

	// Mirror the spoke's finalized version set (schemas, served/storage flags, printer columns) onto
	// the hub in one shot: this both drops the pruned versions and adds any the hub was missing.
	//
	// "vacuum" is carried over from the HUB when the spoke has none. A spoke CRD on its first
	// version has no vacuum at all — GenerateCRD emits a single storage version and AppendVersion
	// only introduces vacuum on the second — so a wholesale copy would drop the hub's vacuum.
	// Measured against kind v1.36.4, the apiserver then REJECTS the update outright
	// ("vacuum was previously a storage version, and must remain in spec.versions until a storage
	// migration ensures no data remains persisted"), which would wedge this sync on every
	// reconcile rather than corrupt anything — but wedged is not a state worth shipping, and the
	// hub is where mirrored Compositions are stored at vacuum.
	// #633: the mirror is computed from the hub CRD as the apiserver holds it on this attempt, not from
	// the (possibly cached) copy read above, so another writer's change made in between survives.
	retainedVacuum := false
	if err := crdclient.ApplyProjected(ctx, e.mgmtDynamic, hubCRD, func(current *apiextensionsv1.CustomResourceDefinition) (*apiextensionsv1.CustomResourceDefinition, error) {
		var out *apiextensionsv1.CustomResourceDefinition
		out, retainedVacuum = mirrorSpokeVersions(current, spokeCRD)
		return out, nil
	}); err != nil {
		return fmt.Errorf("applying hub composition CRD version sync: %w", err)
	}
	if retainedVacuum {
		e.log.Info("Retained hub vacuum storage version absent from the spoke", "gvr", gr.String())
	}
	e.log.Info("Synced hub composition CRD served versions to spoke", "gvr", gr.String(), "pruned", pruned)
	return nil
}

// mirrorSpokeVersions is syncHubCompositionCRDVersions's spec change as a pure function of the hub CRD
// it replaces (#633: it runs on every write attempt, over the object that attempt re-read). It returns
// hub with spec.versions mirrored from the spoke's finalized set (schemas, served/storage flags,
// printer columns) -- dropping the versions the spoke pruned and adding any the hub lacked -- and
// whether the hub's "vacuum" was retained because the spoke has none.
//
// "vacuum" is carried over from the HUB when the spoke has none. A spoke CRD on its first version has
// no vacuum at all -- GenerateCRD emits a single storage version and AppendVersion only introduces
// vacuum on the second -- so a wholesale copy would drop the hub's vacuum. Measured against kind
// v1.36.4, the apiserver then REJECTS the update outright ("vacuum was previously a storage version,
// and must remain in spec.versions until a storage migration ensures no data remains persisted"),
// which would wedge this sync on every reconcile rather than corrupt anything; and the hub is where
// mirrored Compositions are stored at vacuum.
func mirrorSpokeVersions(hub, spoke *apiextensionsv1.CustomResourceDefinition) (*apiextensionsv1.CustomResourceDefinition, bool) {
	hubCRD := hub.DeepCopy()
	var hubVacuum *apiextensionsv1.CustomResourceDefinitionVersion
	for i := range hubCRD.Spec.Versions {
		if hubCRD.Spec.Versions[i].Name == "vacuum" {
			hubVacuum = hubCRD.Spec.Versions[i].DeepCopy()
			break
		}
	}
	hubCRD.Spec.Versions = make([]apiextensionsv1.CustomResourceDefinitionVersion, 0, len(spoke.Spec.Versions)+1)
	spokeHasVacuum := false
	for i := range spoke.Spec.Versions {
		if spoke.Spec.Versions[i].Name == "vacuum" {
			spokeHasVacuum = true
		}
		hubCRD.Spec.Versions = append(hubCRD.Spec.Versions, *spoke.Spec.Versions[i].DeepCopy())
	}
	retained := false
	if !spokeHasVacuum && hubVacuum != nil {
		// Exactly one storage version is allowed, and the retained vacuum must be it -- otherwise the
		// single spoke version arrives as storage=true and the apiserver sees two.
		for i := range hubCRD.Spec.Versions {
			hubCRD.Spec.Versions[i].Storage = false
		}
		hubVacuum.Served = false
		hubVacuum.Storage = true
		hubCRD.Spec.Versions = append(hubCRD.Spec.Versions, *hubVacuum)
		retained = true
	}
	// Keep None conversion and the composition-version printer column explicit (idempotent): the spoke
	// versions already carry both, but this guards a spoke CRD that predates either.
	if spoke.Spec.Conversion != nil {
		hubCRD.Spec.Conversion = spoke.Spec.Conversion.DeepCopy()
	}
	crdutils.AddCompositionVersionColumn(hubCRD)
	return hubCRD, retained
}

func (e *external) Create(ctx context.Context, mg resource.Managed) error {
	cr, ok := mg.(*compositiondefinitionsv1alpha1.CompositionDefinition)
	if !ok {
		return fmt.Errorf(errNotCR)
	}
	// core-provider#423: every write this reconcile makes is recorded with the definition as its cause.
	ctx = auditrec.WithScope(ctx, e.audit, auditrec.CauseOfDefinition(cr))

	// Bound to ctx so each record carries the reconcile's trace_id/span_id (review of #434, L1).
	log := logging.WithContext(e.log, ctx).WithValues("operation", "create")
	ctx = contexttools.CtxWithLogger(ctx, log)

	log.Info("Creating CompositionDefinition")

	pkg, dir, err := chart.ChartInfoFromSpec(ctx, e.mgmtDynamic, cr.Spec.Chart, cr.Namespace)
	if err != nil {
		return err
	}

	gvk, err := chart.ChartGroupVersionKind(pkg, dir)
	if err != nil {
		return err
	}

	// Create runs only while this Kind+version has no CRD version yet. If another definition
	// already owns it, that one is establishing it: wait for it rather than apply a second copy.
	if owner, err := e.controllerOwner(ctx, cr, gvk); err != nil {
		return err
	} else if owner != nil {
		return fmt.Errorf("waiting for CompositionDefinition %s/%s to establish %s", owner.Namespace, owner.Name, gvk.String())
	}

	inferOptIn, _ := chart.OptIn(cr.GetAnnotations())
	specSchema, err := chart.SpecSchema(pkg, dir, inferOptIn) // #568 child 6: the same seam as Observe
	if err != nil {
		return fmt.Errorf("error getting JSON schema: %w", err)
	}
	specSchemaBytes := specSchema.Bytes
	crd, err := crdFromChart(specSchema, gvk)
	if err != nil {
		return fmt.Errorf("error generating CRD: %w", err)
	}
	if crd == nil {
		return fmt.Errorf("error generating CRD: crd is nil")
	}
	if err := crdutils.ApplyDeclaredStatusFields(crd, statusFieldsFromSpec(cr)); err != nil {
		return err
	}

	// #484: the target and hub CRD writes, with the prune-due versions dropped in the same write; a
	// vacated version still inside its grace makes the add wait, which is not a failure.
	gvr, err := e.applyCompositionCRD(ctx, cr, gvk, crd)
	if stop, err := settleAddWait(log, err); stop || err != nil {
		return err
	}

	if err := e.ensureCompositionVersionPolicy(ctx); err != nil {
		return err
	}
	if err := e.ensureNumberOrStringPolicy(ctx, specSchemaBytes, gvr); err != nil {
		return err
	}
	if err := e.ensureInspectorReads(ctx, cr, gvr); err != nil {
		return err
	}

	// Seed a remote target BEFORE deploying the cdc: Deploy projects the cdc into cr.Namespace on
	// the spoke, so that namespace must already exist there; and the cdc resolves its package from
	// a local shadow CompositionDefinition. No-op for local deployments.
	if err := e.seedRemoteTargetIfNeeded(ctx, cr, gvr, gvk); err != nil {
		return err
	}

	// core-provider's own authn mapping, which Deploy needs and does not write (#642). Before the
	// relocation below, so a mapping that cannot be ensured stops nothing.
	selfMapping := e.ensureSelfAuthnMapping(ctx, cr, true)
	if selfMapping.err != nil {
		recordAuthnMappingApplied(cr, mappingRead{err: errMappingNotRead}, selfMapping)
		return selfMapping.err
	}

	// #313: move this version's controller out of the definition's namespace first, stop-before-start.
	if err := e.relocateLegacyController(ctx, cr, gvr, log); err != nil {
		return err
	}
	authnSupport, aerr := e.authnSupport(ctx, cr)
	if aerr != nil {
		return aerr
	}
	profile, perr := e.controllerProfileFor(ctx, cr)
	if perr != nil {
		return perr
	}
	opts := deploy.DeployOptions{
		RBACFolderPath:                 CDCrbacConfigFolder,
		DiscoveryClient:                memory.NewMemCacheClient(e.client.Discovery()),
		KubeClient:                     e.kube,
		Namespace:                      cr.Namespace,
		ControllerNamespace:            controllerNamespace(cr),
		GVR:                            gvr,
		Spec:                           cr.Spec.Chart.DeepCopy(),
		Controller:                     cr.Spec.Controller.DeepCopy(),
		Profile:                        profile.settings,
		Pool:                           poolOf(cr),
		Pools:                          e.poolOptions(cr),
		DeploymentTemplatePath:         CDCtemplateDeploymentPath,
		ConfigmapTemplatePath:          CDCtemplateConfigmapPath,
		JsonSchemaTemplatePath:         JSONSchemaTemplateConfigmapPath,
		ServiceTemplatePath:            ServiceTemplatePath,
		JsonSchemaBytes:                specSchemaBytes,
		DynClient:                      e.dynamic,
		HubDynClient:                   e.mgmtDynamic,
		StatusDataTemplate:             encodeStatusDataTemplate(cr),
		ApiRefName:                     apiRefName(cr),
		ApiRefDelegation:               apiRefDelegation(cr),
		AuthnSupport:                   authnSupport,
		ApiRefNamespace:                apiRefNamespace(cr),
		ApiRefExtras:                   encodeApiRefExtras(cr),
		AuthnNamespace:                 AuthnNamespace,
		SnowplowURL:                    SnowplowURL,
		AuthnURL:                       AuthnURL,
		ControllerAuthnURL:             controllerAuthnURL(e.remote, e.targetAuthnURL, AuthnURL, AuthnNamespace),
		KeepLiveReplicas:               scaleToZeroOptedIn(cr),
		KeepDigestHold:                 pinsChartDigest(cr),
		CredentialGrantNeededElsewhere: e.credentialGrantNeededElsewhere(cr, gvk),
		CredentialGrantCleanupDeferred: e.credentialGrantCleanupDeferred(cr),
		DefinitionName:                 cr.Name,
	}

	if perr := e.planApiRef(ctx, cr, gvr, &opts); perr != nil {
		return perr
	}
	dig, err := deploy.Deploy(ctx, e.kube, opts)
	e.recordApiRef(cr, err)
	recordAuthnDelegation(cr, authnSupport)
	recordLiveAuthnMappings(ctx, cr, opts, selfMapping)
	if err != nil {
		return err
	}
	// Deploy put this controller in its pool; a pool it was in before it was recreated may be empty now.
	if err := e.reconcilePools(ctx, cr, nil); err != nil {
		return err
	}

	log.Debug("Dynamic Controller successfully deployed",
		"gvr", gvr.String(),
		"namespace", cr.Namespace,
	)

	cr.Status.Digest = dig
	recordAppliedControllerProfile(cr, profile) // #901: with the digest, what a missing profile holds

	return nil
}

// remoteChartRefused is the refusal's predicate: a remote definition whose chart URL a spoke cannot reach.
func remoteChartRefused(cr *compositiondefinitionsv1alpha1.CompositionDefinition, pkgURL string) bool {
	return clusterkube.IsRemote(cr.Spec.Deploy) && deploy.IsClusterLocalChartURL(pkgURL)
}

// remoteSeedRefusal is the seed's refusal (C2): a remote definition whose chart URL is cluster-local to the
// management cluster. It is pure: a string check on the URL, no read and no write, so it costs a healthy
// pass nothing. It sets Ready=False/RemoteChartUnreachable and marks the spec judged (#644), and returns the
// error assessed (#649: a plain error from Observe made the runtime replace this Ready with NotObserved, so
// the reason was never served; the mark means nothing to Create and Update). Nil for a local definition
// and for a reachable URL.
//
// Observe calls it BEFORE any return that hands the pass to Update (#872): markUpdatePending judges
// nothing, so a refusal that waited for Update's own seed left GenerationNotObserved true and
// status.observedGeneration one pass behind the Ready it sat beside.
func (e *external) remoteSeedRefusal(cr *compositiondefinitionsv1alpha1.CompositionDefinition, pkgURL string) error {
	if !remoteChartRefused(cr, pkgURL) {
		return nil
	}
	cr.SetConditions(cdreason.RemoteChartUnreachable.WithMessage(fmt.Sprintf(
		"chart %q is cluster-local to the management cluster and unreachable from the remote target; "+
			"publish it to a spoke-reachable registry (public OCI/HTTPS)", pkgURL)))
	e.markSpecJudged() // #644: the refusal is about this spec's chart
	return reconciler.ReadyAssessed(fmt.Errorf("remote chart %q is cluster-local and unreachable from the target", pkgURL))
}

// seedRemoteTargetIfNeeded makes a projected cdc self-sufficient on a remote target. No-op for
// local deployments. When the CompositionDefinition deploys to a remote KubernetesTarget,
// core-provider does not run there, so it seeds what the cdc needs but nothing else installs:
//   - Inc 1: the compositiondefinitions CRD + a status-only shadow CompositionDefinition (the cdc's
//     package getter reads it) + the target namespace.
//   - Inc 2: the chart-inspector workload (SA/RBAC/Deployment/Service), read from the management
//     cluster and projected under the same name/namespace, so the cdc's baked URL_CHART_INSPECTOR
//     resolves locally on the spoke.
func (e *external) seedRemoteTargetIfNeeded(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvr schema.GroupVersionResource, gvk schema.GroupVersionKind) error {
	if !clusterkube.IsRemote(cr.Spec.Deploy) {
		return nil
	}
	pkgURL, err := e.remoteHooks.packageURLOf(ctx, e.mgmtDynamic, cr.Spec.Chart, cr.Namespace)
	if err != nil {
		return fmt.Errorf("loading chart for remote seed: %w", err)
	}

	// C2 — packageURL reachability. The resolved chart URL is passed through to the projected cdc
	// unchanged, so it must be reachable FROM the spoke. A cluster-local URL (a management-cluster
	// Service DNS / localhost / private IP) resolves on the hub but not on the spoke, so the
	// composition would silently fail. Surface it as a condition instead of projecting it.
	if err := e.remoteSeedRefusal(cr, pkgURL); err != nil {
		return err
	}

	// #766 — the hub's id: the ownership label on what the seed creates, and the value the target's own
	// id is compared with before any write.
	hubID, err := e.remoteHooks.hubIDOf(ctx, e.apiReader)
	if err != nil {
		return fmt.Errorf("identifying the hub for remote seed: %w", err)
	}
	// A KubernetesTarget that is about to hold a projected credential must not be deletable while the
	// copy is live: the finalizer is put on it BEFORE the first copy is written, never after.
	if _, _, named := cr.Spec.Chart.CredentialSecret(); named {
		if err := e.remoteHooks.ensureTargetGuardFn()(ctx, e.mgmt, cr.Namespace, cr.Spec.Deploy.TargetRef.Name); err != nil {
			return fmt.Errorf("guarding the remote target while it holds a projected credential: %w", err)
		}
	}

	if err := e.remoteHooks.seedTargetFn()(ctx, e.kube, e.dynamic, deploy.RemoteSeedOptions{
		HubID:      hubID,
		Namespace:  cr.Namespace,
		CDName:     cr.Name,
		Chart:      cr.Spec.Chart,
		PackageURL: pkgURL,
		APIVersion: gvr.GroupVersion().String(),
		Kind:       gvk.Kind,
		Resource:   gvr.Resource,
		WrittenBy:  e.writtenBy,
	}); err != nil {
		return fmt.Errorf("seeding remote target: %w", err)
	}

	// #759 — the cdc on the spoke pulls the chart with spec.chart.credentials.passwordRef read on the
	// SPOKE, so the credential Secret is projected there (and re-applied when it rotates on the hub:
	// enqueueForReferencedSecret re-reconciles this definition, and this runs on every Observe).
	if err := e.remoteHooks.projectCredentialFn()(ctx, e.mgmtDynamic, e.dynamic, cr.Namespace, cr.Name, cr.Spec.Chart); err != nil {
		return fmt.Errorf("projecting chart credential to remote target: %w", err)
	}
	// spec.chart.credentials.pullSecretRef: the cluster's dockerconfigjson Secret, copied as is.
	if err := e.remoteHooks.projectPullSecretFn()(ctx, e.mgmtDynamic, e.dynamic, cr.Namespace, cr.Name, cr.Spec.Chart); err != nil {
		return fmt.Errorf("projecting chart pull secret to remote target: %w", err)
	}

	// Inc 2 — project the chart-inspector so the projected cdc's URL_CHART_INSPECTOR (a management-
	// cluster Service DNS baked into its ConfigMap) resolves on the spoke. Coordinates come from the
	// same cdc-configmap template core-provider uses to wire every cdc, so no new config is needed.
	if err := e.remoteHooks.doProjectInspector(ctx, e.mgmt, e.kube, e.dynamic, hubID); err != nil {
		return err
	}
	return nil
}

// teardownRemoteSeedIfNeeded reverses the remote seed when a remote CompositionDefinition is deleted:
// it removes this CD's shadow CompositionDefinition on the spoke and, ref-counted by the shadow CDs
// still present there, the SHARED chart-inspector set and the compositiondefinitions CRD (only when
// this was the last remote composition on the target). No-op for local deployments.
func (e *external) teardownRemoteSeedIfNeeded(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) error {
	if !clusterkube.IsRemote(cr.Spec.Deploy) {
		return nil
	}
	// #759 — before the own shadow goes: the credential is kept while another shadow still names it.
	if err := e.remoteHooks.deleteCredentialFn()(ctx, e.dynamic, cr.Namespace, cr.Name, cr.Spec.Chart); err != nil {
		return fmt.Errorf("removing projected chart credential: %w", err)
	}
	hubID, err := e.remoteHooks.hubIDOf(ctx, e.apiReader)
	if err != nil {
		return fmt.Errorf("identifying the hub for remote teardown: %w", err)
	}
	// The pull secret copy: this definition's label comes off it, and the copy goes with its last user.
	// An unreachable target is an error here, so the teardown stays pending and is retried.
	if err := e.remoteHooks.deletePullSecretFn()(ctx, e.dynamic, cr.Namespace, cr.Name, cr.Spec.Chart); err != nil {
		return fmt.Errorf("removing projected chart pull secret: %w", err)
	}
	return e.remoteHooks.doTeardownSeed(ctx, e.kube, e.dynamic, cr.Namespace, cr.Name, hubID)
}

// remoteSeedHooks: see external.remoteHooks. A nil field is the real step.
type remoteSeedHooks struct {
	hubID             func(ctx context.Context, hub client.Reader) (string, error)
	packageURL        func(ctx context.Context, hub dynamic.Interface, chart *compositiondefinitionsv1alpha1.ChartInfo, cdNamespace string) (string, error)
	seedTarget        func(ctx context.Context, kube client.Client, dyn dynamic.Interface, opts deploy.RemoteSeedOptions) error
	projectCredential func(ctx context.Context, hub, spoke dynamic.Interface, cdNamespace, cdName string, chart *compositiondefinitionsv1alpha1.ChartInfo) error
	projectInspector  func(ctx context.Context, mgmt, kube client.Client, dyn dynamic.Interface) error
	deleteCredential  func(ctx context.Context, spoke dynamic.Interface, namespace, cdName string, chart *compositiondefinitionsv1alpha1.ChartInfo) error
	projectPullSecret func(ctx context.Context, hub, spoke dynamic.Interface, cdNamespace, cdName string, chart *compositiondefinitionsv1alpha1.ChartInfo) error
	deletePullSecret  func(ctx context.Context, spoke dynamic.Interface, cdNamespace, cdName string, chart *compositiondefinitionsv1alpha1.ChartInfo) error
	ensureTargetGuard func(ctx context.Context, hub client.Client, namespace, targetName string) error
	teardownSeed      func(ctx context.Context, kube client.Client, dyn dynamic.Interface, namespace, cdName string) error
	// targetID identifies the target for remoteDeleteGate (#779); nil is deploy.TargetClusterID.
	targetID func(ctx context.Context, dyn dynamic.Interface) (string, error)
}

// hubIDOf reads the hub's id through hub, which MUST be the manager's uncached API reader, never its
// cached client (#798): a cached Get of a kind with no informer starts a cluster-wide informer, which
// needs list and watch, and the chart grants the Namespace kind get only. The informer never syncs, the
// Get times out, and health.CacheSynced (the readiness probe) fails for the whole pod.
func (h remoteSeedHooks) hubIDOf(ctx context.Context, hub client.Reader) (string, error) {
	if h.hubID != nil {
		return h.hubID(ctx, hub)
	}
	return deploy.HubClusterID(ctx, hub)
}

func (h remoteSeedHooks) packageURLOf(ctx context.Context, hub dynamic.Interface, chart *compositiondefinitionsv1alpha1.ChartInfo, cdNamespace string) (string, error) {
	if h.packageURL != nil {
		return h.packageURL(ctx, hub, chart, cdNamespace)
	}
	pkgFS, err := chartfs.ForSpec(ctx, hub, chart, cdNamespace)
	if err != nil {
		return "", err
	}
	return pkgFS.PackageURL(), nil
}

func (h remoteSeedHooks) seedTargetFn() func(context.Context, client.Client, dynamic.Interface, deploy.RemoteSeedOptions) error {
	if h.seedTarget != nil {
		return h.seedTarget
	}
	return deploy.SeedRemoteTarget
}

func (h remoteSeedHooks) projectCredentialFn() func(context.Context, dynamic.Interface, dynamic.Interface, string, string, *compositiondefinitionsv1alpha1.ChartInfo) error {
	if h.projectCredential != nil {
		return h.projectCredential
	}
	return deploy.ProjectChartCredential
}

func (h remoteSeedHooks) projectPullSecretFn() func(context.Context, dynamic.Interface, dynamic.Interface, string, string, *compositiondefinitionsv1alpha1.ChartInfo) error {
	if h.projectPullSecret != nil {
		return h.projectPullSecret
	}
	return deploy.ProjectPullSecret
}

func (h remoteSeedHooks) deletePullSecretFn() func(context.Context, dynamic.Interface, string, string, *compositiondefinitionsv1alpha1.ChartInfo) error {
	if h.deletePullSecret != nil {
		return h.deletePullSecret
	}
	return deploy.DeleteProjectedPullSecret
}

func (h remoteSeedHooks) ensureTargetGuardFn() func(context.Context, client.Client, string, string) error {
	if h.ensureTargetGuard != nil {
		return h.ensureTargetGuard
	}
	return ensureTargetFinalizer
}

// ensureTargetFinalizer puts deploy.TargetFinalizer on the KubernetesTarget (the kubernetestargets
// controller releases it once no projected credential is left on the target, or when the operator
// abandons them). A target that cannot be read is an error: nothing may be projected onto a target
// whose deletion cannot be refused.
func ensureTargetFinalizer(ctx context.Context, hub client.Client, namespace, targetName string) error {
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{}
	if err := hub.Get(ctx, types.NamespacedName{Namespace: namespace, Name: targetName}, kt); err != nil {
		return fmt.Errorf("reading KubernetesTarget %s/%s: %w", namespace, targetName, err)
	}
	if kt.DeletionTimestamp != nil || controllerutil.ContainsFinalizer(kt, deploy.TargetFinalizer) {
		return nil
	}
	base := kt.DeepCopy()
	controllerutil.AddFinalizer(kt, deploy.TargetFinalizer)
	if err := hub.Patch(ctx, kt, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("adding finalizer %s to KubernetesTarget %s/%s: %w", deploy.TargetFinalizer, namespace, targetName, err)
	}
	return nil
}

func (h remoteSeedHooks) deleteCredentialFn() func(context.Context, dynamic.Interface, string, string, *compositiondefinitionsv1alpha1.ChartInfo) error {
	if h.deleteCredential != nil {
		return h.deleteCredential
	}
	return deploy.DeleteProjectedChartCredential
}

func (h remoteSeedHooks) doProjectInspector(ctx context.Context, mgmt, kube client.Client, dyn dynamic.Interface, hubID string) error {
	if h.projectInspector != nil {
		return h.projectInspector(ctx, mgmt, kube, dyn)
	}
	// Inc 2 coordinates come from the same cdc-configmap template core-provider uses to wire every cdc.
	coords, err := deploy.ChartInspectorCoordsFromConfigmapTemplate(CDCtemplateConfigmapPath)
	if err != nil {
		return fmt.Errorf("resolving chart-inspector coordinates for remote seed: %w", err)
	}
	if err := deploy.ProjectChartInspector(ctx, mgmt, kube, dyn, coords, hubID); err != nil {
		return fmt.Errorf("projecting chart-inspector to remote target: %w", err)
	}
	return nil
}

func (h remoteSeedHooks) doTeardownSeed(ctx context.Context, kube client.Client, dyn dynamic.Interface, namespace, cdName, hubID string) error {
	if h.teardownSeed != nil {
		return h.teardownSeed(ctx, kube, dyn, namespace, cdName)
	}
	coords, err := deploy.ChartInspectorCoordsFromConfigmapTemplate(CDCtemplateConfigmapPath)
	if err != nil {
		return fmt.Errorf("resolving chart-inspector coordinates for remote teardown: %w", err)
	}
	if err := deploy.TeardownRemoteSeed(ctx, kube, dyn, deploy.RemoteSeedTeardownOptions{
		HubID:          hubID,
		Namespace:      namespace,
		CDName:         cdName,
		ChartInspector: coords,
	}); err != nil {
		return fmt.Errorf("tearing down remote seed: %w", err)
	}
	return nil
}

func (e *external) Update(ctx context.Context, mg resource.Managed) error {
	cr, ok := mg.(*compositiondefinitionsv1alpha1.CompositionDefinition)
	if !ok {
		return fmt.Errorf(errNotCR)
	}
	// core-provider#423: every write this reconcile makes is recorded with the definition as its cause.
	ctx = auditrec.WithScope(ctx, e.audit, auditrec.CauseOfDefinition(cr))

	// Bound to ctx so each record carries the reconcile's trace_id/span_id (review of #434, L1).
	log := logging.WithContext(e.log, ctx).WithValues("operation", "update")
	ctx = contexttools.CtxWithLogger(ctx, log)

	log.Info("Updating CompositionDefinition")
	digestBefore := cr.Status.Digest

	// #846: stop a controller that cannot enforce the pin, and release one that no longer needs holding,
	// before anything below that can fail on the chart.
	// A follower never stops the controller it shares: only its owner's Update does, for the owner's pin.
	if heldGVR, ok := statusGVR(cr); ok {
		holdOwner, err := e.controllerOwner(ctx, cr, cr.Status.CurrentGVK())
		if err != nil {
			return err
		}
		if holdOwner == nil {
			if err := e.reconcileDigestHold(ctx, cr, heldGVR, controllerPlacement(cr, heldGVR)); err != nil {
				return fmt.Errorf("stopping a controller that cannot enforce spec.chart.digest: %w", err)
			}
		}
	}

	pkg, dir, err := chart.ChartInfoFromSpec(ctx, e.mgmtDynamic, cr.Spec.Chart, cr.Namespace)
	if err != nil {
		return fmt.Errorf("error getting chart info: %w", err)
	}
	pkgFS, err := chartfs.ForSpec(ctx, e.mgmtDynamic, cr.Spec.Chart, cr.Namespace)
	if err != nil {
		return err
	}

	gvk, err := chart.ChartGroupVersionKind(pkg, dir)
	if err != nil {
		return err
	}

	inferOptIn, _ := chart.OptIn(cr.GetAnnotations())
	specSchema, err := chart.SpecSchema(pkg, dir, inferOptIn) // #568 child 6: the same seam as Observe
	if err != nil {
		return fmt.Errorf("error getting JSON schema: %w", err)
	}
	specSchemaBytes := specSchema.Bytes
	crd, err := crdFromChart(specSchema, gvk)
	if err != nil {
		return fmt.Errorf("error generating CRD: %w", err)
	}
	if crd == nil {
		return fmt.Errorf("error generating CRD: crd is nil")
	}
	if err := crdutils.ApplyDeclaredStatusFields(crd, statusFieldsFromSpec(cr)); err != nil {
		return err
	}

	// A follower leaves this Kind+version's CRD and controller to the definition that owns them
	// (controllerowner.go) and hands over any controller of its own. Everything below still runs for
	// it: retiring its old-version controllers, migrating its OWN instances and pruning are per
	// definition, and no other definition does them on its behalf.
	owner, err := e.controllerOwner(ctx, cr, gvk)
	if err != nil {
		return err
	}
	// The pools this Kind's controllers run in before this pass moves any of them (reconcilePools, below).
	poolsBefore, err := e.poolsOfKind(ctx, cr, cr.Status.CurrentGVR())
	if err != nil {
		return err
	}
	var gvr schema.GroupVersionResource
	if owner != nil {
		gvr, err = e.yieldController(ctx, cr, gvk, owner, log)
		// A follower publishes the schema in its own namespace too (definitionschema.go): only the
		// owner runs Deploy, which writes the owner's copy.
		if err == nil {
			// Only the follower that publishes in its namespace (definitionschema.go): one that shares it
			// with the owner, or with an older follower, leaves the ConfigMap to them (#991).
			err = e.publishSchemaIfMine(ctx, cr, gvk, gvr, specSchemaBytes)
		}
	} else {
		gvr, err = e.deployController(ctx, cr, gvk, crd, specSchemaBytes, log)
	}
	// #880: the apiserver refused the CRD write as too large; Ready says so beside the error.
	markCRDWriteRejected(cr, err)
	if merr := e.finishMoveBeforeAdd(ctx, cr, err, log); merr != nil {
		return merr
	}
	// #484: the add waits out a vacated version's grace. Nothing of the new version was written, so
	// nothing below may run for it; Observe keeps reporting it not served (with this reason) and the
	// next poll retries. Returned as success: the wait is the intended outcome, not a failure, and an
	// error would back off and report Synced=False for something working as designed.
	if stop, err := settleAddWait(log, err); stop || err != nil {
		return err
	}

	// Adopt the instances a hand-over left naming a deleted definition (#215) BEFORE retiring
	// old-version controllers and migrating: the migration below is scoped to this definition's
	// instances, so only once adopted are they migrated rather than left behind on a version whose
	// controller is about to go.
	if err := e.adoptOrphans(ctx, cr, gvk, gvr, log); err != nil {
		return err
	}

	oldGVK := cr.Status.CurrentGVK()
	oldGVR := cr.Status.CurrentGVR()

	// UpgradePolicy (4.1) gates instance migration AND the retirement of the old version's
	// controller together: retiring the old controller without migrating its instances would orphan
	// the coexisting old-version instances. When migration is not approved (Manual without the
	// upgrade-to-version annotation, or Paused) both are skipped — the new version is still served
	// (deployed above), so old and new coexist, and served-version pruning keeps any version whose
	// label an instance still carries. Automatic (default) preserves the eager self-healing behavior.
	migrate := cr.MigrationApproved(gvk.Version)
	if !migrate {
		log.Debug("Skipping instance migration and old-controller retirement per UpgradePolicy; old version coexists",
			"upgradePolicy", cr.Spec.UpgradePolicy, "current", gvk.Version)
	}
	// Undeploy olders versions of the CRD
	if migrate && oldGVK != gvk {
		for _, vi := range cr.Status.Managed.VersionInfo {
			if oldGVK.Kind == cr.Status.Managed.Kind && oldGVK.Version == vi.Version {
				// Reference-counted retirement: one CRD/Kind can be shared by multiple
				// CompositionDefinitions at different versions, and a per-(CRD,version)
				// controller is shared across them. Only retire this version's controller when
				// NO OTHER definition still targets it — otherwise we'd tear a controller out
				// from under another definition's instances.
				referenced, refErr := e.versionReferencedByAnotherDefinition(ctx, schema.GroupVersionKind{
					Group: oldGVK.Group, Kind: oldGVK.Kind, Version: vi.Version,
				}, cr.Name, cr.Namespace)
				if refErr != nil {
					return fmt.Errorf("error checking references for version %s: %w", vi.Version, refErr)
				}
				if referenced {
					// The version lives on in another definition. Only one controller runs per
					// Kind+version, so if it was ours, hand it to that definition rather than
					// leaving it running here; the shared RBAC and the CRD version stay.
					oldVerGVK := schema.GroupVersionKind{Group: oldGVK.Group, Kind: oldGVK.Kind, Version: vi.Version}
					successor, serr := e.controllerSuccessor(ctx, cr, oldVerGVK, chartRefOfProps(vi.Chart))
					if serr != nil {
						return serr
					}
					if successor != nil && vi.Chart != nil {
						if herr := e.handOverController(ctx, cr, (*compositiondefinitionsv1alpha1.ChartInfo)(vi.Chart), oldGVR, successor, log); herr != nil {
							return herr
						}
					}
					log.Debug("Skipping controller retirement: version still referenced by another CompositionDefinition", "version", vi.Version)
					continue
				}
				if err := e.retireController(ctx, cr, (*compositiondefinitionsv1alpha1.ChartInfo)(vi.Chart),
					oldGVR, gvr, owner, log); err != nil {
					return err
				}
			}
		}
	}
	// Migrate any composition still carrying a previous served version's label onto the
	// current version. Driven by the managed served-versions list rather than a single
	// status.apiVersion comparison so it is idempotent and self-healing: stragglers from a
	// prior transition — or a composition (re)written through an old endpoint after status
	// advanced — are migrated on a later reconcile instead of being orphaned forever (the
	// new label-scoped controller never selects an old-labelled CR). UpdateCompositionsVersion
	// is a no-op when nothing carries the old label, so this is safe to run every transition.
	//
	// #614: if the pass moved anything, the instances on the current version are then validated
	// without ratcheting and MigratedValuesValid reports the ones it refuses (migratedvalues.go).
	if migrate {
		log.Debug("Migrating Compositions to current version", "gvr", gvr.String())
		if err := e.migrateAndCheck(ctx, cr, gvr, gvk, log); err != nil {
			return err
		}
	}

	// Prune served versions that are no longer in use. After migration every composition is on the
	// current version, so any OTHER non-vacuum served version that no definition references and no
	// instance carries its label is dead weight in the CRD's spec.versions (#103) — and a stale
	// served endpoint a client can pick that silently prunes fields written through it. Best-effort:
	// a failure is logged and retried on the next reconcile; it never blocks the reconcile.
	pruned, perr := e.pruneStaleServedVersions(ctx, cr, gvk, gvr)
	if perr != nil {
		log.Info("served-version prune failed (Observe will re-drive)", "error", perr.Error())
	}

	// #270 / #327. Retire per-version controllers that LEAKED: created by core-provider and never
	// retired, because a retirement that ran while 2.13.45's drain wedge was live aborted Undeploy
	// partway. On 057 that left installers-v0-3-480-controller running eight days and twelve cdc
	// versions late, invisible to the rewrite because the rewrite only touches controllers still in
	// the desired set. 2.13.46 to 2.13.73 detected it and only logged it (#279); nothing removed it.
	//
	// WHAT IS RETIRED is exactly what findLeakedControllers reports, with its refusals unchanged: any
	// unaccounted instance blocks everything, a version still in the CRD is never a candidate, and a
	// version another definition references is kept. Retirement is the SAME routine the version
	// change uses, so the bindings naming the leaked identity are moved onto the current one (#166).
	//
	// A FAILED RECLAIM NEVER FAILS THE UPDATE. It is logged and tried again on the next Update. A
	// retirement able to wedge the definition is how these leaks were made in the first place.
	//
	// Called from Update, and DRIVEN by Observe (#977): the reclaim runs right after the prune, and a
	// pass that misses a controller (the predicate's refusals are real, and a read can be late) would
	// otherwise wait for the next unrelated Update. Observe asks leftoverControllerCandidate first, a
	// cache-only check, so a definition with nothing left over pays no extra API call per reconcile
	// across 68 controllers.
	e.reclaimAfterPrune(ctx, cr, gvk, gvr, owner, pruned, log)

	// #414. Bindings that name ONLY a retired controller version's ServiceAccount, which is absent,
	// for a version no longer on the CRD. Derived RBAC was renamed twice and ResubjectDerivedRBAC
	// repoints only the current name, so the older-named bindings kept their era's identity after
	// retirement deleted it (128 on 057, 2026-11-09). After the reclaim, so whatever it just retired
	// has been repointed first. Like the reclaim, a failure never fails the Update: it is logged and
	// tried again on the next one.
	sweep, serr := e.sweepDanglingControllerRBAC(ctx, gvr, controllerPlacements(cr), false)
	msg, kv := danglingSweepLogLine(danglingPhaseUpdate, gvr.Resource, sweep, serr)
	log.Info(msg, kv...)

	// The pools, once every controller this pass deploys or retires is in its place. Before the status
	// below, so a failure leaves the old version in it and the whole step is run again.
	if err := e.reconcilePools(ctx, cr, poolsBefore); err != nil {
		return err
	}

	// Refresh status against the LIVE CRD (post-deploy/prune), not the freshly generated single-version
	// `crd`: the VersionInfo projection keeps only versions present in the CRD it is given, so feeding
	// it the generated CRD would collapse VersionInfo to just the current version every reconcile. The
	// live CRD carries the full served-version set, so the projection stays stable and per-version
	// Chart is preserved. Fall back to the generated CRD if the live one can't be fetched.
	liveCRD, getErr := crdclient.Get(ctx, e.kube, gvr.GroupResource())
	// Converge the hub composition CRD's served-version set onto the finalized spoke CRD, so the hub
	// does not accumulate served versions the spoke has pruned (hub↔spoke version skew). Uses the LIVE
	// spoke CRD (post-prune) as the source of truth; skipped when it can't be read (nothing reliable to
	// mirror). Best-effort, like the spoke prune above: a failure is logged and re-driven on the next
	// version bump rather than blocking the reconcile. No-op for local CDs.
	if getErr == nil && liveCRD != nil {
		if err := e.syncHubCompositionCRDVersions(ctx, liveCRD); err != nil {
			log.Info("hub composition CRD version sync failed (next version bump will re-drive)", "error", err.Error())
		}
	}
	if getErr != nil || liveCRD == nil {
		liveCRD = crd
	}
	servedBefore := cr.Status.ApiVersion
	if err := status.RefreshCompositionDefinitionStatus(cr, liveCRD, gvr, gvk, pkgFS.PackageURL()); err != nil {
		return fmt.Errorf("error refreshing CompositionDefinition status: %w", err)
	}
	readyOnVersionSwitch(cr, servedBefore)
	e.readyOnRollout(ctx, cr, gvr, digestBefore)

	return nil
}

// reclaimAfterPrune is Update's leaked-controller reclaim (#327): it retires every controller
// findLeakedControllers reports, through retireController. A failure never fails the Update; it is logged
// and the next pass retries (Observe re-drives it, observeLeftoverController).
//
// pruned is what this pass's served-version prune removed. A pass that pruned a version is the one whose
// reclaim has something to say (#977: it is the moment a controller's version leaves the CRD), so its
// outcome, what was kept and why included, is logged at Info; any other pass keeps today's levels.
func (e *external) reclaimAfterPrune(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvk schema.GroupVersionKind, gvr schema.GroupVersionResource, owner *compositiondefinitionsv1alpha1.CompositionDefinition,
	pruned []string, log logging.Logger) {
	reclaimed, failed, kept, lerr := e.reclaimLeakedControllers(ctx, gvk, gvr, cr.Name, cr.Namespace, controllerPlacements(cr),
		func(ctx context.Context, retired schema.GroupVersionResource) error {
			return e.retireController(ctx, cr, cr.Spec.Chart.DeepCopy(), retired, gvr, owner, log)
		})
	justPruned := len(pruned) > 0
	switch {
	case lerr != nil:
		if justPruned {
			log.Info("could not check for leaked controllers after pruning served versions", "pruned", pruned, "error", lerr.Error())
		} else {
			log.Debug("could not check for leaked controllers", "error", lerr.Error())
		}
	default:
		if len(reclaimed) > 0 {
			log.Info("retired leaked per-version controllers nothing claims (#327)",
				"deployments", reclaimed, "namespace", cr.Namespace)
		}
		for name, ferr := range failed {
			log.Info("could not retire a leaked per-version controller; will retry on the next update (#327)",
				"deployment", name, "namespace", cr.Namespace, "error", ferr.Error())
		}
		if justPruned {
			log.Info("leaked-controller reclaim after pruning served versions (#977)",
				"pruned", pruned, "reclaimed", reclaimed, "kept", kept, "failed", len(failed))
		} else if len(kept) > 0 {
			log.Debug("leaked-controller check kept candidates", "reasons", kept)
		}
	}
}

// readyOnVersionSwitch keeps Ready about what status names (openstack's catch, Diego 2026-11-16).
// During a chart bump the definition keeps its last Ready while status still names the old version
// (servedVersionAddReady). When this Update switches status.apiVersion to the new version, that Ready
// describes the OLD version's controller, and the runtime does not re-observe until the next pass, so
// a gate reading "apiVersion == X and Ready=True" would pass before X's controller was looked at. So
// the switch says Creating, and the next Observe, woken by the controller Deployment's own events,
// decides Available from X's controller.
func readyOnVersionSwitch(cr *compositiondefinitionsv1alpha1.CompositionDefinition, servedBefore string) {
	if cr.Status.ApiVersion == servedBefore || servedBefore == "" {
		return
	}
	cr.SetConditions(cdreason.Creating.WithMessage("now serving " + cr.Status.ApiVersion + "; its controller has not been observed yet"))
}

// readyOnRollout says Creating in the write that records a new digest, when that Deploy started a rollout
// of the controller. The definition kept its old Ready=True there, so it was written once with the digest
// and once more by the next Observe with the rollout: two writes of every definition on each update of
// core-provider, and a Ready=True that no longer held in between. The condition is the one Observe gives
// for the same Deployment. An unreadable Deployment, or one that isn't rolling out, is Observe's to judge.
func (e *external) readyOnRollout(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvr schema.GroupVersionResource, digestBefore string) {
	if digestBefore == "" || cr.Status.Digest == digestBefore || clusterkube.IsRemote(cr.Spec.Deploy) ||
		cr.GetCondition(rtv1.TypeReady).Reason != rtv1.ReasonAvailable {
		return
	}
	at := controllerPlacement(cr, gvr)
	var dep appsv1.Deployment
	if err := e.apiReader.Get(ctx, types.NamespacedName{Namespace: at.Namespace, Name: at.Deployment}, &dep); err != nil {
		return
	}
	replicas := int32(1)
	if dep.Spec.Replicas != nil {
		replicas = *dep.Spec.Replicas
	}
	if state, _ := controllerRollout(&dep, replicas); replicas == 0 || state != rolloutInProgress {
		return
	}
	ready, _ := controllerReadiness(cr, cr.Status.Kind, &dep, nil, nil)
	cr.SetConditions(ready)
	writtenby.Set(cr, e.writtenBy)
}

// deployController is Update's apply of this definition's CRD version and composition controller,
// for the definition that owns its Kind+version (controllerowner.go).
func (e *external) deployController(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind, crd *apiextensionsv1.CustomResourceDefinition, specSchemaBytes []byte, log logging.Logger) (schema.GroupVersionResource, error) {
	// #484: the target and hub CRD writes, with the prune-due versions dropped in the same write. A
	// vacated version still inside its grace returns the add-waits outcome, which Update handles.
	gvr, err := e.applyCompositionCRD(ctx, cr, gvk, crd)
	if err != nil {
		return gvr, err
	}

	if err := e.ensureCompositionVersionPolicy(ctx); err != nil {
		return gvr, err
	}
	if err := e.ensureNumberOrStringPolicy(ctx, specSchemaBytes, gvr); err != nil {
		return gvr, err
	}
	if err := e.ensureInspectorReads(ctx, cr, gvr); err != nil {
		return gvr, err
	}

	// Seed the remote target BEFORE deploying the cdc (namespace must exist for the cdc; shadow
	// CompositionDefinition must exist for the cdc's package getter). No-op for local deployments.
	if err := e.seedRemoteTargetIfNeeded(ctx, cr, gvr, gvk); err != nil {
		return gvr, err
	}

	// core-provider's own authn mapping, which Deploy needs and does not write (#642). Before the
	// relocation below, so a mapping that cannot be ensured stops nothing.
	selfMapping := e.ensureSelfAuthnMapping(ctx, cr, true)
	if selfMapping.err != nil {
		recordAuthnMappingApplied(cr, mappingRead{err: errMappingNotRead}, selfMapping)
		return gvr, selfMapping.err
	}

	// #313: move this version's controller out of the definition's namespace first, stop-before-start.
	if err := e.relocateLegacyController(ctx, cr, gvr, log); err != nil {
		return gvr, err
	}
	authnSupport, aerr := e.authnSupport(ctx, cr)
	if aerr != nil {
		return gvr, aerr
	}
	profile, perr := e.controllerProfileFor(ctx, cr)
	if perr != nil {
		return gvr, perr
	}
	opts := deploy.DeployOptions{
		RBACFolderPath:                 CDCrbacConfigFolder,
		DiscoveryClient:                memory.NewMemCacheClient(e.client.Discovery()),
		KubeClient:                     e.kube,
		Namespace:                      cr.Namespace,
		ControllerNamespace:            controllerNamespace(cr),
		GVR:                            gvr,
		Spec:                           cr.Spec.Chart.DeepCopy(),
		Controller:                     cr.Spec.Controller.DeepCopy(),
		Profile:                        profile.settings,
		Pool:                           poolOf(cr),
		Pools:                          e.poolOptions(cr),
		DeploymentTemplatePath:         CDCtemplateDeploymentPath,
		ConfigmapTemplatePath:          CDCtemplateConfigmapPath,
		JsonSchemaTemplatePath:         JSONSchemaTemplateConfigmapPath,
		ServiceTemplatePath:            ServiceTemplatePath,
		JsonSchemaBytes:                specSchemaBytes,
		DynClient:                      e.dynamic,
		HubDynClient:                   e.mgmtDynamic,
		StatusDataTemplate:             encodeStatusDataTemplate(cr),
		ApiRefName:                     apiRefName(cr),
		ApiRefDelegation:               apiRefDelegation(cr),
		AuthnSupport:                   authnSupport,
		ApiRefNamespace:                apiRefNamespace(cr),
		ApiRefExtras:                   encodeApiRefExtras(cr),
		AuthnNamespace:                 AuthnNamespace,
		SnowplowURL:                    SnowplowURL,
		AuthnURL:                       AuthnURL,
		ControllerAuthnURL:             controllerAuthnURL(e.remote, e.targetAuthnURL, AuthnURL, AuthnNamespace),
		KeepLiveReplicas:               scaleToZeroOptedIn(cr),
		KeepDigestHold:                 pinsChartDigest(cr),
		CredentialGrantNeededElsewhere: e.credentialGrantNeededElsewhere(cr, gvk),
		CredentialGrantCleanupDeferred: e.credentialGrantCleanupDeferred(cr),
		DefinitionName:                 cr.Name,
	}

	if perr := e.planApiRef(ctx, cr, gvr, &opts); perr != nil {
		return gvr, perr
	}
	dig, err := deploy.Deploy(ctx, e.kube, opts)
	e.recordApiRef(cr, err)
	recordAuthnDelegation(cr, authnSupport)
	recordLiveAuthnMappings(ctx, cr, opts, selfMapping)
	if err != nil {
		return gvr, fmt.Errorf("error deploying dynamic controller: %w", err)
	}
	cr.Status.Digest = dig
	recordAppliedControllerProfile(cr, profile) // #901: with the digest, what a missing profile holds

	log.Debug("Dynamic Controller successfully updated",
		"gvr", gvr.String(),
		"namespace", cr.Namespace,
	)

	return gvr, nil
}

// ensureInspectorReads has chart-inspector allowed to read the definition's Kind before its controller starts
// (chartInspector.kinds.mode): the controller's first question is about a composition of that Kind. Local only: the
// chart-inspector on a remote target reads every kind there.
func (e *external) ensureInspectorReads(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvr schema.GroupVersionResource) error {
	if clusterkube.IsRemote(cr.Spec.Deploy) {
		return nil
	}
	return e.inspectorKinds.Ensure(ctx, gvr.GroupResource())
}

// deleteGVK resolves the GVK Delete tears down, from the chart when it is readable and from status
// when it is not (#314). Extracted so the decision is testable on its own, without the clients the
// rest of Delete needs.
//
//	chart readable                     -> the chart's GVK
//	chart unreadable, GVK on status    -> the recorded GVK. Delete uses nothing else from the chart.
//	chart unreadable, nothing recorded -> the chart error. Never reconciled, so in principle nothing
//	                                      to tear down — but on a teardown path "could not determine"
//	                                      must not read as "nothing to do". It is also unreachable in
//	                                      practice: observeWithoutChart reports ResourceExists=false
//	                                      for a definition with no recorded GVK, so the runtime
//	                                      finalizes it without calling Delete. Reaching it means
//	                                      something disagrees, and an error saying so is safer than a
//	                                      finalizer removed on a guess.
func deleteGVK(chartGVK schema.GroupVersionKind, chartErr error, recorded schema.GroupVersionKind) (schema.GroupVersionKind, error) {
	if chartErr == nil {
		return chartGVK, nil
	}
	if recorded.Empty() {
		return schema.GroupVersionKind{}, chartErr
	}
	return recorded, nil
}

// statusGVR returns the generated GroupVersionResource recorded on the CompositionDefinition status
// at deploy time (apiVersion + resource). For a remote target this is the source of truth, since the
// generated CRD is not visible to the management-cluster pluralizer. ok is false until status records it.
func statusGVR(cr *compositiondefinitionsv1alpha1.CompositionDefinition) (schema.GroupVersionResource, bool) {
	if cr.Status.ApiVersion == "" || cr.Status.Resource == "" {
		return schema.GroupVersionResource{}, false
	}
	gv, err := schema.ParseGroupVersion(cr.Status.ApiVersion)
	if err != nil {
		return schema.GroupVersionResource{}, false
	}
	return gv.WithResource(cr.Status.Resource), true
}

// refusesUnreadableChart reports whether a definition that never reconciled (no GVK on status) and
// whose chart cannot be read is refused from Observe (#713) rather than answered "absent". The input
// states, all with an unreadable chart:
//
//	never reconciled, no create handshake, Create allowed -> refuse: Create would only read Creating
//	create pending or half-created (marker newest)        -> answer absent: the runtime's unresolved-
//	                                                         create recovery runs only on an ANSWER (#235)
//	being deleted                                         -> answer absent: the runtime finalizes it
//	Create withheld by policy                             -> answer absent: Create is never called, so
//	                                                         the runtime's own CreateWithheldByPolicy stands
//
// A definition with a recorded GVK never reaches it.
func refusesUnreadableChart(cr *compositiondefinitionsv1alpha1.CompositionDefinition) bool {
	return createFollows(cr)
}

// createFollows reports whether the runtime calls Create after an Observe that answers "absent" for cr:
// not while the definition is being deleted, not while an earlier create is unresolved (the runtime
// resolves it from the answer), and not when the management policy withholds create.
func createFollows(cr *compositiondefinitionsv1alpha1.CompositionDefinition) bool {
	return !meta.WasDeleted(cr) &&
		!meta.ExternalCreateIncomplete(cr) &&
		meta.ManagementDecision(cr).May(managementpolicy.Create)
}

// observeWithoutChart answers "does the external resource exist?" when the chart cannot be read
// (#235).
//
// The runtime's unresolved-create recovery is gated on an ANSWER from Observe, not on an error:
//
//	observation, err := external.Observe(...)
//	if err != nil { ... return }                  // returns HERE
//	if unresolvedCreate { switch { ... } }        // never reached
//
// So while Observe errors, a half-created CompositionDefinition keeps
// krateo.io/external-create-pending as its newest marker and every reconcile refuses with
// "cannot determine creation result" — forever, on provider-runtime v1.5.2 exactly as on v1.3.0.
// The bump bounds the CONFLICT wedge; it cannot help an ERROR wedge, because there is nothing for
// the guard to act on.
//
// Observe used to return bare on every chart-read failure, and a chart can stay unreadable
// indefinitely: a private registry, a pulled chart, credentials that stopped working. This file
// already records a definition that sat failing its chart fetch for FIVE DAYS on krateo-057.
// Half-created plus unreadable chart was therefore a permanent wedge that no runtime version fixed.
//
// The question does not actually need the chart. It needs the GVK, and a definition that has
// reconciled even once records that on its status — which is what statusGVR already derives for
// the remote-delete path, for the same reason. A definition that has NEVER reconciled has no
// status and no generated CRD, so "does not exist" is the truthful answer for it too.
//
// The chart failure is NOT swallowed. ResourceUpToDate is false, so the runtime proceeds to
// Create or Update, both of which read the chart themselves and fail there — surfacing the same
// error from the phase that can act on it, and (for Create) stamping external-create-failed so
// the handshake closes instead of hanging. The condition set here names the chart error so the
// cause is visible on the object without waiting for that.
//
// The one exception is #713: a definition that never reconciled, with no create handshake in
// flight, is refused here (refusesUnreadableChart) because the runtime overwrites this Ready with
// Creating on the failed Create, and Creating has no deadline.
func (e *external) observeWithoutChart(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, cause error, log logging.Logger) (reconciler.ExternalObservation, error) {
	gvr, ok := statusGVR(cr)

	// #773: a retryable fetch failure (timeout, 5xx, 429, reset) keeps the Ready the definition has for a
	// bounded grace, so one flaky registry call does not fail the rollup for the ~80 s to the next
	// Observe. Answered "exists and up to date": the runtime then neither creates nor updates (both would
	// read the chart again) and requeues at the interval the poll hook returns. Ready is KEPT, so
	// observedGeneration is not recorded (it names the spec Ready was decided from). A CRD that is not
	// there to vouch for it is no hold.
	if e.holdsForChartFetch(cr, cause, ok, log) {
		if crd, err := crdclient.Get(ctx, e.kube, gvr.GroupResource()); err == nil && crd != nil {
			return reconciler.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
		}
		e.requeue.set(client.ObjectKeyFromObject(cr), time.Time{})
	}

	cr.SetConditions(chartUnreadableCondition(cause))

	if !ok && refusesUnreadableChart(cr) {
		// #713: never reconciled, and the runtime WOULD call Create. Create fails on the same chart and
		// the runtime writes Ready=False/Creating with every Create outcome, over the Unavailable set
		// above: a converging reason with no deadline for a definition that is stuck. Observe keeps
		// Ready and returns an error instead, the way ValuesSchemaMissing and the other refusals do, so
		// Create is never called and no create handshake starts. Each pass re-reads the chart, so a
		// chart that becomes readable takes the normal create path.
		log.Info("Chart unreadable and the definition never reconciled; refusing before Create, which would read Creating for ever",
			"error", cause.Error())
		e.markSpecJudged() // #644: Unavailable is about this spec's chart
		return reconciler.ExternalObservation{}, reconciler.ReadyAssessed(fmt.Errorf("chart could not be read: %w", cause))
	}
	if !ok {
		// Never reconciled: no recorded GVK, therefore no generated CRD. "Does not exist" is true.
		log.Info("Chart unreadable and no GVK on status; reporting the external resource absent so an unresolved create can recover",
			"error", cause.Error())
		e.markSpecJudged() // #644: persisted only when no Create follows (it re-reads the status)
		return reconciler.ExternalObservation{ResourceExists: false, ResourceUpToDate: false}, nil
	}

	// #719: a definition being deleted asks the same hand-over question the readable path asks. A
	// sibling that keeps the shared Kind's CRD makes Delete skip it and return nil, so answering from
	// the CRD alone would say "exists" again and run Delete for ever. The chart is not needed for it:
	// handedOver reads the recorded GVK and the other definitions. "Cannot determine" is an error,
	// never "absent".
	if meta.WasDeleted(cr) {
		gone, err := e.handedOver(ctx, cr, cr.Status.CurrentGVK(), gvr)
		if err != nil {
			return reconciler.ExternalObservation{}, fmt.Errorf("error checking whether this definition has handed over while the chart is unreadable: %w", err)
		}
		if gone {
			log.Info("Chart unreadable and the definition is being deleted; its Kind is kept by another definition and its own controller is gone, reporting the external resource absent",
				"gvr", gvr.String(), "error", cause.Error())
			return reconciler.ExternalObservation{ResourceExists: false}, nil
		}
	}

	crd, err := crdclient.Get(ctx, e.kube, gvr.GroupResource())
	if err != nil {
		// A failed CRD read is a live apiserver problem, not a permanent state, and retrying is
		// right. Returning the error here cannot wedge anything the way the chart path did.
		err = fmt.Errorf("error getting CRD while the chart is unreadable: %w", err)
		// The chart is unreadable whatever the CRD read says, so Ready stays Unavailable (#649). Not on a
		// definition being deleted: an Observe error there reads Deleting, which the runtime writes.
		if !meta.WasDeleted(cr) {
			e.markSpecJudged()
			err = reconciler.ReadyAssessed(err)
		}
		return reconciler.ExternalObservation{}, err
	}
	exists := crd != nil
	log.Info("Chart unreadable; answered from the GVK on status rather than returning an error",
		"gvr", gvr.String(), "resourceExists", exists, "error", cause.Error())
	e.markSpecJudged() // #644: Unavailable is about this spec's chart
	return reconciler.ExternalObservation{ResourceExists: exists, ResourceUpToDate: false}, nil
}

func (e *external) Delete(ctx context.Context, mg resource.Managed) error {
	cr, ok := mg.(*compositiondefinitionsv1alpha1.CompositionDefinition)
	if !ok {
		return fmt.Errorf(errNotCR)
	}
	// core-provider#423: every write this reconcile makes is recorded with the definition as its cause.
	ctx = auditrec.WithScope(ctx, e.audit, auditrec.CauseOfDefinition(cr))
	// Bound to ctx so each record carries the reconcile's trace_id/span_id (review of #434, L1).
	log := logging.WithContext(e.log, ctx).WithValues("operation", "delete")
	ctx = contexttools.CtxWithLogger(ctx, log)

	cr.SetConditions(cdreason.Deleting.Condition())

	// DELETE NEEDS THE GVK, NOT THE CHART — and it must not wedge when the chart is unreadable
	// (#314). This used to return on any chart-read failure, BEFORE every guard below, and that
	// made a CompositionDefinition whose chart had become unreadable impossible to delete:
	//
	//	Observe  chart unreadable -> observeWithoutChart -> CRD still exists -> ResourceExists=true
	//	runtime  WasDeleted && ResourceExists -> calls Delete
	//	Delete   chart fetch fails -> returns here, before the instance guard or Undeploy
	//	runtime  Synced=False "delete failed: error getting chart info" -> requeue -> forever
	//
	// Observe has answered from status on every chart-read failure since #235, for exactly this
	// reason — "the question does not actually need the chart, it needs the GVK". Delete never got
	// the same treatment, so the two disagreed: one could proceed without the chart and the other
	// could not, on the path where the chart is MOST likely to be gone. A namespace deletion removes
	// a passwordRef Secret living in that namespace before any CD finalizer runs, and this file
	// already records a definition that failed its chart fetch for five days on krateo-057.
	//
	// Nothing below uses the chart's CONTENTS: pkg and dir are read only to derive the GVK, and
	// Undeploy works from cr.Spec.Chart and fixed template paths. So status is a complete substitute,
	// not a degraded one.
	//
	// CurrentGVK RATHER THAN statusGVR or a fresh parse of the raw fields: #234A made it the single
	// authoritative reconstruction of the generated-CRD reference, and a third derivation here is
	// exactly what that consolidated away.
	var chartGVK schema.GroupVersionKind
	pkg, dir, chartErr := chart.ChartInfoFromSpec(ctx, e.mgmtDynamic, cr.Spec.Chart, cr.Namespace)
	if chartErr != nil {
		chartErr = fmt.Errorf("error getting chart info: %w", chartErr)
	} else if chartGVK, chartErr = chart.ChartGroupVersionKind(pkg, dir); chartErr != nil {
		chartErr = fmt.Errorf("error getting chart GVK: %w", chartErr)
	}
	gvk, err := deleteGVK(chartGVK, chartErr, cr.Status.CurrentGVK())
	if err != nil {
		return err
	}
	if chartErr != nil {
		log.Info("Chart unreadable during delete; tearing down the GVK recorded on status instead",
			"gvk", gvk.String(), "error", chartErr.Error())
	}

	var gvr schema.GroupVersionResource
	crdExist := true
	gvr, err = e.pluralizer.GVKtoGVR(gvk)
	if apierrors.IsNotFound(err) {
		// The pluralizer resolves against the MANAGEMENT cluster, but a remote target's generated CRD
		// lives on the SPOKE — so discovery misses it and we would skip the whole Undeploy /
		// composition-deletion block, orphaning the spoke's cdc, generated CRD and composition
		// instances. Fall back to the GVR recorded on status at deploy time so a remote delete still
		// tears the spoke down. Local deploys keep the discovery result (status may be empty).
		if sgvr, ok := statusGVR(cr); ok {
			gvr, crdExist, err = sgvr, true, nil
			log.Debug("Plural not found on management cluster; using status GVR for remote teardown", "gvr", gvr.String())
		} else {
			crdExist = false
			log.Debug("Plural not found, CRD not found, skipping deletion", "gvk", gvk.String())
		}
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("error converting GVK to GVR: %w - GVK: %s", err, gvk.String())
	}
	if crdExist {
		lst, err := getters.GetCompositionDefinitionsWithVersion(ctx, e.mgmt, schema.GroupVersionKind{
			Group:   gvk.Group,
			Kind:    gvk.Kind,
			Version: gvk.Version,
		})
		if err != nil {
			return fmt.Errorf("error getting CompositionDefinitions: %w", err)
		}
		// A remote definition's compositions are always removed, and its CRD is removed unless another
		// remote definition of the Kind deploys to the same spoke (#802). The len==1 / skipCRD gates
		// below exist for a LOCAL shared CRD and are additionally unreliable for a remote CD whose status
		// GVK the management-cluster counting may not see during termination, which left the spoke's
		// instance and generated CRD orphaned. The spoke CRD is NOT dedicated to one definition: two
		// definitions of one Kind on one cluster share it, so remoteKeep decides, below.
		remote := clusterkube.IsRemote(cr.Spec.Deploy)

		// NOTE: adopter (below) and successor answer different questions. successor is about the
		// CONTROLLER for this exact Kind+version; adopter is about who inherits the INSTANCES,
		// which can be a definition on another version of the same Kind.
		//
		// The live local definition that takes this Kind+version's controller over once this one is
		// gone (controllerowner.go). While there is one, this delete is a hand-over: instances, the
		// CRD and the shared cluster-scoped RBAC all stay, and only what lives in this definition's
		// namespace is removed. This is what makes moving a definition with live instances to another
		// namespace (create the new one, then delete the old) safe.
		var successor *compositiondefinitionsv1alpha1.CompositionDefinition
		if !remote {
			successor, err = e.controllerSuccessor(ctx, cr, schema.GroupVersionKind{
				Group:   gvk.Group,
				Kind:    gvk.Kind,
				Version: gvk.Version,
			}, chartRefOf(cr.Spec.Chart))
			if err != nil {
				return err
			}
		}

		// #218: instances that another live definition will adopt are that definition's to
		// migrate, not this one's to destroy. Version-specific gates alone cannot see this: a
		// move that also bumps the chart leaves nothing targeting the old version, so both of
		// them say "last definition" while the instances have a successor waiting.
		adopter, err := e.instancesWillBeAdopted(ctx, cr, gvk, gvr)
		if err != nil {
			return fmt.Errorf("error checking whether %s compositions will be adopted: %w", gvr.String(), err)
		}

		// #802: whether another remote definition of this Kind deploys to the same spoke. Decided before
		// anything is deleted, because it also says whose instances may go. "Could not determine" is an
		// error and the finalizer stays.
		var remoteKeep keepReason
		var ownsOnSpoke func(*unstructured.Unstructured) bool
		if remote {
			remoteKeep, err = e.remoteKindSharedOnSpoke(ctx, cr, gvk.GroupKind())
			if err != nil {
				return fmt.Errorf("error checking whether %s is still used by another definition on this target: %w", gvk.GroupKind().String(), err)
			}
			if remoteKeep.keep {
				ownsOnSpoke, err = e.ownedOnSpoke(ctx, cr, gvr, gvk.GroupKind())
				if err != nil {
					return fmt.Errorf("error determining which %s compositions on the target belong to this definition: %w", gvr.String(), err)
				}
			}
		}

		// #1035: before anything is uninstalled, the definitions that have not reconciled yet are asked too,
		// by reading their charts. Only here, because it costs a fetch for each of them. Not for a version
		// that is no longer served: nothing could adopt its instances (see instancesWillBeAdopted).
		var unread []string
		if !remote && deletesInstances(successor, adopter, remote, len(lst)) {
			adopter, unread, err = e.adopterFromCharts(ctx, gvk, gvr)
			if err != nil {
				return fmt.Errorf("error checking whether a definition without a status takes %s compositions over: %w", gvr.String(), err)
			}
		}

		if deletesInstances(successor, adopter, remote, len(lst)) {
			log.Debug("Deleting Compositions of this version", "gvk", gvk.String(), "remote", remote, "sharedSpoke", remoteKeep.keep)

			// Delete compositions of this version manually
			ul, err := getters.GetCompositions(ctx, e.dynamic, gvr)
			if err != nil {
				return fmt.Errorf("error getting compositions: %w", err)
			}
			ul = spokeScope(ul, ownsOnSpoke)
			if err := waitForUnread(unread, ul.Items, gvk.GroupKind()); err != nil {
				return err
			}

			for i := range ul.Items {
				log.Debug("Deleting composition", "name", ul.Items[i].GetName(), "namespace", ul.Items[i].GetNamespace())
				_, err := kube.Uninstall(ctx, e.dynamic, gvr, &ul.Items[i], kube.UninstallOptions{})
				if err != nil {
					return err
				}
			}

			ul, err = getters.GetCompositions(ctx, e.dynamic, gvr)
			if err != nil {
				return fmt.Errorf("error getting compositions: %w", err)
			}
			ul = spokeScope(ul, ownsOnSpoke)
			if len(ul.Items) > 0 {
				// Retry until the cdc (still running — Undeploy runs only after this passes) finalizes
				// the instances, so a composition is never orphaned by removing its cdc first.
				return fmt.Errorf("error undeploying CompositionDefinition: waiting for composition deletion")
			}
		}

		// Keep the shared CRD while any other live definition on the same cluster still needs this Kind,
		// on ANY version, judged from the spec when a sibling has no status yet (#214). A local
		// definition's siblings are the local ones; a remote one's are the remote definitions that deploy
		// to the same spoke (remoteKeep, #802). The whole CRD stays, as it does locally: a delete never
		// removes one version from a CRD another definition still uses.
		keep := remoteKeep
		if !remote {
			keep, err = e.kindReferencedElsewhere(ctx, cr, gvk.GroupKind())
			if err != nil {
				return fmt.Errorf("error checking whether %s is still referenced: %w", gvk.GroupKind().String(), err)
			}
		}
		skipCRD := keep.keep
		switch {
		case skipCRD:
			log.Debug("Skipping CRD deletion, another CompositionDefinition still needs this Kind",
				"gvk", gvk.String(), "referencedBy", keep.String())
		case successor != nil:
			// The hand-over below returns before the Undeploy, so no CRD deletion happens either
			// way; say so rather than announce one that never runs.
			log.Debug("Skipping CRD deletion, handing this version over", "gvk", gvk.String(),
				"to", successor.Namespace+"/"+successor.Name)
		default:
			log.Debug("Deleting CRD", "gvk", gvk.String(), "remote", remote)
		}

		poolsBefore, err := e.poolsOfKind(ctx, cr, gvr)
		if err != nil {
			return err
		}

		// Retire any coexisting OLD-version controllers first (Manual/Paused UpgradePolicy can leave
		// more than one version's controller running). Their per-version-named Deployment/RBAC/Service
		// would otherwise be orphaned once the CRD is removed below. Best-effort + SkipCRD (the CRD is
		// torn down by the main Undeploy). All composition instances were already deleted above via the
		// current served endpoint (None conversion serves every version's objects), so this only sheds
		// the extra controllers.
		var goneVersions []schema.GroupVersionResource // old versions whose controller this delete removed (#885 d)
		for _, vi := range cr.Status.Managed.VersionInfo {
			if vi.Version == gvr.Version {
				continue
			}
			// The vacuum storage placeholder (and any version never realized as the current chart) has
			// no Chart recorded and thus no controller to retire; Undeploy would dereference the nil
			// Spec (deploy.go) and panic. Only versions that were once served have a Chart.
			if vi.Chart == nil {
				continue
			}
			oldVerGVR := schema.GroupVersionResource{Group: gvr.Group, Version: vi.Version, Resource: gvr.Resource}
			// An old version another live definition still targets is handed over, not torn down.
			if !remote {
				oldSuccessor, serr := e.controllerSuccessor(ctx, cr, schema.GroupVersionKind{Group: gvk.Group, Kind: gvk.Kind, Version: vi.Version}, chartRefOfProps(vi.Chart))
				if serr != nil {
					return serr
				}
				if oldSuccessor != nil {
					if herr := e.handOverController(ctx, cr, (*compositiondefinitionsv1alpha1.ChartInfo)(vi.Chart), oldVerGVR, oldSuccessor, log); herr != nil {
						log.Debug("Best-effort hand-over of coexisting old-version controller on delete failed", "version", vi.Version, "error", herr.Error())
					}
					continue
				}
			}
			if uerr := deploy.Undeploy(ctx, e.kube, e.deleteUndeployOptions(cr,
				(*compositiondefinitionsv1alpha1.ChartInfo)(vi.Chart), oldVerGVR, true, remote)); errors.Is(uerr, deploy.ErrPoolMemberNotDrained) {
				// Not best effort: its pool may still be running it, and what follows removes the CRD.
				return uerr
			} else if uerr != nil && !errors.Is(uerr, deploy.ErrCompositionStillExist) {
				log.Debug("Best-effort retire of coexisting old-version controller on delete failed", "version", vi.Version, "error", uerr.Error())
			} else if uerr == nil {
				goneVersions = append(goneVersions, oldVerGVR)
			}
		}

		if successor != nil {
			if err := e.handOverController(ctx, cr, cr.Spec.Chart.DeepCopy(), gvr, successor, log); err != nil {
				return err
			}
			// A hand-over returns before Undeploy, which is where an owner's copy is removed, so the
			// copy this definition published in its own namespace is removed here (definitionschema.go).
			if err := e.removeOwnSchema(ctx, cr, gvk, gvr, log); err != nil {
				return err
			}
			return e.teardownRemoteSeedIfNeeded(ctx, cr)
		}

		opts := e.deleteUndeployOptions(cr, cr.Spec.Chart.DeepCopy(), gvr, skipCRD, remote)

		err = deploy.Undeploy(ctx, e.kube, opts)
		if err != nil {
			if errors.Is(err, deploy.ErrCompositionStillExist) {
				return fmt.Errorf("error undeploying CompositionDefinition: waiting for composition deletion")
			}
			return fmt.Errorf("error undeploying CompositionDefinition: %w", err)

		}

		// #885 d: with the definition gone, the composition watches of every version it ran go too, unless
		// another definition is at that version or the CRD (kept for another definition of the Kind)
		// still carries it; the prune retires those when it takes them. Never fails the delete.
		for _, v := range append(goneVersions, gvr) {
			e.retireCompositionWatches(ctx, gvk.Kind, v, cr.Name, cr.Namespace)
		}

		// #776: this Delete removed the Kind's CRD, so its number|string policies go with it. Not when
		// the CRD stays for another definition: a version that stays keeps its policy.
		if !skipCRD {
			if err := e.removeNumberOrStringPolicies(ctx, gvr); err != nil {
				return fmt.Errorf("error removing the number|string admission policies: %w", err)
			}
		}

		// #414: the bindings this definition's controllers leave behind. The sweep in Update reaches
		// only definitions that still exist, so a deleted definition's leftovers were never removed
		// (15 of 130 on krateo-057). Runs after Undeploy, so the current controller's ServiceAccount
		// is gone too. When this Delete removed the Kind's CRD (no other definition keeps it), every
		// version is retired by that act; otherwise the live CRD says which are. A handed-over
		// controller returned above, before this, because its ServiceAccount lives on.
		if err := e.sweepOnDelete(ctx, gvr, controllerPlacements(cr), skipCRD, log); err != nil {
			return err
		}
		// A member leaving with its definition: Undeploy stopped it and took it out of its pool, which is
		// deleted here when it was the last (§5c Lifecycle).
		if err := e.reconcilePools(ctx, cr, poolsBefore); err != nil {
			return err
		}
	} else {
		log.Debug("CRD not found, deletion has already been completed", "gvk", gvk.String())
	}

	// Remote teardown: clean the spoke-side seed (shadow CD + ref-counted chart-inspector / CD CRD).
	// No-op for local deployments. Runs after Undeploy so the cdc is gone first.
	if err := e.teardownRemoteSeedIfNeeded(ctx, cr); err != nil {
		return err
	}

	return nil
}
