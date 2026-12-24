package compositiondefinitions

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/plumbing/labels"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/scaletozero"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// defaultScaleToZeroHoldDown is spec.controller.scaleToZeroHoldDown when unset (#393).
const defaultScaleToZeroHoldDown = 10 * time.Minute

// notDeployedRequeue is how soon a definition that opted in but has no generated GVK yet is looked
// at again. The main reconciler records the GVK when it deploys, and a status write does not bump
// generation, so nothing else would requeue it.
const notDeployedRequeue = 30 * time.Second

const (
	// restingRecheck is how often a resting controller's Kind is looked at without an event: the watch is what
	// wakes the controller, and this bounds what an event that did not arrive can cost (#1064).
	restingRecheck = 5 * time.Minute
	// waitingRecheck is how soon it is looked at again while compositions wait for the controller.
	waitingRecheck = 15 * time.Second
)

// scaleToZeroReconciler scales an opted-in definition's composition controller between zero and the
// chart's replica count with provider-runtime's scaletozero helper (#393).
//
// A SEPARATE CONTROLLER, NOT OBSERVE. Scaling is a write, and the definition's Observe is a pure
// read by rule. It owns exactly two things: the controller Deployment's spec.replicas (through the
// helper's scale patch; the definition's own re-apply keeps the live value, see
// DeployOptions.KeepLiveReplicas) and status.scaleToZero (a merge patch on that field only). The
// definition's main reconciler reads status.scaleToZero and the live Deployment to report Ready and
// ControllerActive.
//
// WHAT TRIGGERS IT. The helper watches nothing. This reconciler runs on a definition's spec changes
// (generation), on a change of the version it serves (status), on the same changes of a sibling definition's spec changes (one sharing the controller can opt in or
// out), on the creation and deletion of an INSTANCE of an opted-in Kind (the wake watch, one
// metadata-only watch per opted-in Kind and version, which only grows: controller-runtime has no
// unwatch), on the helper's own RequeueAfter during the hold-down, every restingRecheck while the controller
// rests, and every waitingRecheck while compositions wait for it.
type scaleToZeroReconciler struct {
	kube  client.Client // the manager's client: definitions
	live  client.Client // built with client.New, as the helper requires: live reads and the scale patch
	cache cache.Cache
	log   logging.Logger
	// active is the replica count a woken controller runs (the chart's cdc.replicaCount).
	active func(gvr schema.GroupVersionResource) (int32, error)
	now    func() time.Time
	// writtenBy is this binary's stamp (#669), carried by every status patch this reconciler sends.
	writtenBy compositiondefinitionsv1alpha1.WrittenBy

	ctrl controller.Controller
}

func (r *scaleToZeroReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var cd compositiondefinitionsv1alpha1.CompositionDefinition
	if err := r.kube.Get(ctx, req.NamespacedName, &cd); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if cd.GetDeletionTimestamp() != nil {
		return reconcile.Result{}, nil
	}
	if !scaleToZeroOptedIn(&cd) {
		// Opted out (or never in): the definition's own re-apply renders the chart's replicas, which
		// wakes a controller left at 0. All that is left here is to drop the state.
		return reconcile.Result{}, r.persist(ctx, &cd, nil)
	}
	gvr, ok := statusGVR(&cd)
	if !ok || (cd.GetCondition(rtv1.TypeReady).Status != metav1.ConditionTrue && !compositionsWait(cd.Status.ScaleToZero)) {
		// Not deployed, or its CRD not yet served: there is no controller to scale and no Kind to
		// watch. Ready=True implies the CRD is Established (#269). A controller that does not wake up makes
		// Ready False as well, and that is when this has to go on (#1064).
		return reconcile.Result{RequeueAfter: notDeployedRequeue}, nil
	}
	gvk := cd.Status.CurrentGVK()

	siblings, err := getters.GetCompositionDefinitionsWithVersion(ctx, r.kube, gvk)
	if err != nil {
		return reconcile.Result{}, err
	}
	if owner := electControllerOwner(&cd, siblings); owner != nil {
		// A follower: the owner runs the shared controller and decides for it. A follower keeps no
		// scale-to-zero state of its own, so a stale block from when it owned the controller goes.
		return reconcile.Result{}, r.persist(ctx, &cd, nil)
	}
	if err := r.ensureWakeWatch(gvk); err != nil {
		return reconcile.Result{}, err
	}

	decision, err := r.decide(ctx, &cd, gvr, gvk, siblings)
	if perr := r.persist(ctx, &cd, decision.status); perr != nil && err == nil {
		err = perr
	}
	if err != nil {
		if compositionsWait(decision.status) {
			// The queue's own delay grows to many minutes, too long for somebody who waits.
			r.log.Info("The controller could not be woken, trying again", "definition", cd.Namespace+"/"+cd.Name,
				"gvk", gvk.String(), "waitingSince", decision.status.WaitingSince.UTC().Format(time.RFC3339), "error", err.Error())
			return reconcile.Result{RequeueAfter: waitingRecheck}, nil
		}
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: decision.requeueAfter}, nil
}

