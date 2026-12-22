package compositiondefinitions

import (
	"context"
	"errors"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

func comp989(gen int64, lbl map[string]string, ann map[string]string) *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default", Generation: gen, Labels: lbl, Annotations: ann}}
}

// The watch's update predicate: what enqueues a composition.
func TestCompositionUpdateWakesGranter(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	rel := func(v string) map[string]string { return map[string]string{ReleaseNameLabel: v} }
	cases := []struct {
		name     string
		old, new *metav1.PartialObjectMetadata
		want     bool
	}{
		{"the spec changed (generation moved)", comp989(1, rel("r"), nil), comp989(2, rel("r"), nil), true},
		{"the release name appeared on a composition with no labels", comp989(1, nil, nil), comp989(1, rel("r"), nil), true},
		{"the release name appeared beside other labels", comp989(1, map[string]string{"a": "b"}, nil), comp989(1, map[string]string{"a": "b", ReleaseNameLabel: "r"}, nil), true},
		{"the release name changed", comp989(1, rel("r1"), nil), comp989(1, rel("r2"), nil), true},
		{"the release name was removed", comp989(1, rel("r"), nil), comp989(1, nil, nil), false},
		{"the release name was emptied", comp989(1, rel("r"), nil), comp989(1, rel(""), nil), false},
		{"the same release name, another label added", comp989(1, rel("r"), nil), comp989(1, map[string]string{ReleaseNameLabel: "r", "x": "y"}, nil), false},
		{"an annotation changed", comp989(1, rel("r"), nil), comp989(1, rel("r"), map[string]string{"a": "b"}), false},
		{"nothing changed (a resync)", comp989(1, rel("r"), nil), comp989(1, rel("r"), nil), false},
		{"another label changed, no release name", comp989(1, map[string]string{"a": "1"}, nil), comp989(1, map[string]string{"a": "2"}, nil), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := compositionUpdateWakesGranter(c.old, c.new); got != c.want {
				t.Errorf("compositionUpdateWakesGranter = %v, want %v", got, c.want)
			}
		})
	}
}

func definition989(name string, gvk schema.GroupVersionKind) *compositiondefinitionsv1alpha1.CompositionDefinition {
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}}
	cd.Status.ApiVersion, cd.Status.Kind, cd.Status.Resource = gvk.GroupVersion().String(), gvk.Kind, "fireworksapps"
	return cd
}

var (
	gvkA989 = schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "FireworksApp"}
	gvkB989 = schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "Gadget"}
)

func registered989(r *rbacGranterReconciler) map[grantRequest]bool {
	got := map[grantRequest]bool{}
	r.noDefinition.Range(func(k, _ any) bool { got[k.(grantRequest)] = true; return true })
	return got
}

// A composition no definition serves is registered; one that is served is not; and the registry is cleared when a
// served pass follows.
func TestAwaitDefinitionRegistersOnlyWhatFindsNone(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	kube := clientfake.NewClientBuilder().WithScheme(scheme885b(t)).Build()
	r := &rbacGranterReconciler{kube: kube, log: logging.NewNopLogger()}
	req := grantRequest{GVK: gvkA989, Namespace: "default", Name: "c"}
	comp := comp989(1, nil, nil)

	cd, err := r.awaitDefinition(context.Background(), req, comp)
	if err != nil || cd != nil {
		t.Fatalf("no definition exists: got %v, %v", cd, err)
	}
	if !registered989(r)[req] {
		t.Fatalf("a composition that found no definition is not registered: %v", registered989(r))
	}

	if err := kube.Create(context.Background(), definition989("d", gvkA989)); err != nil {
		t.Fatal(err)
	}
	cd, err = r.awaitDefinition(context.Background(), req, comp)
	if err != nil || cd == nil || cd.Name != "d" {
		t.Fatalf("the definition exists now: got %v, %v", cd, err)
	}
	if len(registered989(r)) != 0 {
		t.Errorf("a composition that found its definition is still registered: %v", registered989(r))
	}
}

