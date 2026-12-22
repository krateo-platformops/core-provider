package compositionmirror

import (
	"context"
	"fmt"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	testAPIVersion = "composition.krateo.io/v1-0-0"
	testKind       = "Portal"
	testNamespace  = "krateo-system"
)

var testGVR = schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v1-0-0", Resource: "portals"}

func portal(name string, spec map[string]interface{}, managed bool) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(testAPIVersion)
	u.SetKind(testKind)
	u.SetNamespace(testNamespace)
	u.SetName(name)
	if spec != nil {
		_ = unstructured.SetNestedMap(u.Object, spec, "spec")
	}
	if managed {
		u.SetLabels(map[string]string{managedByLabel: managedByValue})
	}
	return u
}

func newFakeDyn(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{testGVR: "PortalList"},
		objs...,
	)
}

// staticResolver returns the same spoke for every target — the single-spoke (no fan-out) case.
func staticResolver(dyn dynamic.Interface) spokeResolver {
	return func(context.Context, string) (dynamic.Interface, error) { return dyn, nil }
}

// mapResolver injects a distinct fake spoke per target name, so the fan-out engine can be exercised
// across several spokes without a real clusterkube.Remote.
func mapResolver(m map[string]dynamic.Interface) spokeResolver {
	return func(_ context.Context, target string) (dynamic.Interface, error) {
		dyn, ok := m[target]
		if !ok {
			return nil, fmt.Errorf("no spoke registered for target %q", target)
		}
		return dyn, nil
	}
}

// withTarget stamps the krateo.io/target fan-out annotation onto a hub Composition.
func withTarget(u *unstructured.Unstructured, target string) *unstructured.Unstructured {
	u.SetAnnotations(map[string]string{targetAnnotation: target})
	return u
}

// reflectInstances must, in one pass: create a hub-only instance on the spoke, force the hub spec
// onto a drifted spoke mirror (hub wins), read the spoke status back onto the hub instance, delete a
// managed spoke mirror with no hub counterpart, and leave an unmanaged spoke instance untouched.
func TestReflectInstances(t *testing.T) {
	t.Attr("okf-feature", "composition-mirror")
	ctx := context.Background()

	// Hub: portal-a is new; portal-b's desired spec is replicas=5.
	hub := newFakeDyn(
		portal("portal-a", map[string]interface{}{"replicas": int64(2)}, false),
		portal("portal-b", map[string]interface{}{"replicas": int64(5)}, false),
	)

	// Spoke: portal-b is a managed mirror with a stale spec (1) and a rendered status; portal-orphan
	// is a managed mirror with no hub counterpart; portal-foreign is NOT managed by us.
	spokeB := portal("portal-b", map[string]interface{}{"replicas": int64(1)}, true)
	_ = unstructured.SetNestedMap(spokeB.Object, map[string]interface{}{"ready": true}, "status")
	spoke := newFakeDyn(
		spokeB,
		portal("portal-orphan", map[string]interface{}{}, true),
		portal("portal-foreign", map[string]interface{}{}, false),
	)

	if err := reflectInstances(ctx, reflectParams{
		hub:           hub,
		resolveSpoke:  staticResolver(spoke),
		defaultTarget: "spoke",
		gvr:           testGVR,
		apiVersion:    testAPIVersion,
		kind:          testKind,
		namespace:     testNamespace,
		log:           logging.NewNopLogger(),
	}); err != nil {
		t.Fatalf("reflectInstances: %v", err)
	}

	spokeRes := spoke.Resource(testGVR).Namespace(testNamespace)
	hubRes := hub.Resource(testGVR).Namespace(testNamespace)

	// portal-a created on the spoke, stamped managed, spec mirrored from the hub.
	a, err := spokeRes.Get(ctx, "portal-a", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("portal-a not created on spoke: %v", err)
	}
	if a.GetLabels()[managedByLabel] != managedByValue {
		t.Errorf("portal-a missing management label")
	}
	if r, _, _ := unstructured.NestedInt64(a.Object, "spec", "replicas"); r != 2 {
		t.Errorf("portal-a spec.replicas = %d, want 2", r)
	}

	// portal-b spec forced to the hub's value (hub wins over the spoke's stale 1).
	b, err := spokeRes.Get(ctx, "portal-b", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("portal-b get: %v", err)
	}
	if r, _, _ := unstructured.NestedInt64(b.Object, "spec", "replicas"); r != 5 {
		t.Errorf("portal-b spec.replicas = %d, want 5 (hub wins on drift)", r)
	}

	// portal-b spoke status read back onto the hub instance.
	hb, err := hubRes.Get(ctx, "portal-b", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("hub portal-b get: %v", err)
	}
	if ready, found, _ := unstructured.NestedBool(hb.Object, "status", "ready"); !found || !ready {
		t.Errorf("hub portal-b status.ready = %v (found=%v), want true", ready, found)
	}

	// orphaned managed mirror deleted.
	if _, err := spokeRes.Get(ctx, "portal-orphan", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("portal-orphan should be garbage-collected, got err=%v", err)
	}

	// unmanaged instance left untouched.
	if _, err := spokeRes.Get(ctx, "portal-foreign", metav1.GetOptions{}); err != nil {
		t.Errorf("portal-foreign (unmanaged) must survive GC, got err=%v", err)
	}
}