type scaleToZeroDecision struct {
	status       *compositiondefinitionsv1alpha1.ScaleToZeroStatus
	requeueAfter time.Duration
}

// decide calls the helper for an owning, opted-in, deployed definition and says what to persist.
func (r *scaleToZeroReconciler) decide(ctx context.Context, cd *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvr schema.GroupVersionResource, gvk schema.GroupVersionKind,
	siblings []compositiondefinitionsv1alpha1.CompositionDefinition) (scaleToZeroDecision, error) {

	holdDown, err := scaleToZeroHoldDown(cd)
	if err != nil {
		return scaleToZeroDecision{status: unknownStatus(cd)}, err
	}
	active, err := r.active(gvr)
	if err != nil {
		return scaleToZeroDecision{status: unknownStatus(cd)}, err
	}
	// The selector is EXACTLY the controller's own (composition-dynamic-controller main.go: one
	// requirement, the composition-version label equal to its version). A narrower one would miss
	// instances and scale a controller to zero while it still has work.
	sel := k8slabels.SelectorFromSet(k8slabels.Set{labels.CompositionVersionLabel: gvk.Version})
	// A controller core-provider holds at zero because its image cannot enforce spec.chart.digest (#846) is
	// not woken here: the helper would start an image that renders by version. The hold is the Deployment's
	// own (annotation = the image it was decided for), so it ends when the template carries another image or
	// the pin is removed; this pass changes nothing and looks again later.
	if held, err := r.heldByChartDigest(ctx, cd, gvr); err != nil {
		return scaleToZeroDecision{status: unknownStatus(cd)}, err
	} else if held {
		st := cd.Status.ScaleToZero.DeepCopy()
		if since := r.waitingSince(ctx, cd, gvr, gvk, sel, nil); st != nil || since != nil {
			if st == nil {
				st = &compositiondefinitionsv1alpha1.ScaleToZeroStatus{}
			}
			st.WaitingSince = since
		}
		return scaleToZeroDecision{status: st, requeueAfter: chartDigestHoldRecheck}, nil
	}
	heldBy := notOptedInSiblings(cd, siblings)
	lastSeen := lastSeenOf(cd)
	if len(heldBy) > 0 {
		// Every definition sharing the controller must opt in (Diego, 2026-11-11). Passing "seen
		// now" makes the helper decide running, so it never scales the shared controller down, and
		// wakes it if it is at 0 (a sibling that never opted in was added after the scale-down).
		// The helper stays the only writer of replicas.
		lastSeen = r.now()
	}

	res, err := scaletozero.Reconcile(ctx, r.live, deploy.ControllerDeploymentKey(controllerNamespace(cd), gvr),
		gvk, sel, lastSeen, holdDown, active)
	st := &compositiondefinitionsv1alpha1.ScaleToZeroStatus{
		Replicas: &res.Replicas,
		Reason:   string(res.Reason),
		HeldBy:   heldBy,
	}
	// LASTSEEN IS PERSISTED ONLY WHILE THE HOLD-DOWN IS RUNNING OR THE KIND IS IDLE. While instances
	// exist the helper hands back "now" on every pass, and this reconciler runs on events, not on a
	// poll, so a stored "now" would age: a controller active for days with no events would carry a
	// lastSeen days old, and deleting its last instance would scale it to zero AT ONCE, skipping the
	// hold-down. Stored as absent instead, the first pass that sees the Kind empty (the deletion's
	// own event) starts the full hold-down there: the helper starts it at "now" for a zero lastSeen.
	// A held controller stores none either: it is decided as "seen now" every pass.
	if err == nil && len(heldBy) == 0 && (res.Reason == scaletozero.ReasonIdleHoldDown || res.Reason == scaletozero.ReasonIdle) {
		t := metav1.NewTime(res.LastSeen.UTC().Truncate(time.Second))
		st.LastSeen = &t
	}
	if err != nil {
		// The helper changed nothing and reports replicas that never read as 0. Keep the last
		// lastSeen so a transient failure does not restart or skip the hold-down.
		st.LastSeen = storedLastSeen(cd)
		st.WaitingSince = r.waitingSince(ctx, cd, gvr, gvk, sel, nil)
		return scaleToZeroDecision{status: st}, err
	}
	st.WaitingSince = r.waitingSince(ctx, cd, gvr, gvk, sel, &res.Exists)
	requeueAfter := res.RequeueAfter
	switch {
	case compositionsWait(st):
		requeueAfter = waitingRecheck
	case res.Reason == scaletozero.ReasonIdle:
		requeueAfter = restingRecheck
	}
	r.log.Debug("Scale-to-zero decision", "definition", cd.Namespace+"/"+cd.Name, "gvk", gvk.String(),
		"replicas", res.Replicas, "reason", string(res.Reason), "patched", res.Patched, "heldBy", heldBy,
		"requeueAfter", requeueAfter.String())
	if res.Patched {
		r.log.Info("Scaled the composition controller", "definition", cd.Namespace+"/"+cd.Name,
			"gvk", gvk.String(), "replicas", res.Replicas, "reason", string(res.Reason))
	}
	return scaleToZeroDecision{status: st, requeueAfter: requeueAfter}, nil
}

