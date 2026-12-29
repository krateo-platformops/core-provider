package compositiondefinitions

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	"github.com/krateo-platformops/plumbing/labels"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// The RBAC granter, SHADOW mode (#812 stage 2, PR 2).
//
// Design: core-provider, not each composition-dynamic-controller (cdc), will create a composition's
// <release>-krateo-rbac roles and bindings, from chart-inspector's output. This is the first step: it
// computes what that grant WOULD be and compares it with what each cdc has self-granted, and writes
// NOTHING (no Role, binding, marker annotation or Lease). The comparison is the measurement the design
// asked for before any write: it is the adoption plan, and it counts the clamp refusals.
//
// THE WATCH. One metadata-only watch per generated Kind and version, started the first time a deployed,
// local definition of that Kind is seen. It is the same PartialObjectMetadata source the apiRef Roles
// reconciler and the scale-to-zero wake watch use. The manager's cache keys metadata informers by GVK
// (controller-runtime pkg/cache/internal/informers.go: tracker.Metadata is a map[GroupVersionKind]),
// so a third source on a Kind that already has one adds no watch to the apiserver; and the composition
// read below is a cached metadata Get on that same informer, so it starts no new cache either. (Read
// from the library, and asserted against a real apiserver by the envtest.)
//
// THE TRIGGER carries no values. The queue key is the composition's identity (GVK, namespace, name);
// chart-inspector itself reads the composition and renders its values, so nothing a cdc could shape
// reaches the granter.
//
// REMOTE TARGETS ARE SKIPPED (Diego, 2026-12-05): they keep the cdc self-grant behind a per-target
// switch. A remote definition starts no watch and a composition attributed to one is counted
// skipped_remote and costs no chart-inspector call.

// grantRequest is the queue key. It is a typed request because a plain reconcile.Request cannot say
// which Kind the object is.
type grantRequest struct {
	GVK       schema.GroupVersionKind
	Namespace string
	Name      string
	// RevokeUID is set only by a composition's delete event, and only in write mode: the UID of the
	// composition that went. GVR is then the resource it lived under, for the live read that confirms it
	// is gone. A request with RevokeUID reads no composition and renders nothing.
	RevokeUID types.UID
	GVR       schema.GroupVersionResource
	// DefinitionName is set only by the form of the request that names a DEFINITION (#989): the pass starts the
	// watch on the definition's Kind, wakes the compositions that found no definition, and re-subjects them when its
	// controller's ServiceAccount moved. GVK, Namespace and Name are then empty; DefinitionNamespace is the
	// definition's. The definition's event handler only builds this request: it runs inside Controller.Start's
	// wait for the handler to see its initial events, and Controller.Watch needs the lock Start holds there, so a
	// handler that starts a watch stalls Start until its cache-sync timeout when a deployed definition already exists.
	DefinitionNamespace string
	DefinitionName      string
}

const (
	// rbacGranterWorkers bounds the renders in flight: a restart would otherwise render every
	// composition at once (design section 8: 2 to 4 workers).
	rbacGranterWorkers = 2
	// rbacGranterResync is how often a composition is looked at again with nothing having changed.
	rbacGranterResync = 30 * time.Minute
	// rbacGranterLiveAbsentRetry is the look-again delay when the live objects do not exist yet: a
	// composition's cdc writes them after the composition is created, so the first look is early.
	rbacGranterLiveAbsentRetry = 5 * time.Minute
	rbacGranterUnreachable     = 30 * time.Second
)

// Results of one pass, the `result` label of the shadow metric and the `result` of the log line.
const (
	granterResultMatch              = "match"
	granterResultMissing            = "missing"
	granterResultExtra              = "extra"
	granterResultMissingExtra       = "missing_extra"
	granterResultSkippedRemote      = "skipped_remote"
	granterResultNoRelease          = "no_release_name"
	granterResultNoDefinition       = "no_definition"
	granterResultTerminating        = "terminating"
	granterResultInspectorDown      = "inspector_unreachable"
	granterResultInspectorRefused   = "inspector_refused"
	granterResultInspectorError     = "inspector_error"
	granterMeterScope               = "github.com/krateo-platformops/core-provider/rbacgranter"
	MetricRBACGranterWrite          = "core_provider_rbac_granter_write_total"
	MetricRBACGranterObjects        = "core_provider_rbac_granter_objects_written_total"
	MetricRBACGranterRevoke         = "core_provider_rbac_granter_revoke_total"
	MetricRBACGranterShadow         = "core_provider_rbac_granter_shadow_total"
	MetricRBACGranterClamp          = "core_provider_rbac_granter_clamp_total"
	MetricRBACGranterAtoms          = "core_provider_rbac_granter_shadow_atoms_total"
	MetricRBACGranterRenderDuration = "core_provider_rbac_granter_render_duration_seconds"
	MetricRBACGranterPrune          = "core_provider_rbac_granter_prune_total"
)

type granterMetrics struct {
	write   metric.Int64Counter
	objects metric.Int64Counter
	revoke  metric.Int64Counter
	shadow  metric.Int64Counter
	clamp   metric.Int64Counter
	atoms   metric.Int64Counter
	render  metric.Float64Histogram
	prune   metric.Int64Counter
}

