package composition

import (
	"context"
	"errors"
	"fmt"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/writtenby"
	"github.com/krateo-platformops/plumbing/versionname"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"log/slog"
	"net/http"
	"time"

	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/chartinspector"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/checkedcharts"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/metrics"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/snowplow"
	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/auditrec"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/rbacgen"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/processor"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/tracer"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/rbac"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/writegate"
	"github.com/krateo-platformops/plumbing/env"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm/utils"
	helmutils "github.com/krateo-platformops/plumbing/helm/utils"
	"github.com/krateo-platformops/plumbing/helm/v3"

	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/plumbing/managementpolicy"
	"github.com/krateo-platformops/plumbing/maps"
	"github.com/krateo-platformops/plumbing/tracecontext"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/meta"
	"github.com/krateo-platformops/unstructured-runtime/pkg/telemetry"
	"go.opentelemetry.io/otel/trace"
	apimeta "k8s.io/apimachinery/pkg/api/meta"

	"github.com/krateo-platformops/unstructured-runtime/pkg/pluralizer"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/statusprojection"

	toolsdynamic "github.com/krateo-platformops/composition-dynamic-controller/internal/tools/dynamic"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

var (
	krateoNamespace = env.String(krateoNamespaceEnvVar, krateoNamespaceDefault)
	helmMaxHistory  = env.Int(helmMaxHistoryEnvvar, 3)
	// derivedRBACEnabled is the off switch of the derived-RBAC cache (#697); on by default.
	derivedRBACEnabled = env.Bool(derivedRBACCacheEnvvar, true)
	// helmOperationTimeout is the Timeout of every helm install, upgrade, rollback and uninstall
	// (#410). helm applies it to EACH wait, not to the operation as a whole: execHook calls
	// WatchUntilReady(resources, timeout) once per hook, in weight order (measured on kind: two
	// 12s hooks under a 20s Timeout finished in 32s, deployed). A Timeout of 0 is NO deadline
	// (watchtools.ContextWithOptionalTimeout -> context.WithCancel(Background)), independent of the
	// reconcile's context. The cdc passed 0, so a hook Job that could never complete held its install,
	// and the reconcile running it, for hours, and the composition's deletion queued behind it with no
	// status. With a bound, a hook that has not finished within it fails the operation: the release
	// is "failed", the composition reports it, and a pending deletion proceeds. A chain of hooks that
	// each finish within it is not cut short, however long the chain. Default 15m (Diego, 2026-11-10).
	helmOperationTimeout = env.Duration(helmTimeoutEnvvar, 15*time.Minute)
	// pendingOperationGrace: a helm release found in a pending-* status is rolled back ONLY if it
	// has been pending LONGER than this — i.e. genuinely stuck (the controller died mid-operation),
	// not legitimately in-flight. A large composition's upgrade (hundreds of children + hooks) can
	// stay pending for tens of seconds; rolling that back mid-flight caused an Upgrade<->Rollback
	// thrash on the 319-resource portal composition. It was 5m, documented as ">= helm's default op
	// timeout", while the real timeout was unbounded. It now defaults to the per-wait bound plus a
	// minute, so a single hook still inside its bound is never taken for stuck. It does NOT cover a
	// whole multi-hook operation, which helm does not bound: an operation longer than the grace can be
	// rolled back by a SECOND live cdc pod, which happens only while a rollout overlaps two pods (there
	// is no leader election). Tunable per deployment.
	pendingOperationGrace = env.Duration(pendingGraceEnvvar, helmOperationTimeout+time.Minute)

	// childTeardownGrace bounds how long Delete waits for finalizer-bearing managed children to
	// finish deleting before it uninstalls the release anyway (krateo-core-provider#108). The wait
	// exists so a child can still reach its credentials while tearing down remote state; past the
	// grace we assume the child cannot finalize (remote already gone, credentials revoked, provider
	// down) and proceed, loudly, rather than holding the composition's own deletion open forever.
	childTeardownGrace = env.Duration(childTeardownGraceEnvvar, 5*time.Minute)
)

const (
	reasonReconciliationGracefullyPaused event.Reason = "ReconciliationGracefullyPaused"

	// #519: a retiring controller's stand-downs, as Events on the composition so they outlive the
	// retiring pod (its log goes with its Deployment). Events, not conditions: no Ready reason.
	reasonRetiringHeldChange   event.Reason = "RetiringControllerHeldChange"
	reasonRetiringLeftInstall  event.Reason = "RetiringControllerLeftInstall"
	reasonRetiringLeftRecovery event.Reason = "RetiringControllerLeftRecovery"

	// #563: the stuck-operation recovery found no deployed revision to return to and rolled the
	// release back to itself (Warning: the interrupted operation's hooks may not have run); a later
	// upgrade ran the hooks and cleared the mark (Normal); or clearing it failed (Warning).
	reasonHooksUnverified         event.Reason = "HooksUnverified"
	reasonHooksUnverifiedCleared  event.Reason = "HooksUnverifiedCleared"
	reasonHooksUnverifiedNotClear event.Reason = "HooksUnverifiedClearFailed"
	// reasonFailedInstallRetried is the Normal Event for each time a failed first install is installed
	// again, install hooks included (#636).
	reasonFailedInstallRetried event.Reason = "FailedInstallRetried"

	// Ready-condition reason used while a helm operation is still in flight and this reconcile is
	// deliberately standing down rather than starting a concurrent one.
	reasonPendingHelmOperation = conditionreason.ReasonPendingHelmOperation

	// Ready-condition reason written BEFORE an install or uninstall starts (#410), so an operation
	// that runs long (a slow hook) is visible on the composition instead of leaving it without status.
	reasonHelmOperationInProgress = conditionreason.ReasonHelmOperationInProgress

	// Event reasons
	reasonCreated = "CompositionCreated"
	reasonDeleted = "CompositionDeleted"
	// reasonWaitingForParent: a deletion that waits for the parent's Helm revision to finish (#1027).
	reasonWaitingForParent = "WaitingForParentRelease"
	// reasonReleaseKept: the composition is gone and its release stayed, because nobody could say whether the
	// parent removed or replaced it (#1027).
	reasonReleaseKept = "ReleaseKept"
	// reasonReleaseLost: on the CompositionDefinition, what became of the objects of a composition that was
	// deleted when its Helm release was already gone.
	reasonReleaseLost = "ReleaseLost"
	// reasonObjectsLeftOut: a rollback did not touch objects whose kind the cluster no longer serves.
	reasonObjectsLeftOut = "ObjectsLeftOut"

	// Raised when finalizer-bearing children outlive the teardown grace: the composition proceeds to
	// uninstall, so their external resources may be left behind (#108). A Warning because abandoning
	// remote state is a real consequence, not routine.
	reasonChildTeardownAbandoned = "ChildTeardownAbandoned"

	// Raised when the pre-teardown RBAC refresh could not run (chart-inspector down, generation
	// failed). The teardown proceeds on the grants already in place, which may not be enough — a
	// Warning so a subsequent rollback/uninstall denial has a recorded cause rather than looking
	// like a fresh permissions mystery (#167).
	reasonRBACRefreshSkipped = "RBACRefreshSkipped"
	reasonUpdated            = "CompositionUpdated"

	// Environment variables
	helmMaxHistoryEnvvar     = "HELM_MAX_HISTORY"
	krateoNamespaceEnvVar    = "KRATEO_NAMESPACE"
	pendingGraceEnvvar       = "COMPOSITION_CONTROLLER_PENDING_GRACE"
	helmTimeoutEnvvar        = "COMPOSITION_CONTROLLER_HELM_TIMEOUT"
	childTeardownGraceEnvvar = "COMPOSITION_CONTROLLER_CHILD_TEARDOWN_GRACE"

	// Default namespace for Krateo Installation
	krateoNamespaceDefault = "krateo-system"
)

var _ controller.ExternalClient = (*handler)(nil)

type HandlerOptions struct {
	Kubeconfig        *rest.Config
	PackageInfoGetter archive.Getter
	EventRecorder     event.APIRecorder
	Pluralizer        pluralizer.PluralizerInterface
	ChartInspectorUrl string
	SaName            string
	SaNamespace       string
	SafeReleaseName   bool
	Mapper            apimeta.RESTMapper
	// CRDs is the CRD watch's cache (nil-safe); the health rollup reads from it whether a child's
	// CRD was generated by rest-dynamic-controller (#751).
	CRDs *toolsdynamic.CRDIndex
	// StatusDataTemplate are the declarative status projections (snowplow
	// widgetDataTemplate shape) shipped by core-provider from the CompositionDefinition.
	StatusDataTemplate []statusprojection.Mapping
	// APIResolver, when set, resolves the CompositionDefinition's apiRef each reconcile to the
	// keyed ".api" projection source. nil disables apiRef resolution (the ".api" source is
	// simply absent and api-dependent mappings degrade individually).
	APIResolver APIResolver
	// Audit writes one controller audit record per child each helm operation writes
	// (core-provider#423). nil records nothing.
	Audit *auditrec.Recorder
	// Metrics is this controller's view of the cdc's own metrics (helm, RBAC, chart-inspector
	// timings), carrying krateo.composition.gvr (docs/design/cdc-pooling.md step 3). Nil uses the
	// process instance, as before.
	Metrics *metrics.Metrics
	// WrittenBy is this binary's build stamp (core-provider#669), put on every composition status
	// the handler writes as status.writtenBy. Zero leaves the field as it is.
	WrittenBy writtenby.Stamp
	// RBACGrantWait switches the wait-for-grant path on (COMPOSITION_CONTROLLER_RBAC_GRANT=wait, #812 stage 2):
	// the controller applies no RBAC and installs only against core-provider's marker. Off (the zero value):
	// it derives and applies its own, as before.
	RBACGrantWait bool
	// RBACPrune is COMPOSITION_CONTROLLER_RBAC_PRUNE (#814): off (the zero value), report or on. See
	// rbacprune.go.
	RBACPrune rbac.PruneMode
	// CheckedChartsFile is CHECKED_CHARTS_FILE: the mounted list of charts whose own `fail` sentences may be
	// shown. Empty: none.
	CheckedChartsFile string
	// Gate says until when the process may change the cluster (nil: always). Kubeconfig carries it too.
	Gate *writegate.Gate
}

// APIResolver resolves the apiRef's RESTAction (via snowplow, under the CDC's authn identity)
// to the keyed `.api.<callName>` source map for a specific composition instance, with snowplow's
// verdict on the RESTAction's stages (a 200 can still be partial).
type APIResolver interface {
	Resolve(ctx context.Context, mg *unstructured.Unstructured) (snowplow.Resolution, error)
}

func NewHandler(opts *HandlerOptions) controller.ExternalClient {
	opts.Metrics.StartRepeatedRepairs(context.Background())
	h := &handler{
		kubeconfig:         opts.Kubeconfig,
		pluralizer:         opts.Pluralizer,
		packageInfoGetter:  opts.PackageInfoGetter,
		eventRecorder:      opts.EventRecorder,
		chartInspectorUrl:  opts.ChartInspectorUrl,
		saName:             opts.SaName,
		saNamespace:        opts.SaNamespace,
		safeReleaseName:    opts.SafeReleaseName,
		mapper:             opts.Mapper,
		crds:               opts.CRDs,
		statusDataTemplate: opts.StatusDataTemplate,
		apiResolver:        opts.APIResolver,
		audit:              opts.Audit,
		metrics:            opts.Metrics,
		writtenBy:          opts.WrittenBy,
		cachedClients:      newHelmCachedClients(opts.Kubeconfig),
		derivedRBAC:        newProductionDerivedRBACCache(derivedRBACEnabled),
		grant:              grantGateFor(opts.RBACGrantWait),
		rbacPrune:          opts.RBACPrune,
		checkedChartsFile:  opts.CheckedChartsFile,
	}
	if opts.Gate != nil {
		return &gatedHandler{handler: h, gate: opts.Gate}
	}
	return h
}

// newHelmCachedClients builds the process-wide discovery client and RESTMapper for helm (#202).
// Degrade-only: a nil kubeconfig (tests) or a discovery failure returns nil, and every call site
// then behaves exactly as it did before this existed. Discovery is lazy inside
// DeferredDiscoveryRESTMapper, so this does not talk to the apiserver here.
func newHelmCachedClients(cfg *rest.Config) *helm.CachedClients {
	if cfg == nil {
		return nil
	}
	cc, err := helm.NewCachedClients(cfg)
	if err != nil {
		return nil
	}
	return &cc
}

type handler struct {
	// checkedChartsFile is the mounted list of charts whose own `fail` sentences may be shown (checkedcharts).
	checkedChartsFile string

	kubeconfig    *rest.Config
	pluralizer    pluralizer.PluralizerInterface
	eventRecorder event.APIRecorder
	mapper        apimeta.RESTMapper
	// crds answers "is this child's CRD one rest-dynamic-controller generated" from the CRD watch's
	// cache, with no request (#751). nil: only the group-suffix rule applies.
	crds *toolsdynamic.CRDIndex

	packageInfoGetter archive.Getter

	chartInspectorUrl string
	saName            string
	saNamespace       string
	// derivedRBAC is what the last chart-inspector answer for each composition was and what it was
	// computed under (#697). nil: every Observe asks chart-inspector, as before.
	derivedRBAC *derivedRBACCache
	// grant is the wait-for-grant path (#812 stage 2, grantwait.go). nil: the flag is off and the controller
	// self-grants exactly as before.
	grant *grantGate
	// rbacPrune is the stale-rule removal switch (#814); the zero value is off.
	rbacPrune rbac.PruneMode
	// lookupGrace is how long each (composition, kind) has been failing a chart lookup on a kind the
	// apiserver is adding or pruning (#797). In memory: a restart restarts the grace.
	lookupGrace lookupGrace
	// fields is the last answer about undeclared fields for each composition (fieldsdeclared.go).
	fields fieldChecks
	// shared is the last answer about objects another release owns too, for each composition (sharedobjects.go).
	shared sharedObjects

	// repairs is what had to be repaired lately (#1092).
	repairs repairs
	// attempts is the last failed Helm attempt of each composition, and when the next may come (#1071).
	attempts attempts
	// lookupDiscoveryOverride replaces the fresh discovery client of the re-check; tests only.
	lookupDiscoveryOverride groupVersionDiscovery
	// audit records every helm child write (core-provider#423); nil records nothing.
	audit *auditrec.Recorder
	// metrics is HandlerOptions.Metrics; withPassContext puts it in each entry point's ctx.
	metrics *metrics.Metrics
	// writtenBy is HandlerOptions.WrittenBy; withPassContext puts it in each entry point's ctx, and
	// updateStatus stamps it on every status the handler writes (#669).
	writtenBy writtenby.Stamp
	// Feature flag to disable random suffix in Helm release names. This is highly discouraged as it can lead to release name collisions, but it can be useful for certain complex charts that have issues with long release names.
	safeReleaseName bool
	// statusDataTemplate are the declarative ${ jq } status projections from the
	// CompositionDefinition, evaluated each reconcile and written under .status.
	statusDataTemplate []statusprojection.Mapping
	// apiResolver resolves the apiRef to the ".api" projection source each reconcile; nil
	// when no apiRef is declared.
	apiResolver APIResolver
	// cachedClients is ONE discovery client and RESTMapper for the whole process, handed to every
	// helm client this handler builds.
	//
	// Without it each helm.NewClient falls to plumbing's uncached RESTClientGetter, whose
	// ToRESTMapper performs a full API discovery -- every group, version and resource in the
	// cluster. Observe builds TWO clients and runs on every resync, so that was two full
	// discoveries per composition per tick. Measured on krateo-057 (#202): a controller managing
	// NOTHING spent ~38s of every 60s tick and allocated 5,190 GB over 16h, 2,466 GB of it (45.3%)
	// in NewDiscoveryRESTMapper.
	//
	// Built here rather than passed in, so no call site can forget it: the cost is invisible when
	// it is missing (a client that builds its own mapper behaves identically, only slower).
	//
	// Safe to share: DeferredDiscoveryRESTMapper guards its delegate with a mutex and the
	// memory-cached discovery client is synchronised, which matters because the fleet runs
	// workers=10. Staleness is handled by plumbing resetting the mapper on a REST-mapping miss --
	// when a lookup proves the cache stale, rather than on every CRD event in the cluster.
	//
	// nil when the kubeconfig is nil (tests) or discovery could not be built; every call site
	// passes it through helmCacheOpt, which omits the option in that case and so keeps the old
	// per-client behaviour rather than failing.
	cachedClients *helm.CachedClients
}

// helmCacheOpts is the shared-discovery option, or nothing when this handler has no cache.
//
// A SLICE rather than a single option because plumbing's ClientOption closes over an unexported
// type, so a caller outside that package cannot write a no-op one. Returning zero options is the
// honest degradation: plumbing refuses a nil *CachedClients by design (a stored nil would make a
// client look cached while every getter check fell through), so omitting the option entirely is
// how a caller says "I have no cache" and gets the previous per-client behaviour.
//
// Centralised so the five helm.NewClient sites cannot diverge.
func (h *handler) helmCacheOpts() []helm.ClientOption {
	if h.cachedClients == nil {
		return nil
	}
	return []helm.ClientOption{helm.WithCachedClients(h.cachedClients), helm.WithMappingRetryObserver(logMappingRetry)}
}

// logMappingRetry logs, at INFO, every reset-and-retry plumbing performs when an operation fails on
// a REST-mapping miss ("no matches for kind"). A retry only exists with the shared cache, which is
// why this rides helmCacheOpts and reaches every helm client the handler builds.
//
// WHY AT INFO. On a composition-version bump the installer umbrella failed on "no matches for kind"
// for 1-3 reconciles, twice on krateo-057 on 2026-11-11, on the Upgrade path the retry covers, with
// the CRD already serving the version when the render ran. Two causes fit and only this line tells
// them apart: outcome "recovered" means the shared mapper was stale and the reset fixed it (this
// controller's cache), and "missed_again" means discovery was re-read and the apiserver still did
// not serve the kind. It fires only on a miss, so it costs nothing at steady state.
func logMappingRetry(ctx context.Context, r helm.MappingRetry) {
	xcontext.Logger(ctx).Info("helm REST-mapping miss: shared mapper reset and the operation retried",
		"operation", r.Operation, "outcome", r.Outcome, "group", r.Group, "kind", r.Kind, "searchedVersions", r.Versions)
}

func (h *handler) Observe(ctx context.Context, mg *unstructured.Unstructured) (observation controller.ExternalObservation, rerr error) {
	ctx = h.withPassContext(ctx)
	if mg.GetDeletionTimestamp() == nil {
		mg = h.atOwnVersion(ctx, mg)
	}
	// #381: on every return, say so when a graceful pause is requested but not yet in effect. Deferred,
	// so the body (and every guard test that reads it) stays where it was.
	defer func() { observation, rerr = withGracefulPausePending(mg, observation, rerr) }()
	// #842: a pass that is not gracefully paused retracts the cdc's stored pause conditions in its one status
	// write (updateStatus); a pass that returns without any write persists the reset here, from the object the
	// pass started from.
	ctx, resumed := withResumeState(ctx)
	input := mg.DeepCopy()
	defer func() { rerr = h.persistResumeReset(ctx, resumed, input, rerr) }()
	ctx = withPassGeneration(ctx, mg) // #831: the generation this pass judges
	if mg.GetDeletionTimestamp() == nil {
		var refusal *chartRefusal
		ctx, refusal = withChartRefusal(ctx)
		defer func(ctx context.Context) { refusal.log(ctx, rerr, time.Now()) }(ctx) // #1020
	}
	ctx = withPassDigest(ctx, mg) // #843: the annotations this pass judges
	mg = mg.DeepCopy()

	log := xcontext.Logger(ctx)

	log = log.WithValues("op", "Observe").
		WithValues("apiVersion", mg.GetAPIVersion()).
		WithValues("kind", mg.GetKind()).
		WithValues("name", mg.GetName()).
		WithValues("namespace", mg.GetNamespace())

	// If the Composition is being deleted, do NOT run the drift observation. Observe computes
	// drift via a helm Upgrade, which fails with "has no deployed releases" once the release is
	// mid-uninstall — and resync re-enqueues Observe every cycle, so the reconcile loops in
	// ReconcileError and never finalizes. Report the resource as existing + up-to-date so the
	// runtime routes the deletion to the Delete handler, which performs/completes the uninstall
	// (it tolerates an already-removed release) and clears the finalizer.
	if mg.GetDeletionTimestamp() != nil {
		log.Debug("Composition has a deletionTimestamp; skipping drift observe — deletion is handled by Delete.")
		return controller.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: true,
		}, nil
	}

	dyn, err := dynamic.NewForConfig(h.kubeconfig)
	if err != nil {
		return controller.ExternalObservation{}, fmt.Errorf("creating dynamic client: %w", err)
	}

	resumed.dyn = dyn // #842: the deferred resume-reset write reuses this pass's client
	updateOpts := tools.UpdateOptions{
		Pluralizer:    h.pluralizer,
		DynamicClient: dyn,
	}

	// THE PAUSE CHECK COMES BEFORE THE RELEASE-NAME RESOLUTION BELOW, and that ordering is now
	// load-bearing rather than incidental. resolveReleaseName performs a helm LIST when the object
	// carries no release-name label, and a paused composition must not touch the cluster at all —
	// that is what pausing is. It used to sit after the resolution harmlessly, because resolution
	// returned early without I/O whenever safeReleaseName was off; removing that early return (it
	// was skipping the same-name collision check) turned a paused composition's Observe into a
	// cluster call that fails when the cluster is unreachable. Caught by
	// TestObserve_PausedBranchMakesThePauseObservable, which is the test #258 added for a different
	// reason entirely.
	_, paused := compositionMeta.GetGracefullyPausedTime(mg)
	if paused && compositionMeta.IsGracefullyPaused(mg) {
		log.Debug("Composition is gracefully paused, skipping observe.")
		h.eventRecorder.Event(mg, event.Normal(reasonReconciliationGracefullyPaused, "Observe", "Reconciliation is paused via the gracefully paused annotation."))
		// unstructured-runtime#78, the cdc's half. The runtime marks its own pause annotation; this
		// pause is the cdc's, so the cdc marks the reconcile root (the active span here) with the same
		// shared event, and trace-based liveness reads a gracefully paused composition as paused, not
		// as freshly reconciled. A no-op with tracing off.
		trace.SpanFromContext(ctx).AddEvent(tracecontext.EventReconcilePaused)

		// #258. RETURNED, not written. Before this the pause was invisible on the object: an
		// already-paused composition kept whatever Ready it had, so one paused while Unavailable
		// went on reporting the FAILURE. Two sessions concluded the annotation was inert and halted
		// a live migration on exactly that, and a gate of "proceed when it reports paused" would
		// have waited forever on the one composition that had to be paused.
		//
		// Writing it here cannot work and must not be attempted: Observe deep-copies mg on entry
		// (see the first line of this function), so a condition set here is discarded — and the
		// runtime re-fetches the object right after Observe returns, so even mutating the shared
		// object would be thrown away. Returning it hands the condition to the runtime, which
		// applies it after that re-fetch and before its own status write (unstructured-runtime
		// v1.7.0). The handler never writes status, which is what makes the "Observe is a pure
		// read" rule above structural rather than a request.
		//
		// BOTH HALVES, because readiness and liveness are different axes (#241).
		//
		// Ready stays TRUE: a pause is a deliberate operator action, not a failure, so every
		// readiness-gating consumer is unaffected by someone pausing a composition.
		//
		// Synced goes FALSE: nothing is converging this, and a `deps:` edge means "wait until
		// converged". That is what #241 was asking for, and it is the shape the runtime's own
		// annotation pause already uses — Synced=False/ReconcilePaused plus
		// Ready=True/ReconcilePausedReady. Setting only the Ready half left two pause mechanisms
		// reporting differently for no reason anyone chose.
		//
		// The Synced half only holds on unstructured-runtime with the handler-condition fix
		// (runtime #41). Before it, the runtime stamped ReconcileSuccess (Synced=True) over
		// whatever the handler returned on the up-to-date path — which is the path this return
		// takes — so this condition would have been overwritten on the same reconcile. That is
		// why #241 could not be implemented here alone.
		// #831: with a spec change waiting behind the pause, Ready is written HERE, with the generation, in one
		// status write (see pausepending.go), and only Synced is returned: the runtime applies returned
		// conditions on the object it re-fetches AFTER this write, so a returned Ready would put True back.
		if pausePending(mg) {
			if perr := recordPausePending(ctx, mg, updateOpts); perr == nil {
				return controller.ExternalObservation{
					ResourceExists:   true,
					ResourceUpToDate: true,
					Conditions:       []metav1.Condition{conditionreason.SyncedGracefullyPaused.Condition()},
				}, nil
			} else if errors.Is(perr, tools.ErrStatusConflict) {
				return controller.ExternalObservation{}, perr // computed from a stale read: requeued quietly, recomputed
			} else {
				log.Debug("Could not record the change pending behind the pause; reporting the pause as before", "error", perr.Error())
			}
		}
		return controller.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: true,
			Conditions: []metav1.Condition{
				conditionreason.ReconcileGracefullyPaused.Condition(),
				conditionreason.SyncedGracefullyPaused.Condition(),
			},
			ObservedAnnotationsDigest: passDigest(ctx), // #843: the Ready above is a verdict on these annotations
		}, nil
	}
	// #964: the request token this pass reads, echoed in its status write. Taken HERE, after the deleting and
	// gracefully-paused returns above, so a pass that reconciles nothing echoes nothing: the pending-change write
	// behind a graceful pause (recordPausePending) goes out through updateStatus and would otherwise echo.
	ctx = withReconcileRequest(ctx, mg)
	// RESOLVED, not minted. On a CR whose UID is new — which is what a recreation produces — a name
	// minted from that UID matches no release, so GetRelease below returns nil, Observe reports
	// ResourceExists=false, and the runtime installs a SECOND release beside the first (#303).
	// resolveReleaseName adopts the existing one instead, which makes this an upgrade.
	// Whether the stored object carries the label, read BEFORE it is set in memory: a release found for an
	// object without one is the adoption path (#303), which the wait-for-grant gate persists (see observeOnGrant).
	hadReleaseNameLabel := mg.GetLabels()[compositionMeta.ReleaseNameLabel] != ""
	resolved, err := h.resolveReleaseName(ctx, mg)
	if err != nil {
		return controller.ExternalObservation{}, fmt.Errorf("resolving release name: %w", err)
	}
	compositionMeta.SetReleaseName(mg, resolved)
	releaseName := compositionMeta.GetReleaseName(mg)
	// Observe MUST be a pure read of external state. It previously persisted metadata here (release
	// name + CD def-ref labels via tools.Update), which bumped the CR's resourceVersion mid-observe.
	// A concurrent writer (an umbrella re-applying the instance, a human kubectl edit, or the
	// reconcile's own external-create annotation write) then made that write 409, so Observe returned
	// an error — and the runtime's incomplete-create recovery treats an Observe error as "cannot
	// determine creation result" and refuses, wedging the resource forever. Metadata is now persisted
	// only in the mutating phases (Create/Update). The ONLY residual write is clearing a STALE
	// gracefully-paused-time annotation (present but not actually paused), and only when present — so
	// the steady-state Observe writes nothing.
	if paused {
		meta.RemoveAnnotations(mg, compositionMeta.AnnotationKeyReconciliationGracefullyPausedTime)
		notePassAnnotation(ctx, mg, compositionMeta.AnnotationKeyReconciliationGracefullyPausedTime) // #843
		if mg, err = tools.Update(ctx, mg, updateOpts); err != nil {
			return controller.ExternalObservation{}, fmt.Errorf("clearing stale paused annotation: %w", err)
		}
	}

	if h.packageInfoGetter == nil {
		return controller.ExternalObservation{}, fmt.Errorf("helm chart package info getter must be specified")
	}
	// pkg is resolved (and used below for the drift dry-run render); the CD def-ref labels it yields
	// are stamped onto the instance in Create/Update, not here — Observe stays side-effect-free.
	pkg, err := h.packageInfoGetter.WithLogger(log).Get(mg)
	if err != nil {
		return controller.ExternalObservation{}, fmt.Errorf("getting package info: %w", err)
	}
	retiring, retiringWhy := retiringController(pkg)
	// core-provider#597: the same decision the runtime gates the dispatch with, read once for this pass.
	decision := meta.ManagementDecision(mg)
	updateWithheld := !decision.May(managementpolicy.Update)

	hc, err := h.newHelmClient(h.kubeconfig, append(h.helmCacheOpts(),
		helm.WithNamespace(mg.GetNamespace()),
		helm.WithLogger(h.getHelmLogger(meta.IsVerbose(mg))),
		helm.WithCache(),
	)...)
	if err != nil {
		return controller.ExternalObservation{}, fmt.Errorf("creating helm client: %w", err)
	}
	// A helm client owns background resources and MUST be closed: WithCache() starts a DiskCache
	// cleanup goroutine (hourly ticker) whose only exit is Close(), and WithCRDInformer would add a
	// second. Observe builds TWO clients and runs on every resync, so never closing them leaked ~2
	// goroutines per reconcile per composition — permanently. That is the monotone, work-correlated
	// growth into the 256Mi limit in krateo-core-provider#99 (and why a controller with zero
	// compositions, which never reaches Observe, stayed flat).
	//
	// Value-captured on purpose: `defer hc.Close()` evaluates hc NOW, whereas a closure would
	// capture the variable and — since hc is reassigned below — close the second client twice.
	// DiskCache.Stop() closes an unguarded channel, so a double close panics.
	defer hc.Close()

	rel, err := hc.GetRelease(ctx, releaseName, &helmconfig.GetConfig{})
	if err != nil {
		return controller.ExternalObservation{}, fmt.Errorf("finding helm release: %w", err)
	}
	if rel == nil {
		if retiring {
			// #519: the install is the current version's controller's, not a retiring one's.
			log.Info("Release not found; this controller is retiring and leaves the install to the current version's controller.",
				"reason", retiringWhy)
			h.eventRecorder.Event(mg, event.Normal(reasonRetiringLeftInstall, "Observe",
				"Release not found; this controller is retiring and leaves the install to the current version's controller: "+retiringWhy))
			return controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
		}
		if !decision.May(managementpolicy.Create) {
			// #597 (D4): nothing is installed, and Ready says so as a refusal, not as "creating". The
			// condition is RETURNED, not written here: the runtime persists a handler's conditions on
			// every branch of its absent-resource handling (unstructured-runtime #241), so this cannot
			// race its own status write.
			log.Info("Release not found, and the management policy withholds create; nothing installed",
				"policy", policyValue(mg))
			return controller.ExternalObservation{
				ResourceExists:            false,
				ResourceUpToDate:          false,
				Conditions:                []metav1.Condition{conditionreason.CreateWithheldByPolicy.WithMessage(createWithheldMessage(mg, decision))},
				ObservedAnnotationsDigest: passDigest(ctx), // #843
			}, nil
		}
		log.Debug("Release not found.")
		return controller.ExternalObservation{
			ResourceExists:   false,
			ResourceUpToDate: false,
		}, nil
	}

	// The release-name label is write-once and Create writes it before fetching the chart, so a labelled
	// CR can name a release another composition installed meanwhile. Everything below applies this
	// composition's chart and RBAC to it: refuse first, on the release already read.
	if ferr := h.refuseForeignRelease(mg, rel); ferr != nil {
		return controller.ExternalObservation{}, ferr
	}

	// #812 stage 2, behind COMPOSITION_CONTROLLER_RBAC_GRANT=wait (h.grant is nil, and this is skipped, when
	// it is off): the grant is read BEFORE Observe declares an act, because nothing below this point may run
	// without it, and a pass that waits applies nothing to mark. See observeOnGrant.
	if h.grant != nil {
		var done bool
		var gobs controller.ExternalObservation
		mg, gobs, done, err = h.observeOnGrant(ctx, mg, pkg, dyn, releaseName, !hadReleaseNameLabel, updateOpts)
		if done {
			return gobs, err
		}
	}

	// unstructured-runtime#77. From here Observe APPLIES changes (derived RBAC, the stuck-release
	// recovery, helm Reconcile), so this is where it declares its act. For the first act on a new
	// krateo.io/traceparent value, StartAct writes the continuation marker and joins the upstream
	// trace, so the change the frontend (or a parent composition) asked for shows in its trace.
	// NOT earlier: a new composition's first Observe ends at the return above, having applied
	// nothing, and the Create pass that installs is the act that must join.
	//
	// A non-nil error is a marker write that lost an optimistic-lock race. Nothing has been applied
	// yet, so the pass ends here; it wraps tools.ErrStatusConflict, and the runtime requeues it
	// quietly. ctx becomes the act's context, so children are stamped from the act step.
	// DeferActedMark (Diego, 2026-11-14: "mark only on a real write"): this apply path runs on EVERY
	// resync, and most passes change nothing, so the pass is marked acted (controller.MarkActed)
	// only where something was written: derived RBAC created or changed, a stuck-release rollback,
	// or a helm reconcile that changed the cluster. Otherwise a tail sampler keeping acted roots
	// keeps every resync.
	actCtx, endAct, aerr := controller.StartAct(ctx, mg, "apply", controller.DeferActedMark())
	if aerr != nil {
		return controller.ExternalObservation{}, fmt.Errorf("writing the trace continuation marker before applying: %w", aerr)
	}
	ctx = actCtx
	defer func() { endAct(rerr) }()

	// RBAC FIRST — before any helm call, including the stuck-operation recovery below.
	//
	// Every helm call in this function runs under the composition's own ServiceAccount, so the
	// derived grants are a PRECONDITION of all of them. This block used to sit after the recovery,
	// which made a wedged release unrecoverable: the recovery's Rollback needs `get` on the chart's
	// resources, it fails without them, and the function returns before ever reaching the only call
	// that can repair the grants (core-provider#167). That is not hypothetical — a binding left
	// pointing at a deleted ServiceAccount after a version bump (core-provider#166) wedged the portal
	// composition for 22 hours, because the one block able to re-subject it was sequenced behind the
	// operation that needed it. ApplyRBAC can always fix this: the static baseline grants
	// rbac.authorization.k8s.io/{roles,rolebindings,clusterroles,clusterrolebindings}.
	// With the wait path on, the grant was settled above and this controller applies no RBAC at all.
	rbacUse := &rbacCacheUse{revision: rel.Revision}
	if h.grant == nil {
		written, err := h.applyDerivedRBACWith(ctx, mg, pkg, dyn, releaseName, rbacUse)
		if written > 0 {
			markWrote(ctx, writeDerivedRBAC) // RBAC created or changed, possibly before an error
		}
		if err != nil {
			return controller.ExternalObservation{}, failObserveOnDerivedRBAC(ctx, mg, err, time.Now(), updateOpts)
		}
	}

	var recovered stuckRecovery
	if isIncompleteHelmOperation(rel.Status) {
		// A pending-* OR uninstalling status means a helm operation is in flight OR its process died
		// mid-flight — helm labels both the same and never re-labels a crash. (StatusUninstalling is
		// included so a release stuck mid-uninstall — e.g. a Delete that died after helm began the
		// uninstall — is detected as stuck and cleared; otherwise it wedges forever, since helm refuses
		// to operate on a release locked in `uninstalling`.) Status alone can't tell in-flight from
		// crashed apart, so we use how long it has been pending (rel.Updated = helm Info.LastDeployed).
		// A LARGE composition's upgrade (hundreds of children + hooks) legitimately stays pending for
		// tens of seconds; the old unconditional rollback reverted such in-flight operations mid-flight
		// (even rolling back a pending-rollback), which — with the reconcile re-enqueue cadence —
		// produced an Upgrade<->Rollback thrash on the 319-resource portal composition.
		pendingFor := time.Since(operationClock(rel))
		// #461, #541: an operation whose starter (pod, or process of this pod) is gone will never settle; clear it now
		// instead of after the grace. Only on positive evidence (see orphanedOperation).
		orphan, why := orphanedOperation(ctx, mg, rel, podLookupFrom(dyn))
		if orphan {
			log.Info("Orphaned helm operation: the controller that started it is gone (a deleted pod, or an earlier process of this pod; see reason); clearing it now instead of waiting out the grace.",
				"status", string(rel.Status), "pendingFor", pendingFor.String(), "reason", why)
		}
		if retiring {
			// #519: recovery is the current version's controller's; two controllers rolling back one
			// release would collide. Reported as waiting, like an operation in flight.
			log.Info("Release has an incomplete helm operation; this controller is retiring and leaves its recovery to the current version's controller.",
				"status", string(rel.Status), "pendingFor", pendingFor.String(), "reason", retiringWhy)
			h.eventRecorder.Event(mg, event.Normal(reasonRetiringLeftRecovery, "Observe",
				fmt.Sprintf("Release is %s; this controller is retiring and leaves its recovery to the current version's controller: %s", rel.Status, retiringWhy)))
		}
		if (pendingFor < pendingOperationGrace && !orphan) || retiring {
			// Recent => legitimately in flight. Do NOT roll it back and do NOT start a concurrent
			// operation; report up-to-date so the in-flight op settles and the next reconcile proceeds.
			log.Debug("Release operation in progress; waiting for it to settle.",
				"status", string(rel.Status), "pendingFor", pendingFor.String())

			// Say so on the CR. Returning UpToDate is right — it is what prevents a second concurrent
			// helm operation — but leaving the conditions untouched makes the resource assert something
			// false for up to the whole grace period: a composition whose spec change is sitting
			// unapplied behind the pending lock kept reporting Ready=True "Composition is up-to-date"
			// (reproduced on kind: the rendered child still held the OLD value for ~4 minutes while the
			// CR claimed convergence). Anything gating on Ready then proceeds on a false premise. The
			// inverse is just as wrong: a stale ReconcileError from an earlier attempt would persist
			// here unchanged. Report the wait explicitly instead; the next reconcile past the grace
			// period rolls the lock back and the normal conditions take over.
			pendingCond := conditionreason.PendingHelmOperation.WithMessage(fmt.Sprintf(
				"waiting for an in-flight helm operation to settle (status %s, pending for %s)",
				string(rel.Status), pendingFor.Truncate(time.Second)))
			if cond, failing := installFailing(mg, pendingCond.Message); failing { // #636: not converging while it waits
				pendingCond = cond
			}
			unstructuredtools.SetConditions(mg, pendingCond)
			_, uerr := updateStatus(ctx, mg, updateOpts)
			if err := pendingConditionWriteOutcome(uerr); err != nil {
				return controller.ExternalObservation{}, err
			}
			if uerr != nil {
				log.Debug("Could not record the pending-operation condition", "error", uerr)
			}
			return controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
		}
		// #597 (Diego, 2026-11-21): the recovery below is a helm ROLLBACK, a write to the release, and
		// a withheld update withholds every write to the release. So it is not attempted; Ready says
		// the release is stuck and that only a human (or allowing update) can recover it.
		//
		// The observation is {exists, up to date}, the same stand-down as the in-flight branch above,
		// and deliberately: exists, so the runtime never dispatches a Create (an install over a stuck
		// release); up to date, so it has no drift to act on and dispatches no Update. The update is
		// withheld anyway, but up to date also keeps the runtime off its withheld-update path, which
		// would describe drift this pass never measured: the reconcile that measures it cannot run
		// while helm holds the pending lock.
		if updateWithheld {
			log.Info("Release stuck in an incomplete helm operation, and the management policy withholds update, so it is not rolled back",
				"status", string(rel.Status), "pendingFor", pendingFor.String(), "orphan", orphan, "policy", policyValue(mg))
			unstructuredtools.SetConditions(mg, conditionreason.RecoveryWithheldByPolicy.WithMessage(
				recoveryWithheldMessage(mg, decision, string(rel.Status), pendingFor, orphan, why)))
			markVerdict(ctx, mg) // #843: a policy refusal is a verdict
			_, uerr := updateStatus(ctx, mg, updateOpts)
			if err := pendingConditionWriteOutcome(uerr); err != nil {
				return controller.ExternalObservation{}, err
			}
			if uerr != nil {
				log.Debug("Could not record the recovery-withheld condition", "error", uerr)
			}
			return controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
		}
		// Stuck longer than any real operation => genuinely wedged (e.g. controller died mid-op). Roll
		// back once to clear the stale pending/uninstalling lock so a fresh upgrade (or a clean re-drive
		// of the uninstall) can proceed — helm refuses to operate on a release stuck pending/uninstalling.
		//
		// #563 (Diego, 2026-11-17): to the LAST DEPLOYED revision, the state before the interrupted
		// operation, so the Reconcile below upgrades to the desired values as a real upgrade and its
		// hooks run. Rolling back to the pending revision itself re-applied the new manifests as a new
		// revision with only rollback hooks, and post-upgrade hooks that never ran never ran. The
		// target comes from the stored history (helm keeps the last deployed revision at any distance,
		// so no window would do); a history that cannot be read or trusted stops the recovery.
		//
		// #1029: only while the composition is still this controller's. Two of the recovery's paths write an
		// annotation first, after which no later write of this pass conflicts any more (overtaken). An error is
		// "could not determine", which must not roll back: not recovering costs one pass.
		if end, derr := overtaken(ctx, mg, updateOpts); derr != nil {
			return controller.ExternalObservation{}, fmt.Errorf("not recovering release %s: re-reading its composition first: %w", releaseName, derr)
		} else if end != "" {
			log.Info("Not recovering the release: this pass was overtaken while it was in flight", "why", string(end), "status", string(rel.Status))
			return controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
		}
		log.Debug("Composition stuck in an incomplete helm operation past the grace period; rolling back to clear it.",
			"status", string(rel.Status), "pendingFor", pendingFor.String(), "grace", pendingOperationGrace.String())
		gate := interruptedGate{
			heldByNobody:  orphan || pendingFor >= pendingOperationGrace,
			createAllowed: decision.May(managementpolicy.Create),
			dyn:           dyn,
		}
		gate.cdAnnotations, gate.cdAnnotationsKnown = definitionAnnotations(pkg)
		if mg, recovered, err = h.recoverStuckOperation(ctx, mg, hc, rel, releaseName, gate, updateOpts, log); err != nil {
			return controller.ExternalObservation{}, err
		}
		rel = recovered.rel
	}
	mg = clearInterruptedInstallAttempts(ctx, mg, rel, updateOpts, log)
	mg = clearNeverDeployedAfterDeploy(ctx, mg, rel, updateOpts, log)
	if rel.Status == helmconfig.StatusDeployed {
		clearInstallFailures(mg)
	}

	cfg := rest.CopyConfig(h.kubeconfig)
	// Wrap, not assignment: an assignment would drop the transport already on the config (secretstatus).
	cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return tracer.NewTracer(ctx, meta.IsVerbose(mg), rt)
	})
	// cfg is a COPY of h.kubeconfig with a traced transport, so it is the same cluster and the
	// shared discovery cache is correct here. One consequence worth knowing: that cache was built
	// from the untraced config, so discovery requests do not appear in the trace -- which keeps
	// the trace about the release rather than about API discovery.
	hc, err = h.newHelmClient(cfg, append(h.helmCacheOpts(),
		helm.WithNamespace(mg.GetNamespace()),
		helm.WithCache(),
	)...)
	if err != nil {
		return controller.ExternalObservation{}, fmt.Errorf("getting helm client: %w", err)
	}
	// Second client in this function (tracing transport) — its own DiskCache janitor, so its own
	// deferred close. See the note above on value capture: this closes THIS client, the earlier
	// defer closes the first one.
	defer hc.Close()

	values, err := helmutils.ValuesFromSpec(mg)
	if err != nil {
		return controller.ExternalObservation{}, fmt.Errorf("getting spec values: %w", err)
	}
	err = values.InjectGlobalValues(mg, h.pluralizer, krateoNamespace)
	if err != nil {
		return controller.ExternalObservation{}, fmt.Errorf("injecting global values: %w", err)
	}
	postrenderLabels, err := utils.LabelPostRenderFromSpec(mg, h.pluralizer, krateoNamespace)
	if err != nil {
		return controller.ExternalObservation{}, fmt.Errorf("creating label post renderer: %w", err)
	}
	// Stamp the active reconcile trace onto every child manifest (krateo.io/traceparent) so the
	// child composition's controller continues the same distributed trace. Excluded from the
	// release digest (processor.ComputeReleaseDigest) so it never churns.
	//
	// NOT a no-op when tracing is disabled, despite what you would expect — an earlier version of
	// this comment claimed it was, and a rollout was planned on that claim. telemetry.SetupTracing
	// installs the W3C propagator UNCONDITIONALLY, before its disabled return, so that an inbound
	// trace is honoured regardless of this process's export config; and the runtime keeps the
	// object's krateo.io/traceparent in ctx either way (unstructured-runtime v1.13.0: with tracing
	// off the reconcile root is not started, and InjectTraceparent falls back to that inbound
	// context). So with tracing off:
	//
	//	object carries no traceparent  -> nothing injected, nothing stamped
	//	object carries a traceparent   -> it IS injected and children ARE stamped
	//
	// The second case propagates: children of a composition are themselves compositions, so one
	// traceparent entering anywhere walks down the whole tree through controllers that have
	// tracing disabled. Treat "no stamping" as a property of the fleet carrying no traceparent,
	// measurable at any time, and never as a consequence of the export config.
	tpCarrier := map[string]string{}
	telemetry.InjectTraceparent(ctx, tpCarrier)
	postrenderLabels.WithTraceparent(tpCarrier[meta.AnnotationKeyTraceparent], tpCarrier[meta.AnnotationKeyTracestate])
	// Self-healing "apply-if-changed" reconcile. Observe is no longer read-only nor an
	// unconditional live Upgrade (the old behaviour created an identical revision every ~60s cycle
	// even at steady state — infinite revision churn and needless API-server load, upstream
	// composition-dynamic-controller#184). Reconcile runs helm's 3-way merge
	// (KubeClient.UpdateThreeWayMerge) through the EXPORTED helm API every cycle: it recreates
	// children deleted out-of-band and patches drifted fields, converging the cluster — but only
	// writes a new helm revision + runs hooks when the live cluster was ACTUALLY mutated.
	//
	// "Actually mutated" is decided by comparing each child's content BEFORE and AFTER the merge
	// with write-volatile and server-owned fields stripped — explicitly NOT a resourceVersion
	// delta and NOT len(Result.Updated), both of which over-counted server-owned no-op re-applies
	// and churned a revision every cycle at steady state (plumbing helm/v3/reconcile.go steps 4-6).
	// An earlier version of this comment claimed the RV-delta WAS the gate; it was replaced
	// precisely because it over-counted, so do not build a prediction on it. At steady
	// state it is a no-op: no revision, no hooks. ResourceUpToDate reflects whether the cluster
	// already matched the desired state; the digest below is computed for STATUS REPORTING only,
	// not as an up-to-date gate.
	// #276 defect 1. Re-check for a deletion IMMEDIATELY before the apply. The guard at the top of
	// Observe is 252 lines upstream of this line, so a reconcile that passed it before a delete was
	// issued would otherwise self-heal — re-creating the children helm is concurrently uninstalling,
	// as orphans with no release annotation that nothing will ever remove.
	//
	// A FAILED RE-READ PROCEEDS, deliberately, and this is the opposite of the choice made in #270.
	// There, "could not confirm the pod is gone" had to refuse, because the destructive act was
	// revoking an identity. Here the destructive act would be HALTING every reconcile on a
	// transient read error, which is the wedge shape #270 was about. Proceeding degrades to exactly
	// the pre-#276 behaviour rather than to a new failure mode, and PR plumbing#60 makes any orphan
	// it produces non-fatal.
	//
	// #1029: the same read says whether the composition is still this controller's (overtaken).
	if end, derr := overtaken(ctx, mg, updateOpts); derr != nil {
		log.Debug("could not re-check the composition before the self-heal; proceeding",
			"error", derr.Error())
	} else if end != "" {
		log.Info("Not reconciling the release: this pass was overtaken while it was in flight", "why", string(end), "package", pkg.URL)
		return controller.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: true,
		}, nil
	}

	actionConfig := &helmconfig.ActionConfig{
		ChartVersion:          pkg.Version,
		Digest:                pkg.ChartDigest, // core-provider#846: a pinned chart is fetched by digest, never by tag
		ChartName:             pkg.Repo,
		Username:              pkg.Auth.Username,
		Password:              pkg.Auth.Password,
		InsecureSkipTLSverify: pkg.InsecureSkipTLSverify,
		Values:                values,
		PostRenderer:          postrenderLabels,
		// Adopt an existing child object rather than aborting the whole release when it carries
		// non-Helm ownership metadata (e.g. a composition instance created/edited out-of-band).
		// Without this, one un-adoptable child 500s the entire reconcile ("cannot be imported
		// into the current release: invalid ownership metadata") and wedges the platform (D1,
		// 2026-07-08); with it the release takes ownership, self-healing the conflict.
		TakeOwnership: true,
		// Bounds the real upgrade Reconcile runs on a detected change, hooks included (#410).
		Timeout: helmOperationTimeout,
	}

	// #636: a first install that failed is installed again, not upgraded, so its install hooks run.
	failedGate := newFailedInstallGate(mg, pkg, dyn)
	failedGate.updateWithheld, failedGate.interrupted, failedGate.hookJobsDeleted = updateWithheld, recovered.interrupted, recovered.hookJobsDeleted
	mg, failed, err := h.assessFailedInstall(ctx, mg, hc, rel, releaseName, failedGate, updateOpts, log, "Observe")
	if err != nil {
		return controller.ExternalObservation{}, err
	}
	if failed.plan == planLeave {
		return controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
	}
	try := h.newAttempt(ctx, mg, pkg, values, rel, failed.plan)
	withheld, repair := "", false
	var reconcileRes *helmconfig.ReconcileResult
	if failed.plan == planInstallAgain {
		if w := waitingIn(try.begin()); w != nil {
			return h.observeWaiting(ctx, mg, w, failed.plan, updateOpts)
		}
		failedGate.try = try
		var installed *helmconfig.Release
		mg, installed, err = h.installAgain(ctx, mg, hc, failed, releaseName, pkg.URL, actionConfig, failedGate, updateOpts, log, "Observe")
		if errors.Is(err, errInstallWhileDeleting) || errors.Is(err, errInstallAfterMove) {
			log.Info("The failed install is not repeated: this pass was overtaken while it was in flight", "release", releaseName, "why", err.Error())
			return controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
		}
		if err != nil {
			return controller.ExternalObservation{}, failInstallAgain(ctx, mg, err, updateOpts)
		}
		reconcileRes = &helmconfig.ReconcileResult{Release: installed, ObjectsComplete: true}
	} else {
		// #461: record the starter pod just before a revision is written (never on a steady reconcile).
		var priorRecord map[string]interface{}
		repair = isRepair(mg, installedChartVersion(rel), pkg.Version)
		recordRevision := operationRecorder(&mg, &priorRecord, repair, updateOpts, log)
		reconcileRes, err = helmPhase(log, "reconcile", releaseName, func() (*helmconfig.ReconcileResult, error) {
			cfg := reconcileConfig(actionConfig, try.before(recordRevision), retiring, updateWithheld)
			// #697 step c: the rollup below reuses what this pass read (reconcileReadsOf) instead of
			// GETting each child again. Observe only: Update discards them, and they carry Secret data.
			cfg.CollectReads = true
			return hc.Reconcile(ctx, releaseName, pkg.URL, cfg)
		})
		// #597: under a withheld update the reconcile wrote nothing, and two of its errors mean only that
		// drift could not be MEASURED (a webhook denied the dry run, or the stored manifest needs a
		// repair that would be a write). Not a reconcile failure: Ready says why (Diego, 2026-11-21).
		if updateWithheld && err != nil && driftUnassessable(err) {
			withheld = unassessableMessage(mg, decision, installedChartVersion(rel), err)
			log.Info("Updates are withheld by the management policy, and drift could not be assessed", "error", err.Error())
			err = nil
			if reconcileRes == nil {
				reconcileRes = &helmconfig.ReconcileResult{WriteWithheld: true, ObjectsComplete: true}
			}
			if reconcileRes.Release == nil {
				reconcileRes.Release = rel
			}
		}
		mg = settleHelmOperationRecord(ctx, mg, priorRecord, err, updateOpts, log) // #461, #520
		if reconcileRes != nil && reconcileRes.DesiredStateHeld {
			log.Info("Held a desired-state change: this controller is retiring and leaves it to the current version's controller.",
				"change", reconcileRes.DesiredStateChange, "reason", retiringWhy)
			h.eventRecorder.Event(mg, event.Normal(reasonRetiringHeldChange, "Reconcile",
				fmt.Sprintf("Held a desired-state change (%s): this controller is retiring and leaves it to the current version's controller: %s", reconcileRes.DesiredStateChange, retiringWhy)))
		}
		if reconcileRes != nil && reconcileRes.Changed {
			markWrote(ctx, writeHelmReconcile) // the reconcile changed the cluster, possibly before an error
		}
		// #640: before the error return below, which a failed retry takes and the drift line never sees.
		reportFailedReleaseHeal(mg, reconcileRes, releaseName, log)
		// Recorded on both outcomes: a partial apply returns its verdicts with the error (#276).
		h.audit.Record(ctx, auditrec.FromReconcile(auditrec.ActionReconcile, reconcileRes, childrenLeft(reconcileRelease(reconcileRes), err)), mg)
		h.reportSharedAfterPass(ctx, mg, reconcileRes)
		if err != nil {
			if w := waitingIn(err); w != nil {
				return h.observeWaiting(ctx, mg, w, failed.plan, updateOpts)
			}
			// #797: a lookup on a kind the apiserver is adding or pruning under the render is
			// transient. Nothing is recorded and the runtime asks again soon; see lookupunserved.go for
			// the bound after which this is reported as the failure it then is.
			if deferred, ok := h.deferOnTransientLookup(log, mg.GetUID(), err); ok {
				return controller.ExternalObservation{}, deferred
			}
			err = try.failed(ctx, hc, releaseName, err)
			return controller.ExternalObservation{}, failObserveWithFinding(ctx, mg, fmt.Errorf("reconciling helm chart: %w", err), judgedReconcileFailure(err), updateOpts)
		}
		try.succeeded()
	}
	h.lookupGrace.clear(mg.GetUID()) // a render succeeded: the next lookup failure starts a new grace (#797)
	installHooksSkipped := recovered.installHooksSkipped || failed.plan == planUpgradeUnverified
	mg = h.clearHooksUnverifiedAfter(ctx, mg, reconcileRes, err, installHooksSkipped, updateOpts, log, "Observe")
	if updateWithheld && withheld == "" {
		withheld = updateWithheldMessage(mg, decision, reconcileRes, installedChartVersion(rel))
		if withheld != "" {
			log.Info("Updates are withheld by the management policy; nothing applied", "withheld", withheld)
		}
	}
	// What status.helmChartVersion records: the chart that is RUNNING, i.e. the release's own chart
	// version, on every path. Under a withheld update that is the stored release (installer: "healthy"
	// must not read as "arrived"); otherwise the reconciled one. Not pkg.Version: that is the
	// definition's spec.chart.version, EMPTY for a chart named by URL with no version pinned, which
	// left helmChartVersion '' (measured live, 2026-11-21).
	chartVersion := installedChartVersion(rel)
	if !updateWithheld && reconcileRes != nil && reconcileRes.Release != nil {
		chartVersion = installedChartVersion(reconcileRes.Release)
	}

	// The reconcile converged the cluster in-place. When it detected a real change it also wrote a
	// fresh revision (reconcileRes.Release); otherwise Release is the stored release. Report the
	// current release's digest under status.digest for observability.
	upgradedRel := reconcileRes.Release
	digest, err := processor.ComputeReleaseDigest(upgradedRel)
	if err != nil {
		return controller.ExternalObservation{}, fmt.Errorf("computing release digest: %w", err)
	}

	if !updateWithheld {
		h.reportFieldsDeclared(ctx, mg, upgradedRel, digest)
	}

	previousDigest, err := maps.NestedString(mg.Object, "status", "digest")
	if err != nil {
		return controller.ExternalObservation{}, fmt.Errorf("getting previous digest from status: %w", err)
	}

	// selfHealed defers the drift return until after the status write below. See #337 at the end of
	// this block.
	selfHealed := false
	// The render dropped objects that the merge did NOT delete. That is the #304 shape ("removed from
	// the spec, child still alive"), and it reads Changed == false: plumbing's changed counts
	// created/deleted/patched, and an intended deletion that didn't happen is none of those. So it
	// must be logged OUTSIDE the Changed branch, or the one case the intendedDeletions field exists
	// for (#346) is never printed. That is exactly how krateo-autopilot on krateo-057 reported "up to
	// date" 62 times with objects its spec no longer renders.
	// Since plumbing v1.35.0 a deletion helm skipped because the object is helm.sh/resource-policy:
	// keep is reported apart (KeptDeletions) and correctly re-records the release, so only what is
	// left, intended and neither deleted nor kept (a deletion that FAILED), is a defect worth a Warn.
	if n := failedIntendedDeletions(reconcileRes); n > 0 {
		log.Warn("Composition render dropped objects whose deletion failed: they are still alive and still in the release", "package", pkg.URL,
			"failedCount", n,
			"intendedDeletions", reconcileRes.IntendedDeletions,
			"intendedDeletionsOmitted", reconcileRes.IntendedDeletionsOmitted,
			"keptDeletions", reconcileRes.KeptDeletions,
			"deleted", reconcileRes.Deleted, "changed", reconcileRes.Changed)
	}
	if kept := len(reconcileRes.KeptDeletions) + reconcileRes.KeptDeletionsOmitted; kept > 0 {
		log.Info("Composition render dropped objects kept by helm.sh/resource-policy: keep; the release now records the change", "package", pkg.URL,
			"keptDeletions", reconcileRes.KeptDeletions,
			"keptDeletionsOmitted", reconcileRes.KeptDeletionsOmitted, "changed", reconcileRes.Changed)
	}
	if gone := len(reconcileRes.GoneDeletions) + reconcileRes.GoneDeletionsOmitted; gone > 0 {
		log.Info("Composition render dropped objects that were already gone; the release now records the change", "package", pkg.URL,
			"goneDeletions", reconcileRes.GoneDeletions,
			"goneDeletionsOmitted", reconcileRes.GoneDeletionsOmitted, "changed", reconcileRes.Changed)
	}
	if repair {
		h.noteRepair(ctx, mg, reconcileRes)
	}
	if reconcileRes.Changed {
		// Info, not Debug (#175). This is the ONLY line that says a composition drifted and what
		// was done about it, and at Debug it was invisible on every cluster that runs at Info —
		// which is why 62,783 revisions on git-provider went unnoticed for 28 days. A self-heal is
		// a real event about the cluster, not controller noise, and it is bounded by how often
		// children actually drift rather than by the reconcile cadence.
		// The COUNTS alone left #175 half-answered: "patched=1" a hundred times an hour says that a
		// child drifted and gives no way to reach which one. Establishing that for one real case
		// took a differential across five compositions — comparing child kinds, revision rates from
		// secret timestamps, and rendered-versus-live specs — to find that three of them render a
		// Config Connector ComputeInstance whose state-into-spec: merge writes GCP state back into
		// the spec helm owns. changedObjects names that child on the first line instead.
		//
		// Added to THIS line rather than a new one, and at Info rather than Debug, for the reason
		// the comment above gives: detail at Debug is invisible on every cluster that runs at Info,
		// which is the defect, not the fix for it. No new call site and no new rate — the line is
		// already gated on Changed, the same gate that decides whether a revision is written.
		//
		// Bounded by the caps in plumbing (ten identities, five paths each, plus omitted counts).
		// Measured before changedPaths: steady-state drift is ONE child, ~108 bytes per line at 120
		// lines/hour; changedPaths adds that child's few paths.
		// The fields themselves, and why each is there (#175's changedObjects, #304's
		// intendedDeletions, plumbing#112's changedPaths), are documented on reconcileDiffFields.
		//
		// A LOG RATHER THAN A CONDITION, deliberately: this is a diagnostic for distinguishing
		// mechanisms, not a state a consumer should gate on. Once the mechanism is known, the fix
		// belongs where the deletion is lost, and a condition asserting "a deletion was skipped"
		// would be reporting a cause we have not yet established.
		log.Info("Composition drift detected and self-healed",
			append([]any{"package", pkg.URL}, reconcileDiffFields(reconcileRes)...)...)
		// A FLAG, NOT A RETURN (#337). This returned here, BEFORE the setStatus/persist pair below,
		// so a reconcile whose self-heal changed any object reported drift without ever computing
		// or writing Ready. The two later drift returns sit AFTER the write and were always fine;
		// this one was earlier than the write by accident of where it was added.
		//
		// The runtime cannot compensate: its !ResourceUpToDate branch persists only the conditions
		// the handler RETURNED (worker.go, persistHandlerConditions), and this path returns none —
		// exactly one return in this file carries Conditions, the graceful-pause branch.
		//
		// Normally invisible, because a composition that has been reconciling keeps whatever Ready
		// a previous pass wrote. It shows only when nothing else ever writes it: a NEW composition
		// whose first Observe self-heals, followed by an Update that fails. Measured by the
		// openstack-ironic-operator-kog session on a constructed probe — `Synced` present and
		// `Ready` ABSENT, which reads to every consumer as "not evaluated yet", indefinitely.
		//
		// AND IT GOT WORSE AS THE CODE GOT BETTER. On 2.13.59 this Observe ERRORED at the
		// chart-inspector call, so the runtime's error path wrote a Ready — a wrong value, but a
		// value. #330 made Observe succeed, and success returns through here, which writes nothing.
		//
		// Deliberately a flag rather than a second setStatus call: one status write before every
		// drift return removes the whole class, where a duplicated write leaves the next person to
		// add a return free to put it in the wrong place again.
		selfHealed = true
	}
	// #636: a release just installed again needs the Update that records its inventory too, and needs no
	// flag for it: no install had succeeded, so none is recorded, and the #273 check below reports drift.

	// #261: a child recorded in status.managed but ABSENT from the cluster is drift by definition —
	// either the record is stale or the child needs recreating, and both are Update's job. Observe
	// cannot repair it: only Create/Update write status.managed, and getting the current render here
	// would cost a full manifest decode on every reconcile (measured: 15-27x the digest-only path
	// and 230KB/11.5MB/125MB of allocation for a 10KB/500KB/5MB manifest, against 32-40 bytes).
	//
	// So report drift and let Update — which already decodes the upgraded release and rewrites the
	// recorded set from it — do the repair. Costs nothing per reconcile: the rollup already performs
	// these GETs to compute Ready.
	var absentChildren []string

	// #964: whether the runtime dispatches an Update after this Observe is known HERE, before the write, from
	// what this pass has already computed; the write that ENDS the pass carries the request echo
	// (observeStatusWrite). staleInventory is computed before the write for that reason; its error is returned
	// where it always was, after the write.
	staleInventory, staleErr := inventoryStaleReason(mg, digest, upgradedRel)

	// The recorded children are those of an earlier release, when this pass has just upgraded it: judged by
	// them, the composition is Ready although none of the new children is. Update records the new ones; until
	// then Ready is judged by what the release holds. Only a stale pass pays for decoding it.
	var judged []any
	if staleErr == nil && staleInventory != "" {
		all, _, derr := processor.DecodeMinRelease(upgradedRel)
		if derr != nil {
			return controller.ExternalObservation{}, fmt.Errorf("decoding release: %w", derr)
		}
		if judged, err = h.populateManagedResources(all, mg.GetNamespace()); err != nil {
			return controller.ExternalObservation{}, fmt.Errorf("populating managed resources: %w", err)
		}
	}

	err = h.setStatus(ctx, mg, &statusManagerOpts{
		judged:         judged,
		force:          false,
		resources:      nil, // we don't need to set resources here as they are already set when a resource is created/updated
		absentChildren: &absentChildren,
		reads:          reconcileReadsOf(reconcileRes, nil), // #697: the error returned above, so nil here; a steady pass's reads replace the rollup's GETs
		previousDigest: previousDigest,
		digest:         digest,
		message:        readyMessageAvailable,
		chartURL:       pkg.URL,
		chartVersion:   chartVersion,
		updateWithheld: withheld,
		// #636: under a withheld update nothing is written, so a failed first install stays as it is.
		installHooksNotRun: installHooksNotRunMessage(failed),
		// #814: the digest of the release this pass leaves deployed; nothing under a withheld update.
		rbacDeployedDigest: observeDeployedDigest(h, mg, pkg, releaseName, upgradedRel, updateWithheld, withheld),

		releaseStatus:   string(rel.Status),
		releaseRevision: rel.Revision,
		releaseName:     rel.Name,
		conditionType:   ConditionTypeAvailable,
	})
	if err != nil {
		return controller.ExternalObservation{}, err
	}

	err = observeStatusWrite(ctx, mg, updateOpts, observeDrifted(selfHealed, updateWithheld && reconcileRes.WouldChange,
		staleErr == nil && staleInventory != "", len(absentChildren) > 0), updateWithheld)
	if err != nil {
		return controller.ExternalObservation{}, err
	}

	// #814: the prune, after the status write so Ready and the deployed stamp are persisted first, and
	// before the drift returns below so a self-healing pass is counted too (it holds on helmWrote).
	h.settleDerivedRBAC(ctx, mg, dyn, pruneInput{
		pkg: pkg, releaseName: releaseName, use: rbacUse, rel: upgradedRel,
		helmWrote: reconcileRes.Changed || failed.plan == planInstallAgain || recovered.rel != nil,
		retiring:  retiring, withheld: updateWithheld,
		undeleted: failedIntendedDeletions(reconcileRes),
	})

	// #337. The self-heal drift return, moved to AFTER the status write and no further: a Changed
	// reconcile previously returned before the checks below and must keep doing so, or this fix
	// quietly changes which drift reason an operator sees.
	if selfHealed {
		return controller.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}
	// #597: something would change and the policy withholds it. Reported as not up to date, so the
	// runtime takes its own withheld-update branch (no Update dispatched), as for any other kind.
	if updateWithheld && reconcileRes.WouldChange {
		return controller.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}

	// #273: the inverse direction of the absentChildren check above. That one catches a child
	// RECORDED but missing from the cluster; this one catches a child RENDERED but missing from the
	// record — `status.managed` a strict subset of what the release actually contains, with no
	// symptom anywhere, because every other status field is independently correct.
	//
	// Keyed on the digest rather than on a decode: a full DecodeMinRelease here costs 15-27x the
	// digest-only path and up to 125MB of allocation (the measurement that settled #261), and it would
	// be paid on EVERY reconcile. The stamp recorded beside the inventory is free — it is the digest
	// Create/Update already computed from the release they decoded.
	//
	// An absent stamp with a present inventory is the unverifiable state, and it is exactly #273's
	// live shape: an inventory written before this fix existed. Reporting drift costs one Update per
	// such composition, once, after which the stamp is set — and that Update is what repairs an
	// already-frozen inventory. An absent stamp with no inventory is #248's ZeroEvidence and is left
	// alone.
	// The RELEASE is handed over, not a flag. An earlier draft passed `true` here, which a mutant
	// flipped to `false` with nothing failing — this call site cannot be exercised without a chart
	// fixture this repository does not have, so a literal here is unguarded by construction.
	// Passing the object Observe already holds means a wrong value has to be written as `nil`,
	// which reads as a lie rather than as a plausible flag.
	if staleErr != nil {
		return controller.ExternalObservation{}, fmt.Errorf("checking whether the recorded set matches the release: %w", staleErr)
	}

	if staleInventory != "" {
		log.Info("Composition's recorded set does not match the current release; reporting drift so it "+
			"is rewritten", "reason", staleInventory)
		return controller.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}

	if len(absentChildren) > 0 {
		// Not an error and not logged as one: the common cause is a child applied moments ago that
		// has not appeared yet, where the Update this triggers is a cheap no-op and records the
		// same set again. The expensive case is the one worth paying for — a chart that RENAMED a
		// child leaves the old name recorded forever, because the digest is unchanged so nothing
		// would otherwise dispatch an Update (#261).
		log.Info("Composition reports managed children that do not exist; reporting drift so the "+
			"recorded set is rewritten", "absent", absentChildren)
		return controller.ExternalObservation{
			ResourceExists:   true,
			ResourceUpToDate: false,
		}, nil
	}

	log.Debug("Composition Observed - installed", "package", pkg.URL)

	return controller.ExternalObservation{
		ResourceExists:   true,
		ResourceUpToDate: true,
	}, nil
}

