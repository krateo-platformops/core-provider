// Package compositionmirror reflects hub Composition instances of a remote-targeted
// CompositionDefinition onto its spoke, and reads the spoke's status back. It is the hub-side half of
// the "remote composition mirror" model (docs/design/remote-composition-mirror.md): the desired
// Composition is authored on the hub; core-provider mirrors its spec down to the spoke, where the
// projected composition-dynamic-controller renders the release, and mirrors the spoke status up.
//
// v1 is resync-driven. The controller reconciles a remote CompositionDefinition — whose generated
// Kind is created at runtime, so a dynamic per-Kind watch is deferred (design §7) — and, on each
// reconcile and every resync, reconciles the *set* of hub Composition instances of that Kind (in the
// CompositionDefinition's namespace) against their spokes:
//   - down: create-or-update each spoke instance's spec from its hub counterpart (hub wins on drift),
//   - back: copy the spoke instance's status onto the hub instance (best-effort),
//   - gc:   delete spoke instances this reflector created that no longer have a hub counterpart.
//
// An instance goes to the spoke named by its krateo.io/target annotation (design §5.1 fan-out), or to
// the CD's spec.deploy.targetRef when unannotated. Instances are grouped by resolved target and each
// spoke is reconciled with exactly the instances bound to it, so the same Kind can fan out per tenant.
//
// Set-difference GC over a management label (rather than a per-instance finalizer) gives
// cross-cluster teardown without a dynamic watch; the finalizer/watch upgrade is a fast-follow.
package compositionmirror

import (
	"context"
	"errors"
	"fmt"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	"github.com/krateo-platformops/plumbing/kubeutil/objectclient"
	"github.com/krateo-platformops/plumbing/labels"
	"github.com/krateo-platformops/plumbing/managementpolicy"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/plumbing/kubeutil/dynamicwatch"
	"github.com/krateo-platformops/provider-runtime/pkg/controller"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// managedByLabel marks spoke Composition instances this reflector created, so garbage collection
	// only ever deletes mirrors it owns — never instances authored directly on the spoke.
	managedByLabel = "compositionmirror.krateo.io/managed-by"
	managedByValue = "core-provider"

	// hubGenerationAnnotation is the metadata.generation of the HUB composition whose spec the mirror
	// carries (core-provider#831). Written by mirrorDown in the same request as the spec, so it names the
	// spec of the mirror's CURRENT generation. The hub and the spoke count generations independently, and
	// the spoke cdc's status.observedGeneration is in the spoke's: mirrorStatusUp translates it through
	// this annotation, since a spoke number copied onto the hub is a number about another object.
	hubGenerationAnnotation = "compositionmirror.krateo.io/hub-generation"

	// cdFinalizer holds a remote CompositionDefinition in Terminating until the reflector has deleted
	// its hub Composition instances, so instances never outlive their type (mirroring how a local CD
	// delete cascades instances via CRD removal). Hub-only cleanup, so it never blocks on the spoke.
	cdFinalizer = "compositionmirror.krateo.io/hub-teardown"

	// targetAnnotation lets a single hub Composition override the CompositionDefinition's default
	// deploy target, so instances of the same Kind can fan out to different spokes per tenant. Its
	// value is the name of a KubernetesTarget in the CompositionDefinition's namespace; absent, the
	// instance follows the CD's spec.deploy.targetRef (backward compatible — the pre-fan-out behavior).
	// It lives in metadata, not spec, so Composition.spec stays pure chart values (design §5.1).
	targetAnnotation = "krateo.io/target"

	// requeueInterval is the steady-state resync: because there is no dynamic watch on the generated
	// hub Kind (v1), drift on a hub Composition is healed at most this long after it happens.
	requeueInterval = 30 * time.Second
	// requeuePending is the shorter backoff used while the CompositionDefinition has not yet recorded
	// its generated GVK (the CRD is still being generated).
	requeuePending = 10 * time.Second
	// reconcileTimeout bounds the spoke-reaching work of a single reconcile so a slow or unreachable
	// target cannot pin a worker indefinitely and starve reflection for other CompositionDefinitions.
	reconcileTimeout = 2 * time.Minute

	// reasonCompositionsKept is the Event reason on a CompositionDefinition whose teardown left hub
	// compositions in place because it could not attribute them to the definition (#795). An Event, not a
	// Ready reason or condition: nothing in the reason tables reads it.
	reasonCompositionsKept = "CompositionsNotAttributed"

	// reasonTeardownOrphaned is the Event reason on a CompositionDefinition released without deleting
	// anything because its management decision forbids Delete (#803). An Event, not a Ready reason.
	reasonTeardownOrphaned = "TeardownOrphaned"

	// reasonMirrorsAbandoned is the Event reason on a CompositionDefinition whose teardown left the
	// mirrors on a spoke that cannot be reached, because an operator recorded a reason in
	// core.krateo.io/abandon-remote-seed (#1077). An Event, not a Ready reason.
	reasonMirrorsAbandoned = "RemoteMirrorsAbandoned"

	// identifyTimeout bounds one attempt to identify one spoke under that annotation. It is per spoke,
	// and outside reconcileTimeout, so a dead spoke cannot use up the time of a healthy one and make it
	// look dead too.
	identifyTimeout = 15 * time.Second
)

// Options configures the compositionmirror reconciler.
type Options struct {
	ControllerOptions controller.Options
	// Audit records the mirror's writes (core-provider#423); nil records nothing.
	Audit *auditrec.Recorder
}

// Setup wires the reflector into the manager. It watches CompositionDefinitions statically; each
// generated composition Kind is watched dynamically the first time its CD reconciles (the Kind is
// created at runtime), so a hub Composition edit reflects immediately instead of at the next resync.
func Setup(mgr ctrl.Manager, o Options) error {
	r := &Reconciler{
		audit:      o.Audit,
		hub:        mgr.GetClient(),
		rec:        mgr.GetEventRecorderFor("compositionmirror"),
		hubDynamic: dynamic.NewForConfigOrDie(mgr.GetConfig()),
		cfgWatch:   dynamicwatch.NewRegistry(mgr.GetCache()),
		log:        o.ControllerOptions.Logger.WithValues("controller", "compositionmirror"),
	}
	c, err := ctrl.NewControllerManagedBy(mgr).
		Named("compositionmirror").
		WithOptions(o.ControllerOptions.ForControllerRuntime()).
		For(&compositiondefinitionsv1alpha1.CompositionDefinition{}).
		Build(r)
	if err != nil {
		return err
	}
	r.ctrl = c
	return nil
}