// A definition event that fires between the first lookup and the registration finds nobody to wake. The second
// lookup after the registration is what still sees that definition.
func TestAwaitDefinitionSeesADefinitionThatArrivesDuringTheLookup(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	lists := 0
	var kube client.WithWatch
	kube = clientfake.NewClientBuilder().WithScheme(scheme885b(t)).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			err := c.List(ctx, list, opts...) // the answer of this call is read BEFORE the definition appears
			lists++
			if lists == 1 {
				if cerr := c.Create(ctx, definition989("late", gvkA989)); cerr != nil {
					t.Error(cerr)
				}
			}
			return err
		}}).Build()
	r := &rbacGranterReconciler{kube: kube, log: logging.NewNopLogger()}
	req := grantRequest{GVK: gvkA989, Namespace: "default", Name: "c"}

	cd, err := r.awaitDefinition(context.Background(), req, comp989(1, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if lists != 2 {
		t.Fatalf("control: the definition list was read %d times, want 2 (the lookup, and the lookup after registering)", lists)
	}
	if cd == nil || cd.Name != "late" {
		t.Fatalf("the definition that arrived during the lookup was not seen: %v (the pass would report no_definition and wait 30 minutes)", cd)
	}
	if len(registered989(r)) != 0 {
		t.Errorf("registered although the definition was found: %v", registered989(r))
	}
}

// The wake takes out exactly the compositions of the definition's Kind.
func TestWakeNoDefinitionTakesOnlyTheKindsCompositions(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	r := &rbacGranterReconciler{log: logging.NewNopLogger()}
	a1 := grantRequest{GVK: gvkA989, Namespace: "default", Name: "a1"}
	a2 := grantRequest{GVK: gvkA989, Namespace: "other", Name: "a2"}
	b1 := grantRequest{GVK: gvkB989, Namespace: "default", Name: "b1"}
	for _, k := range []grantRequest{a1, a2, b1} {
		r.noDefinition.Store(k, struct{}{})
	}
	got := r.wakeNoDefinition(gvkA989)
	if len(got) != 2 {
		t.Fatalf("woke %v, want the two compositions of %s", got, gvkA989)
	}
	for _, g := range got {
		if g.GVK != gvkA989 {
			t.Errorf("woke %v, a composition of another Kind", g)
		}
	}
	if left := registered989(r); len(left) != 1 || !left[b1] {
		t.Errorf("registry after the wake = %v, want only %v", left, b1)
	}
	if again := r.wakeNoDefinition(gvkA989); len(again) != 0 {
		t.Errorf("a second wake returned %v: the first did not take them out", again)
	}
}

func queue989() workqueue.TypedRateLimitingInterface[grantRequest] {
	return workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[grantRequest]())
}

func drain989(q workqueue.TypedRateLimitingInterface[grantRequest]) []grantRequest {
	var out []grantRequest
	for q.Len() > 0 {
		it, _ := q.Get()
		q.Done(it)
		out = append(out, it)
	}
	return out
}

var defReq989 = grantRequest{DefinitionNamespace: "default", DefinitionName: "d"}

// The definition's event handler only names the definition: no API read, no watch start (a handler that starts a watch
// stalls the controller's Start, see grantRequest.DefinitionName).
func TestDefinitionRequestOnlyNamesTheDefinition(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	got := definitionRequest(context.Background(), definition989("d", gvkA989))
	if len(got) != 1 || got[0] != defReq989 {
		t.Fatalf("definitionRequest = %v, want exactly %v", got, defReq989)
	}
}