func (h *handler) Create(ctx context.Context, mg *unstructured.Unstructured) (err error) {
	// WHETHER A FAILED CREATE MAY BE RETRIED AT ONCE (unstructured-runtime#97, v1.22.0). The runtime
	// re-creates immediately only after a failure the handler classified as not committed; any
	// other failure is confirmed absent first (Observe), and an absent release waits out a 2m grace.
	// Every return before the helm call starts wrote no release, so it is not committed: a chart
	// that cannot be fetched or a refused RBAC apply retries exactly as before. From the helm call
	// on, a release may exist (helm stores one before it applies), so the failure is left
	// unclassified and the existence check decides.
	helmCalled := false
	defer func() {
		if err != nil && !helmCalled {
			err = controller.CreateNotCommitted(err)
		}
	}()
	ctx = h.withPassContext(ctx)
	ctx = withPassGeneration(ctx, mg)   // #831
	ctx = withPassDigest(ctx, mg)       // #843: the annotations this pass judges
	ctx = withReconcileRequest(ctx, mg) // #964: the request token this pass reads, echoed in its status write
	if mg.GetDeletionTimestamp() == nil {
		var refusal *chartRefusal
		ctx, refusal = withChartRefusal(ctx)
		defer func(ctx context.Context) { refusal.log(ctx, err, time.Now()) }(ctx) // #1020
	}
	mg = mg.DeepCopy()
	markOperation(ctx, operationCreate)

	log := xcontext.Logger(ctx)
	log = log.WithValues("op", "Create").
		WithValues("apiVersion", mg.GetAPIVersion()).
		WithValues("kind", mg.GetKind()).
		WithValues("name", mg.GetName()).
		WithValues("namespace", mg.GetNamespace())

	dyn, err := dynamic.NewForConfig(h.kubeconfig)
	if err != nil {
		return fmt.Errorf("creating dynamic client: %w", err)
	}

	updateOpts := tools.UpdateOptions{
		Pluralizer:    h.pluralizer,
		DynamicClient: dyn,
	}

	if _, p := compositionMeta.GetGracefullyPausedTime(mg); p && compositionMeta.IsGracefullyPaused(mg) {
		log.Debug("Composition is gracefully paused, skipping create.")
		h.eventRecorder.Event(mg, event.Normal(reasonReconciliationGracefullyPaused, "Update", "Reconciliation is paused via the gracefully paused annotation."))
		return nil
	}

	// RESOLVED, not minted, for the same reason as in Observe (#303) — and it matters here even
	// though Observe should have routed a recreated CR to Update instead: if Create is reached at
	// all, the name it persists must be the adopted one, or the write-once label would freeze the
	// wrong release for the rest of this CR's life.
	resolvedRelease, rerr := h.resolveReleaseName(ctx, mg)
	if rerr != nil {
		return fmt.Errorf("resolving release name: %w", rerr)
	}
	compositionMeta.SetReleaseName(mg, resolvedRelease)
	// Freeze this CR's origin version (#168). At FIRST reconcile the delivered apiVersion is the
	// version the object was actually written at, so this is the one moment it can be captured
	// truthfully; after a chart-version bump re-points the CRD the apiVersion no longer says
	// anything about where the object came from. Write-once, so a later reconcile through a
	// re-pointed endpoint cannot overwrite it.
	compositionMeta.SetOriginVersion(mg, mg.GroupVersionKind().Version)
	releaseName := compositionMeta.GetReleaseName(mg)
	mg, err = tools.Update(ctx, mg, updateOpts)
	if err != nil {
		return fmt.Errorf("updating cr with values: %w", err)
	}

	if h.packageInfoGetter == nil {
		return fmt.Errorf("helm chart package info getter must be specified")
	}

	pkg, err := h.packageInfoGetter.WithLogger(log).Get(mg)
	if err != nil {
		return fmt.Errorf("getting package info: %w", err)
	}
	if retiring, why := retiringController(pkg); retiring {
		// #519: the install is the current version's controller's. Reached only if Observe ran
		// before the definition moved; the error keeps the composition honest (Ready names why).
		return fmt.Errorf("not installing: this controller is retiring (%s); the current version's controller installs it", why)
	}
	// Stamp the owning CompositionDefinition identity (name/namespace/GVR) onto the instance. Observe
	// used to do this on every reconcile, but Observe is now a pure read; the archive getter reads
	// these def-ref labels to disambiguate the owning CD across chart-version bumps, so they are
	// persisted here in the create (mutating) phase instead.
	compositionMeta.SetCompositionDefinitionLabels(mg, compositionMeta.CompositionDefinitionInfo{
		Name:      pkg.CompositionDefinitionInfo.Name,
		Namespace: pkg.CompositionDefinitionInfo.Namespace,
		GVR:       pkg.CompositionDefinitionInfo.GVR,
	})
	if mg, err = tools.Update(ctx, mg, updateOpts); err != nil {
		return fmt.Errorf("stamping composition-definition labels: %w", err)
	}
	// ONE RBAC PATH, not two. This block used to be an inline copy of applyDerivedRBAC --
	// identical GVR conversion, identical chart-inspector client, identical rbgen call, identical
	// #265 failure classification, identical ApplyRBAC -- differing only in the wording of one
	// error wrap.
	//
	// Consolidated as part of #331 because the duplication is what made the defect land twice and
	// be testable in neither place: the ChartRenderable success arm had to be added at two sites,
	// and a mutant that removed EITHER one survived the whole suite, since neither site can be
	// reached without a chart-inspector and a real chart. One path is one place to wire, and
	// applyDerivedRBAC takes everything it needs as arguments, so a test can call it directly.
	//
	// Behaviour preserved deliberately: the error text differs ("applying rbac" rather than
	// "installing rbac") and nothing matches on it -- checked, no test or consumer greps either
	// string.
	var rbacErr error
	hadRefusedValues := hasRefusedValues(mg)
	if h.grant != nil {
		// #812 stage 2: no RBAC is applied here. Waiting or refused ends the Create before any helm call.
		if gerr := h.createOnGrant(ctx, mg, pkg, dyn, releaseName); gerr != nil {
			var refused *createFailed
			if errors.As(gerr, &refused) { // #831: a refusal is a verdict on this spec; waiting is not
				recordJudgedGeneration(ctx, mg, refused.conds, updateOpts)
			}
			return gerr
		}
	} else {
		_, rbacErr = h.applyDerivedRBAC(ctx, mg, pkg, dyn, releaseName)
	}
	// #646: from here every failure returns what this computed. Read off mg now: a later annotation patch
	// replaces mg with the stored object, which does not carry it.
	computed := derivedRBACConditions(mg)
	defer func(self *unstructured.Unstructured) { // self: a failed write leaves mg nil
		err = carryOnFailedCreate(ctx, self, err, computed, updateOpts)
	}(mg)
	if rbacErr != nil {
		computed, err = createFailedOnDerivedRBAC(ctx, mg, rbacErr, time.Now())
		if isCreateVerdict(rbacErr) {
			// #831: the Ready this returns is a verdict on the spec (the chart or values refused, or RBAC the
			// API server refused). The runtime writes it and has no hook for observedGeneration, so it is
			// persisted here; a chart-inspector that gave no answer is not a verdict and stamps nothing.
			recordJudgedGeneration(ctx, mg, computed, updateOpts)
		} else if hadRefusedValues && !hasRefusedValues(mg) {
			// The runtime writes the conditions onto the stored object, which still has the list of another verdict.
			_, _ = updateStatus(ctx, mg, updateOpts) // best effort, like the line above
		}
		return err
	}

	hc, err := h.newHelmClient(h.kubeconfig, append(h.helmCacheOpts(),
		helm.WithNamespace(mg.GetNamespace()),
		helm.WithLogger(h.getHelmLogger(meta.IsVerbose(mg))),
	)...)
	if err != nil {
		return fmt.Errorf("creating helm client: %w", err)
	}
	// Close the client's background resources — see the note in Observe (#99). This client is
	// built without WithCache(), so there is no janitor to stop today; closing is still correct
	// and keeps the leak from reappearing if caching is ever enabled on this path.
	defer hc.Close()

	values, err := helmutils.ValuesFromSpec(mg)
	if err != nil {
		return fmt.Errorf("getting spec values: %w", err)
	}
	err = values.InjectGlobalValues(mg, h.pluralizer, krateoNamespace)
	if err != nil {
		return fmt.Errorf("injecting global values: %w", err)
	}
	postrenderLabels, err := utils.LabelPostRenderFromSpec(mg, h.pluralizer, krateoNamespace)
	if err != nil {
		return fmt.Errorf("creating label post renderer: %w", err)
	}
	// Cross-composition trace propagation (see Observe); excluded from the release digest.
	tpCarrier := map[string]string{}
	telemetry.InjectTraceparent(ctx, tpCarrier)
	postrenderLabels.WithTraceparent(tpCarrier[meta.AnnotationKeyTraceparent], tpCarrier[meta.AnnotationKeyTracestate])

	actionConfig := &helmconfig.ActionConfig{
		ChartVersion:          pkg.Version,
		Digest:                pkg.ChartDigest, // core-provider#846: a pinned chart is fetched by digest, never by tag
		ChartName:             pkg.Repo,
		Values:                values,
		Username:              pkg.Auth.Username,
		Password:              pkg.Auth.Password,
		InsecureSkipTLSverify: pkg.InsecureSkipTLSverify,
		PostRenderer:          postrenderLabels,
		// Adopt an existing child object rather than aborting the whole release when it carries
		// non-Helm ownership metadata (out-of-band-created/edited composition instance). Otherwise one
		// un-adoptable child 500s the entire reconcile and wedges the platform (D1); with it the
		// release takes ownership and self-heals the conflict.
		TakeOwnership: true,
		// Bounds the install (or upgrade) and its hooks (#410).
		Timeout: helmOperationTimeout,
	}

	// Check if the release already exists before attempting to install, this can happen if the create event is triggered after a failed install
	rel, err := hc.GetRelease(ctx, releaseName, &helmconfig.GetConfig{})
	if err != nil {
		return fmt.Errorf("finding helm release: %w", err)
	}
	// Create upgrades a release that is already there; it must be this composition's.
	if ferr := h.refuseForeignRelease(mg, rel); ferr != nil {
		return ferr
	}
	// #636: a first install that failed is installed again, not upgraded, so its install hooks run.
	failedGate := newFailedInstallGate(mg, pkg, dyn)
	mg, failed, err := h.assessFailedInstall(ctx, mg, hc, rel, releaseName, failedGate, updateOpts, log, "Create")
	if err != nil {
		return err
	}
	try := h.newAttempt(ctx, mg, pkg, values, rel, failed.plan)
	failedGate.try = try
	if w := waitingIn(try.begin()); w != nil {
		helmCalled = true // not in this pass, but the release exists
		if failed.plan == planInstallAgain {
			return &installFailed{err: fmt.Errorf("installing helm chart: %w", w), ready: failedInstallReady(mg, w.last.err)}
		}
		return fmt.Errorf("upgrading existing helm release: %w", w)
	}
	if rel == nil {
		// A new release counts its revisions from 1 again, which a mark left from an earlier one of the
		// same name would vouch for. It is removed first, or nothing is installed.
		if mg, err = clearNeverDeployedMark(ctx, mg, updateOpts); err != nil {
			return fmt.Errorf("removing the mark of an earlier release before installing: %w", err)
		}
	}

	// #410: say what is about to run before it runs, so an install held by a slow or hung hook is
	// visible on the composition. Bounded by helmOperationTimeout. installAgain records its own, after
	// it has waited for the previous attempt's hook Jobs.
	priorRecord, started := priorHelmOperationRecord(mg), time.Now()
	// #925: a first install (no release yet) stamps status.firstInstallStartedTime in the same write that
	// records helmOperation. A release that exists is upgraded below, and a retry (installAgain) is not
	// the first start: neither stamps it.
	firstInstallStarted := stampInstallStart(mg, rel != nil, failed.plan == planInstallAgain, started)
	if failed.plan != planInstallAgain {
		if mg, err = recordHelmOperation(ctx, mg, "install", started, updateOpts, log); err != nil {
			return err
		}
	}

	helmMetrics := metrics.NewHelmMetrics(ctx)
	installedHere := false // an install (not an upgrade) ran in this pass; acted on only once it returned without error
	if failed.plan == planInstallAgain {
		log.Debug("The release's first install failed, installing it again.")
		helmCalled = true
		installedHere = true
		mg, rel, err = h.installAgain(ctx, mg, hc, failed, releaseName, pkg.URL, actionConfig, failedGate, updateOpts, log, "Create")
		if err != nil {
			return err
		}
	} else if rel != nil {
		log.Debug("Release already exists, upgrading instead of installing.")
		helmCalled = true
		rel, err = helmPhase(log, "upgrade", releaseName, func() (*helmconfig.Release, error) {
			return helmMetrics.TimedUpgradeWithResult(func() (*helmconfig.Release, error) {
				op, err := hc.Upgrade(ctx, releaseName, pkg.URL, upgradeConfig(actionConfig))
				h.audit.Record(ctx, auditrec.FromOperation(auditrec.ActionUpgrade, op, childrenLeft(releaseOf(op), err)), mg)
				h.reportSharedAfter(ctx, mg, op)
				return releaseOf(op), err
			})
		})
		markWrote(ctx, writeHelmUpgrade)                                           // the upgrade ran, which writes, whether or not it then failed
		mg = settleHelmOperationRecord(ctx, mg, priorRecord, err, updateOpts, log) // #461, #520
		// Unchecked, a failed upgrade left rel nil and the status write below dereferenced it: the
		// controller panicked mid-reconcile. Reproduced on a fresh vcluster child, where the portal's
		// first install outlived pendingOperationGrace, was rolled back, and this upgrade then ran
		// against a release still locked pending-rollback. Returning the error lets the next
		// reconcile's Observe clear the lock instead.
		if err != nil {
			return fmt.Errorf("upgrading existing helm release: %w", try.failed(ctx, hc, releaseName, err))
		}
		try.succeeded()
	} else {
		helmCalled = true
		installedHere = true
		rel, err = helmPhase(log, "install", releaseName, func() (*helmconfig.Release, error) {
			return helmMetrics.TimedInstallWithResult(func() (*helmconfig.Release, error) {
				op, err := hc.Install(ctx, releaseName, pkg.URL, &helmconfig.InstallConfig{
					ActionConfig: actionConfig,
				})
				h.audit.Record(ctx, auditrec.FromOperation(auditrec.ActionInstall, op, childrenLeft(releaseOf(op), err)), mg)
				h.reportSharedAfter(ctx, mg, op)
				return releaseOf(op), err
			})
		})
		markWrote(ctx, writeHelmInstall) // the install ran, which writes, whether or not it then failed
		if installNameInUse(err) {
			// Refused: another install took the name since the read above, so this call's record is false.
			mg = settleHelmOperationRecord(ctx, mg, priorRecord, errors.Join(helmconfig.ErrOperationInProgress, err), updateOpts, log)
		} else {
			mg = settleHelmOperationRecord(ctx, mg, priorRecord, err, updateOpts, log) // #461, #520
		}
		if err != nil {
			_, err = afterFailedInstall(ctx, mg, hc, releaseName, started, try.failed(ctx, hc, releaseName, err), updateOpts, log) // #636
			return fmt.Errorf("installing helm chart: %w", err)
		}
		try.succeeded()
		clearInstallFailures(mg)
	}
	installedAt := time.Now()
	// #461, #520: settled right after each call above, on the error returns too. A false record left
	// there was NOT harmless: a refused upgrade's record named this live pod over the record of the
	// process actually holding the lock, so orphanedOperation could not clear it.

	log.Debug("Installing composition package", "package", pkg.URL)

	all, digest, err := processor.DecodeMinRelease(rel)
	if err != nil {
		return fmt.Errorf("decoding release: %w", err)
	}

	// #925: the install returned successfully (every error path above returned), so status.firstInstalledTime
	// goes into the same in-memory status as status.managed, which setStatus fills and updateStatus writes
	// together below. An upgrade never sets installedHere. The start time is re-stamped (write-once) from this
	// pass's own value in case a status patch above replaced mg with a stored copy that lacked it.
	stampInstallReturned(mg, installedHere, firstInstallStarted, installedAt)

	err = h.setStatus(ctx, mg, &statusManagerOpts{
		force:           true,
		resources:       all,
		recordManaged:   true,
		previousDigest:  "",
		digest:          digest,
		message:         readyMessageInstalled,
		chartURL:        pkg.URL,
		chartVersion:    installedChartVersion(rel), // the installed release's chart, not spec.chart.version (empty for a URL chart)
		releaseStatus:   string(rel.Status),
		releaseRevision: rel.Revision,
		releaseName:     rel.Name,
		// #814: the install returned, so the release is deployed at this generation.
		rbacDeployedDigest: h.deployedDigest(mg, pkg, releaseName, rel),
		// Creating, not Available: children cannot be healthy the instant Install returns; the first
		// post-install Observe runs the child-health rollup and promotes to Available (or Unavailable).
		conditionType: ConditionTypeCreating,
	})
	if err != nil {
		return fmt.Errorf("setting status: %w", err)
	}

	log.Debug("Composition created.", "package", pkg.URL)

	h.eventRecorder.Event(mg, event.Normal(reasonCreated, "Create", fmt.Sprintf("Composition created: %s", mg.GetName())))
	mg, err = updateStatus(ctx, mg, updateOpts)
	if err != nil {
		return fmt.Errorf("updating cr with values: %w", err)
	}

	meta.RemoveAnnotations(mg, compositionMeta.AnnotationKeyReconciliationGracefullyPausedTime)
	notePassAnnotation(ctx, mg, compositionMeta.AnnotationKeyReconciliationGracefullyPausedTime) // #843
	_, err = tools.Update(ctx, mg, updateOpts)
	if err != nil {
		return fmt.Errorf("updating cr with values: %w", err)
	}

	return nil
}