// Reconciler mirrors the hub Composition instances of a remote CompositionDefinition onto its spokes.
type Reconciler struct {
	// audit records this controller's writes (core-provider#423); nil records nothing.
	audit      *auditrec.Recorder
	hub        client.Client
	hubDynamic dynamic.Interface
	// newSpoke builds a spoke's dynamic client from a target name. It is the injection seam for fan-out:
	// production leaves it nil and spokeResolverFor defaults to clusterkube.Remote, while unit tests set
	// it to return per-target fakes so the engine can be exercised across several spokes without a real
	// cluster.
	newSpoke func(ctx context.Context, mgmt client.Client, ns, target string) (dynamic.Interface, error)
	// newDiscovery builds a spoke's discovery client from a target name. It is used only on the 404 path,
	// to tell a Kind the spoke does not serve (TargetNotSeeded) from an object it does not have. Production
	// leaves it nil and servedCheckerFor defaults to clusterkube.Remote; tests inject a fake.
	newDiscovery func(ctx context.Context, mgmt client.Client, ns, target string) (discovery.DiscoveryInterface, error)
	// placement writes status.placement on the hub Compositions; built on first use.
	placement     *placementWriter
	placementOnce sync.Once
	// cfgWatch and ctrl back the dynamic per-Kind watches. Because composition Kinds are generated at
	// runtime, the reflector registers a watch for each Kind the first time it reconciles that Kind's
	// CompositionDefinition (see ensureWatch); cfgWatch (plumbing/kubeutil/dynamicwatch.Registry) dedupes
	// registration across reconciles of many different CompositionDefinitions.
	cfgWatch *dynamicwatch.Registry
	ctrl     crcontroller.Controller
	log      logging.Logger
	// rec records the Event naming the hub compositions a teardown kept (#795); nil records nothing.
	rec record.EventRecorder
}

// Reconcile enumerates and reflects the hub Composition instances of one remote CompositionDefinition.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	if err := r.hub.Get(ctx, req.NamespacedName, cd); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	// core-provider#423: every write this reconcile makes (mirror, hub delete) is recorded with the
	// definition as its cause.
	ctx = auditrec.WithScope(ctx, r.audit, auditrec.CauseOfDefinition(cd))

	// Teardown first: on delete, remove the hub Composition instances this CD's type owns, then release
	// our finalizer. Handled before the remote check so the finalizer can never get stuck (even if the
	// CD stopped being remote). It is hub-only, so it never blocks on an unreachable spoke.
	if cd.DeletionTimestamp != nil {
		return r.reconcileDelete(ctx, cd)
	}

	// Only remote CompositionDefinitions have a hub-desired / spoke-realized split. A local CD's
	// Composition instances are rendered in place by the local cdc — there is nothing to mirror. Drop
	// a stale finalizer if this CD is (no longer) remote.
	if !clusterkube.IsRemote(cd.Spec.Deploy) {
		if controllerutil.RemoveFinalizer(cd, cdFinalizer) {
			if err := r.hub.Update(ctx, cd); err != nil {
				return reconcile.Result{}, err
			}
		}
		return reconcile.Result{}, nil
	}

	// Hold the CD until the reflector has torn its hub Compositions down on delete (reconcileDelete).
	if controllerutil.AddFinalizer(cd, cdFinalizer) {
		if err := r.hub.Update(ctx, cd); err != nil {
			return reconcile.Result{}, err
		}
	}

	// The generated GVK is recorded on the CD status once its CRD exists (on both hub and spoke, see
	// increment 1). Until then there is nothing to author against — retry shortly.
	if cd.Status.ApiVersion == "" || cd.Status.Kind == "" || cd.Status.Resource == "" {
		return reconcile.Result{RequeueAfter: requeuePending}, nil
	}
	gv, err := schema.ParseGroupVersion(cd.Status.ApiVersion)
	if err != nil {
		r.log.Debug("compositionmirror: invalid generated apiVersion", "cd", req.String(), "apiVersion", cd.Status.ApiVersion, "error", err)
		return reconcile.Result{RequeueAfter: requeueInterval}, nil
	}
	gvr := gv.WithResource(cd.Status.Resource)

	// React to hub Composition changes immediately by watching this generated Kind. Best-effort: if
	// the Kind is not discoverable yet (its CRD was just created), the periodic resync still drives
	// reflection and the next reconcile retries the registration.
	r.ensureWatch(gv.WithKind(cd.Status.Kind))

	// Bound all spoke-reaching work: an unreachable target fails this reconcile instead of blocking a
	// worker until the client's own (possibly absent) timeouts fire — isolating one bad spoke from the
	// rest. Spoke failures are returned as errors so controller-runtime applies rate-limited backoff
	// (a persistently down spoke stops being retried at the flat resync interval and is surfaced),
	// while the happy path keeps the fixed resync cadence that drives drift healing.
	ctx, cancel := context.WithTimeout(ctx, reconcileTimeout)
	defer cancel()

	// Every KubernetesTarget in the CD's namespace is also swept for orphaned mirrors of this Kind, so a
	// spoke an instance was retargeted AWAY from (its annotation now names another target) still gets its
	// stale mirror collected — the current annotation set alone would miss it. Best-effort: a failure to
	// list targets just skips the orphan sweep this pass (retried next resync); it never blocks the
	// reflection of the CD's live targets, and the GC is Kind+label scoped so it can only ever touch this
	// reflector's own mirrors of THIS Kind, never another CD's.
	sweepTargets, err := r.namespaceTargets(ctx, cd.Namespace)
	if err != nil {
		r.log.Debug("compositionmirror: listing namespace targets for orphan sweep failed", "cd", req.String(), "error", err)
	}

	// Each hub instance is mirrored to the spoke named by its krateo.io/target annotation, or to the
	// CD's default deploy target when unannotated. Spoke clients are built per resolved target and
	// memoized for this reconcile (spokeResolverFor), so many instances bound to one spoke share a
	// client. KubernetesTargets are namespaced and resolved in the CD's own namespace.
	kid, _ := kindOfDefinition(cd)
	defs, err := remoteDefinitionsOfKind(ctx, r.hub, cd.Namespace, kid)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("compositionmirror: attributing hub compositions for %s: %w", req, err)
	}
	var unattributed notAttributed
	if err := reflectInstances(ctx, reflectParams{
		claim:         r.claimer(cd, gvr, defs, &unattributed),
		hub:           r.hubDynamic,
		resolveSpoke:  r.spokeResolverFor(cd.Namespace),
		defaultTarget: cd.Spec.Deploy.TargetRef.Name,
		sweepTargets:  sweepTargets,
		placement:     r.placementWriter(),
		served:        r.servedCheckerFor(cd.Namespace),
		gvr:           gvr,
		apiVersion:    cd.Status.ApiVersion,
		kind:          cd.Status.Kind,
		namespace:     cd.Namespace,
		log:           r.log,
	}); err != nil {
		r.reportUnattributed(cd, gvr, unattributed, defs.unknown)
		return reconcile.Result{}, fmt.Errorf("compositionmirror: reflecting %s: %w", req, err)
	}
	r.reportUnattributed(cd, gvr, unattributed, defs.unknown)

	return reconcile.Result{RequeueAfter: requeueInterval}, nil
}

// placementWriter returns the Reconciler's status.placement writer, building it on first use.
func (r *Reconciler) placementWriter() *placementWriter {
	r.placementOnce.Do(func() {
		if r.placement == nil {
			r.placement = newPlacementWriter(r.log)
		}
	})
	return r.placement
}

// servedCheckerFor returns the servedChecker for targets in namespace ns: it builds the target's
// discovery client (re-reading the KubernetesTarget and its Secret, which is acceptable because it runs
// only after a 404) and asks whether the resource is served.
func (r *Reconciler) servedCheckerFor(ns string) servedChecker {
	build := r.newDiscovery
	if build == nil {
		build = remoteSpokeDiscovery
	}
	return func(ctx context.Context, target string, gvr schema.GroupVersionResource) (bool, error) {
		disc, err := build(ctx, r.hub, ns, target)
		if err != nil {
			return false, err
		}
		return spokeServes(disc, gvr)
	}
}

