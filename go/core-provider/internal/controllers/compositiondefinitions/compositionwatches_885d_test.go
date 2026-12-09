package compositiondefinitions

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/krateo-platformops/core-provider/apis"
	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// #885 d. The per-version composition watches of three reconcilers ride one metadata informer per GVK,
// so one owner removes it and forgets every subscriber.

var (
	cw885Group = "composition.krateo.io"
	cw885V1    = schema.GroupVersionKind{Group: cw885Group, Version: "v1-0-0", Kind: "FireworksApp"}
	cw885V2    = schema.GroupVersionKind{Group: cw885Group, Version: "v2-0-0", Kind: "FireworksApp"}
)

// removalCache records RemoveInformer; everything else is the embedded nil interface (never called).
type removalCache struct {
	cache.Cache
	mu      sync.Mutex
	removed []schema.GroupVersionKind
	err     error
}

func (c *removalCache) RemoveInformer(_ context.Context, obj client.Object) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	c.removed = append(c.removed, obj.GetObjectKind().GroupVersionKind())
	return nil
}

func (c *removalCache) removals(gvk schema.GroupVersionKind) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, g := range c.removed {
		if g == gvk {
			n++
		}
	}
	return n
}

var allSubscribers885 = []string{watchSubscriberApiRefRoles, watchSubscriberScaleToZero, watchSubscriberRBACGranter}

func TestCompositionWatches_EnsureIsIdempotentPerSubscriber(t *testing.T) {
	w := newCompositionWatches(&removalCache{})
	starts := map[string]int{}
	for i := 0; i < 3; i++ {
		for _, s := range allSubscribers885 {
			s := s
			if err := w.Ensure(cw885V1, s, func() error { starts[s]++; return nil }); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, s := range allSubscribers885 {
		if starts[s] != 1 {
			t.Errorf("subscriber %s started %d times, want 1", s, starts[s])
		}
		if !w.Registered(cw885V1, s) {
			t.Errorf("subscriber %s not registered", s)
		}
	}
	// Another GVK is its own registration.
	n := 0
	if err := w.Ensure(cw885V2, watchSubscriberScaleToZero, func() error { n++; return nil }); err != nil || n != 1 {
		t.Fatalf("v2 start n=%d err=%v, want one start", n, err)
	}
}

func TestCompositionWatches_FailedStartIsRetried(t *testing.T) {
	w := newCompositionWatches(&removalCache{})
	boom := errors.New("boom")
	if err := w.Ensure(cw885V1, watchSubscriberApiRefRoles, func() error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the start's error", err)
	}
	if w.Registered(cw885V1, watchSubscriberApiRefRoles) {
		t.Fatal("a failed start must not be registered")
	}
	n := 0
	if err := w.Ensure(cw885V1, watchSubscriberApiRefRoles, func() error { n++; return nil }); err != nil || n != 1 {
		t.Fatalf("retry n=%d err=%v", n, err)
	}
}

// Retire removes the informer ONCE however many subscribers there are, clears all of them, and leaves
// another GVK's registrations alone. Ensure after Retire registers again.
func TestCompositionWatches_RetireRemovesOnceAndClearsEverySubscriber(t *testing.T) {
	c := &removalCache{}
	w := newCompositionWatches(c)
	for _, s := range allSubscribers885 {
		_ = w.Ensure(cw885V1, s, func() error { return nil })
		_ = w.Ensure(cw885V2, s, func() error { return nil })
	}
	if err := w.Retire(context.Background(), cw885V1); err != nil {
		t.Fatal(err)
	}
	if got := c.removals(cw885V1); got != 1 {
		t.Fatalf("informer removed %d times, want exactly 1", got)
	}
	if got := c.removals(cw885V2); got != 0 {
		t.Fatalf("v2's informer removed %d times, want 0", got)
	}
	for _, s := range allSubscribers885 {
		if w.Registered(cw885V1, s) {
			t.Errorf("%s still registered on retired v1", s)
		}
		if !w.Registered(cw885V2, s) {
			t.Errorf("%s lost its v2 registration", s)
		}
	}
	// Re-serve: every subscriber registers again.
	for _, s := range allSubscribers885 {
		n := 0
		if err := w.Ensure(cw885V1, s, func() error { n++; return nil }); err != nil || n != 1 {
			t.Errorf("%s: Ensure after Retire started %d times (err %v), want 1", s, n, err)
		}
	}
}

// A removal that fails leaves the registrations: the informer is still there and still feeds them.
func TestCompositionWatches_FailedRetireKeepsRegistrations(t *testing.T) {
	c := &removalCache{err: errors.New("no")}
	w := newCompositionWatches(c)
	_ = w.Ensure(cw885V1, watchSubscriberApiRefRoles, func() error { return nil })
	if err := w.Retire(context.Background(), cw885V1); err == nil {
		t.Fatal("want the removal error")
	}
	if !w.Registered(cw885V1, watchSubscriberApiRefRoles) {
		t.Fatal("registration cleared although the informer was not removed")
	}
}

func TestCompositionWatches_ConcurrentEnsureStartsOnce(t *testing.T) {
	w := newCompositionWatches(&removalCache{})
	var mu sync.Mutex
	starts := 0
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = w.Ensure(cw885V1, watchSubscriberRBACGranter, func() error { mu.Lock(); starts++; mu.Unlock(); return nil })
		}()
	}
	wg.Wait()
	if starts != 1 {
		t.Fatalf("started %d times, want 1", starts)
	}
}