func (h *handler) Update(ctx context.Context, mg *unstructured.Unstructured) error {
	ctx = h.withPassContext(ctx)
	ctx = withPassGeneration(ctx, mg)   // #831
	ctx = withPassDigest(ctx, mg)       // #843: the annotations this pass judges
	ctx = withReconcileRequest(ctx, mg) // #964: the request token this pass reads, echoed in its status write
	mg = mg.DeepCopy()
	markOperation(ctx, operationUpdate)

	// RESOLVED, NOT READ OFF THE LABEL (#335). This read the label, and on #303's adoption path the
	// label does not exist: its absence is what triggers adoption. So Update got "" and every helm
	// call it makes failed on an empty release name --
	//
	//	update failed: upgrading helm chart: reconcile: getting stored release:
	//	  get release failed: releaseContent: Release name is invalid:
	//
	// -- with nothing after the colon, forever. Measured on 2.13.61 by the
	// openstack-ironic-operator-kog session against their constructed probe: the adoption decision,
	// the helm upgrade and convergence to desired state ALL worked (rev 1 -> 2, content
	// cycle-1 -> cycle-2), and the composition then reported Synced=False/ReconcileError
	// indefinitely. Three of four pass conditions is not three quarters of a fix.
	//
	// I FOUND THIS GAP AND DID NOT CLOSE IT. #322 wired resolveReleaseName at Observe, Create and
	// Exists; I noted at the time that Update and Delete still read the label, then fixed the
	// chart-inspector half (#330) instead. Their original diagnosis named both halves -- "persist
	// AND propagate the adopted name" -- and #330 took only the propagate half, so every OTHER
	// consumer of the label still read "". The chart-inspector call was simply the one that failed
	// first and loudest.
	resolved, rerr := h.resolveReleaseName(ctx, mg)
	if rerr != nil {
		return fmt.Errorf("resolving release name: %w", rerr)
	}
	compositionMeta.SetReleaseName(mg, resolved)
	releaseName := compositionMeta.GetReleaseName(mg)

	log := xcontext.Logger(ctx)

	log = log.WithValues("op", "Update").
		WithValues("apiVersion", mg.GetAPIVersion()).
		WithValues("kind", mg.GetKind()).
		WithValues("name", mg.GetName()).
		WithValues("namespace", mg.GetNamespace())

	dyn, err := dynamic.NewForConfig(h.kubeconfig)
	if err != nil {
		return fmt.Errorf("creating dynamic client: %w", err)
	}

	updateOpts := tools.UpdateOptions{
		Pluralizer:    h.pluralizer,
		DynamicClient: dyn,
	}

	if _, p := compositionMeta.GetGracefullyPausedTime(mg); p && compositionMeta.IsGracefullyPaused(mg) {
		log.Debug("Composition is gracefully paused, skipping update.")
		h.eventRecorder.Event(mg, event.Normal(reasonReconciliationGracefullyPaused, "Update", "Reconciliation is paused via the gracefully paused annotation."))
		return nil
	}

	log.Debug("Handling composition update")

	if h.packageInfoGetter == nil {
		return fmt.Errorf("helm chart package info getter must be specified")
	}

	pkg, err := h.packageInfoGetter.WithLogger(log).Get(mg)
	if err != nil {
		return fmt.Errorf("getting package info: %w", err)
	}
	retiring, retiringWhy := retiringController(pkg)

	// Keep the CompositionDefinition def-ref labels current on the instance (mutating phase); Observe
	// no longer persists them (same rationale as Create).
	compositionMeta.SetCompositionDefinitionLabels(mg, compositionMeta.CompositionDefinitionInfo{
		Name:      pkg.CompositionDefinitionInfo.Name,
		Namespace: pkg.CompositionDefinitionInfo.Namespace,
		GVR:       pkg.CompositionDefinitionInfo.GVR,
	})
	// Backfill the origin stamp for compositions that predate it (#168), so the fleet stops
	// depending on the old race within one reconcile rather than only at its next bump.
	//
	// The value written here is the delivered apiVersion, which for an object mid-bump may be the
	// NEW version rather than its true origin. That is not a regression: an un-stamped object
	// already falls back to exactly this value, so the worst case reproduces today's behaviour
	// for the bump in flight and is correct for every bump after it. Write-once means a correct
	// stamp can never be spoiled by a later one.
	compositionMeta.SetOriginVersion(mg, mg.GroupVersionKind().Version)
	if mg, err = tools.Update(ctx, mg, updateOpts); err != nil {
		return fmt.Errorf("stamping composition-definition labels: %w", err)
	}

	// Converge the helm release. Reconcile, NOT Upgrade (#175).
	//
	// The comment that stood here said Observe renders as a dry-run so the live mutation happens
	// here. That stopped being true: Observe calls hc.Reconcile, which converges the cluster and
	// writes a revision when it actually changed something. By the time the runtime routes here —
	// which it does precisely BECAUSE Observe reported drift — the drift is already healed, and an
	// unconditional Upgrade wrote a second revision for it.
	//
	// Measured on krateo-057: strictly bimodal pairs, ~3s apart within a pair and ~58s between
	// pairs, against a 60s reconcile cadence. git-provider reached 62,783 revisions over 28 days
	// and cloud-meetup-turin sat at 99.8% of the theoretical 2.00/min ceiling. One drifting child,
	// two revisions and two helm operations per cycle, indefinitely.
	//
	// Reconcile removes the doubling STRUCTURALLY rather than by suppressing this call: it is
	// apply-if-changed, so when Observe has already converged the cluster it writes no revision and
	// runs no hooks. A genuine change still converges — once. No signal has to pass from Observe to
	// Update, which is what makes this robust to either phase changing later.
	//
	// Suppressing the dispatch instead (returning ResourceUpToDate on self-heal) was the obvious
	// alternative and is wrong: Update is the ONLY place that keeps the def-ref labels current,
	// backfills the #168 origin stamp, and refreshes status.managed. A composition that only ever
	// self-heals — alert-provider, whose Job is deleted by ttlSecondsAfterFinished every 10
	// minutes — would silently stop getting all three.
	//
	// Same values, global-value injection, post-render labels + traceparent and TakeOwnership as
	// the Observe reconcile, so the two agree on the desired state and the second genuinely is a
	// no-op.
	hc, err := h.newHelmClient(h.kubeconfig, append(h.helmCacheOpts(),
		helm.WithNamespace(mg.GetNamespace()),
		helm.WithLogger(h.getHelmLogger(meta.IsVerbose(mg))),
	)...)
	if err != nil {
		return fmt.Errorf("creating helm client: %w", err)
	}
	// Close the client's background resources — see the note in Observe (#99). This client is
	// built without WithCache(), so there is no janitor to stop today; closing is still correct
	// and keeps the leak from reappearing if caching is ever enabled on this path.
	defer hc.Close()

	values, err := helmutils.ValuesFromSpec(mg)
	if err != nil {
		return fmt.Errorf("getting spec values: %w", err)
	}
	err = values.InjectGlobalValues(mg, h.pluralizer, krateoNamespace)
	if err != nil {
		return fmt.Errorf("injecting global values: %w", err)
	}
	postrenderLabels, err := utils.LabelPostRenderFromSpec(mg, h.pluralizer, krateoNamespace)
	if err != nil {
		return fmt.Errorf("creating label post renderer: %w", err)
	}
	// Cross-composition trace propagation (see Observe); excluded from the release digest.
	tpCarrier := map[string]string{}
	telemetry.InjectTraceparent(ctx, tpCarrier)
	postrenderLabels.WithTraceparent(tpCarrier[meta.AnnotationKeyTraceparent], tpCarrier[meta.AnnotationKeyTracestate])

	helmMetrics := metrics.NewHelmMetrics(ctx)
	actionConfig := &helmconfig.ActionConfig{
		ChartVersion:          pkg.Version,
		Digest:                pkg.ChartDigest, // core-provider#846: a pinned chart is fetched by digest, never by tag
		ChartName:             pkg.Repo,
		Username:              pkg.Auth.Username,
		Password:              pkg.Auth.Password,
		InsecureSkipTLSverify: pkg.InsecureSkipTLSverify,
		Values:                values,
		PostRenderer:          postrenderLabels,
		TakeOwnership:         true,
		Timeout:               helmOperationTimeout, // #410
	}
	// #636: a first install that failed is installed again, not upgraded, so its install hooks run. A
	// spec change reaches Update directly, so this site decides it too.
	rel, err := hc.GetRelease(ctx, releaseName, &helmconfig.GetConfig{})
	if err != nil {
		return fmt.Errorf("finding helm release: %w", err)
	}
	if ferr := h.refuseForeignRelease(mg, rel); ferr != nil {
		return ferr
	}
	failedGate := newFailedInstallGate(mg, pkg, dyn)
	mg, failed, err := h.assessFailedInstall(ctx, mg, hc, rel, releaseName, failedGate, updateOpts, log, "Update")
	if err != nil {
		return err
	}
	if failed.plan == planLeave {
		return nil
	}
	var reconcileRes *helmconfig.ReconcileResult
	var upgradedRel *helmconfig.Release
	try := h.newAttempt(ctx, mg, pkg, values, rel, failed.plan)
	if failed.plan == planInstallAgain {
		if w := waitingIn(try.begin()); w != nil {
			return recordWaiting(ctx, mg, w, failed.plan, updateOpts)
		}
		failedGate.try = try
		mg, upgradedRel, err = h.installAgain(ctx, mg, hc, failed, releaseName, pkg.URL, actionConfig, failedGate, updateOpts, log, "Update")
		if errors.Is(err, errInstallWhileDeleting) || errors.Is(err, errInstallAfterMove) {
			log.Info("The failed install is not repeated: this update was overtaken while it was in flight", "release", releaseName, "why", err.Error())
			return nil
		}
		if err != nil {
			return failInstallAgain(ctx, mg, err, updateOpts)
		}
	} else {
		// As before Observe's reconcile (#276, #1029): deleted, or moved to another version, since this pass began?
		if end, derr := overtaken(ctx, mg, updateOpts); derr != nil {
			log.Debug("could not re-check the composition before the upgrade; proceeding", "error", derr.Error())
		} else if end != "" {
			log.Info("Not upgrading the release: this update was overtaken while it was in flight", "why", string(end), "release", releaseName)
			return nil
		}
		// #461: record the starter pod just before a revision is written, as Observe does.
		var priorRecord map[string]interface{}
		recordRevision := operationRecorder(&mg, &priorRecord, isRepair(mg, installedChartVersion(rel), pkg.Version), updateOpts, log)
		upgradedRel, err = helmPhase(log, "upgrade", releaseName, func() (*helmconfig.Release, error) {
			return helmMetrics.TimedUpgradeWithResult(func() (*helmconfig.Release, error) {
				res, rerr := hc.Reconcile(ctx, releaseName, pkg.URL, reconcileConfig(actionConfig, try.before(recordRevision), retiring, false)) // the runtime dispatches Update only when the policy allows it
				// Recorded on both outcomes: a partial apply returns its verdicts with the error (#276).
				h.audit.Record(ctx, auditrec.FromReconcile(auditrec.ActionReconcile, res, childrenLeft(reconcileRelease(res), rerr)), mg)
				h.reportSharedAfterPass(ctx, mg, res)
				reportFailedReleaseHeal(mg, res, releaseName, log) // #640, on both outcomes, as in Observe
				if rerr != nil {
					return nil, rerr
				}
				reconcileRes = res
				return res.Release, nil
			})
		})
		mg = settleHelmOperationRecord(ctx, mg, priorRecord, err, updateOpts, log) // #461, #520
	}
	if reconcileRes != nil && reconcileRes.DesiredStateHeld {
		log.Info("Held a desired-state change: this controller is retiring and leaves it to the current version's controller.",
			"change", reconcileRes.DesiredStateChange, "reason", retiringWhy)
		h.eventRecorder.Event(mg, event.Normal(reasonRetiringHeldChange, "Reconcile",
			fmt.Sprintf("Held a desired-state change (%s): this controller is retiring and leaves it to the current version's controller: %s", reconcileRes.DesiredStateChange, retiringWhy)))
	}
	if reconcileRes != nil && reconcileRes.Changed {
		markWrote(ctx, writeHelmReconcile) // what this Update wrote; the runtime marks the pass acted itself
	}
	if w := waitingIn(err); w != nil {
		return recordWaiting(ctx, mg, w, failed.plan, updateOpts)
	}
	if err != nil {
		return fmt.Errorf("upgrading helm chart: %w", try.failed(ctx, hc, releaseName, err))
	}
	try.succeeded()
	if upgradedRel == nil {
		log.Debug("Release not found after upgrade.")
		return fmt.Errorf("release not found after upgrade")
	}
	mg = h.clearHooksUnverifiedAfter(ctx, mg, reconcileRes, err, failed.plan == planUpgradeUnverified, updateOpts, log, "Update")
	// Changed==false is the normal, desired outcome: Observe's reconcile already converged the
	// cluster, so this one had nothing to do and wrote no revision. Logged at Info when it DID
	// write, because that is the case worth seeing — it means Observe's convergence did not hold,
	// or a change arrived between the two phases.
	if reconcileRes != nil && reconcileRes.Changed {
		log.Info("Update wrote a helm revision; Observe's reconcile had not fully converged",
			append([]any{"package", pkg.URL, "revision", upgradedRel.Revision}, reconcileDiffFields(reconcileRes)...)...)
	}

	previousDigest, err := maps.NestedString(mg.Object, "status", "digest")
	if err != nil {
		return fmt.Errorf("getting previous digest from status: %w", err)
	}

	all, digest, err := processor.DecodeMinRelease(upgradedRel)
	if err != nil {
		return fmt.Errorf("decoding release: %w", err)
	}

	managed, err := h.populateManagedResources(all, mg.GetNamespace())
	if err != nil {
		return fmt.Errorf("populating managed resources: %w", err)
	}
	setManagedResources(mg, managed)

	log.Debug("Composition values updated.", "package", pkg.URL)

	h.eventRecorder.Event(mg, event.Normal(reasonUpdated, "Update", fmt.Sprintf("Updated composition: %s", mg.GetName())))

	// Decided BEFORE setStatus, and that ordering is the whole of #232. Pausedness selects the
	// conditionType, and setStatus ALSO uses the conditionType to decide whether to evaluate the
	// statusDataTemplate projection — so a decision taken after setStatus can reach neither. It used
	// to be taken after, by assigning statusOpts.conditionType at a point where statusOpts is never
	// read again, which made both effects unreachable: ConditionTypeReconcileGracefullyPaused was
	// never passed to setStatus from anywhere, so setGracefullyPausedCondition could not be called
	// and the projection gate could not fire. A paused composition reported Ready=True/Available and
	// had its status projected as if it were reconciling.
	//
	// Checked here rather than at the top of Update because Observe already returns early when
	// paused: reaching this point at all means the annotation arrived DURING this reconcile, and the
	// latest read of it is the useful one.
	paused := compositionMeta.IsGracefullyPaused(mg)

	statusOpts := &statusManagerOpts{
		force:           false,
		resources:       all,
		recordManaged:   true,
		digest:          digest,
		previousDigest:  previousDigest,
		message:         readyMessageAvailable,
		chartURL:        pkg.URL,
		chartVersion:    installedChartVersion(upgradedRel), // the upgraded release's chart, not spec.chart.version
		releaseStatus:   string(upgradedRel.Status),
		releaseRevision: upgradedRel.Revision,
		releaseName:     upgradedRel.Name,
		conditionType:   convergedConditionType(paused),
		// #814: the upgrade returned, so the release is deployed at this generation.
		rbacDeployedDigest: h.deployedDigest(mg, pkg, releaseName, upgradedRel),
	}
	err = h.setStatus(ctx, mg, statusOpts)
	if err != nil {
		return fmt.Errorf("setting status: %w", err)
	}

	mg, err = updateStatus(ctx, mg, tools.UpdateOptions{
		Pluralizer:    h.pluralizer,
		DynamicClient: dyn,
	})
	if err != nil {
		return fmt.Errorf("updating cr status with values: %w", err)
	}

	// The ANNOTATION work has to stay here, after the status update, even though the decision above
	// moved earlier. updateStatus returns the server's response to a status-subresource
	// write, which does not carry local metadata edits — so annotations set on mg before it are
	// silently dropped, and only edits applied to the returned object survive tools.Update below.
	if paused {
		compositionMeta.SetGracefullyPausedTime(mg, time.Now())
		notePassAnnotation(ctx, mg, compositionMeta.AnnotationKeyReconciliationGracefullyPausedTime) // #843
		log.Debug("Composition gracefully paused.")
		h.eventRecorder.Event(mg, event.Normal(reasonReconciliationGracefullyPaused, "Update", "Reconciliation paused via the gracefully paused annotation."))
	} else {
		meta.RemoveAnnotations(mg, compositionMeta.AnnotationKeyReconciliationGracefullyPausedTime)
		notePassAnnotation(ctx, mg, compositionMeta.AnnotationKeyReconciliationGracefullyPausedTime) // #843
	}

	mg, err = tools.Update(ctx, mg, updateOpts)
	if err != nil {
		return fmt.Errorf("updating cr with values: %w", err)
	}
	return nil
}