func newGranterMetrics(mp metric.MeterProvider) (*granterMetrics, error) {
	m := mp.Meter(granterMeterScope)
	shadow, err := m.Int64Counter(MetricRBACGranterShadow,
		metric.WithDescription("Shadow passes of the RBAC granter by result: match, missing, extra, missing_extra, or why none was made (skipped_remote, no_release_name, no_definition, terminating, inspector_unreachable, inspector_refused, inspector_error)."))
	if err != nil {
		return nil, err
	}
	clamp, err := m.Int64Counter(MetricRBACGranterClamp,
		metric.WithDescription("The clamp's verdict on a shadow pass: allowed, excepted or refused."))
	if err != nil {
		return nil, err
	}
	atoms, err := m.Int64Counter(MetricRBACGranterAtoms,
		metric.WithDescription("Rule atoms (apiGroup, resource, verb) that differ between the grant the granter would write and the live roles, by class: missing_in_live or extra_in_live."))
	if err != nil {
		return nil, err
	}
	render, err := m.Float64Histogram(MetricRBACGranterRenderDuration,
		metric.WithDescription("Duration of the granter's chart-inspector call."), metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}
	write, err := m.Int64Counter(MetricRBACGranterWrite,
		metric.WithDescription("Write-mode passes of the RBAC granter by result: granted, refused, namespace_pending, error."))
	if err != nil {
		return nil, err
	}
	objects, err := m.Int64Counter(MetricRBACGranterObjects,
		metric.WithDescription("RBAC objects the granter persisted, by kind and verb (create, update, marker, release, delete)."))
	if err != nil {
		return nil, err
	}
	revoke, err := m.Int64Counter(MetricRBACGranterRevoke,
		metric.WithDescription("Revocations after a composition was deleted, by result: done, still_exists, error; and the objects skipped because they carried the owner key under a name the platform does not generate."))
	if err != nil {
		return nil, err
	}
	prune, err := m.Int64Counter(MetricRBACGranterPrune,
		metric.WithDescription("Stale derived-RBAC rules (#814) by result: removed (written), would_remove (report mode, nothing written), held (the reason says why nothing was removed) or released (a departing owner's object); the value is the number of rules, 1 per hold or release."))
	if err != nil {
		return nil, err
	}
	return &granterMetrics{write: write, objects: objects, revoke: revoke, shadow: shadow, clamp: clamp, atoms: atoms, render: render, prune: prune}, nil
}

// rbacGranterSkipNameValidation is nil in production; the envtests, which start several managers in one
// process, set it.
var rbacGranterSkipNameValidation *bool

// rbacGranterReconciler is the shadow granter.
type rbacGranterReconciler struct {
	kube       client.Client     // the manager's client: cached metadata composition reads, definitions
	dyn        dynamic.Interface // LIVE reads of the roles the cdc wrote: a cached read would start an informer
	cache      cache.Cache
	log        logging.Logger
	inspector  rbacgrant.Inspector
	exceptions rbacgrant.Exceptions
	mode       rbacgrant.Mode
	met        *granterMetrics
	// prune is #814's stale-rule removal (off, report, on); the zero value is off. Its own switch, beside
	// the mode, and it only has an effect in write mode.
	prune    rbacgrant.PruneMode
	liveness rbacgrant.Liveness
	audit    *auditrec.Recorder // records the writes, each caused by the composition; nil records nothing

	ctrl controller.TypedController[grantRequest]
	// subjects remembers the ServiceAccount last seen serving each Kind (write mode only).
	subjects sync.Map // schema.GroupVersionKind -> rbacv1.Subject
	// noDefinition holds the compositions whose last pass found no definition serving them (#989). A definition
	// event for their Kind enqueues them, instead of leaving them to the rbacGranterResync timer. It lives in
	// memory: a restart enqueues every composition again anyway. An entry for a composition that is deleted
	// meanwhile is taken out by that wake, whose pass finds the composition gone.
	noDefinition sync.Map // grantRequest -> struct{}
	// queue is the controller's work queue, captured by a source the controller starts (setupRBACGranter), so that
	// a pass can enqueue other compositions: the ones that waited for a definition, the ones of a re-subjected Kind.
	queueMu sync.RWMutex
	queue   workqueue.TypedRateLimitingInterface[grantRequest]
}

func (r *rbacGranterReconciler) setQueue(q workqueue.TypedRateLimitingInterface[grantRequest]) {
	r.queueMu.Lock()
	r.queue = q
	r.queueMu.Unlock()
}

// enqueue adds req to the work queue; an error means there is no queue (the controller has not started), which a
// pass reports so that the queue retries it.
func (r *rbacGranterReconciler) enqueue(req grantRequest) error {
	r.queueMu.RLock()
	q := r.queue
	r.queueMu.RUnlock()
	if q == nil {
		return errors.New("the rbac granter's work queue is not available yet")
	}
	q.Add(req)
	return nil
}

var (
	rolesGVR        = schema.GroupVersionResource{Group: rbacv1.GroupName, Version: "v1", Resource: "roles"}
	clusterRolesGVR = schema.GroupVersionResource{Group: rbacv1.GroupName, Version: "v1", Resource: "clusterroles"}
	cdGVR           = compositiondefinitionsv1alpha1.SchemeGroupVersion.WithResource("compositiondefinitions")
)

// writes is the single gate every write of the granter goes through. It is rbacgrant.Mode.Writes, an
// allow-list: only the write mode writes, so off and shadow cannot.
func (r *rbacGranterReconciler) writes() bool { return r.mode.Writes() }