// remoteSpokeDiscovery builds a spoke's discovery client for a target name via clusterkube.Remote.
func remoteSpokeDiscovery(ctx context.Context, mgmt client.Client, ns, target string) (discovery.DiscoveryInterface, error) {
	clients, err := clusterkube.Remote(ctx, mgmt, ns, &compositiondefinitionsv1alpha1.DeploymentTarget{
		TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: target},
	})
	if err != nil {
		return nil, err
	}
	return clients.Clientset.Discovery(), nil
}

// reconcileDelete tears down a deleted CompositionDefinition: it clears the managed spoke mirrors on
// every spoke its instances fanned out to, deletes the hub Composition instances (so they never
// outlive their type), then releases the reflector's finalizer. The finalizer is held until every
// target's spoke cleanup succeeds, so a mirror is never orphaned by a premature release.
//
// Ordering is load-bearing for fan-out: the spokes an instance was mirrored to are recorded only by
// its krateo.io/target annotation, so the target set is read from the live hub Compositions and their
// mirrors are collected BEFORE the hub Compositions are deleted. Were the hub side cleared first, a
// spoke GC that failed and retried would have lost the annotated targets and orphaned their mirrors.
//
// Hub deletes are issued but not awaited: a hub Composition held by a user's own finalizer finishes
// deleting on its own, and the CD must not block on it.
//
// A definition whose management decision forbids Delete (deletion-policy orphan) skips all of this:
// see releaseOrphaned (#803).
//
// A definition with a reason in core.krateo.io/abandon-remote-seed skips only the spokes that cannot be
// reached or identified: see unreachableTargets (#1077).
func (r *Reconciler) reconcileDelete(ctx context.Context, cd *compositiondefinitionsv1alpha1.CompositionDefinition) (reconcile.Result, error) {
	if !controllerutil.ContainsFinalizer(cd, cdFinalizer) {
		return reconcile.Result{}, nil
	}
	// #803: the decision comes before anything else, spoke resolution included, so an unreachable
	// target cannot hold an orphaned definition. This is provider-runtime's own predicate, verbatim
	// (provider-runtime v1.28.0 pkg/reconciler/reconciler.go:1120): when it is false the runtime
	// releases its finalizer and calls nothing else, and the mirror must do the same.
	if !meta.ManagementDecision(cd).May(managementpolicy.Delete) {
		return r.releaseOrphaned(ctx, cd)
	}
	var abandoned map[string]error
	if cd.Status.ApiVersion != "" && cd.Status.Kind != "" && cd.Status.Resource != "" {
		gv, err := schema.ParseGroupVersion(cd.Status.ApiVersion)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("compositionmirror: parsing generated apiVersion %q: %w", cd.Status.ApiVersion, err)
		}
		gvr := gv.WithResource(cd.Status.Resource)
		// #795: what this definition owns. A Kind can be generated by several definitions in one
		// namespace, and a CRD serves every instance at every version, so "every instance of the Kind"
		// is not "this definition's instances". The version is the one this definition generates.
		kid, _ := kindOfDefinition(cd)
		defs, err := remoteDefinitionsOfKind(ctx, r.hub, cd.Namespace, kid)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("compositionmirror: attributing hub compositions for %s/%s: %w", cd.Namespace, cd.Name, err)
		}
		own := ownershipOf(cd, gv.Version, defs)
		owner := own.owner

		// For a remote CD, clear the managed spoke mirrors on every target the instances fanned out to.
		// This is required, not just tidy: the spoke cdc finalizes each mirror's Helm release on delete,
		// and the CompositionDefinition's own teardown waits for the spoke composition instances to be
		// gone before it removes the cdc/CRD — so leaving the mirrors would deadlock that teardown.
		// Bounded + spoke-dependent: an unreachable spoke keeps the CD Terminating and retries, the same
		// failure mode as that teardown. We do NOT release the finalizer until every live target succeeds.
		if clusterkube.IsRemote(cd.Spec.Deploy) {
			// This CD's live targets: the current-annotation targets + the default, read from the live hub
			// Compositions BEFORE they are deleted (below). These MUST be torn down — they are the spokes
			// this CD is actively mirroring to — so a failure here keeps the CD Terminating and retries.
			liveTargets, ownedNames, err := mirrorTargets(ctx, r.hubDynamic, gvr, cd.Namespace, cd.Spec.Deploy.TargetRef.Name, own)
			if err != nil {
				return reconcile.Result{}, fmt.Errorf("compositionmirror: enumerating spoke targets for %s/%s: %w", cd.Namespace, cd.Name, err)
			}

			resolve := r.spokeResolverFor(cd.Namespace)
			if reason, _ := cdreason.AbandonRemoteSeedReason(cd.GetAnnotations()); reason != "" {
				if abandoned, err = unreachableTargets(ctx, resolve, liveTargets); err != nil {
					return reconcile.Result{}, fmt.Errorf("compositionmirror: identifying spoke targets for %s/%s: %w", cd.Namespace, cd.Name, err)
				}
			}

			tctx, cancel := context.WithTimeout(ctx, reconcileTimeout)
			defer cancel()
			live := make(map[string]struct{}, len(liveTargets))
			for _, target := range liveTargets {
				live[target] = struct{}{}
				if _, skip := abandoned[target]; skip {
					continue
				}
				spoke, err := resolve(tctx, target)
				if err != nil {
					return reconcile.Result{}, fmt.Errorf("compositionmirror: reaching spoke %q to tear down %s/%s: %w", target, cd.Namespace, cd.Name, err)
				}
				// Only the mirrors of THIS definition's instances (#795), and only managed ones — never an
				// instance authored directly on the spoke, nor a sibling definition's mirror of the Kind.
				if err := garbageCollectWhere(tctx, spoke.Resource(gvr).Namespace(cd.Namespace), gvr, auditrec.LabelsFrom(spoke), ownsMirror(owner, ownedNames), r.log); err != nil {
					return reconcile.Result{}, fmt.Errorf("compositionmirror: tearing down spoke %q mirrors for %s/%s: %w", target, cd.Namespace, cd.Name, err)
				}
			}

			// Also sweep every OTHER KubernetesTarget in the namespace, to collect a mirror left on a spoke
			// an instance was retargeted away from (no annotation names it anymore, so mirrorTargets can't
			// see it). Best-effort: these targets are not this CD's active spokes, so an unreachable or
			// unrelated one must NOT block this CD's teardown — log and continue. The GC is Kind+label
			// scoped AND owner scoped (#795), so this can only ever remove this reflector's mirrors of
			// THIS definition's instances, never a sibling definition's mirror of the same Kind.
			nsTargets, err := r.namespaceTargets(tctx, cd.Namespace)
			if err != nil {
				r.log.Debug("compositionmirror: listing namespace targets for teardown sweep failed", "cd", cd.Name, "error", err)
			}
			for _, target := range nsTargets {
				if _, done := live[target]; done {
					continue
				}
				spoke, err := resolve(tctx, target)
				if err != nil {
					r.log.Debug("compositionmirror: sweep-only spoke unreachable at teardown, skipping", "cd", cd.Name, "target", target, "error", err)
					continue
				}
				if err := garbageCollectWhere(tctx, spoke.Resource(gvr).Namespace(cd.Namespace), gvr, auditrec.LabelsFrom(spoke), ownsMirror(owner, ownedNames), r.log); err != nil {
					r.log.Debug("compositionmirror: sweep-only teardown GC failed, skipping", "cd", cd.Name, "target", target, "error", err)
				}
			}
		}

		// Live spokes are clean; now clear THIS definition's hub Compositions (hub-only, always reachable).
		set, err := deleteOwnedHubCompositions(ctx, r.hubDynamic, gvr, cd.Namespace, own)
		r.reportUndetermined(cd, gvr, set)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("compositionmirror: cleaning hub compositions for %s/%s: %w", cd.Namespace, cd.Name, err)
		}
	}
	controllerutil.RemoveFinalizer(cd, cdFinalizer)
	if err := r.hub.Update(ctx, cd); err != nil {
		return reconcile.Result{}, err
	}
	if len(abandoned) > 0 {
		r.reportAbandoned(ctx, cd, abandoned)
	}
	return reconcile.Result{}, nil
}