func (h *handler) Delete(ctx context.Context, mg *unstructured.Unstructured) error {
	ctx = h.withPassContext(ctx)
	mg = mg.DeepCopy()
	// #697: the composition is going; so is what was remembered of its derived RBAC.
	h.derivedRBAC.forget(mg.GetUID())
	h.forgetShared(ctx, mg.GetUID())
	h.repairs.forget(mg.GetUID())
	h.attempts.forget(mg.GetUID())
	markOperation(ctx, operationDelete)

	// RESOLVED HERE TOO (#335), for the same reason as Update -- and with a guard, because this is
	// a teardown path. A composition deleted before any phase persisted the label would otherwise
	// hand helm an empty release name, and on a teardown "could not determine the name" must never
	// read as "nothing to uninstall": that direction orphans a release nobody will ever record.
	resolvedForDelete, derr := h.resolveReleaseName(ctx, mg)
	if derr != nil {
		return h.deleteBesideHeldRelease(ctx, mg, fmt.Errorf("resolving release name for teardown: %w", derr), xcontext.Logger(ctx))
	}
	compositionMeta.SetReleaseName(mg, resolvedForDelete)
	releaseName := compositionMeta.GetReleaseName(mg)
	if releaseName == "" {
		// Cannot happen while CalculateReleaseName returns a non-empty name for a named object, and
		// asserted anyway because the consequence is an orphan rather than an error: every path out
		// of here either uninstalls this name or reports nothing to do.
		return fmt.Errorf("refusing to tear down %s/%s with an empty helm release name: the name "+
			"could not be resolved, and proceeding would read as \"nothing to uninstall\"",
			mg.GetNamespace(), mg.GetName())
	}

	log := xcontext.Logger(ctx)

	log = log.WithValues("op", "Delete").
		WithValues("apiVersion", mg.GetAPIVersion()).
		WithValues("kind", mg.GetKind()).
		WithValues("name", mg.GetName()).
		WithValues("namespace", mg.GetNamespace())

	dyn, err := dynamic.NewForConfig(h.kubeconfig)
	if err != nil {
		return fmt.Errorf("creating dynamic client: %w", err)
	}

	updateOpts := tools.UpdateOptions{
		Pluralizer:    h.pluralizer,
		DynamicClient: dyn,
	}

	if _, p := compositionMeta.GetGracefullyPausedTime(mg); p && compositionMeta.IsGracefullyPaused(mg) {
		log.Debug("Composition is gracefully paused, skipping delete.")
		h.eventRecorder.Event(mg, event.Normal(reasonReconciliationGracefullyPaused, "Delete", "Reconciliation is paused via the gracefully paused annotation."))
		return nil
	}

	if h.packageInfoGetter == nil {
		return fmt.Errorf("helm chart package info getter must be specified")
	}

	hc, err := h.newHelmClient(h.kubeconfig, append(h.helmCacheOpts(),
		helm.WithNamespace(mg.GetNamespace()),
		helm.WithLogger(h.getHelmLogger(meta.IsVerbose(mg))),
	)...)
	if err != nil {
		return fmt.Errorf("creating helm client: %w", err)
	}
	// Close the client's background resources — see the note in Observe (#99). This client is
	// built without WithCache(), so there is no janitor to stop today; closing is still correct
	// and keeps the leak from reappearing if caching is ever enabled on this path.
	defer hc.Close()

	// The release FIRST, the definition only when there is something to tear down (#419).
	//
	// The definition is needed for exactly two things here: the migration-handover decision
	// (pkg.DefinitionVersion, read from its spec.chart.version) and the definition's identity for
	// the RBAC fallback. Both matter only while there is a release or a recorded remnant of one.
	// Locating it first made a composition with NOTHING installed undeletable whenever its
	// definition could not be located: a definition deleted before core-provider's first status
	// write never lets the cdc's Create run (Get requires status), so the composition never gets
	// the definition-ref labels either, and Locate's label-less search skips every definition with
	// no status as soon as there is more than one in the cluster ("too many definitions"). The
	// definition waits for its compositions, the composition waited for the definition: the #313 /
	// #419 namespace-deletion deadlock, which the label-trusting branch in Locate (#417) closed
	// only for a composition that had been labelled.
	//
	// Not a relaxation of the teardown rule: where something IS installed, a definition that cannot
	// be located is still an error and the finalizer stays (locateForTeardown), because the
	// handover decision cannot be made without it and guessing either way is unsafe.
	rel, err := hc.GetRelease(ctx, releaseName, &helmconfig.GetConfig{})
	if err != nil {
		return fmt.Errorf("finding helm release: %w", err)
	}
	if rel == nil {
		children, err := recordedChildren(mg)
		if err != nil {
			return err
		}
		if len(children) > 0 {
			h.rebindRBAC(ctx, mg, dyn, log)
			stay, err := h.teardownWithoutRelease(ctx, mg, dyn, hc, releaseName, children, log)
			if err != nil || stay {
				return err
			}
		}
		// #576: a previous Delete uninstalled the release and then failed to delete some of its
		// hook Jobs. The release is gone, so the list recorded on the composition is the only
		// record of them: finish that teardown rather than returning as if nothing remained.
		pending, perr := pendingHookJobs(mg)
		if perr != nil {
			return perr
		}
		if len(pending) > 0 {
			pkg, err := h.locateForTeardown(log, mg)
			if err != nil {
				return err
			}
			log.Info("Release already uninstalled; finishing its teardown", "hookJobsToDelete", len(pending))
			return h.finishTeardown(ctx, mg, dyn, pkg, updateOpts, log)
		}
		if len(children) > 0 {
			if err := h.releaseOwnedRBAC(ctx, mg, dyn); err != nil {
				return err
			}
		}
		log.Debug("Release not found, nothing to uninstall.")
		h.eventRecorder.Event(mg, event.Normal(reasonDeleted, "Delete", fmt.Sprintf("Release not found, nothing to uninstall: %s", mg.GetName())))
		return nil
	}

	// Never uninstall (or roll back) a release another composition owns. "Cannot determine" is not
	// reached here: a release with no readable identity has always been torn down by name.
	if ferr := h.refuseForeignRelease(mg, rel); ferr != nil {
		return h.deleteBesideHeldRelease(ctx, mg, fmt.Errorf("refusing to tear down: %w", ferr), log)
	}

	pkg, err := h.locateForTeardown(log, mg)
	if err != nil {
		return err
	}

	// GVK version-migration handover. When a composition's chart version is bumped, its CR's
	// apiVersion (composition.krateo.io/v<ver>) changes, so the umbrella prunes the old-GVK CR
	// and creates a new-GVK one — both bound (via the stable krateo.io/release-name label) to the
	// SAME helm release. This Delete fires for the pruned old-GVK CR. Uninstalling here would
	// destroy the release and its stateful children (e.g. ClickHouse/Keeper -> a fresh reinstall
	// that re-rolls them into ZK-auth staleness). Instead, detect the handover and skip the
	// uninstall: the new-version controller's Reconcile is install-or-upgrade, so it upgrades the
	// surviving release IN PLACE (helm upgrade, not uninstall+install).
	//
	// Note "the umbrella prunes": this whole scenario requires a PARENT that re-renders. A
	// standalone composition is never deleted by a bump, so it cannot reach the handover branch —
	// see isVersionMigrationHandover. An earlier version of this comment called the detection
	// "race-free" via the CD's chart version; it was not, it was race-DEPENDENT on whether the CRD
	// re-point beat the Delete, and silent when it lost (portal 1.8.70 -> 1.8.71 lost it and the
	// release was uninstalled). The origin stamp is what makes the outcome the same either way.
	switch next, why := h.successorOf(ctx, mg, pkg, hc, releaseName, log); next {
	case successorUnsettled:
		return h.waitForParent(mg, why)
	case successorRestored:
		log.Info("The parent brings this composition back; its release is kept", "release", releaseName, "why", why)
		h.eventRecorder.Event(mg, event.Normal(reasonDeleted, "Delete", fmt.Sprintf("The release %s is kept for the composition that comes back: %s", releaseName, why)))
		return nil
	case successorTakesOver:
		log.Info("GVK version-migration handover detected; skipping uninstall so the new-version controller upgrades the release in place", "release", releaseName, "why", why)
		h.eventRecorder.Event(mg, event.Normal(reasonDeleted, "Delete", fmt.Sprintf("GVK migration: release %s handed over to the new version for in-place helm upgrade; uninstall skipped", releaseName)))
		return nil
	case successorUnknown:
		log.Info("The release is kept: whether this composition is removed or replaced cannot be determined", "release", releaseName, "why", why)
		h.eventRecorder.Event(mg, event.Warning(reasonReleaseKept, "Delete", errors.New(releaseKept(mg, releaseName, why))))
		return nil
	case successorNone, successorGone:
	}

	// RBAC FIRST — before the recovery below and the uninstall that follows it. Both run under this
	// composition's ServiceAccount and both need the chart's OWN kinds: the rollback `get`s every
	// resource in the manifest, the uninstall deletes them. If the binding has drifted off a replaced
	// ServiceAccount (core-provider#166), every route out of here is denied and the composition loops
	// on rollback->uninstall forever. Observe cannot help: it returns at the deletionTimestamp check,
	// so this handler is the ONLY one that can repair the grants of a composition being deleted
	// (core-provider#167).
	//
	// Deliberately NOT fatal, unlike the Observe path. A teardown must not become impossible because
	// chart-inspector is unavailable — that trades one wedge for another. Say so and carry on with
	// whatever grants are already in place; the uninstall may well succeed on them.
	//
	// With the wait path on (#812 stage 2) there is nothing to refresh: this controller never writes the
	// grants, core-provider's granter does, and it never revokes while the composition exists.
	if h.grant == nil {
		if _, err := h.applyDerivedRBAC(ctx, mg, pkg, dyn, releaseName); err != nil {
			log.Info("Could not refresh derived RBAC before teardown; continuing with the grants already in place",
				"release", releaseName, "error", err.Error())
			h.eventRecorder.Event(mg, event.Warning(reasonRBACRefreshSkipped, "Delete", err))
			h.rebindRBAC(ctx, mg, dyn, log)
		}
	}

	// A release stuck mid-uninstall (a prior Delete that died after helm began the uninstall) can never
	// be re-driven: helm refuses to operate on a release locked in `uninstalling`, so the Uninstall
	// below would fail every reconcile and the composition would wedge in Deleting forever. Mirror the
	// Observe recovery: within the grace period the uninstall may still be legitimately in flight (wait
	// and retry); past it, roll back to clear the lock, then re-drive the uninstall cleanly below.
	if rel.Status == helmconfig.StatusUninstalling {
		stuckFor := time.Since(operationClock(rel))                        // #497: the uninstall's start, not the deploy
		orphan, why := orphanedOperation(ctx, mg, rel, podLookupFrom(dyn)) // #461, as in Observe
		if orphan {
			log.Info("Orphaned helm uninstall: the controller that started it is gone (a deleted pod, or an earlier process of this pod; see reason); clearing it now instead of waiting out the grace.",
				"stuckFor", stuckFor.String(), "reason", why)
		}
		// #497: a lock left by an uninstall whose call RETURNED (with an error) is not in flight.
		returned, rwhy := returnedOperation(mg, rel, "uninstall")
		if returned {
			log.Info("Stuck uninstall was left by a call that already returned; clearing it now instead of waiting out the grace.",
				"stuckFor", stuckFor.String(), "reason", rwhy)
		}
		if stuckFor < pendingOperationGrace && !orphan && !returned {
			log.Debug("Release uninstall in progress; waiting for it to settle before re-driving delete.",
				"stuckFor", stuckFor.String(), "grace", pendingOperationGrace.String())
			return fmt.Errorf("waiting for an in-flight uninstall of release %s to settle (stuck for %s)",
				releaseName, stuckFor.Truncate(time.Second))
		}
		log.Debug("Release stuck in uninstalling past the grace period; rolling back to clear the lock before re-driving the uninstall.",
			"stuckFor", stuckFor.String(), "grace", pendingOperationGrace.String())
		priorRecord := priorHelmOperationRecord(mg)
		if mg, err = recordHelmOperation(ctx, mg, "rollback", time.Now(), updateOpts, log); err != nil {
			return err
		}
		_, rerr := helmPhase(log, "rollback", releaseName, func() (*helmconfig.Release, error) {
			op, err := hc.Rollback(ctx, releaseName, rollbackConfig(rel.Revision))
			h.audit.Record(ctx, auditrec.FromOperation(auditrec.ActionRollback, op, childrenLeft(releaseOf(op), err)), mg)
			h.reportLeftOut(mg, "Delete", releaseName, op, log)
			return releaseOf(op), err
		})
		mg = settleHelmOperationRecord(ctx, mg, priorRecord, rerr, updateOpts, log) // #461, #520
		if rerr != nil {
			return fmt.Errorf("clearing stuck uninstall of release %s before delete: %w", releaseName, rerr)
		}
	}

	// Ordered teardown (#108). helm deletes unknown kinds LAST ("unknown kind is last", helm's
	// kind_sorter.go), so a plain uninstall removes the credential Secret at position 32 of
	// UninstallOrder BEFORE the custom resources that need those credentials to delete their remote
	// state — stranding them with held finalizers and no parent left to repair them. Drain the
	// finalizer-bearing children first, while their dependencies still exist.
	pending, reads := h.drainFinalizerBoundChildren(ctx, dyn, mg)
	if len(pending) > 0 {
		waited := drainedFor(pending, time.Now())
		if waited < childTeardownGrace {
			// Requeue: the composition keeps its finalizer and Delete is re-invoked. This is a
			// bounded version of the hot loop these children are already stuck in today.
			log.Debug("Waiting for managed children to finalize before uninstalling.",
				"pending", len(pending), "children", pendingIDs(pending),
				"waited", waited.String(), "grace", childTeardownGrace.String())
			return waitingForChildrenErr(pending, waited)
		}
		// Past the grace the child cannot finalize on its own (remote already gone, credentials
		// revoked, provider down). Proceed rather than hold the composition's deletion open forever —
		// but say so, because the remote state is now being abandoned rather than cleaned up.
		log.Info("Managed children did not finalize within the grace period; uninstalling anyway — their remote state may be left behind",
			"pending", len(pending), "children", pendingIDs(pending), "grace", childTeardownGrace.String())
		h.eventRecorder.Event(mg, event.Warning(reasonChildTeardownAbandoned, "Delete", fmt.Errorf(
			"%d managed child(ren) did not finalize within %s (%s); uninstalling anyway, their external resources may be orphaned",
			len(pending), childTeardownGrace, pendingIDs(pending))))
	}

	// #576: record the release's hook Jobs BEFORE the uninstall, which erases the record they come
	// from. Merged with any still pending from an earlier attempt.
	hookJobs, err := recordedHookJobs(rel)
	if err != nil {
		return fmt.Errorf("reading the release's hook Jobs: %w", err)
	}
	if len(hookJobs) > 0 {
		pending, perr := pendingHookJobs(mg)
		if perr != nil {
			return perr
		}
		setPendingHookJobs(mg, append(pending, hookJobs...))
		updated, uerr := tools.Update(ctx, mg, updateOpts)
		if uerr != nil {
			return fmt.Errorf("recording the release's hook Jobs before uninstalling: %w", uerr)
		}
		mg = updated
	}

	// #410: the uninstall runs pre/post-delete hooks too; say so before it starts.
	if mg, err = recordHelmOperation(ctx, mg, "uninstall", time.Now(), updateOpts, log); err != nil {
		return err
	}

	helmMetrics := metrics.NewHelmMetrics(ctx)
	uninstalled := false // helm found the release and deleted its objects
	err = helmPhaseErr(log, "uninstall", releaseName, func() error {
		return helmMetrics.TimedUninstall(func() error {
			op, err := hc.Uninstall(ctx, releaseName, &helmconfig.UninstallConfig{
				IgnoreNotFound: true,
				Timeout:        helmOperationTimeout,
			})
			uninstalled = releaseOf(op) != nil
			// An uninstall leaves no release, so no child is counted unchanged (-1).
			// #1016: with the uids this pass read, and without the children it found already gone.
			audited, alreadyGone := reads.correct(op)
			h.audit.Record(ctx, auditrec.FromOperation(auditrec.ActionUninstall, audited, -1), mg)
			h.audit.CountExcluded(ctx, auditrec.ActionUninstall, auditrec.ExcludedAlreadyGone, alreadyGone)
			return err
		})
	})
	markWrote(ctx, writeHelmUninstall) // the uninstall ran, which writes, whether or not it then failed
	if err != nil {
		// #497: the call RETURNED; whatever lock helm left (uninstalling) is not in flight. Say so in
		// the record, so the next Delete clears it at once instead of waiting the pending grace. A
		// failed write only costs that wait: the grace path still recovers.
		markHelmOperationReturned(mg, time.Now())
		if updated, werr := updateStatus(ctx, mg, updateOpts); werr != nil {
			log.Debug("Could not record that the failed uninstall returned; the next Delete waits the pending grace", "error", werr.Error())
		} else if updated != nil {
			mg = updated
		}
		return fmt.Errorf("uninstalling helm chart: %w", err)
	}

	rel, err = hc.GetRelease(ctx, releaseName, &helmconfig.GetConfig{})
	if err != nil {
		return fmt.Errorf("finding helm release: %w", err)
	}
	if rel != nil {
		return fmt.Errorf("composition not deleted, release %s still exists", releaseName)
	}
	if !uninstalled {
		// Helm found no release and reports success (IgnoreNotFound). It was there at the top of this pass:
		// the deletion of the namespace took it in between, and helm deleted nothing.
		children, err := recordedChildren(mg)
		if err != nil {
			return err
		}
		stay, err := h.teardownWithoutRelease(ctx, mg, dyn, hc, releaseName, children, log)
		if err != nil || stay {
			return err
		}
	}

	return h.finishTeardown(ctx, mg, dyn, pkg, updateOpts, log)
}

