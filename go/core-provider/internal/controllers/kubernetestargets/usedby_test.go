package kubernetestargets

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const ns = "krateo-system"

func cd(name, namespace, target string) *compositiondefinitionsv1alpha1.CompositionDefinition {
	c := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	if target != "" {
		c.Spec.Deploy = &compositiondefinitionsv1alpha1.DeploymentTarget{
			TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: target},
		}
	}
	return c
}

func target(name string) *compositiondefinitionsv1alpha1.KubernetesTarget {
	return &compositiondefinitionsv1alpha1.KubernetesTarget{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{
			KubeconfigRef: rtv1.SecretKeySelector{Reference: rtv1.Reference{Name: name + "-kc", Namespace: ns}, Key: "kubeconfig"},
		},
	}
}

// reconcileUsedBy runs the real Reconcile (the missing kubeconfig drives the Down branch; the healthy
// branch shares record) and returns the stored usedBy of each named target.
func reconcileUsedBy(t *testing.T, objs []client.Object, targets ...string) map[string]*compositiondefinitionsv1alpha1.KubernetesTargetUsage {
	t.Helper()
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).
		WithStatusSubresource(&compositiondefinitionsv1alpha1.KubernetesTarget{}).Build()
	r := &Reconciler{client: cl, log: logging.NewNopLogger(), poll: defaultPollInterval}
	out := map[string]*compositiondefinitionsv1alpha1.KubernetesTargetUsage{}
	for _, n := range targets {
		if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: n}}); err != nil {
			t.Fatalf("Reconcile %s: %v", n, err)
		}
		got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: n}, got); err != nil {
			t.Fatal(err)
		}
		out[n] = got.Status.UsedBy
	}
	return out
}

func defNames(u *compositiondefinitionsv1alpha1.KubernetesTargetUsage) []string {
	var n []string
	for _, d := range u.Definitions {
		n = append(n, d.Name)
	}
	return n
}

func TestUsedBy_CountsOnlyDefinitionsNamingThisTargetInItsNamespace(t *testing.T) {
	got := reconcileUsedBy(t, []client.Object{
		target("t1"), target("t2"),
		cd("zeta", ns, "t1"), cd("alpha", ns, "t1"), cd("beta", ns, "t2"),
		cd("local", ns, ""),
		cd("other-ns", "elsewhere", "t1"), // same target name, other namespace: not this target's
	}, "t1", "t2")
	if u := got["t1"]; u == nil || u.DefinitionCount != 2 || !reflect.DeepEqual(defNames(u), []string{"alpha", "zeta"}) || u.Truncated || u.ObservedAt.IsZero() {
		t.Fatalf("t1 usedBy = %+v", u)
	}
	if u := got["t2"]; u == nil || u.DefinitionCount != 1 || !reflect.DeepEqual(defNames(u), []string{"beta"}) {
		t.Fatalf("t2 usedBy = %+v", u)
	}
}

// An unused target reports an explicit 0, not an absent field: absent means "not computed".
func TestUsedBy_UnusedTargetIsAnExplicitZero(t *testing.T) {
	got := reconcileUsedBy(t, []client.Object{target("t1"), cd("local", ns, "")}, "t1")
	if u := got["t1"]; u == nil || u.DefinitionCount != 0 || len(u.Definitions) != 0 {
		t.Fatalf("usedBy = %+v, want present with count 0", u)
	}
}

func TestUsedBy_CapsTheListAndKeepsTheCountExact(t *testing.T) {
	objs := []client.Object{target("t1")}
	for i := 0; i < 101; i++ {
		objs = append(objs, cd(fmt.Sprintf("cd-%03d", i), ns, "t1"))
	}
	u := reconcileUsedBy(t, objs, "t1")["t1"]
	if u.DefinitionCount != 101 || len(u.Definitions) != 100 || !u.Truncated {
		t.Fatalf("count=%d len=%d truncated=%v, want 101/100/true", u.DefinitionCount, len(u.Definitions), u.Truncated)
	}
	if !sort.StringsAreSorted(defNames(u)) || u.Definitions[99].Name != "cd-099" {
		t.Fatalf("cap must keep the first 100 by name, got last %q", u.Definitions[99].Name)
	}
	exact := reconcileUsedBy(t, objs[:101], "t1")["t1"] // target + 100 definitions: at the cap, not over it
	if exact.DefinitionCount != 100 || exact.Truncated {
		t.Fatalf("100 definitions must not be truncated, got %+v", exact)
	}
}