// Fan-out: an instance carrying krateo.io/target is mirrored to the annotated target's spoke, while an
// unannotated instance goes to the CD's default spoke. Each spoke is garbage-collected only against
// the instances bound to IT — so a managed orphan on the annotated spoke is removed, and neither
// instance leaks onto the other's spoke.
func TestReflectInstances_FanOut(t *testing.T) {
	t.Attr("okf-feature", "composition-mirror")
	ctx := context.Background()

	// Hub: portal-default has no annotation (-> default spoke); portal-tenant targets "spoke-b".
	hub := newFakeDyn(
		portal("portal-default", map[string]interface{}{"replicas": int64(2)}, false),
		withTarget(portal("portal-tenant", map[string]interface{}{"replicas": int64(7)}, false), "spoke-b"),
	)

	spokeDefault := newFakeDyn()
	// spoke-b already holds a managed mirror with no hub counterpart bound to it -> must be GC'd.
	spokeB := newFakeDyn(portal("portal-orphan-b", map[string]interface{}{}, true))

	if err := reflectInstances(ctx, reflectParams{
		hub: hub,
		resolveSpoke: mapResolver(map[string]dynamic.Interface{
			"spoke-default": spokeDefault,
			"spoke-b":       spokeB,
		}),
		defaultTarget: "spoke-default",
		gvr:           testGVR,
		apiVersion:    testAPIVersion,
		kind:          testKind,
		namespace:     testNamespace,
		log:           logging.NewNopLogger(),
	}); err != nil {
		t.Fatalf("reflectInstances: %v", err)
	}

	defRes := spokeDefault.Resource(testGVR).Namespace(testNamespace)
	bRes := spokeB.Resource(testGVR).Namespace(testNamespace)

	// portal-default mirrored to the default spoke only.
	if d, err := defRes.Get(ctx, "portal-default", metav1.GetOptions{}); err != nil {
		t.Fatalf("portal-default not on default spoke: %v", err)
	} else if r, _, _ := unstructured.NestedInt64(d.Object, "spec", "replicas"); r != 2 {
		t.Errorf("portal-default spec.replicas = %d, want 2", r)
	}
	if _, err := bRes.Get(ctx, "portal-default", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("portal-default must NOT leak onto the annotated spoke, got err=%v", err)
	}

	// portal-tenant mirrored to the annotated spoke only.
	if b, err := bRes.Get(ctx, "portal-tenant", metav1.GetOptions{}); err != nil {
		t.Fatalf("portal-tenant not on spoke-b: %v", err)
	} else if r, _, _ := unstructured.NestedInt64(b.Object, "spec", "replicas"); r != 7 {
		t.Errorf("portal-tenant spec.replicas = %d, want 7", r)
	}
	if _, err := defRes.Get(ctx, "portal-tenant", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("portal-tenant must NOT leak onto the default spoke, got err=%v", err)
	}

	// The annotated spoke's own orphan is garbage-collected (per-target desired set).
	if _, err := bRes.Get(ctx, "portal-orphan-b", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("portal-orphan-b should be garbage-collected on spoke-b, got err=%v", err)
	}
}