// locateForTeardown is Delete's read of the composition's definition: Locate, not Get (#402),
// because Delete never fetches the chart and so must not need the chart's credentials (with Get, a
// composition whose passwordRef Secret was gone could never finish deleting). The definition is
// still read, and a failure to read it is returned, never defaulted: pkg.DefinitionVersion decides
// isVersionMigrationHandover, and guessing it would either uninstall a release a version migration
// still shares or orphan one. Delete calls it only once it knows there is something to tear down
// (#419).
func (h *handler) locateForTeardown(log logging.Logger, mg *unstructured.Unstructured) (*archive.Info, error) {
	pkg, err := h.packageInfoGetter.WithLogger(log).Locate(mg)
	if err != nil {
		return nil, fmt.Errorf("getting package info: %w", err)
	}
	return pkg, nil
}

// finishTeardown is everything after the release is gone: the release's recorded hook Jobs (#576),
// then the derived RBAC (#402), then the composition's own record. The hook Jobs go FIRST because
// deleting them uses the derived grants (hook objects are granted since #311), which the RBAC step
// releases. A hook Job that could not be deleted stays recorded and fails the pass, so Delete is
// retried and finishes here even though the release no longer exists.
func (h *handler) finishTeardown(ctx context.Context, mg *unstructured.Unstructured, dyn dynamic.Interface, pkg *archive.Info, updateOpts tools.UpdateOptions, log logging.Logger) error {
	pending, err := pendingHookJobs(mg)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		deleted, remaining, derr := deleteHookJobs(ctx, dyn, pending)
		setPendingHookJobs(mg, remaining)
		if derr != nil {
			if _, uerr := tools.Update(ctx, mg, updateOpts); uerr != nil {
				return fmt.Errorf("%w (and recording the %d hook Jobs still to delete failed: %v)", derr, len(remaining), uerr)
			}
			return fmt.Errorf("deleting the release's hook Jobs (%d of %d remain, retried on the next pass): %w", len(remaining), len(pending), derr)
		}
		log.Debug("Deleted the release's hook Jobs", "deleted", deleted, "recorded", len(pending))
	}
	helmMetrics := metrics.NewHelmMetrics(ctx)

	log.Debug("Uninstalling RBAC", "package", pkg.URL)

	// #402: release the derived RBAC by the owner recorded on it, which needs no chart. Regenerating it
	// from the chart (chart-inspector, which reads the passwordRef Secret too) is the fallback for RBAC
	// written before owners were recorded; a composition labelled on any apply since is never wedged by
	// an unreadable chart here.
	rbInstaller := rbac.NewRBACInstaller(h.audit.RoleClient(dyn, mg))
	if h.rbacPrune.Computes() { // #814: a departing owner also drops its provenance and the rules only it claimed
		if gvr, gerr := h.pluralizer.GVKtoGVR(mg.GroupVersionKind()); gerr == nil {
			rbInstaller.Prune = h.pruneConfig(ctx, mg, pkg, dyn, "", rbac.CompositionRef(gvr.Group, gvr.Resource, mg.GetNamespace(), mg.GetName()))
		}
	}
	var released int
	err = helmMetrics.TimedRBAC(func() error {
		var rerr error
		released, rerr = rbInstaller.UninstallOwned(ctx, mg.GetUID())
		return rerr
	})
	if err != nil {
		return fmt.Errorf("releasing rbac owned by %s/%s: %w", mg.GetNamespace(), mg.GetName(), err)
	}
	if released == 0 {
		if err := h.uninstallRegeneratedRBAC(ctx, mg, pkg, rbInstaller, helmMetrics); err != nil {
			return err
		}
	} else {
		log.Debug("Released derived RBAC by recorded owner", "objects", released)
	}

	h.eventRecorder.Event(mg, event.Normal(reasonDeleted, "Delete", fmt.Sprintf("Deleted composition: %s", mg.GetName())))
	log.Debug("Composition package removed.", "package", pkg.URL)
	h.fields.forget(mg.GetUID())
	meta.RemoveAnnotations(mg, compositionMeta.AnnotationKeyReconciliationGracefullyPausedTime)
	notePassAnnotation(ctx, mg, compositionMeta.AnnotationKeyReconciliationGracefullyPausedTime) // #843

	_, err = tools.Update(ctx, mg, updateOpts)
	if err != nil {
		return fmt.Errorf("updating cr with values: %w", err)
	}

	return nil
}