// compositionsWait says whether st records compositions that wait for the controller.
func compositionsWait(st *compositiondefinitionsv1alpha1.ScaleToZeroStatus) bool {
	return st != nil && st.WaitingSince != nil
}

// waitingSince says since when compositions of gvk have waited for a controller without an available pod, nil
// when none waits. exists is what the caller knows about them already. What cannot be read changes nothing: an
// alert counts from this time, so it must not start again while the waiting lasts.
func (r *scaleToZeroReconciler) waitingSince(ctx context.Context, cd *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvr schema.GroupVersionResource, gvk schema.GroupVersionKind, sel k8slabels.Selector, exists *bool) *metav1.Time {
	var stored *metav1.Time
	if compositionsWait(cd.Status.ScaleToZero) {
		stored = cd.Status.ScaleToZero.WaitingSince.DeepCopy()
	}
	if exists == nil {
		found, err := scaletozero.Exists(ctx, r.live, gvk, sel)
		if err != nil {
			return stored
		}
		exists = &found
	}
	if !*exists {
		return nil
	}
	var dep appsv1.Deployment
	if err := r.live.Get(ctx, deploy.ControllerDeploymentKey(controllerNamespace(cd), gvr), &dep); err != nil && !apierrors.IsNotFound(err) {
		return stored
	}
	switch {
	case dep.Status.AvailableReplicas > 0:
		return nil
	case stored != nil:
		return stored
	}
	now := metav1.NewTime(r.now().UTC().Truncate(time.Second))
	return &now
}