// Retarget: an instance's krateo.io/target now points at spoke-b, but a stale managed mirror still sits
// on spoke-a — which no current annotation names, so only the namespace sweep (injected sweepTargets)
// reaches it. reflectInstances must GC the stale mirror on spoke-a, create the mirror on spoke-b, and
// leave an UNMANAGED instance on spoke-a untouched.
func TestReflectInstances_RetargetSweepsOrphan(t *testing.T) {
	ctx := context.Background()

	hub := newFakeDyn(
		withTarget(portal("portal-tenant", map[string]interface{}{"replicas": int64(3)}, false), "spoke-b"),
	)

	// spoke-a: the stale managed mirror + an unmanaged foreign instance. spoke-b: empty.
	spokeA := newFakeDyn(
		portal("portal-tenant", map[string]interface{}{"replicas": int64(3)}, true),
		portal("portal-foreign", map[string]interface{}{}, false),
	)
	spokeB := newFakeDyn()

	if err := reflectInstances(ctx, reflectParams{
		hub: hub,
		resolveSpoke: mapResolver(map[string]dynamic.Interface{
			"spoke-default": newFakeDyn(),
			"spoke-a":       spokeA,
			"spoke-b":       spokeB,
		}),
		defaultTarget: "spoke-default",
		sweepTargets:  []string{"spoke-a"}, // no instance targets spoke-a anymore, but it must be swept
		gvr:           testGVR,
		apiVersion:    testAPIVersion,
		kind:          testKind,
		namespace:     testNamespace,
		log:           logging.NewNopLogger(),
	}); err != nil {
		t.Fatalf("reflectInstances: %v", err)
	}

	aRes := spokeA.Resource(testGVR).Namespace(testNamespace)
	bRes := spokeB.Resource(testGVR).Namespace(testNamespace)

	// Stale managed mirror on spoke-a is garbage-collected by the sweep.
	if _, err := aRes.Get(ctx, "portal-tenant", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("retargeted-away mirror on spoke-a should be swept, got err=%v", err)
	}
	// The unmanaged instance on spoke-a survives (sweep only ever touches our own mirrors).
	if _, err := aRes.Get(ctx, "portal-foreign", metav1.GetOptions{}); err != nil {
		t.Errorf("unmanaged instance on spoke-a must survive the sweep, got err=%v", err)
	}
	// The mirror is now present on the new target spoke-b.
	if _, err := bRes.Get(ctx, "portal-tenant", metav1.GetOptions{}); err != nil {
		t.Errorf("portal-tenant should be mirrored to spoke-b, got err=%v", err)
	}
}

// A resolve failure on a sweep-only target (one with no instances) must NOT fail the reconcile: an
// unreachable or unrelated namespace KubernetesTarget can't break this CD's reflection. The live
// instance still reflects to its default spoke.
func TestReflectInstances_SweepOnlyResolveFailureIsNonFatal(t *testing.T) {
	ctx := context.Background()

	hub := newFakeDyn(portal("portal-x", map[string]interface{}{"replicas": int64(1)}, false))
	spokeDefault := newFakeDyn()

	err := reflectInstances(ctx, reflectParams{
		hub: hub,
		resolveSpoke: func(_ context.Context, target string) (dynamic.Interface, error) {
			if target == "dead" {
				return nil, fmt.Errorf("boom: %q unreachable", target)
			}
			return spokeDefault, nil
		},
		defaultTarget: "spoke-default",
		sweepTargets:  []string{"dead"}, // no instance targets "dead" -> best-effort, must not fail
		gvr:           testGVR,
		apiVersion:    testAPIVersion,
		kind:          testKind,
		namespace:     testNamespace,
		log:           logging.NewNopLogger(),
	})
	if err != nil {
		t.Fatalf("sweep-only resolve failure must be non-fatal, got %v", err)
	}
	// The live instance still reflected despite the dead sweep target.
	if _, err := spokeDefault.Resource(testGVR).Namespace(testNamespace).Get(ctx, "portal-x", metav1.GetOptions{}); err != nil {
		t.Errorf("portal-x should still be mirrored to the default spoke, got err=%v", err)
	}
}

func remoteCD(name, ns, targetRef string) *compositiondefinitionsv1alpha1.CompositionDefinition {
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
	}
	if targetRef != "" {
		cd.Spec.Deploy = &compositiondefinitionsv1alpha1.DeploymentTarget{
			TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: targetRef},
		}
	}
	return cd
}

func newReconciler(t *testing.T, objs ...client.Object) *Reconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := compositiondefinitionsv1alpha1.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	hub := fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return &Reconciler{hub: hub, hubDynamic: newFakeDyn(), log: logging.NewNopLogger()}
}

func reconcileReq(name, ns string) reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}}
}

// A local CompositionDefinition (no deploy.targetRef) is a strict no-op for the reflector.
func TestReconcile_LocalIsNoOp(t *testing.T) {
	r := newReconciler(t, remoteCD("local-cd", "krateo-system", ""))
	res, err := r.Reconcile(context.Background(), reconcileReq("local-cd", "krateo-system"))
	if err != nil {
		t.Fatalf("local CD reconcile: unexpected error %v", err)
	}
	if res != (reconcile.Result{}) {
		t.Fatalf("local CD reconcile should not requeue, got %+v", res)
	}
}

// A remote CD whose generated GVK is not yet recorded requeues on the short pending interval and does
// not reach the spoke.
func TestReconcile_PendingGVKRequeuesShort(t *testing.T) {
	r := newReconciler(t, remoteCD("pending-cd", "krateo-system", "spoke"))
	res, err := r.Reconcile(context.Background(), reconcileReq("pending-cd", "krateo-system"))
	if err != nil {
		t.Fatalf("pending CD reconcile: unexpected error %v", err)
	}
	if res.RequeueAfter != requeuePending {
		t.Fatalf("pending CD should requeue after %v, got %v", requeuePending, res.RequeueAfter)
	}
}