// applyDerivedRBAC derives this composition's RBAC from its chart (via chart-inspector) and applies
// it. Applying also RE-SUBJECTS the generated bindings to the controller's CURRENT ServiceAccount,
// which is the part that is easy to miss and the reason this is called before any helm operation.
//
// The generated objects are RELEASE-scoped (`<release>-krateo-rbac`, stable across versions), while
// the ServiceAccount is {resource}-{apiVersion}-scoped and is REPLACED on every chart bump. Nothing
// else repoints the binding, so between a bump and the next successful apply the composition holds a
// binding naming a ServiceAccount that no longer exists — RBAC is name-based, so it resolves against
// nothing and the controller silently runs on the static baseline alone (core-provider#166).
func (h *handler) applyDerivedRBAC(ctx context.Context, mg *unstructured.Unstructured, pkg *archive.Info, dyn dynamic.Interface, releaseName string) (written int, err error) {
	return h.applyDerivedRBACWith(ctx, mg, pkg, dyn, releaseName, nil)
}

// applyDerivedRBACWith is applyDerivedRBAC, and with a non-nil use it skips the chart-inspector call
// when nothing that determines its answer has changed since the last successful one (#697; see
// derivedrbaccache.go). The cached rules are then APPLIED exactly as a fresh answer would be, so a
// deleted or edited grant is restored on that pass too.
func (h *handler) applyDerivedRBACWith(ctx context.Context, mg *unstructured.Unstructured, pkg *archive.Info, dyn dynamic.Interface, releaseName string, use *rbacCacheUse) (written int, err error) {
	compositionGVR, err := h.pluralizer.GVKtoGVR(mg.GroupVersionKind())
	if err != nil {
		return 0, fmt.Errorf("converting GVK to GVR: %w", err)
	}

	var (
		key       derivedRBACKey
		cacheable bool
		generated *rbac.RBAC
		reason    string
	)
	cached := use != nil && h.derivedRBAC.enabled()
	if cached {
		key, reason = h.derivedRBACKeyFor(ctx, mg, pkg, releaseName, use.revision)
		cacheable = reason == ""
	}
	if cacheable {
		if rules, hit := h.derivedRBAC.lookup(mg.GetUID(), key); hit {
			generated = rules
			reason = rbacDecisionSkipped
			xcontext.Logger(ctx).Debug("Derived RBAC unchanged since the last chart-inspector answer; re-applying it without asking chart-inspector",
				"key", key.String())
			markChartRenderable(ctx, mg)
		} else {
			reason = rbacDecisionKeyChanged
		}
	}
	if cached {
		metrics.FromContext(ctx).IncRBACGenerationDecision(ctx, reason)
	}
	if generated == nil {
		var served *string
		generated, err = h.generateDerivedRBAC(ctx, mg, pkg, releaseName, compositionGVR, func(v string) {
			served = &v
			h.derivedRBAC.observeVersion(v)
		})
		if err != nil {
			// A changed key's answer failed: whatever was kept belongs to a key that no longer holds.
			h.derivedRBAC.forget(mg.GetUID())
			return 0, err
		}
		if cacheable {
			// Keyed by the version that ANSWERED, not the one read before asking.
			if served != nil {
				key.InspectorVersion = *served
			}
			h.derivedRBAC.store(mg.GetUID(), key, generated)
		}
	}

	rbInstaller := rbac.NewRBACInstaller(h.audit.RoleClient(dyn, mg))
	if h.rbacPrune.Computes() {
		// #814: the apply paths write provenance in mode on (union-only: the claim grows, nothing is removed
		// here); the prune itself is Observe's, behind its gates.
		rbInstaller.Prune = h.pruneConfig(ctx, mg, pkg, dyn, releaseName,
			rbac.CompositionRef(compositionGVR.Group, compositionGVR.Resource, mg.GetNamespace(), mg.GetName()))
		if use != nil {
			use.computed = generated.DeepCopy()
		}
	}
	var report rbac.ApplyReport
	applyErr := metrics.NewHelmMetrics(ctx).TimedRBAC(func() error {
		var err error
		report, err = rbInstaller.ApplyRBAC(ctx, generated)
		return err
	})
	// #357: RBAC into a terminating namespace was skipped, not failed. Say so on the CR.
	setRBACCompleteCondition(ctx, mg, rbacCompleteCondition(true, report, applyErr))
	if len(report.SkippedTerminating) > 0 {
		xcontext.Logger(ctx).Info("Skipped RBAC into namespaces being deleted",
			"skipped", describeSkipped(report.SkippedTerminating))
	}
	// Written is reported on the error path too: an apply can write some objects and then fail.
	if applyErr != nil {
		return report.Written, &rbacApplyFailed{err: applyErr}
	}
	return report.Written, nil
}