// Reconcile computes and compares one composition. In shadow mode it never writes. In write mode it then
// writes the grant, behind r.writes().
func (r *rbacGranterReconciler) Reconcile(ctx context.Context, req grantRequest) (reconcile.Result, error) {
	if req.RevokeUID != "" {
		ctx = auditrec.WithScope(ctx, r.audit, audit.CauseRef{Group: req.GVR.Group, Version: req.GVR.Version, Resource: req.GVR.Resource,
			Namespace: req.Namespace, Name: req.Name, UID: string(req.RevokeUID)})
		return r.revokeFor(ctx, req)
	}
	if req.DefinitionName != "" {
		return r.reconcileDefinition(ctx, req)
	}
	comp := &metav1.PartialObjectMetadata{}
	comp.SetGroupVersionKind(req.GVK)
	if err := r.kube.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: req.Name}, comp); err != nil {
		// Gone: shadow mode revokes nothing.
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	log := r.log.WithValues("controller", "rbacgranter", "mode", string(r.mode), "gvk", req.GVK.String(),
		"composition", req.Namespace+"/"+req.Name)
	if comp.GetDeletionTimestamp() != nil {
		r.count(ctx, granterResultTerminating)
		return reconcile.Result{}, nil
	}

	cd, err := r.awaitDefinition(ctx, req, comp)
	if err != nil {
		return reconcile.Result{}, err
	}
	if cd == nil {
		r.count(ctx, granterResultNoDefinition)
		log.Info("rbac granter shadow: no definition serves this composition; nothing compared", "result", granterResultNoDefinition)
		return reconcile.Result{RequeueAfter: rbacGranterResync}, nil
	}
	log = log.WithValues("definition", cd.Namespace+"/"+cd.Name)
	if clusterkube.IsRemote(cd.Spec.Deploy) {
		r.count(ctx, granterResultSkippedRemote)
		log.Debug("rbac granter shadow: remote target keeps the cdc self-grant; skipped", "result", granterResultSkippedRemote)
		return reconcile.Result{}, nil
	}
	release := comp.GetLabels()[ReleaseNameLabel]
	if release == "" {
		// The adoption path (#303): the label is absent until the cdc persists it. Re-deriving it here
		// would be a guess about what the cdc resolves; the design has the cdc persist it.
		r.count(ctx, granterResultNoRelease)
		log.Info("rbac granter shadow: the composition has no release-name label yet; nothing compared", "result", granterResultNoRelease)
		return reconcile.Result{RequeueAfter: rbacGranterLiveAbsentRetry}, nil
	}

	ctx = auditrec.WithScope(ctx, r.audit, audit.CauseRef{Group: req.GVK.Group, Version: req.GVK.Version, Resource: cd.Status.Resource,
		Namespace: req.Namespace, Name: req.Name, UID: string(comp.GetUID()), Generation: comp.GetGeneration()})
	digest := rbacgrant.Digest(rbacgrant.DigestInputs{
		CompositionUID: string(comp.GetUID()), CompositionGeneration: comp.GetGeneration(), ReleaseName: release,
		DefinitionUID: string(cd.UID), DefinitionGeneration: cd.Generation,
		ChartURL: chartURL(cd), ChartVersion: chartVersion(cd), ChartDigest: chartDigest(cd),
	})
	params := rbacgrant.Parameters{
		CompositionName: req.Name, CompositionNamespace: req.Namespace,
		CompositionGroup: req.GVK.Group, CompositionVersion: req.GVK.Version, CompositionResource: cd.Status.Resource,
		CompositionDefinitionName: cd.Name, CompositionDefinitionNamespace: cd.Namespace,
		CompositionDefinitionGroup: cdGVR.Group, CompositionDefinitionVersion: cdGVR.Version, CompositionDefinitionResource: cdGVR.Resource,
		ReleaseName: release,
	}
	start := time.Now()
	resources, err := r.inspector.Resources(ctx, params)
	r.met.render.Record(ctx, time.Since(start).Seconds())
	if err != nil {
		return r.inspectorFailure(ctx, log, err, comp, release, digest)
	}
	want := rbacgrant.Compute(resources)
	// What the approved exceptions of this release add (#942): escalate on the named roles, nothing else. It
	// is kept apart from want: want is what the shared <release>-krateo-rbac objects hold (both writers claim
	// it, #814), the exception grant is written to objects only the granter writes.
	exc := r.exceptions.Grant(release, resources)
	verdict, refusals := rbacgrant.Clamp(want, release, r.exceptions)
	r.met.clamp.Add(ctx, 1, metric.WithAttributes(attribute.String("verdict", string(verdict))))

	live, err := r.readLive(ctx, release, comp.GetUID())
	if err != nil {
		return reconcile.Result{}, err
	}
	diff := rbacgrant.Compare(want, live)
	r.met.atoms.Add(ctx, int64(diff.Missing()), metric.WithAttributes(attribute.String("class", "missing_in_live")))
	r.met.atoms.Add(ctx, int64(diff.Extra()), metric.WithAttributes(attribute.String("class", "extra_in_live")))
	result := diff.Class()
	r.count(ctx, result)

	msg := "rbac granter shadow: compared the grant it would write with what the cdc wrote; nothing written"
	if r.writes() {
		msg = "rbac granter write: compared the grant it will write with what the cdc wrote"
	}
	log.Info(msg,
		"result", result, "clamp", string(verdict), "release", release, "digest", digest,
		"wouldGrantClusterRules", len(want.Cluster), "wouldGrantNamespaces", len(want.Namespaced),
		"missingInLive", diff.Missing(), "extraInLive", diff.Extra(),
		"missingSample", sample(diff, true), "extraSample", sample(diff, false),
		"liveAbsent", absentScopes(diff), "refusals", refusalStrings(refusals))

	if r.writes() {
		return r.writeGrant(ctx, log, cd, req.GVK, comp, release, want, exc, verdict, refusals, digest)
	}
	// Shadow: report what the exception objects would hold, and what they hold now. Nothing is written.
	if state, err := r.shadowExceptions(ctx, release, exc); err != nil {
		return reconcile.Result{}, err
	} else {
		log.Info("rbac granter shadow: the exception grant it would write to "+rbacgrant.ExceptionsObjectName(release),
			"exceptionsWouldGrantClusterRules", len(exc.Cluster), "exceptionsWouldGrantNamespaces", len(exc.Namespaced), "exceptionsLive", state)
	}
	if len(absentScopes(diff)) > 0 {
		return reconcile.Result{RequeueAfter: rbacGranterLiveAbsentRetry}, nil
	}
	return reconcile.Result{RequeueAfter: rbacGranterResync}, nil
}