// Failure isolation: when the spoke is unreachable (its KubernetesTarget is missing), the reflector
// SURFACES the error so controller-runtime applies rate-limited backoff — rather than swallowing it
// and hammering the dead target at the flat resync interval.
func TestReconcile_UnreachableSpokeSurfacesError(t *testing.T) {
	cd := remoteCD("remote-cd", "krateo-system", "missing-target")
	cd.Status.ApiVersion = testAPIVersion
	cd.Status.Kind = testKind
	cd.Status.Resource = "portals"

	r := newReconciler(t, cd)
	_, err := r.Reconcile(context.Background(), reconcileReq("remote-cd", "krateo-system"))
	if err == nil {
		t.Fatal("expected reconcile to return an error for an unreachable spoke (backoff), got nil")
	}
}

// A hub Composition event maps only to the remote-targeted CompositionDefinition of the SAME Kind in
// the SAME namespace — never a local CD (which doesn't reflect), a different Kind, or another namespace.
func TestEnqueueCDForComposition(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := compositiondefinitionsv1alpha1.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}

	remote := remoteCD("portal-cd", "krateo-system", "spoke")
	remote.Status.Kind = "Portal"
	local := remoteCD("portal-local", "krateo-system", "") // local, same Kind -> excluded (no reflection)
	local.Status.Kind = "Portal"
	otherKind := remoteCD("db-cd", "krateo-system", "spoke")
	otherKind.Status.Kind = "Database" // different Kind -> excluded
	otherNS := remoteCD("portal-elsewhere", "team-b", "spoke")
	otherNS.Status.Kind = "Portal" // different namespace -> excluded

	hub := fakeclient.NewClientBuilder().WithScheme(scheme).
		WithObjects(remote, local, otherKind, otherNS).Build()

	comp := &unstructured.Unstructured{}
	comp.SetGroupVersionKind(schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "Portal"})
	comp.SetNamespace("krateo-system")
	comp.SetName("my-portal")

	reqs := enqueueCDForComposition(hub)(context.Background(), comp)
	if len(reqs) != 1 {
		t.Fatalf("expected exactly one enqueued CD, got %d: %v", len(reqs), reqs)
	}
	if reqs[0].Name != "portal-cd" || reqs[0].Namespace != "krateo-system" {
		t.Fatalf("expected krateo-system/portal-cd, got %v", reqs[0].NamespacedName)
	}
}

// mirrorStatusUp must NOT write when the hub status already equals the spoke's. An unconditional
// UpdateStatus would bump the hub Composition's resourceVersion and re-fire the dynamic watch, looping
// forever. Here hub and spoke already agree, so zero status writes must occur.
func TestReflectInstances_StatusIdempotent(t *testing.T) {
	ctx := context.Background()
	ready := map[string]interface{}{"phase": "ready"}

	hubA := portal("portal-a", map[string]interface{}{"tenant": "acme"}, false)
	_ = unstructured.SetNestedMap(hubA.Object, ready, "status")
	hub := newFakeDyn(hubA)

	spokeA := portal("portal-a", map[string]interface{}{"tenant": "acme"}, true)
	_ = unstructured.SetNestedMap(spokeA.Object, ready, "status")
	spoke := newFakeDyn(spokeA)

	var statusWrites int
	hub.PrependReactor("update", "portals", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() == "status" {
			statusWrites++
		}
		return false, nil, nil
	})

	if err := reflectInstances(ctx, reflectParams{
		hub: hub, resolveSpoke: staticResolver(spoke), defaultTarget: "spoke", gvr: testGVR,
		apiVersion: testAPIVersion, kind: testKind, namespace: testNamespace, log: logging.NewNopLogger(),
	}); err != nil {
		t.Fatalf("reflectInstances: %v", err)
	}
	if statusWrites != 0 {
		t.Errorf("expected 0 hub status writes when status is unchanged, got %d — would loop the dynamic watch", statusWrites)
	}
}

// A live remote CD gets the hub-teardown finalizer so the reflector observes its deletion. (The
// reconcile then errors on the missing spoke, but the finalizer must already be persisted.)
func TestReconcile_AddsFinalizerToRemoteCD(t *testing.T) {
	ctx := context.Background()
	cd := remoteCD("remote-cd", "krateo-system", "missing-target")
	cd.Status.ApiVersion = testAPIVersion
	cd.Status.Kind = testKind
	cd.Status.Resource = "portals"

	r := newReconciler(t, cd)
	_, _ = r.Reconcile(ctx, reconcileReq("remote-cd", "krateo-system"))

	got := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	if err := r.hub.Get(ctx, types.NamespacedName{Name: "remote-cd", Namespace: "krateo-system"}, got); err != nil {
		t.Fatalf("get CD: %v", err)
	}
	if !controllerutil.ContainsFinalizer(got, cdFinalizer) {
		t.Errorf("remote CD should carry the hub-teardown finalizer, has %v", got.GetFinalizers())
	}
}