// chartDigestHoldRecheck is how soon a controller held by the chart-digest stop is looked at again.
const chartDigestHoldRecheck = time.Minute

// heldByChartDigest says whether the controller Deployment is held at zero for the image it runs now.
// A Deployment that cannot be read is an error, never "not held": waking it is the destructive reading.
func (r *scaleToZeroReconciler) heldByChartDigest(ctx context.Context, cd *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvr schema.GroupVersionResource) (bool, error) {
	if !pinsChartDigest(cd) {
		return false, nil
	}
	var dep appsv1.Deployment
	if err := r.live.Get(ctx, deploy.ControllerDeploymentKey(controllerNamespace(cd), gvr), &dep); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	image := ""
	if cs := dep.Spec.Template.Spec.Containers; len(cs) > 0 {
		image = cs[0].Image
	}
	return image != "" && dep.GetAnnotations()[deploy.DigestHoldAnnotation] == image, nil
}

// unknownStatus keeps what was known when nothing could be decided.
func unknownStatus(cd *compositiondefinitionsv1alpha1.CompositionDefinition) *compositiondefinitionsv1alpha1.ScaleToZeroStatus {
	st := cd.Status.ScaleToZero.DeepCopy()
	if st == nil {
		st = &compositiondefinitionsv1alpha1.ScaleToZeroStatus{}
	}
	st.Reason = string(scaletozero.ReasonUnknown)
	return st
}

func storedLastSeen(cd *compositiondefinitionsv1alpha1.CompositionDefinition) *metav1.Time {
	if cd.Status.ScaleToZero == nil || cd.Status.ScaleToZero.LastSeen == nil {
		return nil
	}
	t := *cd.Status.ScaleToZero.LastSeen
	return &t
}

func lastSeenOf(cd *compositiondefinitionsv1alpha1.CompositionDefinition) time.Time {
	if t := storedLastSeen(cd); t != nil {
		return t.Time
	}
	return time.Time{}
}

// scaleToZeroHoldDown is spec.controller.scaleToZeroHoldDown, or the default. Admission already
// rejects a non-positive or malformed duration; an error here means a definition stored before that
// rule, and it is reported rather than defaulted, so a typo cannot silently become 10m.
func scaleToZeroHoldDown(cd *compositiondefinitionsv1alpha1.CompositionDefinition) (time.Duration, error) {
	c := cd.Spec.Controller
	if c == nil || c.ScaleToZeroHoldDown == nil {
		return defaultScaleToZeroHoldDown, nil
	}
	d, err := time.ParseDuration(*c.ScaleToZeroHoldDown)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("spec.controller.scaleToZeroHoldDown %q is not a positive Go duration", *c.ScaleToZeroHoldDown)
	}
	return d, nil
}

// notOptedInSiblings names, sorted, the live local definitions that share self's controller and
// have not opted in. self is excluded (it is opted in, or this is not called).
func notOptedInSiblings(self *compositiondefinitionsv1alpha1.CompositionDefinition,
	siblings []compositiondefinitionsv1alpha1.CompositionDefinition) []string {
	var out []string
	for i := range siblings {
		s := &siblings[i]
		if s.GetName() == self.GetName() && s.GetNamespace() == self.GetNamespace() {
			continue
		}
		if s.GetDeletionTimestamp() != nil || scaleToZeroOptedIn(s) || clusterkube.IsRemote(s.Spec.Deploy) {
			continue
		}
		out = append(out, s.GetNamespace()+"/"+s.GetName())
	}
	sort.Strings(out)
	return out
}