func (r *rbacGranterReconciler) writer() *grantWriter {
	w := &grantWriter{dyn: auditrec.RoleClient(r.dyn), onWrite: func(ctx context.Context, kind, verb string) {
		r.met.objects.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", kind), attribute.String("verb", verb)))
	}}
	if r.prune.Computes() && r.writes() {
		w.prune = &granterPrune{mode: r.prune, liveness: r.liveness, outcome: func(ctx context.Context, result, reason string, n int) {
			if n > 0 {
				r.met.prune.Add(ctx, int64(n), metric.WithAttributes(attribute.String("result", result), attribute.String("reason", reason)))
			}
		}}
	}
	return w
}

func (r *rbacGranterReconciler) countWrite(ctx context.Context, result string) {
	r.met.write.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
}

// writeGrant is the write mode's second half, reached only through r.writes(): by now the composition has
// a definition, is local, has a release name, chart-inspector answered, and the live roles were READ
// successfully (a failed read returned before this point). Anything this function cannot decide is an
// error and writes nothing further.
func (r *rbacGranterReconciler) writeGrant(ctx context.Context, log logging.Logger, cd *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvk schema.GroupVersionKind, comp *metav1.PartialObjectMetadata, release string, want, exc rbacgrant.Grant,
	verdict rbacgrant.Verdict, refusals []rbacgrant.Refusal, digest string) (reconcile.Result, error) {
	w := r.writer()
	if verdict == rbacgrant.VerdictRefused {
		// A refusal writes the marker and no rule. The wildcard is not written even for the rules that
		// are not wildcards: the grant is whole or it is refused.
		n, err := w.refuse(ctx, release, comp.GetUID(), digest, refusalMessage(release, refusals))
		if err != nil {
			r.countWrite(ctx, "error")
			return reconcile.Result{}, fmt.Errorf("writing the refused marker of release %s: %w", release, err)
		}
		r.countWrite(ctx, "refused")
		log.Info("rbac granter write: grant REFUSED by the clamp; only the marker was written", "result", "refused", "release", release,
			"digest", digest, "objectsWritten", n, "refusals", refusalStrings(refusals))
		return reconcile.Result{RequeueAfter: rbacGranterResync}, nil
	}
	subject, err := r.controllerSubject(ctx, cd, gvk)
	if err != nil {
		r.countWrite(ctx, "error")
		return reconcile.Result{}, fmt.Errorf("naming the controller's ServiceAccount for release %s: %w", release, err)
	}
	ref := rbacgrant.CompositionRef(gvk.Group, cd.Status.Resource, comp.GetNamespace(), comp.GetName())
	n, err := w.grant(ctx, grantInput{release: release, uid: comp.GetUID(), want: want, exceptions: exc, subject: subject, digest: digest, ref: ref})
	var np *namespacePending
	var gr *grantRefusal
	switch {
	case err == nil:
		r.pruneAfterGrant(ctx, log, w, schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: cd.Status.Resource}, comp,
			settleInput{release: release, own: ownerRef{uid: comp.GetUID(), ref: ref}, want: want, digest: digest,
				inputs: rbacgrant.DigestInputs{
					CompositionUID: string(comp.GetUID()), CompositionGeneration: comp.GetGeneration(), ReleaseName: release,
					DefinitionUID: string(cd.UID), DefinitionGeneration: cd.Generation,
					ChartURL: chartURL(cd), ChartVersion: chartVersion(cd), ChartDigest: chartDigest(cd),
				}, cdNamespace: cd.Namespace, cdName: cd.Name})
		r.countWrite(ctx, "granted")
		log.Info("rbac granter write: granted", "result", "granted", "release", release, "digest", digest, "objectsWritten", n,
			"subject", subject.Namespace+"/"+subject.Name, "clamp", string(verdict))
		return reconcile.Result{RequeueAfter: rbacGranterResync}, nil
	case errors.As(err, &np):
		// No marker: a grant with a Role missing is not committed. The cdc creates the Namespace.
		r.countWrite(ctx, "namespace_pending")
		log.Info("rbac granter write: a namespace does not exist yet; no marker written", "result", "namespace_pending",
			"release", release, "namespaces", np.namespaces, "objectsWritten", n)
		return reconcile.Result{RequeueAfter: rbacGranterUnreachable}, nil
	case errors.As(err, &gr):
		// An object the granter must not touch. Deny, visibly: the marker says Refused.
		if _, merr := w.refuse(ctx, release, comp.GetUID(), digest, gr.msg); merr != nil {
			r.countWrite(ctx, "error")
			return reconcile.Result{}, fmt.Errorf("the grant for release %s is refused (%s) and the marker could not be written: %w", release, gr.msg, merr)
		}
		r.countWrite(ctx, "refused")
		log.Info("rbac granter write: grant REFUSED; only the marker was written", "result", "refused", "release", release, "reason", gr.msg)
		return reconcile.Result{RequeueAfter: rbacGranterResync}, nil
	}
	r.countWrite(ctx, "error")
	return reconcile.Result{}, fmt.Errorf("granting release %s: %w", release, err)
}