// unreachableTargets says which of targets cannot be reached or identified, with the error of each. It
// asks what the definition's own teardown asks before it accepts the same annotation (#779): the UID of
// the spoke's kube-system Namespace. A spoke that answers is not in the result, so its mirrors are
// cleaned as without the annotation. It returns an error only when ctx itself ended: a pass that was cut
// short says nothing about a spoke.
func unreachableTargets(ctx context.Context, resolve spokeResolver, targets []string) (map[string]error, error) {
	out := map[string]error{}
	for _, target := range targets {
		err := func() error {
			ictx, cancel := context.WithTimeout(ctx, identifyTimeout)
			defer cancel()
			spoke, err := resolve(ictx, target)
			if err != nil {
				return err
			}
			_, err = deploy.TargetClusterID(ictx, spoke)
			return err
		}()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			out[target] = err
		}
	}
	return out, nil
}

// reportAbandoned records the release of a definition whose mirrors stay on the abandoned spokes
// (#1077): a log line, an audit record of the released finalizer and a Warning Event per spoke.
func (r *Reconciler) reportAbandoned(ctx context.Context, cd *compositiondefinitionsv1alpha1.CompositionDefinition, abandoned map[string]error) {
	auditrec.RecordAbandon(ctx, auditrec.ActionRemoteSeedAbandon, auditrec.Target{
		GVR: orphanedDefinitionGVR, Kind: "CompositionDefinition", Namespace: cd.Namespace, Name: cd.Name,
	}, string(cd.UID))
	reason, _ := cdreason.AbandonRemoteSeedReason(cd.GetAnnotations())
	names := make([]string, 0, len(abandoned))
	for target := range abandoned {
		names = append(names, target)
	}
	sort.Strings(names)
	for _, target := range names {
		r.log.Info("compositionmirror: releasing a remote definition without cleaning a target that cannot be reached",
			"cd", cd.Namespace+"/"+cd.Name, "target", target, "reason", reason, "targetError", abandoned[target].Error())
		if r.rec != nil {
			r.rec.Eventf(cd, corev1.EventTypeWarning, reasonMirrorsAbandoned,
				"%s: %q; the mirrors on target %q stay, nothing is deleted there (it could not be reached or identified: %v)",
				cdreason.AbandonRemoteSeedAnnotation, reason, target, abandoned[target])
		}
	}
}

// orphanedDefinitionGVR is the definition's own resource, the object_ref of the orphan audit record.
var orphanedDefinitionGVR = schema.GroupVersionResource{Group: "core.krateo.io", Version: "v1alpha1", Resource: "compositiondefinitions"}

// releaseOrphaned releases the mirror's finalizer from a definition whose management decision forbids
// Delete (#803), deleting and garbage-collecting nothing, on the hub or on any spoke, and never
// resolving or contacting a spoke. What it kept is counted from the hub only, best effort: a count that
// cannot be read is reported as unknown and never holds the release.
func (r *Reconciler) releaseOrphaned(ctx context.Context, cd *compositiondefinitionsv1alpha1.CompositionDefinition) (reconcile.Result, error) {
	owned, targets := "unknown", "unknown"
	if cd.Status.ApiVersion != "" && cd.Status.Kind != "" && cd.Status.Resource != "" && r.hubDynamic != nil && cd.Spec.Deploy != nil && cd.Spec.Deploy.TargetRef != nil {
		if gv, err := schema.ParseGroupVersion(cd.Status.ApiVersion); err == nil {
			kid, _ := kindOfDefinition(cd)
			if defs, err := remoteDefinitionsOfKind(ctx, r.hub, cd.Namespace, kid); err == nil {
				own := ownershipOf(cd, gv.Version, defs)
				if liveTargets, names, err := mirrorTargets(ctx, r.hubDynamic, gv.WithResource(cd.Status.Resource), cd.Namespace, cd.Spec.Deploy.TargetRef.Name, own); err == nil {
					owned, targets = fmt.Sprint(len(names)), fmt.Sprint(len(liveTargets))
				}
			}
		}
	}
	controllerutil.RemoveFinalizer(cd, cdFinalizer)
	if err := r.hub.Update(ctx, cd); err != nil {
		return reconcile.Result{}, err
	}
	auditrec.RecordRelease(ctx, auditrec.ActionRemoteOrphan, auditrec.Target{
		GVR: orphanedDefinitionGVR, Kind: "CompositionDefinition", Namespace: cd.Namespace, Name: cd.Name,
	}, string(cd.UID))
	msg := fmt.Sprintf("the management decision forbids delete (%s): nothing was deleted; kept %s hub composition(s) owned by this definition and the mirrors on %s spoke target(s)",
		managementpolicy.DeletionAnnotationKey, owned, targets)
	r.log.Info("compositionmirror: releasing an orphaned remote definition without deleting anything",
		"cd", cd.Namespace+"/"+cd.Name, "ownedHubCompositions", owned, "spokeTargets", targets)
	if r.rec != nil {
		r.rec.Event(cd, corev1.EventTypeNormal, reasonTeardownOrphaned, msg)
	}
	return reconcile.Result{}, nil
}

// teardownSet is the hub Composition instances of a Kind in one namespace, split by whether this
// definition's teardown may take them (#795).
//
//   - owned: the instance names this definition as owner (krateo.io/composition-definition-name and
//     -namespace) AND carries the version label of the version it generates. Selected by
//     getters.GetOwnedCompositionsInNamespace, the same rule the definition's own version migration uses.
//   - undetermined: everything that is neither owned nor provably another definition's: no owner labels
//     (created before any cdc stamped them, or never stamped), no or an unknown version label, or this
//     definition's own label at another version. Teardown does not delete these: "could not determine
//     the owner" must never resolve to delete. They are counted and reported.
//
// An instance whose owner labels name ANOTHER definition is in neither set: it is simply not this
// definition's, and is not a finding.
type teardownSet struct {
	owned        []unstructured.Unstructured
	undetermined []unstructured.Unstructured
}