// scaleToZeroPatch is st as a JSON merge patch that REPLACES the stored block: every field is named,
// with null for an absent one. Marshalling st directly would omit its empty fields (omitempty),
// and in a merge patch an omitted key means "unchanged", so a lastSeen cleared here would survive in
// the stored object, which is exactly the stale lastSeen the hold-down rule exists to prevent
// (caught by the envtest suite: Active and held passes kept a 20-minute-old lastSeen). nil removes
// the whole block.
func scaleToZeroPatch(st *compositiondefinitionsv1alpha1.ScaleToZeroStatus) any {
	if st == nil {
		return nil
	}
	m := map[string]any{"lastSeen": nil, "replicas": nil, "reason": nil, "heldBy": nil, "waitingSince": nil}
	if st.LastSeen != nil {
		m["lastSeen"] = st.LastSeen
	}
	if st.Replicas != nil {
		m["replicas"] = *st.Replicas
	}
	if st.Reason != "" {
		m["reason"] = st.Reason
	}
	if len(st.HeldBy) > 0 {
		m["heldBy"] = st.HeldBy
	}
	if st.WaitingSince != nil {
		m["waitingSince"] = st.WaitingSince
	}
	return m
}

// scaleToZeroStatusEqual says whether a and b are the same stored state: the fields the patch
// writes, compared by VALUE. reflect.DeepEqual is wrong here
// (#684): a metav1.Time read back from the apiserver is decoded into the Local location, one built
// from res.LastSeen.UTC() is not, so DeepEqual called the same instant different and every pass with
// a lastSeen patched. lastSeen is compared with Time.Equal, and an empty heldBy equals an absent one
// because scaleToZeroPatch writes both as null. Nothing here is stamped per pass, so there is no field
// to exclude: lastSeen is the helper's own value, not an observation time.
func scaleToZeroStatusEqual(a, b *compositiondefinitionsv1alpha1.ScaleToZeroStatus) bool {
	if a == nil || b == nil {
		return a == b
	}
	if (a.LastSeen == nil) != (b.LastSeen == nil) || (a.LastSeen != nil && !a.LastSeen.Equal(b.LastSeen)) {
		return false
	}
	if (a.Replicas == nil) != (b.Replicas == nil) || (a.Replicas != nil && *a.Replicas != *b.Replicas) {
		return false
	}
	if (a.WaitingSince == nil) != (b.WaitingSince == nil) || (a.WaitingSince != nil && !a.WaitingSince.Equal(b.WaitingSince)) {
		return false
	}
	return a.Reason == b.Reason && slices.Equal(a.HeldBy, b.HeldBy)
}

// persist writes status.scaleToZero with a merge patch on that field only, and only when it
// changed, so the reconciler adds no write while nothing changes. nil removes it. A patch it does
// send also carries status.writtenBy (#669): it is a status write by this binary. The stamp is
// decided after the no-change return, so it never causes a write.
func (r *scaleToZeroReconciler) persist(ctx context.Context, cd *compositiondefinitionsv1alpha1.CompositionDefinition,
	st *compositiondefinitionsv1alpha1.ScaleToZeroStatus) error {
	if scaleToZeroStatusEqual(cd.Status.ScaleToZero, st) {
		return nil
	}
	status := map[string]any{"scaleToZero": scaleToZeroPatch(st)}
	if r.writtenBy != (compositiondefinitionsv1alpha1.WrittenBy{}) {
		status["writtenBy"] = r.writtenBy
	}
	body, err := json.Marshal(map[string]any{"status": status})
	if err != nil {
		return err
	}
	if err := r.kube.Status().Patch(ctx, cd, client.RawPatch(types.MergePatchType, body)); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("writing status.scaleToZero: %w", err)
	}
	return nil
}

// ensureWakeWatch starts, once per Kind and version, a metadata-only watch on its instances that
// enqueues every definition of that Kind and version when one is created or deleted. Creation is
// the wake-up; deletion starts the hold-down without waiting for any poll.
func (r *scaleToZeroReconciler) ensureWakeWatch(gvk schema.GroupVersionKind) error {
	return watchesFor(r.cache).Ensure(gvk, watchSubscriberScaleToZero, func() error { return r.startWakeWatch(gvk) })
}