// ---- the three reconcilers go through the registry ----

type fakeCtrl885 struct {
	controller.Controller
	n int
}

func (f *fakeCtrl885) Watch(source.TypedSource[reconcile.Request]) error { f.n++; return nil }

type fakeTypedCtrl885 struct {
	controller.TypedController[grantRequest]
	n int
}

func (f *fakeTypedCtrl885) Watch(source.TypedSource[grantRequest]) error { f.n++; return nil }

// The three reconcilers register through ONE owner per cache, each under its own name: after all three
// watched v1, Retire(v1) makes every one of them start a watch again (and only v1's), and the owner is
// per cache.
func TestCompositionWatches_ThreeReconcilersShareTheOwner(t *testing.T) {
	c := &removalCache{}
	ac, sc, gc := &fakeCtrl885{}, &fakeCtrl885{}, &fakeTypedCtrl885{}
	apiRef := &apiRefRolesReconciler{cache: c, ctrl: ac, log: logging.NewNopLogger()}
	stz := &scaleToZeroReconciler{cache: c, ctrl: sc, log: logging.NewNopLogger()}
	granter := &rbacGranterReconciler{cache: c, ctrl: gc, log: logging.NewNopLogger()}
	gvr := schema.GroupVersionResource{Group: cw885Group, Version: cw885V1.Version, Resource: "fireworksapps"}
	watchAll := func(gvk schema.GroupVersionKind) {
		for i := 0; i < 2; i++ { // twice: the second is a no-op
			if err := apiRef.ensureCompositionWatch(gvk); err != nil {
				t.Fatal(err)
			}
			if err := stz.ensureWakeWatch(gvk); err != nil {
				t.Fatal(err)
			}
			if err := granter.ensureWatch(gvk, gvr); err != nil {
				t.Fatal(err)
			}
		}
	}
	want := func(n int, when string) {
		t.Helper()
		if ac.n != n || sc.n != n || gc.n != n {
			t.Fatalf("%s: watches started apiRef=%d stz=%d granter=%d, want %d each", when, ac.n, sc.n, gc.n, n)
		}
	}
	watchAll(cw885V1)
	want(1, "first sight")
	w := watchesFor(c)
	for _, s := range allSubscribers885 {
		if !w.Registered(cw885V1, s) {
			t.Errorf("%s is not registered with the shared owner", s)
		}
	}
	watchAll(cw885V2)
	want(2, "second version")
	if err := w.Retire(context.Background(), cw885V1); err != nil {
		t.Fatal(err)
	}
	watchAll(cw885V2)
	want(2, "v2 after v1 retired: untouched")
	watchAll(cw885V1)
	want(3, "v1 re-served: all three watch again")
	if watchesFor(c) != w {
		t.Fatal("the same cache must give the same owner")
	}
	if watchesFor(&removalCache{}) == w {
		t.Fatal("two caches must not share an owner")
	}
}

// ---- retireCompositionWatches: what keeps a version's watches ----

func retireFixture885(t *testing.T, crdVersions []string, defs ...*compositiondefinitionsv1alpha1.CompositionDefinition) (*external, *removalCache) {
	t.Helper()
	sc := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(sc)
	_ = apiextensionsv1.AddToScheme(sc)
	if err := apis.AddToScheme(sc); err != nil {
		t.Fatal(err)
	}
	crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "fireworksapps." + cw885Group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{Group: cw885Group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "fireworksapps", Kind: "FireworksApp"}}}
	for _, v := range crdVersions {
		crd.Spec.Versions = append(crd.Spec.Versions, apiextensionsv1.CustomResourceDefinitionVersion{Name: v, Served: true})
	}
	objs := []client.Object{crd}
	for _, d := range defs {
		objs = append(objs, d)
	}
	kc := clientfake.NewClientBuilder().WithScheme(sc).WithObjects(objs...).Build()
	c := &removalCache{}
	w := newCompositionWatches(c)
	for _, g := range []schema.GroupVersionKind{cw885V1, cw885V2} {
		for _, s := range allSubscribers885 {
			_ = w.Ensure(g, s, func() error { return nil })
		}
	}
	return &external{kube: kc, mgmt: kc, watches: w, log: logging.NewNopLogger()}, c
}