func deletingCD(t *testing.T, name, targetRef string, extra ...client.Object) client.Client {
	t.Helper()
	ctx := context.Background()
	cd := remoteCD(name, "krateo-system", targetRef)
	cd.Status.ApiVersion = testAPIVersion
	cd.Status.Kind = testKind
	cd.Status.Resource = "portals"
	cd.SetFinalizers([]string{cdFinalizer})

	scheme := runtime.NewScheme()
	if err := compositiondefinitionsv1alpha1.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	hub := fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(append([]client.Object{cd}, extra...)...).Build()
	// Delete: because the CD carries a finalizer this only sets deletionTimestamp.
	if err := hub.Delete(ctx, cd); err != nil {
		t.Fatalf("delete CD: %v", err)
	}
	return hub
}

func hasCDFinalizer(t *testing.T, hub client.Client, name string) (found, present bool) {
	t.Helper()
	got := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	err := hub.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "krateo-system"}, got)
	if apierrors.IsNotFound(err) {
		return false, false
	}
	if err != nil {
		t.Fatalf("get CD: %v", err)
	}
	return true, controllerutil.ContainsFinalizer(got, cdFinalizer)
}

// A finalized CD with no remote target still cleans up its hub Composition instances and releases the
// finalizer — the hub side never wedges, and no spoke is required.
func TestReconcile_DeleteCleansHubAndReleases(t *testing.T) {
	ctx := context.Background()
	hub := deletingCD(t, "local-cd", "") // no targetRef -> local: skips the spoke teardown
	hubDyn := newFakeDyn(ownedBy(portal("portal-1", nil, false), "local-cd", "v1-0-0"), ownedBy(portal("portal-2", nil, false), "local-cd", "v1-0-0"))

	r := &Reconciler{hub: hub, hubDynamic: hubDyn, log: logging.NewNopLogger()}
	if _, err := r.Reconcile(ctx, reconcileReq("local-cd", "krateo-system")); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	res := hubDyn.Resource(testGVR).Namespace(testNamespace)
	for _, n := range []string{"portal-1", "portal-2"} {
		if _, err := res.Get(ctx, n, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("hub composition %s should be deleted on teardown, got err=%v", n, err)
		}
	}
	if found, present := hasCDFinalizer(t, hub, "local-cd"); found && present {
		t.Errorf("finalizer should be released once teardown completes")
	}
}

// Fail-safe: a remote CD whose spoke is unreachable at delete time must NOT release the finalizer — it
// stays Terminating and retries, so the spoke mirrors can never be orphaned by a premature release.
func TestReconcile_DeleteBlocksOnUnreachableSpoke(t *testing.T) {
	ctx := context.Background()
	hub := deletingCD(t, "remote-cd", "missing-target") // target doesn't exist -> clusterkube.Remote fails

	r := &Reconciler{hub: hub, hubDynamic: newFakeDyn(), log: logging.NewNopLogger()}
	if _, err := r.Reconcile(ctx, reconcileReq("remote-cd", "krateo-system")); err == nil {
		t.Fatal("expected an error when the spoke is unreachable at teardown, got nil")
	}
	found, present := hasCDFinalizer(t, hub, "remote-cd")
	if !found || !present {
		t.Errorf("finalizer must NOT be released while the spoke is unreachable (found=%v present=%v)", found, present)
	}
}