// Reconcile rewrites status on every probe (lastProbeTime moves), so there is no write to suppress
// when usedBy is unchanged; what must hold is that an unchanged set yields unchanged content.
func TestUsedBy_UnchangedSetYieldsUnchangedContent(t *testing.T) {
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithObjects(target("t1"), cd("a", ns, "t1"), cd("b", ns, "t1")).
		WithStatusSubresource(&compositiondefinitionsv1alpha1.KubernetesTarget{}).Build()
	r := &Reconciler{client: cl, log: logging.NewNopLogger(), poll: defaultPollInterval}
	key := types.NamespacedName{Namespace: ns, Name: "t1"}
	var prev []string
	for i := 0; i < 2; i++ {
		if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
		if err := cl.Get(context.Background(), key, got); err != nil {
			t.Fatal(err)
		}
		cur := append(defNames(got.Status.UsedBy), fmt.Sprint(got.Status.UsedBy.DefinitionCount, got.Status.UsedBy.Truncated))
		if prev != nil && !reflect.DeepEqual(prev, cur) {
			t.Fatalf("usedBy changed with no input change: %v -> %v", prev, cur)
		}
		prev = cur
	}
}

func drain(q workqueue.TypedRateLimitingInterface[reconcile.Request]) []string {
	var out []string
	for q.Len() > 0 {
		r, _ := q.Get()
		out = append(out, r.Name)
		q.Done(r)
	}
	sort.Strings(out)
	return out
}

func newQueue() workqueue.TypedRateLimitingInterface[reconcile.Request] {
	return workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
}

func TestDefinitionHandler_RetargetEnqueuesOldAndNew(t *testing.T) {
	h := definitionHandler()
	q := newQueue()
	defer q.ShutDown()
	h.Update(context.Background(), event.UpdateEvent{ObjectOld: cd("a", ns, "t1"), ObjectNew: cd("a", ns, "t2")}, q)
	if got := drain(q); !reflect.DeepEqual(got, []string{"t1", "t2"}) {
		t.Fatalf("retarget t1->t2 enqueued %v, want both [t1 t2]", got)
	}
	// local -> remote and remote -> local touch the one target involved.
	h.Update(context.Background(), event.UpdateEvent{ObjectOld: cd("a", ns, ""), ObjectNew: cd("a", ns, "t2")}, q)
	if got := drain(q); !reflect.DeepEqual(got, []string{"t2"}) {
		t.Fatalf("local->t2 enqueued %v", got)
	}
	h.Update(context.Background(), event.UpdateEvent{ObjectOld: cd("a", ns, "t1"), ObjectNew: cd("a", ns, "")}, q)
	if got := drain(q); !reflect.DeepEqual(got, []string{"t1"}) {
		t.Fatalf("t1->local enqueued %v", got)
	}
}

func TestDefinitionHandler_CreateAndDeleteEnqueueTheTarget(t *testing.T) {
	h := definitionHandler()
	q := newQueue()
	defer q.ShutDown()
	h.Create(context.Background(), event.CreateEvent{Object: cd("a", ns, "t1")}, q)
	h.Delete(context.Background(), event.DeleteEvent{Object: cd("b", ns, "t2")}, q)
	h.Create(context.Background(), event.CreateEvent{Object: cd("local", ns, "")}, q)
	if got := drain(q); !reflect.DeepEqual(got, []string{"t1", "t2"}) {
		t.Fatalf("enqueued %v, want [t1 t2] (a local definition names no target)", got)
	}
}

func TestRetargetedPredicate(t *testing.T) {
	if retargeted(event.UpdateEvent{ObjectOld: cd("a", ns, "t1"), ObjectNew: cd("a", ns, "t1")}) {
		t.Fatal("an update that keeps the target must not enqueue")
	}
	if !retargeted(event.UpdateEvent{ObjectOld: cd("a", ns, "t1"), ObjectNew: cd("a", ns, "t2")}) {
		t.Fatal("a retarget must pass")
	}
	if !retargeted(event.UpdateEvent{ObjectOld: cd("a", ns, ""), ObjectNew: cd("a", ns, "t2")}) {
		t.Fatal("local->remote must pass")
	}
}