// revokeFor handles a composition's delete event: it confirms with a LIVE read that the composition is
// gone (a failed read is an error and revokes nothing), then releases its owner key everywhere.
func (r *rbacGranterReconciler) revokeFor(ctx context.Context, req grantRequest) (reconcile.Result, error) {
	log := r.log.WithValues("controller", "rbacgranter", "gvk", req.GVK.String(), "composition", req.Namespace+"/"+req.Name, "uid", string(req.RevokeUID))
	if !r.writes() {
		return reconcile.Result{}, nil
	}
	gone, err := compositionGone(ctx, r.dyn, req.GVR, req.Namespace, req.Name, req.RevokeUID)
	if err != nil {
		r.met.revoke.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "error")))
		return reconcile.Result{}, fmt.Errorf("confirming the composition is gone before revoking its RBAC: %w", err)
	}
	if !gone {
		r.met.revoke.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "still_exists")))
		log.Info("rbac granter write: the composition still exists; nothing revoked")
		return reconcile.Result{}, nil
	}
	w := r.writer()
	res, err := w.revoke(ctx, req.RevokeUID)
	if err == nil {
		// The exception grant's own objects (#942) carry their own owner key and are revoked beside the shared ones.
		var exRes revokeResult
		exRes, err = w.revokeExceptions(ctx, req.RevokeUID)
		res.Deleted += exRes.Deleted
		res.Released += exRes.Released
		res.SkippedForeign += exRes.SkippedForeign
	}
	if res.SkippedForeign > 0 {
		r.met.revoke.Add(ctx, int64(res.SkippedForeign), metric.WithAttributes(attribute.String("result", "skipped_foreign")))
	}
	if err != nil {
		r.met.revoke.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "error")))
		return reconcile.Result{}, err
	}
	r.met.revoke.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "done")))
	log.Info("rbac granter write: revoked the deleted composition's RBAC by owner label",
		"deleted", res.Deleted, "released", res.Released, "skippedForeign", res.SkippedForeign)
	return reconcile.Result{}, nil
}

// ReleaseNameLabel is the label that carries a composition's helm release name. It is the cdc's
// (go/composition-dynamic-controller/pkg/meta ReleaseNameLabel); the two are pinned by a test.
const ReleaseNameLabel = "krateo.io/release-name"

func (r *rbacGranterReconciler) count(ctx context.Context, result string) {
	r.met.shadow.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
}

// inspectorFailure classifies a failed render. An unreachable chart-inspector says nothing about the
// composition and is retried soon; a refusal is chart-inspector's answer about this composition and is
// recorded as such.
func (r *rbacGranterReconciler) inspectorFailure(ctx context.Context, log logging.Logger, err error, comp *metav1.PartialObjectMetadata, release, digest string) (reconcile.Result, error) {
	var se *rbacgrant.StatusError
	switch {
	case rbacgrant.IsUnreachable(err):
		r.count(ctx, granterResultInspectorDown)
		log.Info("rbac granter shadow: chart-inspector unreachable; nothing compared", "result", granterResultInspectorDown, "error", err.Error())
		return reconcile.Result{RequeueAfter: rbacGranterUnreachable}, nil
	case errors.As(err, &se) && se.Code >= 400 && se.Code < 500:
		r.count(ctx, granterResultInspectorRefused)
		if r.writes() {
			// chart-inspector's verdict on THIS composition (400 ValuesSchemaViolation or TemplateRefused,
			// 422 a kind that is not served) is a refusal the cdc must see. Any other 4xx (408, 429, an
			// auth failure) says nothing about the composition: no marker, a retry.
			if se.Code != http.StatusBadRequest && se.Code != http.StatusUnprocessableEntity {
				log.Info("rbac granter write: chart-inspector answered a 4xx that is not a verdict on the composition; no marker written",
					"result", granterResultInspectorRefused, "status", se.Code)
				return reconcile.Result{RequeueAfter: rbacGranterUnreachable}, nil
			}
			body := se.Body
			if len(body) > 300 {
				body = body[:300]
			}
			msg := fmt.Sprintf("chart-inspector refused release %s (HTTP %d): %s", release, se.Code, strings.TrimSpace(body))
			if _, werr := r.writer().refuse(ctx, release, comp.GetUID(), digest, msg); werr != nil {
				r.countWrite(ctx, "error")
				return reconcile.Result{}, fmt.Errorf("writing the refused marker of release %s: %w", release, werr)
			}
			r.countWrite(ctx, "refused")
			log.Info("rbac granter write: chart-inspector refused the composition; only the marker was written", "result", "refused", "status", se.Code)
			return reconcile.Result{RequeueAfter: rbacGranterResync}, nil
		}
		log.Info("rbac granter shadow: chart-inspector refused the composition; nothing compared", "result", granterResultInspectorRefused, "status", se.Code)
		return reconcile.Result{RequeueAfter: rbacGranterResync}, nil
	}
	r.count(ctx, granterResultInspectorError)
	log.Info("rbac granter shadow: chart-inspector failed; nothing compared", "result", granterResultInspectorError, "error", err.Error())
	return reconcile.Result{}, fmt.Errorf("asking chart-inspector for the composition's resources: %w", err)
}

// awaitDefinition is definitionOf for a pass that can wait for the answer (#989). A composition no definition
// serves is registered, so that the event of the definition that arrives later enqueues it, and the lookup is
// repeated once after the registration: a definition event that fired between the first lookup and the
// registration found nobody to wake, and only this second look can still see that definition.
func (r *rbacGranterReconciler) awaitDefinition(ctx context.Context, req grantRequest, comp *metav1.PartialObjectMetadata) (*compositiondefinitionsv1alpha1.CompositionDefinition, error) {
	key := grantRequest{GVK: req.GVK, Namespace: req.Namespace, Name: req.Name}
	cd, err := r.definitionOf(ctx, comp, req.GVK)
	if err != nil || cd != nil {
		r.noDefinition.Delete(key)
		return cd, err
	}
	r.noDefinition.Store(key, struct{}{})
	if cd, err = r.definitionOf(ctx, comp, req.GVK); err != nil || cd != nil {
		r.noDefinition.Delete(key)
		return cd, err
	}
	return nil, nil
}

// wakeNoDefinition takes the compositions of gvk that were waiting for a definition out of the registry and
// returns them, to be enqueued. A composition that still finds no definition registers itself again.
func (r *rbacGranterReconciler) wakeNoDefinition(gvk schema.GroupVersionKind) []grantRequest {
	var reqs []grantRequest
	r.noDefinition.Range(func(k, _ any) bool {
		if req := k.(grantRequest); req.GVK == gvk {
			reqs = append(reqs, req)
			r.noDefinition.Delete(k)
		}
		return true
	})
	return reqs
}