// Fan-out teardown: on CD delete the reflector must garbage-collect the managed mirrors on EVERY spoke
// its instances fanned out to (default + each krateo.io/target), AND sweep the other KubernetesTargets
// in the namespace so a mirror left on a spoke an instance was retargeted away from is also collected —
// then release the finalizer. The live targets are read from the hub Compositions before they are
// deleted; spoke-c is a namespace target no current annotation names but which still holds an orphan.
func TestReconcile_DeleteCleansAllFanOutTargets(t *testing.T) {
	ctx := context.Background()
	// spoke-c: a namespace KubernetesTarget nothing currently references (an instance was retargeted
	// away from it), leaving a managed orphan there that the namespace sweep must still collect.
	ktC := &compositiondefinitionsv1alpha1.KubernetesTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "spoke-c", Namespace: "krateo-system"},
	}
	hub := deletingCD(t, "remote-cd", "spoke-default", ktC)

	// Hub Compositions record the live fan-out: portal-default -> default spoke, portal-tenant -> spoke-b.
	hubDyn := newFakeDyn(
		ownedBy(portal("portal-default", map[string]interface{}{}, false), "remote-cd", "v1-0-0"),
		withTarget(ownedBy(portal("portal-tenant", map[string]interface{}{}, false), "remote-cd", "v1-0-0"), "spoke-b"),
	)

	// Each spoke holds a managed mirror teardown must delete; spoke-c's is a retargeted-away orphan.
	spokeDefault := newFakeDyn(portal("portal-default", map[string]interface{}{}, true))
	spokeB := newFakeDyn(portal("portal-tenant", map[string]interface{}{}, true))
	spokeC := newFakeDyn(ownedBy(portal("portal-ghost", map[string]interface{}{}, true), "remote-cd", "v1-0-0"))
	spokes := map[string]dynamic.Interface{
		"spoke-default": spokeDefault, "spoke-b": spokeB, "spoke-c": spokeC,
	}

	r := &Reconciler{
		hub:        hub,
		hubDynamic: hubDyn,
		log:        logging.NewNopLogger(),
		newSpoke: func(_ context.Context, _ client.Client, _, target string) (dynamic.Interface, error) {
			dyn, ok := spokes[target]
			if !ok {
				return nil, fmt.Errorf("no spoke for target %q", target)
			}
			return dyn, nil
		},
	}
	if _, err := r.Reconcile(ctx, reconcileReq("remote-cd", "krateo-system")); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	// The two live spokes AND the swept namespace spoke all have their managed mirrors removed.
	for _, tc := range []struct {
		spoke dynamic.Interface
		name  string
	}{
		{spokeDefault, "portal-default"},
		{spokeB, "portal-tenant"},
		{spokeC, "portal-ghost"},
	} {
		if _, err := tc.spoke.Resource(testGVR).Namespace(testNamespace).Get(ctx, tc.name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("mirror %s should be torn down, got err=%v", tc.name, err)
		}
	}

	// Hub Compositions cleared and the finalizer released.
	if list, err := hubDyn.Resource(testGVR).Namespace(testNamespace).List(ctx, metav1.ListOptions{}); err != nil {
		t.Fatalf("list hub: %v", err)
	} else if len(list.Items) != 0 {
		t.Errorf("hub compositions should be deleted on teardown, %d remain", len(list.Items))
	}
	if found, present := hasCDFinalizer(t, hub, "remote-cd"); found && present {
		t.Errorf("finalizer should be released once all fan-out spokes are torn down")
	}
}

func TestDeleteOwnedHubCompositions(t *testing.T) {
	ctx := context.Background()
	hubDyn := newFakeDyn(ownedBy(portal("a", nil, false), "cd", "v1-0-0"), ownedBy(portal("b", nil, false), "cd", "v1-0-0"))
	if _, err := deleteOwnedHubCompositions(ctx, hubDyn, testGVR, testNamespace, ownership{owner: getters.DefinitionRef{Name: "cd", Namespace: testNamespace}, versions: []string{"v1-0-0"}}); err != nil {
		t.Fatalf("deleteOwnedHubCompositions: %v", err)
	}
	list, err := hubDyn.Resource(testGVR).Namespace(testNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list.Items) != 0 {
		t.Errorf("expected all hub compositions deleted, %d remain", len(list.Items))
	}
}

func withLabels(u *unstructured.Unstructured, labels map[string]string) *unstructured.Unstructured {
	existing := u.GetLabels()
	if existing == nil {
		existing = map[string]string{}
	}
	for k, v := range labels {
		existing[k] = v
	}
	u.SetLabels(existing)
	return u
}

// The spoke cdc resolves an instance's CompositionDefinition from krateo.io/composition-definition-*
// (+ composition-version) labels. mirrorDown must carry the hub Composition's labels onto the spoke
// mirror so resolution doesn't depend on the projected admission policy or the unique-kind fallback —
// while keeping the management marker and preserving any labels the spoke itself added.
func TestReflectInstances_PropagatesDefinitionRefLabels(t *testing.T) {
	ctx := context.Background()
	refLabels := map[string]string{
		"krateo.io/composition-definition-name":     "my-cd",
		"krateo.io/composition-definition-resource": "portals",
		"krateo.io/composition-version":             "v1-0-0",
	}

	// portal-new: hub-only (create path). portal-upd: already mirrored with a spoke-added label
	// (update path — must be preserved).
	hub := newFakeDyn(
		withLabels(portal("portal-new", map[string]interface{}{"replicas": int64(1)}, false), refLabels),
		withLabels(portal("portal-upd", map[string]interface{}{"replicas": int64(1)}, false), refLabels),
	)
	spoke := newFakeDyn(
		withLabels(portal("portal-upd", map[string]interface{}{"replicas": int64(9)}, true), map[string]string{"spoke.local/added": "keep"}),
	)

	if err := reflectInstances(ctx, reflectParams{
		hub:           hub,
		resolveSpoke:  mapResolver(map[string]dynamic.Interface{"spoke-default": spoke}),
		defaultTarget: "spoke-default",
		gvr:           testGVR,
		apiVersion:    testAPIVersion,
		kind:          testKind,
		namespace:     testNamespace,
		log:           logging.NewNopLogger(),
	}); err != nil {
		t.Fatalf("reflectInstances: %v", err)
	}
	res := spoke.Resource(testGVR).Namespace(testNamespace)

	// create path: mirror carries the definition-ref labels + management marker.
	nw, err := res.Get(ctx, "portal-new", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("portal-new mirror not created: %v", err)
	}
	for k, want := range refLabels {
		if nw.GetLabels()[k] != want {
			t.Errorf("portal-new mirror label %q = %q, want %q (labels %v)", k, nw.GetLabels()[k], want, nw.GetLabels())
		}
	}
	if nw.GetLabels()[managedByLabel] != managedByValue {
		t.Errorf("portal-new mirror missing management label")
	}

	// update path: definition-ref labels synced on, management marker kept, spoke-added label preserved.
	up, err := res.Get(ctx, "portal-upd", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("portal-upd get: %v", err)
	}
	if up.GetLabels()["krateo.io/composition-definition-name"] != "my-cd" {
		t.Errorf("portal-upd mirror missing synced definition-ref label, has %v", up.GetLabels())
	}
	if up.GetLabels()[managedByLabel] != managedByValue {
		t.Errorf("portal-upd mirror lost management label")
	}
	if up.GetLabels()["spoke.local/added"] != "keep" {
		t.Errorf("portal-upd mirror dropped the spoke-added label, has %v", up.GetLabels())
	}
}