func (r *scaleToZeroReconciler) startWakeWatch(gvk schema.GroupVersionKind) error {
	obj := &metav1.PartialObjectMetadata{}
	obj.SetGroupVersionKind(gvk)
	src := source.Kind[client.Object](r.cache, obj,
		handler.EnqueueRequestsFromMapFunc(r.definitionsOf(gvk)),
		predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return true },
			DeleteFunc:  func(event.DeleteEvent) bool { return true },
			UpdateFunc:  func(event.UpdateEvent) bool { return false },
			GenericFunc: func(event.GenericEvent) bool { return false },
		})
	if err := r.ctrl.Watch(src); err != nil {
		// not registered: the next pass tries again
		return fmt.Errorf("starting the scale-to-zero wake watch on %s: %w", gvk.String(), err)
	}
	return nil
}

// definitionsOf maps an instance event to every definition currently at that Kind and version.
func (r *scaleToZeroReconciler) definitionsOf(gvk schema.GroupVersionKind) handler.MapFunc {
	return func(ctx context.Context, _ client.Object) []reconcile.Request {
		cds, err := getters.GetCompositionDefinitionsWithVersion(ctx, r.kube, gvk)
		if err != nil {
			r.log.Info("Scale-to-zero wake watch could not list definitions; the next definition event retries",
				"gvk", gvk.String(), "error", err.Error())
			return nil
		}
		out := make([]reconcile.Request, 0, len(cds))
		for i := range cds {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: cds[i].Namespace, Name: cds[i].Name}})
		}
		return out
	}
}

// SetupScaleToZero registers the scale-to-zero reconciler (#393). live must be built with
// client.New (the helper reads live and paginates); templatePath is the shipped controller
// Deployment template, the source of the replica count a controller is woken to.
// writtenBy is this binary's stamp (#669), put on every status patch the reconciler sends.
func SetupScaleToZero(mgr ctrl.Manager, live client.Client, log logging.Logger, templatePath string,
	writtenBy compositiondefinitionsv1alpha1.WrittenBy) error {
	return setupScaleToZero(mgr, live, log, func(gvr schema.GroupVersionResource) (int32, error) {
		return deploy.ChartControllerReplicas(templatePath, gvr)
	}, writtenBy)
}

// specOrVersionChanged passes a definition whose spec changed, or whose served version did. The version
// follows a spec change later, in the status: the pass for the spec change still decides for the old
// version, and without a second one nobody watches or scales the controller of the new one (#1063).
var specOrVersionChanged = predicate.Or(predicate.GenerationChangedPredicate{}, predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		was, ok := e.ObjectOld.(*compositiondefinitionsv1alpha1.CompositionDefinition)
		now, ok2 := e.ObjectNew.(*compositiondefinitionsv1alpha1.CompositionDefinition)
		return ok && ok2 && was.Status.CurrentGVK() != now.Status.CurrentGVK()
	},
})

// setupScaleToZero is SetupScaleToZero with the replica source injected, so a test runs the real
// controller without the mounted chart template.
func setupScaleToZero(mgr ctrl.Manager, live client.Client, log logging.Logger, active func(schema.GroupVersionResource) (int32, error),
	writtenBy compositiondefinitionsv1alpha1.WrittenBy) error {
	r := &scaleToZeroReconciler{
		kube:      mgr.GetClient(),
		live:      live,
		cache:     mgr.GetCache(),
		log:       log.WithValues("controller", "scaletozero"),
		active:    active,
		now:       time.Now,
		writtenBy: writtenBy,
	}
	c, err := ctrl.NewControllerManagedBy(mgr).
		Named("compositiondefinition-scaletozero").
		For(&compositiondefinitionsv1alpha1.CompositionDefinition{}, builder.WithPredicates(specOrVersionChanged)).
		Watches(&compositiondefinitionsv1alpha1.CompositionDefinition{},
			handler.EnqueueRequestsFromMapFunc(enqueueSiblingDefinitions(mgr.GetClient())),
			builder.WithPredicates(specOrVersionChanged)).
		Build(r)
	if err != nil {
		return err
	}
	r.ctrl = c
	return nil
}