// definitionOf finds the definition that serves the composition: the one its labels name, else the
// oldest live one of the Kind and version (the controller owner).
func (r *rbacGranterReconciler) definitionOf(ctx context.Context, comp *metav1.PartialObjectMetadata, gvk schema.GroupVersionKind) (*compositiondefinitionsv1alpha1.CompositionDefinition, error) {
	lbl := comp.GetLabels()
	if name, ns := lbl[labels.CompositionDefinitionNameLabel], lbl[labels.CompositionDefinitionNamespaceLabel]; name != "" && ns != "" {
		var cd compositiondefinitionsv1alpha1.CompositionDefinition
		err := r.kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &cd)
		switch {
		case err == nil:
			return &cd, nil
		case !apierrors.IsNotFound(err):
			return nil, err
		}
	}
	cds, err := getters.GetCompositionDefinitionsWithVersion(ctx, r.kube, gvk)
	if err != nil {
		return nil, err
	}
	cds = slices.DeleteFunc(cds, func(cd compositiondefinitionsv1alpha1.CompositionDefinition) bool {
		return cd.GetDeletionTimestamp() != nil
	})
	if len(cds) == 0 {
		return nil, nil
	}
	// Deterministic, and LOCAL first: the cache lists in no stable order, and a remote sibling of the
	// same Kind must not capture an unlabelled composition (that would skip a local one). A Kind served
	// only by remote definitions yields a remote one, which the caller skips.
	sort.SliceStable(cds, func(i, j int) bool {
		li, lj := !clusterkube.IsRemote(cds[i].Spec.Deploy), !clusterkube.IsRemote(cds[j].Spec.Deploy)
		if li != lj {
			return li
		}
		if !cds[i].CreationTimestamp.Equal(&cds[j].CreationTimestamp) {
			return cds[i].CreationTimestamp.Before(&cds[j].CreationTimestamp)
		}
		return cds[i].Namespace+"/"+cds[i].Name < cds[j].Namespace+"/"+cds[j].Name
	})
	return &cds[0], nil
}

// readLive reads, with LIVE reads (a cached read of Roles would start a cluster-wide informer), the
// ClusterRole and every Role named <release>-krateo-rbac. A failed read is an error, never an empty
// result: an unreadable role must not be reported as "the cdc wrote nothing".
func (r *rbacGranterReconciler) readLive(ctx context.Context, release string, uid types.UID) (rbacgrant.Live, error) {
	name := rbacgrant.ObjectName(release)
	live := rbacgrant.Live{Roles: map[string][]rbacv1.PolicyRule{}, Self: string(uid), RoleAnnotations: map[string]map[string]string{}}

	cru, err := r.dyn.Resource(clusterRolesGVR).Get(ctx, name, metav1.GetOptions{})
	switch {
	case err == nil:
		var cr rbacv1.ClusterRole
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(cru.Object, &cr); err != nil {
			return live, fmt.Errorf("reading ClusterRole %s: %w", name, err)
		}
		live.ClusterRoleFound, live.ClusterRole, live.ClusterRoleAnnotations = true, cr.Rules, cr.Annotations
	case !apierrors.IsNotFound(err):
		return live, fmt.Errorf("getting ClusterRole %s: %w", name, err)
	}
	roles, err := r.dyn.Resource(rolesGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + name})
	if err != nil {
		return live, fmt.Errorf("listing Roles named %s: %w", name, err)
	}
	for i := range roles.Items {
		var ro rbacv1.Role
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(roles.Items[i].Object, &ro); err != nil {
			return live, fmt.Errorf("reading Role %s/%s: %w", roles.Items[i].GetNamespace(), name, err)
		}
		live.Roles[ro.Namespace] = ro.Rules
		live.RoleAnnotations[ro.Namespace] = ro.Annotations
	}
	return live, nil
}

func chartURL(cd *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	if cd.Spec.Chart == nil {
		return ""
	}
	return cd.Spec.Chart.Url
}

// chartDigest is spec.chart.digest, "" when unset: an input of the grant digest the cdc computes too
// (rbacgrant.DigestInputs.ChartDigest), so the two sides name the same grant (#846).
func chartDigest(cd *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	if cd.Spec.Chart == nil {
		return ""
	}
	return cd.Spec.Chart.Digest
}

func chartVersion(cd *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	if cd.Spec.Chart == nil {
		return ""
	}
	return cd.Spec.Chart.Version
}

func absentScopes(d rbacgrant.Diff) []string {
	var out []string
	for _, s := range d.Scopes {
		if !s.Found {
			out = append(out, s.Scope.String())
		}
	}
	return out
}

// sample is the first few differing atoms across scopes, for the log line (the metric carries counts).
func sample(d rbacgrant.Diff, missing bool) []string {
	const max = 8
	var out []string
	for _, s := range d.Scopes {
		list := s.ExtraInLive
		if missing {
			list = s.MissingInLive
		}
		for _, a := range list {
			if len(out) == max {
				return out
			}
			out = append(out, s.Scope.String()+" "+a)
		}
	}
	return out
}

func refusalStrings(rs []rbacgrant.Refusal) []string {
	var out []string
	for _, r := range rs {
		s := r.String()
		if r.Excepted {
			s += " (excepted)"
		}
		out = append(out, s)
	}
	return out
}

// ensureWatch starts, once per Kind and version, a metadata-only watch on the Kind's compositions that
// enqueues a composition when it is created, its generation changes or its release-name label appears or changes. In write mode a delete is also a
// trigger: it enqueues a revocation request (the composition's UID and the resource it lived under), which
// revokeFor confirms with a live read before it touches anything. In shadow mode Delete is not a trigger:
// shadow revokes nothing.
func (r *rbacGranterReconciler) ensureWatch(gvk schema.GroupVersionKind, gvr schema.GroupVersionResource) error {
	return watchesFor(r.cache).Ensure(gvk, watchSubscriberRBACGranter, func() error { return r.startWatch(gvk, gvr) })
}