// teardownInstances lists the hub Compositions of gvr in ns and splits them (see teardownSet). A missing
// resource (its CRD already gone) is an empty set.
//
// owned is, first, what the definition's own selector takes: the owner labels AND a version label of a
// version it generated (getters.GetOwnedCompositionsInNamespace, once per version). Then an instance with
// no owner labels is owned if attribute() derives this definition for it. An instance whose recorded owner
// is this definition at a version it did not generate is undetermined, and an unattributable one too.
func teardownInstances(ctx context.Context, hubDyn dynamic.Interface, gvr schema.GroupVersionResource, ns string, own ownership) (*teardownSet, error) {
	set := &teardownSet{}
	ownedNames := map[string]struct{}{}
	for _, version := range own.versions {
		got, err := getters.GetOwnedCompositionsInNamespace(ctx, hubDyn, gvr, ns, version, own.owner)
		if err != nil {
			if apierrors.IsNotFound(err) { // wrapped by the getter; IsNotFound unwraps
				return &teardownSet{}, nil
			}
			return nil, fmt.Errorf("listing hub compositions: %w", err)
		}
		for i := range got.Items {
			if _, dup := ownedNames[got.Items[i].GetName()]; dup {
				continue
			}
			ownedNames[got.Items[i].GetName()] = struct{}{}
			set.owned = append(set.owned, got.Items[i])
		}
	}
	all, err := hubDyn.Resource(gvr).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return &teardownSet{}, nil
		}
		return nil, fmt.Errorf("listing hub compositions: %w", err)
	}
	for i := range all.Items {
		it := &all.Items[i]
		if _, ok := ownedNames[it.GetName()]; ok {
			continue
		}
		v := attribute(it, own.defs)
		switch {
		case v.attributed && v.owner != own.owner:
			// Another definition's, recorded or derived: not a finding.
		case v.attributed && !v.recorded:
			set.owned = append(set.owned, *it)
		default:
			// Recorded as this definition's at a version it did not generate, or not attributable.
			set.undetermined = append(set.undetermined, *it)
		}
	}
	return set, nil
}

// reportUndetermined says, on the log (Warning, with the names) and as an Event on the definition,
// which hub instances this teardown left in place because it could not tell they are its own (#795).
func (r *Reconciler) reportUndetermined(cd *compositiondefinitionsv1alpha1.CompositionDefinition, gvr schema.GroupVersionResource, set *teardownSet) {
	if set == nil || len(set.undetermined) == 0 {
		return
	}
	names := make([]string, 0, len(set.undetermined))
	for i := range set.undetermined {
		names = append(names, set.undetermined[i].GetName())
	}
	r.log.Warn("compositionmirror: teardown kept hub compositions it could not attribute to this definition",
		"cd", cd.Namespace+"/"+cd.Name, "gvr", gvr.String(), "count", len(names), "names", strings.Join(names, ","))
	if r.rec != nil {
		r.rec.Eventf(cd, corev1.EventTypeWarning, reasonCompositionsKept,
			"%d hub composition(s) of %s in %s were not deleted: they are not provably this definition's (%s)",
			len(names), gvr.Resource, cd.Namespace, strings.Join(names, ", "))
	}
}

// mirrorTargets returns the distinct KubernetesTargets the hub Composition instances OWNED BY this
// definition fan out to: each instance's krateo.io/target annotation, or defaultTarget when it has none.
// defaultTarget is always included (first) so its spoke is torn down even when no instance currently
// targets it. It also returns the names of those instances, which scope the spoke teardown. Only this
// definition's instances count (#795): another definition's annotation must not make this teardown
// reach into its spoke. It must be called before the hub Compositions are deleted, since the
// annotations are the only record of which spokes hold mirrors.
func mirrorTargets(ctx context.Context, hubDyn dynamic.Interface, gvr schema.GroupVersionResource, ns, defaultTarget string, own ownership) ([]string, map[string]struct{}, error) {
	set, err := teardownInstances(ctx, hubDyn, gvr, ns, own)
	if err != nil {
		return nil, nil, err
	}
	seen := map[string]struct{}{defaultTarget: {}}
	targets := []string{defaultTarget}
	names := make(map[string]struct{}, len(set.owned))
	for i := range set.owned {
		names[set.owned[i].GetName()] = struct{}{}
		t := targetOf(&set.owned[i], defaultTarget)
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		targets = append(targets, t)
	}
	return targets, names, nil
}

// ownsMirror is the teardown GC's predicate: a managed spoke mirror is this definition's to remove when
// it mirrors one of its hub instances (by name), or carries this definition's owner labels. A mirror of
// another definition's instance of the same Kind, or one whose owner cannot be told, stays (#795).
func ownsMirror(owner getters.DefinitionRef, ownedNames map[string]struct{}) func(*unstructured.Unstructured) bool {
	return func(m *unstructured.Unstructured) bool {
		if _, ok := ownedNames[m.GetName()]; ok {
			return true
		}
		l := m.GetLabels()
		return l[labels.CompositionDefinitionNameLabel] == owner.Name && l[labels.CompositionDefinitionNamespaceLabel] == owner.Namespace
	}
}

// namespaceTargets lists the names of every KubernetesTarget in namespace ns. These are the candidate
// spokes a CD's instances can fan out to; the reflector sweeps them for orphaned mirrors so a spoke an
// instance was retargeted away from — one no current annotation names — still gets its stale mirror
// collected. It reads from the hub, so it is always reachable; callers treat a failure as best-effort.
func (r *Reconciler) namespaceTargets(ctx context.Context, ns string) ([]string, error) {
	var list compositiondefinitionsv1alpha1.KubernetesTargetList
	if err := r.hub.List(ctx, &list, client.InNamespace(ns)); err != nil {
		return nil, fmt.Errorf("listing KubernetesTargets in %s: %w", ns, err)
	}
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		names = append(names, list.Items[i].GetName())
	}
	return names, nil
}

// deleteOwnedHubCompositions issues a delete for every hub Composition of the given Kind in the
// namespace that is owned by owner at this definition's version (teardownSet.owned). Instances it cannot
// attribute are left in place and returned in the set for the caller to report. A missing resource (its
// CRD already gone) and already-absent instances are treated as success.
func deleteOwnedHubCompositions(ctx context.Context, hubDyn dynamic.Interface, gvr schema.GroupVersionResource, ns string, own ownership) (*teardownSet, error) {
	set, err := teardownInstances(ctx, hubDyn, gvr, ns, own)
	if err != nil {
		return nil, err
	}
	res := hubDyn.Resource(gvr).Namespace(ns)
	for i := range set.owned {
		name := set.owned[i].GetName()
		err := res.Delete(ctx, name, metav1.DeleteOptions{})
		auditrec.RecordDeleteSent(ctx, auditrec.ActionCompositionHubDelete,
			auditrec.Target{GVR: gvr, Kind: set.owned[i].GetKind(), Namespace: ns, Name: name, Namespaces: auditrec.LabelsFrom(hubDyn)}, string(set.owned[i].GetUID()), err)
		if err != nil && !apierrors.IsNotFound(err) {
			return set, fmt.Errorf("deleting hub composition %q: %w", name, err)
		}
	}
	return set, nil
}

// ensureWatch registers a dynamic informer-backed watch on the given generated composition Kind the
// first time it is seen, so hub Composition edits enqueue their CompositionDefinition and reflect at
// once rather than at resync latency. Registration is best-effort and deduped per GVK: a Kind that is
// not yet discoverable simply isn't watched this pass and is retried on the next reconcile.
//
// Note (v1): watches are not torn down when a CD is deleted — controller-runtime has no clean
// per-source stop. A lingering watch on a since-removed Kind is harmless (its informer errors and idles),
// and the hub composition CRD outlives the CD today anyway. Watch teardown is tracked in the design's
// open items.
func (r *Reconciler) ensureWatch(gvk schema.GroupVersionKind) {
	if r.ctrl == nil {
		return // not wired for dynamic watches (e.g. under unit tests); resync still reflects
	}
	// GenerationChangedPredicate reconciles on spec changes, creates and deletes, but NOT on
	// status-only / metadata updates. That is essential: the reflector writes the spoke status back
	// onto the hub Composition, and reconciling on that write would loop. (Status updates leave
	// metadata.generation unchanged because the composition CRD has a status subresource.)
	if err := r.cfgWatch.EnsureWatch(r.ctrl, gvk, enqueueCDForComposition(r.hub), predicate.GenerationChangedPredicate{}); err != nil {
		r.log.Debug("compositionmirror: dynamic watch registration deferred", "gvk", gvk.String(), "error", err)
		return
	}
	r.log.Debug("compositionmirror: registered dynamic watch on hub Kind", "gvk", gvk.String())
}