// generateDerivedRBAC asks chart-inspector for the composition's derived RBAC and builds the objects.
// Its failure handling (ChartRenderable, RBACComplete, the wrapped error) is what applyDerivedRBAC
// always did; it is unchanged by #697.
func (h *handler) generateDerivedRBAC(ctx context.Context, mg *unstructured.Unstructured, pkg *archive.Info, releaseName string, compositionGVR schema.GroupVersionResource, onVersion func(string)) (*rbac.RBAC, error) {
	chartInspector := chartinspector.NewChartInspector(h.chartInspectorUrl)
	chartInspector.WithVersionObserver(onVersion)
	rbgen := metrics.WrapRBACGen(rbacgen.NewRBACGen(h.saName, h.saNamespace, &chartInspector))
	generated, err := rbgen.
		WithBaseName(releaseName).
		Generate(ctx, rbacgen.Parameters{
			CompositionName:                mg.GetName(),
			CompositionNamespace:           mg.GetNamespace(),
			CompositionGVR:                 compositionGVR,
			CompositionDefinitionName:      pkg.CompositionDefinitionInfo.Name,
			CompositionDefinitionNamespace: pkg.CompositionDefinitionInfo.Namespace,
			CompositionDefintionGVR:        pkg.CompositionDefinitionInfo.GVR,
			// core-provider#846: chart-inspector renders the definition's chart, pinned or not.
			RequireChartDigest: pkg.ChartDigest != "" || pkg.DefinitionChartDigest != "",
		})
	if err != nil {
		// #265. Name whose fault this is. A blueprint referencing a kind the cluster does not serve
		// is a 422 and resolves itself once the CRD exists; chart-inspector failing is a 5xx and is
		// not the blueprint's problem. Both used to arrive folded into Synced's message as an
		// indistinguishable 500. Best-effort: the condition is a report, so failing to write it
		// must not replace the real error with a reporting error.
		reason, message := chartRenderableFailure(err)
		if cerr := setChartRenderableCondition(mg, reason, message); cerr != nil {
			xcontext.Logger(ctx).Info("setting ChartRenderable condition", "error", cerr.Error())
		}
		setRefusedValues(mg, err)
		noteChartRefused(ctx, mg, reason, err)
		// #577: an unreachable chart-inspector leaves RBACComplete as last assessed here. Inside the
		// grace that stands (the grants applied then are still in place); once it ends,
		// failObserveOnDerivedRBAC records this same NotEvaluated, so after the grace nothing differs
		// from before #577.
		if !chartinspector.IsNoAssessment(err) {
			setRBACCompleteCondition(ctx, mg, rbacCompleteCondition(false, rbac.ApplyReport{}, nil))
		}
		return nil, fmt.Errorf("generating RBAC using chart-inspector: %w", err)
	}
	markChartRenderable(ctx, mg)
	// #402: record this composition as an owner of every derived object, so its Delete can release
	// them without the chart.
	generated.SetOwner(mg.GetUID())
	return generated, nil
}