// withStatus stamps a rendered status onto a spoke instance.
func withStatus(u *unstructured.Unstructured, status map[string]interface{}) *unstructured.Unstructured {
	_ = unstructured.SetNestedMap(u.Object, status, "status")
	return u
}

// rejectWrites makes the fake spoke refuse every create/update of the named instance, the way a spoke
// whose admission rejects one hub spec does. It records every delete the spoke receives.
func rejectWrites(spoke *dynamicfake.FakeDynamicClient, bad ...string) *[]string {
	var deleted []string
	isBad := func(obj runtime.Object) bool {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return false
		}
		for _, b := range bad {
			if u.GetName() == b {
				return true
			}
		}
		return false
	}
	spoke.PrependReactor("*", "portals", func(a clienttesting.Action) (bool, runtime.Object, error) {
		switch act := a.(type) {
		case clienttesting.DeleteAction:
			deleted = append(deleted, act.GetName())
		case clienttesting.CreateAction:
			if isBad(act.GetObject()) {
				return true, nil, apierrors.NewBadRequest("spec rejected by the spoke")
			}
		case clienttesting.UpdateAction:
			if isBad(act.GetObject()) {
				return true, nil, apierrors.NewBadRequest("spec rejected by the spoke")
			}
		}
		return false, nil, nil
	})
	return &deleted
}

func hubStatusReady(t *testing.T, hub dynamic.Interface, name string) bool {
	t.Helper()
	h, err := hub.Resource(testGVR).Namespace(testNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("hub get %s: %v", name, err)
	}
	ready, _, _ := unstructured.NestedBool(h.Object, "status", "ready")
	return ready
}

func spokeReplicas(t *testing.T, spoke dynamic.Interface, name string) int64 {
	t.Helper()
	s, err := spoke.Resource(testGVR).Namespace(testNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("spoke get %s: %v", name, err)
	}
	r, _, _ := unstructured.NestedInt64(s.Object, "spec", "replicas")
	return r
}

// core-provider#755: A, bad, C bound to one target; the spoke rejects "portal-bad". A and C must still
// be mirrored down and statused up, the error must name the failing instance, and nothing may be deleted
// (the failing instance is in desired, so its stale spoke copy is not an orphan).
func TestReflectInstances_FailingInstanceDoesNotStarveLaterOnes(t *testing.T) {
	ctx := context.Background()
	hub := newFakeDyn(
		portal("portal-a", map[string]interface{}{"replicas": int64(2)}, false),
		portal("portal-bad", map[string]interface{}{"replicas": int64(3)}, false),
		portal("portal-c", map[string]interface{}{"replicas": int64(4)}, false),
	)
	ready := map[string]interface{}{"ready": true}
	spoke := newFakeDyn(
		withStatus(portal("portal-a", map[string]interface{}{"replicas": int64(1)}, true), ready),
		withStatus(portal("portal-bad", map[string]interface{}{"replicas": int64(1)}, true), ready),
		withStatus(portal("portal-c", map[string]interface{}{"replicas": int64(1)}, true), ready),
	)
	deleted := rejectWrites(spoke, "portal-bad")

	err := reflectInstances(ctx, reflectParams{
		hub: hub, resolveSpoke: staticResolver(spoke), defaultTarget: "spoke",
		gvr: testGVR, apiVersion: testAPIVersion, kind: testKind, namespace: testNamespace,
		log: logging.NewNopLogger(),
	})
	if err == nil || !strings.Contains(err.Error(), "portal-bad") {
		t.Fatalf("want an error naming portal-bad, got %v", err)
	}
	if r := spokeReplicas(t, spoke, "portal-a"); r != 2 {
		t.Errorf("portal-a spoke replicas = %d, want 2 (mirrored down)", r)
	}
	if r := spokeReplicas(t, spoke, "portal-c"); r != 4 {
		t.Errorf("portal-c spoke replicas = %d, want 4 (mirrored down after the failure)", r)
	}
	if !hubStatusReady(t, hub, "portal-a") || !hubStatusReady(t, hub, "portal-c") {
		t.Errorf("portal-a and portal-c must be statused up")
	}
	if len(*deleted) != 0 {
		t.Errorf("nothing may be deleted, got %v", *deleted)
	}
}