// enqueueCDForComposition maps a hub Composition event to the reconcile of its owning
// CompositionDefinition — the remote-targeted CD in the same namespace whose generated Kind matches
// the Composition's. (Local CDs do not reflect, so they are skipped.)
func enqueueCDForComposition(hub client.Client) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		var cds compositiondefinitionsv1alpha1.CompositionDefinitionList
		if err := hub.List(ctx, &cds, client.InNamespace(obj.GetNamespace())); err != nil {
			return nil
		}
		kind := obj.GetObjectKind().GroupVersionKind().Kind
		var reqs []reconcile.Request
		for i := range cds.Items {
			cd := &cds.Items[i]
			if clusterkube.IsRemote(cd.Spec.Deploy) && cd.Status.Kind == kind {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cd)})
			}
		}
		return reqs
	}
}

// spokeResolver returns the dynamic client for the spoke addressed by a resolved target name. The
// engine calls it once per distinct target in a reconcile; the production implementation
// (spokeResolverFor) memoizes and wraps clusterkube.Remote, while unit tests supply per-target fakes.
type spokeResolver func(ctx context.Context, target string) (dynamic.Interface, error)

// reflectParams carries everything reflectInstances needs. The hub is a dynamic client and spokes are
// obtained through resolveSpoke, so the engine is unit-testable with fakes, independent of controller
// wiring.
type reflectParams struct {
	hub           dynamic.Interface
	resolveSpoke  spokeResolver
	defaultTarget string // CD spec.deploy.targetRef.Name — the spoke for instances without an annotation
	// sweepTargets are additional spokes (every KubernetesTarget in the namespace) to garbage-collect
	// for orphaned mirrors, even when no current instance targets them — so a spoke an instance was
	// retargeted away from still gets its stale mirror collected. Best-effort: a sweep-only target that
	// won't resolve or GC does not fail the reconcile (it isn't one this CD is actively mirroring to).
	sweepTargets []string
	// placement writes status.placement on each instance after its pass; nil writes none (unit tests of
	// the engine that do not exercise placement).
	placement *placementWriter
	// served answers whether a spoke serves a resource, on the 404 path only; nil means unknown, so a 404
	// classifies as MirrorFailing rather than TargetNotSeeded.
	served     servedChecker
	gvr        schema.GroupVersionResource
	apiVersion string
	kind       string
	namespace  string
	log        logging.Logger
	// claim decides whether this definition owns a hub instance (attribution, #795), stamping its owner
	// labels when it is attributed but not yet labelled. An instance it refuses is not mirrored, and its
	// spoke mirror, if any, is not garbage-collected: it is somebody else's or nobody's. nil claims all.
	claim func(context.Context, *unstructured.Unstructured) bool
}

// reflectInstances mirrors the hub Composition instances of one Kind (in a single namespace) onto their
// spokes and reads their status back, then garbage-collects spoke mirrors with no hub counterpart.
//
// Instances are grouped by resolved target (krateo.io/target annotation, else defaultTarget) so each
// spoke is reconciled with exactly the instances bound to it. The set of spokes visited is the union of
// the group targets, the default, and sweepTargets (every namespace KubernetesTarget) — the last so a
// spoke an instance was RETARGETED AWAY from, which no current annotation names, still has its orphaned
// mirror collected. Targets this CD actively mirrors to (any group target, and the default) are
// authoritative: a resolve or GC failure there is returned so the reconcile backs off and retries.
// Sweep-only targets (no instances of this CD) are best-effort: an unreachable or unrelated namespace
// target is logged and skipped, never breaking this CD's reflection. The GC is Kind+label scoped, so
// sweeping unrelated targets can only ever touch this reflector's own mirrors of THIS Kind.
//
// Residual limit: an orphan on a spoke that is BOTH retargeted-away-from AND permanently unreachable is
// not collected (its GC keeps being skipped best-effort); every reachable spoke is swept at resync.
//
// Failures do not stop the pass (core-provider#755): one hub Composition the spoke rejects, or one
// unreachable target, used to return at once and starve every later instance and target on every pass.
// Each failure is recorded, the rest of the pass still runs, and all of them are returned joined so the
// reconcile still backs off and the log names each one. GC still runs on a target after an instance
// failed to mirror: the instance is added to desired BEFORE its mirrorDown, so a failed write only
// means its spoke copy may be stale and can never make a live mirror look like an orphan. A target
// that could not be resolved, or whose spoke could not be listed, is never GC'd (nothing was read).
func reflectInstances(ctx context.Context, p reflectParams) error {
	hubRes := p.hub.Resource(p.gvr).Namespace(p.namespace)

	hubList, err := hubRes.List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing hub compositions: %w", err)
	}

	// Group instances by their resolved target; seed the default so its spoke is always reconciled.
	groups := map[string][]*unstructured.Unstructured{p.defaultTarget: nil}
	notMine := map[string]struct{}{}
	for i := range hubList.Items {
		inst := &hubList.Items[i]
		if p.claim != nil && !p.claim(ctx, inst) {
			notMine[inst.GetName()] = struct{}{}
			continue
		}
		target := targetOf(inst, p.defaultTarget)
		groups[target] = append(groups[target], inst)
	}

	// The full set of spokes to visit: group targets (already includes the default) plus the sweep set.
	sweepSet := make(map[string]struct{}, len(groups)+len(p.sweepTargets))
	for target := range groups {
		sweepSet[target] = struct{}{}
	}
	for _, target := range p.sweepTargets {
		if target != "" {
			sweepSet[target] = struct{}{}
		}
	}

	var errs []error
	for target := range sweepSet {
		insts := groups[target] // nil for a sweep-only target
		// Authoritative = this CD is actively mirroring to the target (it has instances, or it is the
		// default). Only these fail the reconcile; sweep-only targets are best-effort.
		authoritative := len(insts) > 0 || target == p.defaultTarget

		spoke, err := p.resolveSpoke(ctx, target)
		if err != nil {
			if authoritative {
				errs = append(errs, fmt.Errorf("building spoke for target %q: %w", target, err))
				state, msg := classifyResolve(err)
				for _, inst := range insts {
					p.placement.record(ctx, hubRes, p.gvr, inst, target, state, msg)
				}
				continue
			}
			p.log.Debug("compositionmirror: sweep-only spoke unresolved, skipping", "target", target, "error", err)
			continue
		}
		spokeRes := spoke.Resource(p.gvr).Namespace(p.namespace)

		desired := make(map[string]struct{}, len(insts))
		for _, inst := range insts {
			desired[inst.GetName()] = struct{}{}

			if _, err := mirrorDown(ctx, spokeRes, p.gvr, auditrec.LabelsFrom(spoke), inst, p.apiVersion, p.kind, p.namespace); err != nil {
				errs = append(errs, fmt.Errorf("mirroring %s/%s to spoke %q: %w", p.namespace, inst.GetName(), target, err))
				state, msg := classify(ctx, err, target, p.gvr, p.served)
				p.placement.record(ctx, hubRes, p.gvr, inst, target, state, msg)
				continue
			}

			if err := mirrorStatusUp(ctx, hubRes, spokeRes, inst.GetName()); err != nil {
				// Status readback is best-effort: a spoke instance not yet rendered has no status, and a
				// composition CRD without a status subresource cannot accept one. Neither is fatal to the
				// desired-state mirror, which is the reflector's primary job, so it does not fail the
				// pass; but it is no longer only a Debug line: the instance is MirrorFailing, with the
				// error on status.placement.message (placement-status.md 3.4).
				p.log.Info("compositionmirror: status readback failed", "name", inst.GetName(), "target", target, "error", err)
				state, msg := classify(ctx, err, target, p.gvr, p.served)
				p.placement.record(ctx, hubRes, p.gvr, inst, target, state, "reading back the spoke status: "+msg)
				continue
			}
			p.placement.record(ctx, hubRes, p.gvr, inst, target, PlacementPlaced, "")
		}

		// desired may be empty (sweep-only target, or the default with no instances): garbageCollect then
		// removes every managed mirror on that spoke — exactly the orphan we are sweeping for.
		// A mirror of an instance this definition does not own is not an orphan: its owner mirrors it.
		if err := garbageCollectWhere(ctx, spokeRes, p.gvr, auditrec.LabelsFrom(spoke), func(m *unstructured.Unstructured) bool {
			if _, keep := desired[m.GetName()]; keep {
				return false
			}
			_, theirs := notMine[m.GetName()]
			return !theirs
		}, p.log); err != nil {
			if authoritative {
				errs = append(errs, fmt.Errorf("garbage-collecting spoke %q: %w", target, err))
				continue
			}
			p.log.Debug("compositionmirror: sweep-only GC failed, skipping", "target", target, "error", err)
		}
	}

	return errors.Join(errs...)
}