func (r *rbacGranterReconciler) startWatch(gvk schema.GroupVersionKind, gvr schema.GroupVersionResource) error {
	obj := &metav1.PartialObjectMetadata{}
	obj.SetGroupVersionKind(gvk)
	enqueue := func(o client.Object) grantRequest {
		return grantRequest{GVK: gvk, Namespace: o.GetNamespace(), Name: o.GetName()}
	}
	src := source.TypedKind[client.Object, grantRequest](r.cache, obj,
		handler.TypedFuncs[client.Object, grantRequest]{
			CreateFunc: func(_ context.Context, e event.TypedCreateEvent[client.Object], q workqueue.TypedRateLimitingInterface[grantRequest]) {
				q.Add(enqueue(e.Object))
			},
			UpdateFunc: func(_ context.Context, e event.TypedUpdateEvent[client.Object], q workqueue.TypedRateLimitingInterface[grantRequest]) {
				q.Add(enqueue(e.ObjectNew))
			},
			DeleteFunc: func(_ context.Context, e event.TypedDeleteEvent[client.Object], q workqueue.TypedRateLimitingInterface[grantRequest]) {
				if !r.writes() {
					return
				}
				q.Add(grantRequest{GVK: gvk, Namespace: e.Object.GetNamespace(), Name: e.Object.GetName(),
					RevokeUID: e.Object.GetUID(), GVR: gvr})
			},
		},
		predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return true },
			DeleteFunc:  func(event.DeleteEvent) bool { return r.writes() },
			UpdateFunc:  func(e event.UpdateEvent) bool { return compositionUpdateWakesGranter(e.ObjectOld, e.ObjectNew) },
			GenericFunc: func(event.GenericEvent) bool { return false },
		})
	if err := r.ctrl.Watch(src); err != nil {
		// not registered: the next definition event tries again
		return fmt.Errorf("starting the rbac granter composition watch on %s: %w", gvk.String(), err)
	}
	return nil
}

// compositionUpdateWakesGranter is the watch's update predicate: a composition's spec changed, or its release
// name appeared or changed.
//
// metadata.generation moves with the composition's spec (the CRD has a status subresource, so a status write does
// not move it). The release-name label (#989) does not move it, and it is what a pass needs: the composition
// controller writes it AFTER the composition is created, so the first pass finds none, writes no marker and, without
// this trigger, looks again only after rbacGranterLiveAbsentRetry. Only that one label: any other label or
// annotation change, and the label's removal (a pass would find none again), enqueue nothing.
func compositionUpdateWakesGranter(oldObj, newObj client.Object) bool {
	if oldObj.GetGeneration() != newObj.GetGeneration() {
		return true
	}
	now := newObj.GetLabels()[ReleaseNameLabel]
	return now != "" && now != oldObj.GetLabels()[ReleaseNameLabel]
}

// definitionRequest is the definition source's map function. It does NOTHING but name the definition: any watch
// start, listing or API read belongs to the worker (reconcileDefinition), not to an event handler (see
// grantRequest.DefinitionName for why).
func definitionRequest(_ context.Context, o client.Object) []grantRequest {
	return []grantRequest{{DefinitionNamespace: o.GetNamespace(), DefinitionName: o.GetName()}}
}