// Two failing instances are both reported: the aggregate does not keep only the first.
func TestReflectInstances_AggregatesEveryFailure(t *testing.T) {
	ctx := context.Background()
	hub := newFakeDyn(
		portal("portal-bad1", map[string]interface{}{"replicas": int64(1)}, false),
		portal("portal-bad2", map[string]interface{}{"replicas": int64(1)}, false),
	)
	spoke := newFakeDyn()
	rejectWrites(spoke, "portal-bad1", "portal-bad2")
	err := reflectInstances(ctx, reflectParams{
		hub: hub, resolveSpoke: staticResolver(spoke), defaultTarget: "spoke",
		gvr: testGVR, apiVersion: testAPIVersion, kind: testKind, namespace: testNamespace,
		log: logging.NewNopLogger(),
	})
	if err == nil || !strings.Contains(err.Error(), "portal-bad1") || !strings.Contains(err.Error(), "portal-bad2") {
		t.Fatalf("want both failures in the error, got %v", err)
	}
}

// core-provider#755: T1 is unreachable and has instances; T2's instances must still be mirrored, and the
// error must name T1. Run repeatedly because the visit order is map order.
func TestReflectInstances_UnreachableTargetDoesNotStarveOthers(t *testing.T) {
	for i := 0; i < 20; i++ {
		ctx := context.Background()
		hub := newFakeDyn(
			withTarget(portal("portal-1", map[string]interface{}{"replicas": int64(1)}, false), "t1"),
			withTarget(portal("portal-2", map[string]interface{}{"replicas": int64(2)}, false), "t2"),
			withTarget(portal("portal-3", map[string]interface{}{"replicas": int64(3)}, false), "t2"),
		)
		t2 := newFakeDyn()
		err := reflectInstances(ctx, reflectParams{
			hub:           hub,
			resolveSpoke:  mapResolver(map[string]dynamic.Interface{"t2": t2}), // t1 unresolvable
			defaultTarget: "t2",
			gvr:           testGVR, apiVersion: testAPIVersion, kind: testKind, namespace: testNamespace,
			log: logging.NewNopLogger(),
		})
		if err == nil || !strings.Contains(err.Error(), `"t1"`) {
			t.Fatalf("want an error naming t1, got %v", err)
		}
		for _, n := range []string{"portal-2", "portal-3"} {
			if _, gerr := t2.Resource(testGVR).Namespace(testNamespace).Get(ctx, n, metav1.GetOptions{}); gerr != nil {
				t.Fatalf("iteration %d: %s not mirrored to t2: %v", i, n, gerr)
			}
		}
	}
}

// GC safety: a failed mirrorDown must not make GC delete a live mirror, while a genuine orphan on the
// same target is still collected (GC ran; it was not skipped wholesale).
func TestReflectInstances_FailedMirrorIsNotAnOrphan(t *testing.T) {
	ctx := context.Background()
	hub := newFakeDyn(portal("portal-bad", map[string]interface{}{"replicas": int64(3)}, false))
	spoke := newFakeDyn(
		portal("portal-bad", map[string]interface{}{"replicas": int64(1)}, true),
		portal("portal-orphan", map[string]interface{}{}, true),
	)
	deleted := rejectWrites(spoke, "portal-bad")
	err := reflectInstances(ctx, reflectParams{
		hub: hub, resolveSpoke: staticResolver(spoke), defaultTarget: "spoke",
		gvr: testGVR, apiVersion: testAPIVersion, kind: testKind, namespace: testNamespace,
		log: logging.NewNopLogger(),
	})
	if err == nil {
		t.Fatal("want the mirror failure returned")
	}
	if _, gerr := spoke.Resource(testGVR).Namespace(testNamespace).Get(ctx, "portal-bad", metav1.GetOptions{}); gerr != nil {
		t.Errorf("live mirror portal-bad must survive GC, got %v", gerr)
	}
	if _, gerr := spoke.Resource(testGVR).Namespace(testNamespace).Get(ctx, "portal-orphan", metav1.GetOptions{}); !apierrors.IsNotFound(gerr) {
		t.Errorf("genuine orphan should still be collected, got %v", gerr)
	}
	if len(*deleted) != 1 || (*deleted)[0] != "portal-orphan" {
		t.Errorf("deletes = %v, want only portal-orphan", *deleted)
	}
}