// A definition's pass hands the waiting compositions of ITS Kind to the queue on every path out of it: in shadow
// mode, when the controller's ServiceAccount cannot be named, and when it has not changed.
func TestReconcileDefinitionEnqueuesTheWaitingCompositionsOnEveryPath(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	oldNS := ManagementNamespace
	t.Cleanup(func() { ManagementNamespace = oldNS })
	waiter := grantRequest{GVK: gvkA989, Namespace: "default", Name: "waiting"}
	other := grantRequest{GVK: gvkB989, Namespace: "default", Name: "elsewhere"}

	cases := []struct {
		name string
		mode rbacgrant.Mode
		ns   string // ManagementNamespace
		same bool   // the ServiceAccount last seen is the one the definition names now
	}{
		{name: "shadow mode", mode: rbacgrant.ModeShadow, ns: "krateo-system"},
		{name: "write mode, the controller's ServiceAccount cannot be named", mode: rbacgrant.ModeWrite, ns: ""},
		{name: "write mode, the ServiceAccount is the one seen before", mode: rbacgrant.ModeWrite, ns: "krateo-system", same: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ManagementNamespace = c.ns
			kube := clientfake.NewClientBuilder().WithScheme(scheme885b(t)).Build()
			cd := definition989("d", gvkA989)
			if err := kube.Create(context.Background(), cd); err != nil {
				t.Fatal(err)
			}
			q := queue989()
			r := &rbacGranterReconciler{kube: kube, log: logging.NewNopLogger(), mode: c.mode}
			r.setQueue(q)
			_ = watchesFor(r.cache).Ensure(gvkA989, watchSubscriberRBACGranter, func() error { return nil })
			if c.same {
				// What the pass itself will compute, so that nothing changed since "last time".
				sub, err := r.controllerSubject(context.Background(), cd, gvkA989)
				if err != nil {
					t.Fatal(err)
				}
				r.subjects.Store(gvkA989, sub)
			}
			r.noDefinition.Store(waiter, struct{}{})
			r.noDefinition.Store(other, struct{}{})
			if _, err := r.reconcileDefinition(context.Background(), defReq989); err != nil {
				t.Fatal(err)
			}
			got := drain989(q)
			if len(got) != 1 || got[0] != waiter {
				t.Fatalf("the pass enqueued %v, want only %v", got, waiter)
			}
			if left := registered989(r); len(left) != 1 || !left[other] {
				t.Errorf("registry after the pass = %v, want only the other Kind's composition", left)
			}
		})
	}

	for _, c := range []struct {
		mode rbacgrant.Mode
		want int
	}{{rbacgrant.ModeWrite, 2}, {rbacgrant.ModeShadow, 0}} {
		t.Run(string(c.mode)+" mode, the ServiceAccount moved: write mode enqueues every composition of the Kind, shadow none", func(t *testing.T) {
			ManagementNamespace = "krateo-system"
			cm := func(name string) metav1.PartialObjectMetadata {
				m := metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}}
				m.SetGroupVersionKind(gvkA989)
				return m
			}
			kube := clientfake.NewClientBuilder().WithScheme(scheme885b(t)).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if pl, ok := list.(*metav1.PartialObjectMetadataList); ok {
						pl.Items = []metav1.PartialObjectMetadata{cm("one"), cm("two")}
						return nil
					}
					return c.List(ctx, list, opts...)
				}}).Build()
			cd := definition989("d", gvkA989)
			if err := kube.Create(context.Background(), cd); err != nil {
				t.Fatal(err)
			}
			q := queue989()
			r := &rbacGranterReconciler{kube: kube, log: logging.NewNopLogger(), mode: c.mode}
			r.setQueue(q)
			_ = watchesFor(r.cache).Ensure(gvkA989, watchSubscriberRBACGranter, func() error { return nil })
			r.subjects.Store(gvkA989, rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: "somewhere", Name: "the-old-one"})
			if _, err := r.reconcileDefinition(context.Background(), defReq989); err != nil {
				t.Fatal(err)
			}
			if got := drain989(q); len(got) != c.want {
				t.Fatalf("the pass enqueued %v, want %d requests", got, c.want)
			}
		})
	}

	t.Run("write mode, the compositions cannot be listed: an error, and the old subject is kept so the retry sees the change", func(t *testing.T) {
		ManagementNamespace = "krateo-system"
		kube := clientfake.NewClientBuilder().WithScheme(scheme885b(t)).WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*metav1.PartialObjectMetadataList); ok {
					return context.DeadlineExceeded
				}
				return c.List(ctx, list, opts...)
			}}).Build()
		cd := definition989("d", gvkA989)
		if err := kube.Create(context.Background(), cd); err != nil {
			t.Fatal(err)
		}
		q := queue989()
		r := &rbacGranterReconciler{kube: kube, log: logging.NewNopLogger(), mode: rbacgrant.ModeWrite}
		r.setQueue(q)
		_ = watchesFor(r.cache).Ensure(gvkA989, watchSubscriberRBACGranter, func() error { return nil })
		old := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: "somewhere", Name: "the-old-one"}
		r.subjects.Store(gvkA989, old)
		r.noDefinition.Store(waiter, struct{}{})
		if _, err := r.reconcileDefinition(context.Background(), defReq989); err == nil {
			t.Fatal("the pass could not list the compositions and returned no error: nothing would retry it")
		}
		if got, _ := r.subjects.Load(gvkA989); got != old {
			t.Errorf("the subject on record is %v after the failed pass, want the old one %v", got, old)
		}
	})

	t.Run("no queue yet: an error, and the waiting composition stays registered", func(t *testing.T) {
		ManagementNamespace = "krateo-system"
		kube := clientfake.NewClientBuilder().WithScheme(scheme885b(t)).Build()
		if err := kube.Create(context.Background(), definition989("d", gvkA989)); err != nil {
			t.Fatal(err)
		}
		r := &rbacGranterReconciler{kube: kube, log: logging.NewNopLogger(), mode: rbacgrant.ModeShadow}
		_ = watchesFor(r.cache).Ensure(gvkA989, watchSubscriberRBACGranter, func() error { return nil })
		r.noDefinition.Store(waiter, struct{}{})
		if _, err := r.reconcileDefinition(context.Background(), defReq989); err == nil {
			t.Fatal("no error although the waiting composition could not be enqueued")
		}
		if !registered989(r)[waiter] {
			t.Errorf("the composition that could not be woken is no longer registered: %v", registered989(r))
		}
	})
}