// isVersionMigrationHandover reports whether this composition CR is being deleted as part of a
// chart-version bump (its GVK changing v<old> -> v<new>) rather than a genuine removal, in which
// case the helm release must survive for the new-version controller to upgrade in place.
//
// It compares this CR's own version — taken from its apiVersion (mg.GroupVersionKind().Version,
// e.g. "v0-1-7"), which is ALWAYS present and independent of any label — against the owning
// CompositionDefinition's current chart version. That version is pkg.DefinitionVersion (#461: not
// pkg.Version, which for an older version's controller is its OWN chart): the getter resolves
// the owning CD (via the definition-ref labels when present, else a robust namespace search that
// tolerates label skew) and reads its spec.chart.version, so this check does NOT depend on the
// krateo.io/composition-definition-* / composition-version labels being present. Normalizing the
// CD's semver ("0.1.8" -> "v0-1-8") and comparing:
//   - CD version == this CR's version: no migration -> NOT a handover (uninstall).
//   - CD version != this CR's version: the definition already advanced to the new version while
//     this old-version CR is pruned -> handover (skip uninstall).
//
// # Where this CR's "own version" comes from, and why not the apiVersion (#168)
//
// The delivered apiVersion is NOT this CR's origin. core-provider re-points the composition CRD to
// serve a single version, so after a bump an object written at v1-8-70 reads back as v1-8-71 —
// and when that re-point lands before the old-version controller has processed the Delete, the
// comparison below degenerates to cdVersion == crVersion and the DESTRUCTIVE branch runs on what
// was only a version bump. Both outcomes were observed on krateo-057: `frontend` 1.8.1 -> 1.8.2
// won the race and was handed over correctly; `portal` 1.8.70 -> 1.8.71 lost it and the release
// was uninstalled. An earlier revision of this comment claimed the detection was "race-free". It
// was not: it was race-DEPENDENT, and silent when it lost, which is why it looked correct for so
// long.
//
// So the origin is read from the krateo.io/composition-origin-version annotation, stamped once at
// first reconcile and never rewritten. krateo.io/composition-version cannot serve this purpose —
// the version MutatingAdmissionPolicy re-stamps it on every write, by design.
//
// Objects that predate the stamp fall back to the delivered apiVersion, i.e. to the old
// race-dependent behaviour, because the alternative — treating "no annotation" as a handover —
// would leak a release on every genuine deletion of an un-stamped composition. The fallback is
// narrow: Create and Update stamp the annotation, so a parent-rendered object keeps the old
// behaviour only until its next reconcile. (It is NOT self-closing in general, as an earlier
// version of this comment claimed: the runtime routes to Update only when Observe reports drift,
// so a composition sitting at steady state is never stamped at all.)
//
// # Why a standalone composition returns early (#199)
//
// The stamp is write-once while the CD's chart version keeps moving, so on a long-lived object the
// comparison below eventually reads "different" permanently and skips EVERY genuine uninstall,
// orphaning the release and all its children. That staleness can only build up where nothing
// recreates the object, which is exactly where a handover is impossible — so the fix is not a
// cleverer version comparison but declining to make one. See compositionMeta.IsParentRendered.
//
// Three shapes were tried and rejected before this one, each fixing one case by breaking the
// other: cd != origin leaks on a long-lived standalone object; cd != delivered restores the
// destructive uninstall; and making the stamp track the last reconcile instead of the first
// reintroduces the race, because the new-version controller can advance it before the old
// controller processes the Delete. No arrangement of origin/delivered/cd satisfies both
// requirements at once — a frozen value cannot pass a steady-state equality test, and a moving one
// cannot be trusted during the window where it moves.
//
// Fail-safe in the other direction too: a failed install that never stamped the
// composition-definition-* labels does not bail to "uninstall" — the owning CD is still resolved
// from the package info, so a version bump is still detected. When the owning CD genuinely cannot
// be resolved the package getter fails UPSTREAM (Delete returns an error and is retried) rather
// than reaching this check.
func isVersionMigrationHandover(mg *unstructured.Unstructured, pkg *archive.Info) bool {
	if pkg == nil || pkg.DefinitionVersion == "" {
		return false
	}
	// A handover requires something to hand over TO, and only a parent-rendered composition has
	// one: its parent re-renders at the new GVK, so helm deletes this object and creates the
	// replacement. A standalone composition is never deleted by a bump — the CRD is re-pointed
	// underneath the object it already has — so every delete it receives is a real teardown and
	// must uninstall (#199). See compositionMeta.IsParentRendered for the evidence.
	//
	// This is also what keeps the origin stamp honest. The stamp is written once and never moves,
	// while the CD's chart version keeps advancing, so on a long-lived object the comparison below
	// eventually reads "different" forever and would skip every genuine uninstall. That staleness
	// can only accumulate on a standalone object, because a parent-rendered one is recreated at
	// each bump and re-stamped at Create. Returning early here means the stale value is never the
	// value consulted.
	if !compositionMeta.IsParentRendered(mg) {
		return false
	}
	// The origin stamp when present; the delivered apiVersion only as a fallback for objects
	// written before the stamp existed.
	crVersion := compositionMeta.GetOriginVersion(mg)
	if crVersion == "" {
		crVersion = mg.GroupVersionKind().Version
	}
	if crVersion == "" {
		return false
	}

	// Is the stamp still TRUE of this object? (#199 residual.)
	//
	// A second question, not a second opinion on the first. IsParentRendered above asks whether
	// there is anything to hand over TO — a structural fact about who renders this object. This
	// asks whether the stamp we are about to compare still describes it.
	//
	// The claim the early return rests on is that a parent-rendered composition is RECREATED at
	// each bump and re-stamped at Create, so its stamp cannot go stale. That holds for a bump
	// delivered by its parent. It does not hold for one delivered OUT OF BAND, past the umbrella's
	// pin: then core-provider re-points the CRD under the object it already has, exactly as it
	// does for a standalone composition, and the write-once stamp freezes while the served version
	// walks away from it. IsParentRendered still says true, the stale stamp is consulted after
	// all, and a genuine delete reads as a migration and skips the uninstall — the #199 defect in
	// the one population #199 exempted.
	//
	// krateo.io/composition-version answers it directly and is the only field that can: the
	// version MutatingAdmissionPolicy re-stamps it on EVERY write, which is what makes it useless
	// as an origin (see AnnotationKeyOriginVersion) and exactly right as a freshness probe. Equal
	// to the stamp means the object has not been re-pointed since it was stamped. Different means
	// it has, and the stamp no longer describes it.
	//
	// Absent means the policy did not run — an old object, or a cluster without it. Then there is
	// no freshness evidence either way, and the guard yields rather than inventing a verdict: the
	// behaviour is exactly what it was before this check existed.
	if served := mg.GetLabels()[compositionMeta.CompositionVersionLabel]; served != "" && served != crVersion {
		return false
	}
	// Normalize the owning CD's semver chart version ("0.1.8", "1.0.0-RC1") to the CR's version form
	// ("v0-1-8", "v1-0-0-rc1"): the version the CRD serves for it, which is what crVersion is (#591).
	// The definition's CURRENT chart version, not the chart this controller renders (#461: an older
	// version's controller renders its own version's chart, and comparing that would read every
	// migration as a genuine delete).
	cdVersion := versionname.ForChart(pkg.DefinitionVersion)
	return cdVersion != crVersion
}

// definitionMoved reports whether mg's definition is at another version than the one mg was created at.
// It is isVersionMigrationHandover without the question whether the origin stamp is still current: in the
// upgrade that moves the definition, the new version's controller may take over a composition that is
// already being deleted, and its first write makes the stamp look stale. While the parent's release is
// unfinished, that must not read as a plain deletion: the parent may still be rolled back to a revision
// that has the composition.
func definitionMoved(mg *unstructured.Unstructured, pkg *archive.Info) bool {
	if pkg == nil || pkg.DefinitionVersion == "" || !asksParent(mg) {
		return false
	}
	return versionname.ForChart(pkg.DefinitionVersion) != ownVersion(mg)
}

// isIncompleteHelmOperation reports whether a release status indicates a helm operation that is
// either in flight or died mid-flight — helm labels both the same and never re-labels a crash. These
// are the statuses the stuck-operation recovery watches: a pending install/upgrade/rollback, or an
// uninstall that never completed (StatusUninstalling). Past the grace period the recovery rolls the
// release back to clear the stale lock, since helm refuses to operate on a release wedged in any of
// these states. StatusUninstalling is included so a Delete that died after helm began the uninstall
// (leaving the release locked in `uninstalling`) can self-recover instead of wedging forever.
func isIncompleteHelmOperation(status helmconfig.Status) bool {
	switch status {
	case helmconfig.StatusPendingInstall,
		helmconfig.StatusPendingUpgrade,
		helmconfig.StatusPendingRollback,
		helmconfig.StatusUninstalling:
		return true
	default:
		return false
	}
}

func (h *handler) getHelmLogger(verbose bool) func(format string, v ...interface{}) {
	if verbose {
		return func(format string, v ...interface{}) {
			slog.Debug(checkedcharts.HelmLine(format, v...))
		}
	}
	return func(format string, v ...interface{}) {}
}

// withGracefulPausePending adds Synced=False/GracefulPausePending when krateo.io/gracefully-paused is
// "true" and the pause has not engaged (no valid gracefully-paused-time yet) (#381). Not on an error,
// which the runtime reports itself; not on a deleting object, which Delete owns; and not once engaged,
// where Observe returns the paused conditions. The runtime keeps a handler-returned Synced on every
// path, including up-to-date, so this survives the converged case it exists for.
func withGracefulPausePending(mg *unstructured.Unstructured, obs controller.ExternalObservation, err error) (controller.ExternalObservation, error) {
	if err != nil || mg.GetDeletionTimestamp() != nil || !compositionMeta.IsGracefullyPaused(mg) {
		return obs, err
	}
	if _, engaged := compositionMeta.GetGracefullyPausedTime(mg); engaged {
		return obs, err
	}
	obs.Conditions = append(obs.Conditions, conditionreason.SyncedGracefulPausePending.WithMessage(syncedGracefulPausePendingMessage))
	return obs, err
}

// failedIntendedDeletions is how many objects the render asked to delete that were neither deleted
// nor kept (helm.sh/resource-policy: keep, reported by plumbing v1.35.0 as KeptDeletions) nor already
// gone (GoneDeletions, plumbing v1.152.0, #1083): deletions that FAILED, so a child that should be
// gone is still alive (#304). It counts the omitted tails too, so a truncated list cannot hide a
// shortfall.
func failedIntendedDeletions(res *helmconfig.ReconcileResult) int {
	if res == nil {
		return 0
	}
	intended := len(res.IntendedDeletions) + res.IntendedDeletionsOmitted
	kept := len(res.KeptDeletions) + res.KeptDeletionsOmitted
	gone := len(res.GoneDeletions) + res.GoneDeletionsOmitted
	if short := intended - res.Deleted - kept - gone; short > 0 {
		return short
	}
	return 0
}

// uninstallRegeneratedRBAC is the pre-#402 teardown: regenerate this composition's RBAC from the
// chart and delete it by name. Only for RBAC that records no owner (written before #402); it needs
// the chart, so it fails while the chart is unreadable.
func (h *handler) uninstallRegeneratedRBAC(ctx context.Context, mg *unstructured.Unstructured, pkg *archive.Info, rbInstaller *rbac.RBACInstaller, helmMetrics *metrics.HelmMetrics) error {
	compositionGVR, err := h.pluralizer.GVKtoGVR(mg.GroupVersionKind())
	if err != nil {
		return fmt.Errorf("converting GVK to GVR: %w", err)
	}
	chartInspector := chartinspector.NewChartInspector(h.chartInspectorUrl)
	rbgen := metrics.WrapRBACGen(rbacgen.NewRBACGen(h.saName, h.saNamespace, &chartInspector))

	generated, err := rbgen.
		WithBaseName(compositionMeta.GetReleaseName(mg)).
		Generate(ctx, rbacgen.Parameters{
			CompositionName:                mg.GetName(),
			CompositionNamespace:           mg.GetNamespace(),
			CompositionGVR:                 compositionGVR,
			CompositionDefinitionName:      pkg.CompositionDefinitionInfo.Name,
			CompositionDefinitionNamespace: pkg.CompositionDefinitionInfo.Namespace,
			CompositionDefintionGVR:        pkg.CompositionDefinitionInfo.GVR,
		})
	if err != nil {
		return fmt.Errorf("generating RBAC for composition %s/%s: %w",
			mg.GetNamespace(), mg.GetName(), err)
	}
	err = helmMetrics.TimedRBAC(func() error {
		return rbInstaller.UninstallRBAC(ctx, generated)
	})
	if err != nil {
		return fmt.Errorf("uninstalling rbac: %w", err)
	}
	return nil
}

// withPassContext is what every entry point the runtime dispatches to puts in its ctx first:
//   - this controller's metrics view, so every timer below it (helm, RBAC, chart-inspector) records
//     with krateo.composition.gvr rather than as the process;
//   - this binary's build stamp (#669), so every status write below it, whichever helper makes it,
//     goes out through updateStatus with status.writtenBy naming this binary.
func (h *handler) withPassContext(ctx context.Context) context.Context {
	return writtenby.NewContext(metrics.NewContext(ctx, h.metrics), h.writtenBy)
}

// syncedGracefulPausePendingMessage is Synced=False/GracefulPausePending's message (#381).
const syncedGracefulPausePendingMessage = "krateo.io/gracefully-paused is set but not yet in effect: it takes effect after the next " +
	"change to this composition is applied, and that change IS applied. Use krateo.io/paused to " +
	"stop reconciliation now."