func defAt885(ns, name string, gvk schema.GroupVersionKind) *compositiondefinitionsv1alpha1.CompositionDefinition {
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	cd.Status.ApiVersion = gvk.GroupVersion().String()
	cd.Status.Kind = gvk.Kind
	return cd
}

func gvr885(gvk schema.GroupVersionKind) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: "fireworksapps"}
}

func TestRetireCompositionWatches_RetiresAVersionThatLeftTheCRD(t *testing.T) {
	self := defAt885("ns", "fw", cw885V2)
	e, c := retireFixture885(t, []string{cw885V2.Version}, self)
	e.retireCompositionWatches(context.Background(), "FireworksApp", gvr885(cw885V1), "fw", "ns")
	if got := c.removals(cw885V1); got != 1 {
		t.Fatalf("v1 informer removed %d times, want 1", got)
	}
	for _, s := range allSubscribers885 {
		if e.watches.Registered(cw885V1, s) {
			t.Errorf("%s still registered on v1", s)
		}
		if !e.watches.Registered(cw885V2, s) {
			t.Errorf("%s lost v2", s)
		}
	}
}

// A version still in the CRD (served, or held by instances, a helm release revision or a prune grace)
// keeps its watches.
func TestRetireCompositionWatches_KeepsAVersionStillInTheCRD(t *testing.T) {
	self := defAt885("ns", "fw", cw885V2)
	e, c := retireFixture885(t, []string{cw885V1.Version, cw885V2.Version}, self)
	e.retireCompositionWatches(context.Background(), "FireworksApp", gvr885(cw885V1), "fw", "ns")
	if got := c.removals(cw885V1); got != 0 {
		t.Fatalf("a version still in the CRD had its informer removed (%d)", got)
	}
	for _, s := range allSubscribers885 {
		if !e.watches.Registered(cw885V1, s) {
			t.Errorf("%s lost a held version's registration", s)
		}
	}
}

// Another definition at the version keeps it, even when the CRD no longer lists it.
func TestRetireCompositionWatches_KeepsAVersionAnotherDefinitionIsAt(t *testing.T) {
	self := defAt885("ns", "fw", cw885V2)
	other := defAt885("ns2", "fw-other", cw885V1)
	e, c := retireFixture885(t, []string{cw885V2.Version}, self, other)
	e.retireCompositionWatches(context.Background(), "FireworksApp", gvr885(cw885V1), "fw", "ns")
	if got := c.removals(cw885V1); got != 0 {
		t.Fatalf("a version another definition is at had its informer removed (%d)", got)
	}
}

// The retiring definition itself does not count as a reference.
func TestRetireCompositionWatches_SelfIsNotAReference(t *testing.T) {
	self := defAt885("ns", "fw", cw885V1) // status still names the version it is leaving
	e, c := retireFixture885(t, []string{cw885V2.Version}, self)
	e.retireCompositionWatches(context.Background(), "FireworksApp", gvr885(cw885V1), "fw", "ns")
	if got := c.removals(cw885V1); got != 1 {
		t.Fatalf("removed %d times, want 1", got)
	}
}

// A removal error never propagates (the function returns nothing) and the registrations stay.
func TestRetireCompositionWatches_ErrorKeepsRegistrations(t *testing.T) {
	e, c := retireFixture885(t, []string{cw885V2.Version}, defAt885("ns", "fw", cw885V2))
	c.err = errors.New("no")
	e.retireCompositionWatches(context.Background(), "FireworksApp", gvr885(cw885V1), "fw", "ns")
	if !e.watches.Registered(cw885V1, watchSubscriberScaleToZero) {
		t.Fatal("registrations cleared although the informer was not removed")
	}
}

func TestRetireCompositionWatches_RemoteAndNilAreNoOps(t *testing.T) {
	e, c := retireFixture885(t, []string{cw885V2.Version})
	e.remote = true
	e.retireCompositionWatches(context.Background(), "FireworksApp", gvr885(cw885V1), "fw", "ns")
	(&external{log: logging.NewNopLogger()}).retireCompositionWatches(context.Background(), "FireworksApp", gvr885(cw885V1), "fw", "ns")
	if got := c.removals(cw885V1); got != 0 {
		t.Fatalf("removed %d times, want 0", got)
	}
}