// failingWatch is a controller whose Watch fails.
type failingWatch struct {
	controller.TypedController[grantRequest]
}

func (failingWatch) Watch(source.TypedSource[grantRequest]) error {
	return errors.New("no watch for you")
}

// A watch that cannot be started is returned, so that the queue retries it; nothing else retries it.
func TestReconcileDefinitionReturnsAFailedWatchStart(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	kube := clientfake.NewClientBuilder().WithScheme(scheme885b(t)).Build()
	if err := kube.Create(context.Background(), definition989("d", gvkB989)); err != nil {
		t.Fatal(err)
	}
	r := &rbacGranterReconciler{kube: kube, log: logging.NewNopLogger(), mode: rbacgrant.ModeShadow, ctrl: failingWatch{}}
	r.setQueue(queue989())
	if _, err := r.reconcileDefinition(context.Background(), defReq989); err == nil {
		t.Fatal("the watch could not be started and the pass returned no error")
	}
}

// Passes that do nothing: a definition that is gone, terminating, remote or not deployed.
func TestReconcileDefinitionIgnoresWhatIsNotDeployedLocal(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	remote := definition989("d", gvkA989)
	remote.Spec.Deploy = &compositiondefinitionsv1alpha1.DeploymentTarget{TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: "spoke"}}
	undeployed := definition989("d", gvkA989)
	undeployed.Status = compositiondefinitionsv1alpha1.CompositionDefinitionStatus{}
	for name, cd := range map[string]*compositiondefinitionsv1alpha1.CompositionDefinition{"absent": nil, "remote": remote, "not deployed": undeployed} {
		t.Run(name, func(t *testing.T) {
			b := clientfake.NewClientBuilder().WithScheme(scheme885b(t))
			if cd != nil {
				b = b.WithObjects(cd)
			}
			// ctrl is the failing one: any attempt to start a watch is an error.
			r := &rbacGranterReconciler{kube: b.Build(), log: logging.NewNopLogger(), mode: rbacgrant.ModeShadow, ctrl: failingWatch{}}
			r.setQueue(queue989())
			r.noDefinition.Store(grantRequest{GVK: gvkA989, Namespace: "default", Name: "waiting"}, struct{}{})
			res, err := r.reconcileDefinition(context.Background(), defReq989)
			if err != nil || res != (reconcile.Result{}) {
				t.Fatalf("got %v, %v; want nothing to do", res, err)
			}
			if len(registered989(r)) != 1 {
				t.Errorf("a definition that serves nothing woke the waiting compositions: %v", registered989(r))
			}
		})
	}
}