// targetOf reports the KubernetesTarget a hub Composition instance is mirrored to: its
// krateo.io/target annotation when set, otherwise the CompositionDefinition's default deploy target.
func targetOf(inst *unstructured.Unstructured, defaultTarget string) string {
	if t := inst.GetAnnotations()[targetAnnotation]; t != "" {
		return t
	}
	return defaultTarget
}

// spokeResolverFor returns a spokeResolver bound to namespace ns for a single reconcile: it builds a
// spoke dynamic client per target name (via r.newSpoke, defaulting to clusterkube.Remote) and memoizes
// the result, so many instances bound to the same target build the client — which re-reads the
// KubernetesTarget and its kubeconfig Secret — only once. Errors are not cached: a transient
// target-read failure should be retried on the next reconcile.
func (r *Reconciler) spokeResolverFor(ns string) spokeResolver {
	build := r.newSpoke
	if build == nil {
		build = remoteSpokeDynamic
	}
	cache := map[string]dynamic.Interface{}
	return func(ctx context.Context, target string) (dynamic.Interface, error) {
		if dyn, ok := cache[target]; ok {
			return dyn, nil
		}
		dyn, err := build(ctx, r.hub, ns, target)
		if err != nil {
			return nil, err
		}
		cache[target] = dyn
		return dyn, nil
	}
}

// remoteSpokeDynamic builds a spoke's dynamic client for a target name via clusterkube.Remote — the
// same client path the single-target reflector used. It is the production spokeResolverFor backend;
// unit tests substitute a fake via Reconciler.newSpoke.
func remoteSpokeDynamic(ctx context.Context, mgmt client.Client, ns, target string) (dynamic.Interface, error) {
	clients, err := clusterkube.Remote(ctx, mgmt, ns, &compositiondefinitionsv1alpha1.DeploymentTarget{
		TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: target},
	})
	if err != nil {
		return nil, err
	}
	return clients.Dynamic, nil
}

// mirrorLabels are the labels a spoke mirror should carry: the hub Composition's own labels — which
// include the krateo.io/composition-definition-* and composition-version labels the spoke cdc uses to
// resolve this instance's CompositionDefinition (see composition-dynamic-controller archive/getter) —
// plus the reflector's management marker so garbage collection can recognise the mirror.
func mirrorLabels(hubInst *unstructured.Unstructured) map[string]string {
	labels := map[string]string{}
	for k, v := range hubInst.GetLabels() {
		labels[k] = v
	}
	labels[managedByLabel] = managedByValue
	return labels
}

// mirrorWrite is the write mirrorDown sent to the spoke, if any.
type mirrorWrite string

const (
	mirrorCreated   mirrorWrite = "created"
	mirrorUpdated   mirrorWrite = "updated"
	mirrorUnchanged mirrorWrite = "unchanged" // the mirror already matched: no request was sent
)

// mirrorDown creates-or-updates the spoke Composition from its hub counterpart, and reports which
// write it sent. The hub is the source of truth for spec (hub wins on drift); the mirror is stamped
// with the management label so GC can recognise it.
//
// A mirror that already carries the hub's labels, the management marker and the hub's spec is left
// alone: no Update is sent (core-provider#423). It used to Update on every resync, so "the mirror
// changed" meant nothing and every resync was a write, which an audit record per write would have
// turned into one row per instance per resync.
func mirrorDown(ctx context.Context, spokeRes dynamic.ResourceInterface, gvr schema.GroupVersionResource, spokeLabels auditrec.NamespaceLabels, hubInst *unstructured.Unstructured, apiVersion, kind, namespace string) (mirrorWrite, error) {
	t := auditrec.Target{GVR: gvr, Kind: kind, Namespace: namespace, Name: hubInst.GetName(), Namespaces: spokeLabels} // core-provider#423: composition.mirror
	spec, _, err := unstructured.NestedMap(hubInst.Object, "spec")
	if err != nil {
		return "", fmt.Errorf("reading hub spec: %w", err)
	}

	live, err := spokeRes.Get(ctx, hubInst.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		mirror := &unstructured.Unstructured{}
		mirror.SetAPIVersion(apiVersion)
		mirror.SetKind(kind)
		mirror.SetNamespace(namespace)
		mirror.SetName(hubInst.GetName())
		mirror.SetLabels(mirrorLabels(hubInst))
		mirror.SetAnnotations(map[string]string{hubGenerationAnnotation: strconv.FormatInt(hubInst.GetGeneration(), 10)})
		if spec != nil {
			if err := unstructured.SetNestedMap(mirror.Object, spec, "spec"); err != nil {
				return "", fmt.Errorf("setting mirror spec: %w", err)
			}
		}
		created, err := spokeRes.Create(ctx, mirror, metav1.CreateOptions{})
		auditrec.RecordApply(ctx, auditrec.ActionCompositionMirror, t, objectclient.ApplyResult{Op: objectclient.ApplyCreated, After: created}, err)
		if err != nil {
			return "", err
		}
		return mirrorCreated, nil
	} else if err != nil {
		return "", fmt.Errorf("reading spoke mirror: %w", err)
	}

	// Sync the hub's labels onto the mirror (hub wins for keys it sets) and ensure the management
	// marker, preserving any other labels the spoke added. The hub's labels include the
	// krateo.io/composition-definition-* and composition-version labels the spoke cdc resolves this
	// instance's CompositionDefinition against, so the mirror carries them directly rather than
	// relying on the projected admission policy or the cdc's unique-kind fallback. Then push the
	// desired spec (hub wins on drift).
	liveLabels := live.GetLabels()
	labels := make(map[string]string, len(liveLabels)+len(hubInst.GetLabels())+1)
	for k, v := range liveLabels {
		labels[k] = v
	}
	for k, v := range hubInst.GetLabels() {
		labels[k] = v
	}
	labels[managedByLabel] = managedByValue

	liveSpec, liveHasSpec, err := unstructured.NestedMap(live.Object, "spec")
	if err != nil {
		return "", fmt.Errorf("reading spoke mirror spec: %w", err)
	}
	specSame := (spec == nil && !liveHasSpec) || (spec != nil && liveHasSpec && reflect.DeepEqual(spec, liveSpec))
	hubGen := strconv.FormatInt(hubInst.GetGeneration(), 10)
	if specSame && labelsEqual(labels, liveLabels) && live.GetAnnotations()[hubGenerationAnnotation] == hubGen {
		return mirrorUnchanged, nil
	}

	before := live.DeepCopy()
	live.SetLabels(labels)
	anns := live.GetAnnotations()
	if anns == nil {
		anns = map[string]string{}
	}
	anns[hubGenerationAnnotation] = hubGen
	live.SetAnnotations(anns)
	if spec != nil {
		if err := unstructured.SetNestedMap(live.Object, spec, "spec"); err != nil {
			return "", fmt.Errorf("updating mirror spec: %w", err)
		}
	} else {
		unstructured.RemoveNestedField(live.Object, "spec")
	}
	updated, err := spokeRes.Update(ctx, live, metav1.UpdateOptions{})
	auditrec.RecordUpdate(ctx, auditrec.ActionCompositionMirror, t, before, updated, err, false)
	if err != nil {
		return "", err
	}
	return mirrorUpdated, nil
}