// reconcileDefinition is a definition's pass. It starts the watch on a deployed, local definition's Kind (a failed
// start is returned, so the queue retries it with backoff); its create events enqueue the compositions. It then
// enqueues the compositions of the Kind whose last pass found no definition (#989), in every mode: the shadow pass
// compares too. In write mode it also enqueues every composition of the Kind when the ServiceAccount that serves
// the Kind has changed since it last looked (a pool joined, the controller's owner moved): that is the re-subject
// trigger of the design, and the bindings of each gain the new subject. The first sight of a Kind enqueues
// nothing there (the creates do).
func (r *rbacGranterReconciler) reconcileDefinition(ctx context.Context, req grantRequest) (reconcile.Result, error) {
	var cd compositiondefinitionsv1alpha1.CompositionDefinition
	if err := r.kube.Get(ctx, client.ObjectKey{Namespace: req.DefinitionNamespace, Name: req.DefinitionName}, &cd); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if cd.GetDeletionTimestamp() != nil || clusterkube.IsRemote(cd.Spec.Deploy) {
		return reconcile.Result{}, nil
	}
	gvr, ok := statusGVR(&cd)
	if !ok {
		return reconcile.Result{}, nil // not deployed: the status write is an event of its own
	}
	gvk := cd.Status.CurrentGVK()
	if err := r.ensureWatch(gvk, gvr); err != nil {
		return reconcile.Result{}, err
	}
	var errs []error
	for _, w := range r.wakeNoDefinition(gvk) {
		if err := r.enqueue(w); err != nil {
			r.noDefinition.Store(w, struct{}{}) // not woken: still waiting
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return reconcile.Result{}, err
	}
	if !r.writes() {
		return reconcile.Result{}, nil
	}
	subject, err := r.controllerSubject(ctx, &cd, gvk)
	if err != nil {
		// undecidable now: the composition passes decide for themselves, and fail closed
		r.log.Info("rbac granter: the controller's ServiceAccount cannot be named yet; no re-subject", "definition", req.DefinitionNamespace+"/"+req.DefinitionName, "error", err.Error())
		return reconcile.Result{}, nil
	}
	prev, seen := r.subjects.Swap(gvk, subject)
	if !seen || prev == subject {
		return reconcile.Result{}, nil
	}
	var list metav1.PartialObjectMetadataList
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err := r.kube.List(ctx, &list); err != nil {
		r.subjects.Store(gvk, prev) // look again: the retry finds the subject changed again
		return reconcile.Result{}, fmt.Errorf("listing the compositions of %s to re-subject them: %w", gvk.String(), err)
	}
	for i := range list.Items {
		if err := r.enqueue(grantRequest{GVK: gvk, Namespace: list.Items[i].Namespace, Name: list.Items[i].Name}); err != nil {
			r.subjects.Store(gvk, prev)
			return reconcile.Result{}, err
		}
	}
	return reconcile.Result{}, nil
}

// RBACGranterOptions are what SetupRBACGranter needs beyond the manager.
type RBACGranterOptions struct {
	Mode rbacgrant.Mode
	// Prune is rbacGranter.prune (#814): off (the zero value), report or on. Only a write mode acts on it.
	Prune      rbacgrant.PruneMode
	Exceptions rbacgrant.Exceptions
	// RestConfig resolves a composition group's served version for the liveness proof; nil leaves every
	// owner unprovable-dead (a shared object is then never pruned past an owner it cannot prove).
	RestConfig *rest.Config
	// InspectorURL is the chart-inspector every cdc is given (URL_CHART_INSPECTOR).
	InspectorURL string
	// LeaseNamespace is core-provider's namespace, where a write mode renews its heartbeat Lease.
	LeaseNamespace string
	// Inspector overrides the HTTP client (tests).
	Inspector rbacgrant.Inspector
	// Audit records the writes; nil records nothing.
	Audit *auditrec.Recorder
	// MeterProvider receives the metrics; nil is a no-op provider.
	MeterProvider metric.MeterProvider
}

// SetupRBACGranter registers the granter. Mode off registers NOTHING: no controller, no watch, no
// client. Shadow registers the controller and no heartbeat.
func SetupRBACGranter(mgr ctrl.Manager, dyn dynamic.Interface, o RBACGranterOptions, log logging.Logger) error {
	if !o.Mode.Enabled() {
		return nil
	}
	return setupRBACGranter(mgr, dyn, o, log)
}

func setupRBACGranter(mgr ctrl.Manager, dyn dynamic.Interface, o RBACGranterOptions, log logging.Logger) error {
	mp := o.MeterProvider
	if mp == nil {
		return errors.New("the rbac granter needs a meter provider")
	}
	met, err := newGranterMetrics(mp)
	if err != nil {
		return err
	}
	insp := o.Inspector
	if insp == nil {
		insp = rbacgrant.NewHTTPInspector(o.InspectorURL)
	}
	r := &rbacGranterReconciler{
		kube: mgr.GetClient(), dyn: dyn, cache: mgr.GetCache(),
		log: log.WithValues("controller", "rbacgranter"), inspector: insp,
		exceptions: o.Exceptions, mode: o.Mode, met: met, prune: o.Prune, audit: o.Audit,
	}
	if o.Prune.Computes() {
		r.liveness = newLiveness(dyn, o.RestConfig)
	}
	c, err := controller.NewTyped[grantRequest]("compositiondefinition-rbacgranter", mgr, controller.TypedOptions[grantRequest]{
		Reconciler:              r,
		MaxConcurrentReconciles: rbacGranterWorkers,
		// The package's envtests start more than one manager in a process.
		SkipNameValidation: rbacGranterSkipNameValidation,
	})
	if err != nil {
		return err
	}
	r.ctrl = c
	if err := c.Watch(source.TypedKind[client.Object, grantRequest](mgr.GetCache(), &compositiondefinitionsv1alpha1.CompositionDefinition{},
		handler.TypedEnqueueRequestsFromMapFunc[client.Object, grantRequest](definitionRequest))); err != nil {
		return err
	}
	// Hands the controller's queue to the reconciler: a pass enqueues other requests (see queue).
	if err := c.Watch(source.TypedFunc[grantRequest](func(_ context.Context, q workqueue.TypedRateLimitingInterface[grantRequest]) error {
		r.setQueue(q)
		return nil
	})); err != nil {
		return err
	}
	// The heartbeat is built only in a write mode (rbacgrant.HeartbeatFor returns nil for shadow).
	hb, err := rbacgrant.HeartbeatFor(o.Mode, rbacgrant.KubeLeaseWriter{Client: mgr.GetClient()}, o.LeaseNamespace, "core-provider")
	if err != nil {
		return err
	}
	if hb != nil {
		return mgr.Add(hb)
	}
	return nil
}

// pruneAfterGrant is #814 on the granter: after a grant is committed (the marker is written), and only in
// a mode that computes, remove the rules the grant no longer needs. It prunes ONLY when the composition's
// status.rbacDeployedDigest equals the marker digest (one unstructured GET): the release the cdc has
// deployed is then the one this grant describes. A missing or different stamp, an unreadable composition or
// any error holds and removes nothing. It never fails the pass: the grant is already written.
func (r *rbacGranterReconciler) pruneAfterGrant(ctx context.Context, log logging.Logger, w *grantWriter, gvr schema.GroupVersionResource,
	comp *metav1.PartialObjectMetadata, in settleInput) {
	if !w.prune.computes() {
		return
	}
	stamp, liveDigest, reason := r.deployedStamp(ctx, gvr, comp.GetNamespace(), comp.GetName(), comp.GetUID(), in)
	if reason == "" && stamp != in.digest {
		reason = "stamp_mismatch"
	}
	if reason == "" && liveDigest != in.digest {
		reason = "live_digest_moved" // the composition or its definition changed since this grant was computed
	}
	if reason != "" {
		w.prune.tell(ctx, pruneHeld, reason, 1)
		return
	}
	if err := w.settle(ctx, in); err != nil {
		log.Info("rbac granter prune did not complete; nothing further removed this pass", "release", in.release, "error", err.Error())
	}
}
