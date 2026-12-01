// Package kubernetestargets reconciles KubernetesTarget objects into a first-class, status-bearing
// registration of a remote spoke (Phase 2). It periodically probes each target's API and records
// reachability (Healthy/Down), the reported Kubernetes version, and the kubeconfig Secret
// resourceVersion the probe used — turning the passive reference into an observable spoke.
package kubernetestargets

import (
	"context"
	"fmt"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/targetreason"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	"github.com/krateo-platformops/provider-runtime/pkg/controller"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/version"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

// Options configures the KubernetesTarget reachability reconciler.
type Options struct {
	ControllerOptions controller.Options
	// PollInterval overrides how often a reachable target is re-probed (default 2m).
	PollInterval time.Duration
}

// Setup wires the reconciler into the manager.
func Setup(mgr ctrl.Manager, o Options) error {
	poll := o.PollInterval
	if poll <= 0 {
		poll = defaultPollInterval
	}
	r := &Reconciler{
		client: mgr.GetClient(),
		log:    o.ControllerOptions.Logger.WithValues("controller", "kubernetestarget"),
		poll:   poll,
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&compositiondefinitionsv1alpha1.KubernetesTarget{}).
		Named("kubernetestarget").
		Complete(r)
}

// Reconciler probes a KubernetesTarget's reachability and records it in status.
type Reconciler struct {
	client client.Client
	log    logging.Logger
	poll   time.Duration
}

// Reconcile probes the target cluster's API and records reachability, version and the credential
// resourceVersion. It always requeues so status tracks the target over time (poll cadence for
// healthy targets, a shorter retry for down ones).
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{}
	if err := r.client.Get(ctx, req.NamespacedName, kt); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	// Probe: build remote clients from the target's kubeconfig Secret and query its discovery API.
	// The KubernetesTarget is namespaced, so it resolves in its own namespace.
	dt := &compositiondefinitionsv1alpha1.DeploymentTarget{
		TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: kt.Name},
	}
	clients, err := clusterkube.Remote(ctx, r.client, kt.Namespace, dt)
	if err != nil {
		// Every error Remote returns is a failure to obtain usable credentials or a client for them
		// (KubernetesTarget or Secret unreadable, key missing, kubeconfig unparseable, neither Secret
		// shape present, client construction refused); none involves a call to the target.
		return r.record(ctx, kt, targetreason.CredentialsUnreadable, fmt.Sprintf("cannot build target clients: %v", err), nil, "")
	}
	ver, err := clients.Clientset.Discovery().ServerVersion()
	if err != nil {
		// A non-2xx answer surfaces as a *apierrors.StatusError, possibly wrapped; IsUnauthorized and
		// IsForbidden look through wrapping (errors.As). Anything else (dial, DNS, timeout, TLS, 5xx) is
		// Unreachable.
		reason := targetreason.Unreachable
		if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
			reason = targetreason.AuthFailed
		}
		return r.record(ctx, kt, reason, fmt.Sprintf("target discovery failed: %v", err), nil, clients.SecretResourceVersion)
	}
	if targetreason.TooOld(*ver) {
		return r.record(ctx, kt, targetreason.VersionTooOld,
			fmt.Sprintf("target runs Kubernetes %s; a target needs %d.%d or newer", ver.GitVersion, targetreason.MinMajor, targetreason.MinMinor),
			ver, clients.SecretResourceVersion)
	}
	return r.record(ctx, kt, targetreason.Available, "", ver, clients.SecretResourceVersion)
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
	if ver != nil {
		kt.Status.Version = ver.GitVersion
	}
	if secretRV != "" {
		kt.Status.KubeconfigSecretResourceVersion = secretRV
	}
	kt.Status.SetConditions(reason.Condition(msg))
	if err := r.client.Status().Update(ctx, kt); err != nil {
		return reconcile.Result{}, err
	}
	r.log.Debug("target probed", "name", kt.Name, "reason", reason.Name, "message", msg)
	if reason.Connection == targetreason.ConnectionDown {
		return reconcile.Result{RequeueAfter: downRetryInterval}, nil
	}
	return reconcile.Result{RequeueAfter: r.poll}, nil
}