// labelsEqual is map equality where a nil and an empty label set are the same.
func labelsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// mirrorStatusUp copies the spoke Composition's status onto the hub Composition. The hub instance is
// re-read so the status write carries a current resourceVersion.
func mirrorStatusUp(ctx context.Context, hubRes, spokeRes dynamic.ResourceInterface, name string) error {
	live, err := spokeRes.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading spoke status: %w", err)
	}
	status, found, err := unstructured.NestedMap(live.Object, "status")
	if err != nil {
		return fmt.Errorf("reading spoke status field: %w", err)
	}
	if !found {
		return nil // nothing rendered on the spoke yet
	}

	cur, err := hubRes.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("re-reading hub composition: %w", err)
	}
	// status.placement belongs to core-provider (placement-status.md 3.4 item 3): a spoke that carries
	// one cannot overwrite the hub's, the equality guard below ignores it on both sides, and the copy
	// carries the hub's own back, because the write replaces the whole status map.
	delete(status, placementKey)
	curStatus, _, _ := unstructured.NestedMap(cur.Object, "status")
	curPlacement, hasPlacement := curStatus[placementKey]
	delete(curStatus, placementKey)
	// status.observedGeneration is the generation the conditions describe (core-provider#831), and the one
	// the spoke cdc wrote counts the SPOKE object's generations. The hub's is derived: when the spoke's
	// conditions describe the mirror's current generation, they describe the hub spec the mirror was last
	// written from (hubGenerationAnnotation); otherwise the hub keeps what it has, which never goes down.
	// A reader of the hub object (a Helm wait) then compares two numbers of the same counter.
	hubObserved := hubObservedGeneration(live, status, curStatus)
	delete(status, observedGenerationKey)
	if hubObserved > 0 {
		status[observedGenerationKey] = hubObserved
	}
	// Skip the write when the hub status already equals the spoke's. Besides avoiding a needless write
	// every resync, this is a second guard against a watch loop: an unconditional UpdateStatus bumps
	// the hub Composition's resourceVersion, which would re-fire the watch even if nothing changed.
	if reflect.DeepEqual(curStatus, status) {
		return nil
	}
	if hasPlacement {
		status[placementKey] = curPlacement
	}
	if err := unstructured.SetNestedMap(cur.Object, status, "status"); err != nil {
		return fmt.Errorf("setting hub status: %w", err)
	}
	if _, err := hubRes.UpdateStatus(ctx, cur, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("writing hub status: %w", err)
	}
	return nil
}

// observedGenerationKey is status.observedGeneration.
const observedGenerationKey = "observedGeneration"

// hubObservedGeneration is the observedGeneration the hub copy carries: the hub generation of the spoke
// mirror's current spec when the spoke's conditions describe that spec (its observedGeneration equals its
// generation), else what the hub copy already has. 0 means none.
func hubObservedGeneration(spoke *unstructured.Unstructured, spokeStatus, hubStatus map[string]any) int64 {
	have, _, _ := unstructured.NestedInt64(hubStatus, observedGenerationKey)
	spokeObserved, found, _ := unstructured.NestedInt64(spokeStatus, observedGenerationKey)
	if !found || spokeObserved != spoke.GetGeneration() {
		return have
	}
	derived, err := strconv.ParseInt(spoke.GetAnnotations()[hubGenerationAnnotation], 10, 64)
	if err != nil || derived < have {
		return have
	}
	return derived
}

// garbageCollect deletes spoke mirrors this reflector owns (management label) that are no longer
// present on the hub. The label is re-checked client-side so the set-difference is correct even if
// the API server does not apply the label selector.
func garbageCollect(ctx context.Context, spokeRes dynamic.ResourceInterface, gvr schema.GroupVersionResource, spokeLabels auditrec.NamespaceLabels, desired map[string]struct{}, log logging.Logger) error {
	return garbageCollectWhere(ctx, spokeRes, gvr, spokeLabels, func(m *unstructured.Unstructured) bool {
		_, keep := desired[m.GetName()]
		return !keep
	}, log)
}

// garbageCollectWhere deletes the spoke mirrors this reflector owns (management label) for which remove
// reports true. Only managed mirrors are ever candidates, whatever remove says.
func garbageCollectWhere(ctx context.Context, spokeRes dynamic.ResourceInterface, gvr schema.GroupVersionResource, spokeLabels auditrec.NamespaceLabels, remove func(*unstructured.Unstructured) bool, log logging.Logger) error {
	managed, err := spokeRes.List(ctx, metav1.ListOptions{LabelSelector: managedByLabel + "=" + managedByValue})
	if err != nil {
		return fmt.Errorf("listing managed spoke mirrors: %w", err)
	}
	for i := range managed.Items {
		item := &managed.Items[i]
		if item.GetLabels()[managedByLabel] != managedByValue {
			continue // defensive: only ever delete mirrors we own
		}
		if !remove(item) {
			continue
		}
		name := item.GetName()
		err := spokeRes.Delete(ctx, name, metav1.DeleteOptions{})
		// core-provider#423: composition.mirror, verb delete.
		auditrec.RecordDeleteSent(ctx, auditrec.ActionCompositionMirror,
			auditrec.Target{GVR: gvr, Kind: item.GetKind(), Namespace: item.GetNamespace(), Name: name, Namespaces: spokeLabels}, string(item.GetUID()), err)
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting orphaned spoke mirror %q: %w", name, err)
		}
		log.Debug("compositionmirror: deleted orphaned spoke mirror", "name", name)
	}
	return nil
}
