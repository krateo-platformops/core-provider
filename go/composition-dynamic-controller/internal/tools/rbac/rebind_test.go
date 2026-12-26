package rbac

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// The recorded grants of a composition go to the controller that has it now. Those it shares with another
// composition, those of another composition and those Helm owns keep their subject.
func TestRebindOwned(t *testing.T) {
	ctx := context.Background()
	to := func(kind, ns, name, sa string, labels map[string]string) *unstructured.Unstructured {
		u := rbacObj(kind, ns, name, labels)
		_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"kind": "ServiceAccount", "name": sa, "namespace": "sys"}}, "subjects")
		return u
	}
	helm := to("RoleBinding", "t2", "helm", "old", owned(ownerA))
	helm.SetAnnotations(map[string]string{"meta.helm.sh/release-name": "x"})
	c := fakeRBACClient(
		to("RoleBinding", "t1", "mine", "old", owned(ownerA)), to("ClusterRoleBinding", "", "mine", "old", owned(ownerA)),
		to("RoleBinding", "t2", "current", "new", owned(ownerA)), to("RoleBinding", "t2", "shared", "old", owned(ownerA, ownerB)),
		to("RoleBinding", "t2", "theirs", "old", owned(ownerB)), helm)
	sa := func(gvr schema.GroupVersionResource, ns, name string) string {
		u, err := (&RBACInstaller{DynamicClient: c}).client(gvr, ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		s, _, _ := unstructured.NestedSlice(u.Object, "subjects")
		return s[0].(map[string]any)["name"].(string)
	}
	n, err := NewRBACInstaller(c).RebindOwned(ctx, ownerA, "sys", "new")
	if err != nil || n != 2 {
		t.Fatalf("changed %d, %v; want 2", n, err)
	}
	for _, w := range []struct {
		gvr            schema.GroupVersionResource
		ns, name, want string
	}{
		{gvrRB, "t1", "mine", "new"}, {gvrCRB, "", "mine", "new"}, {gvrRB, "t2", "current", "new"},
		{gvrRB, "t2", "shared", "old"}, {gvrRB, "t2", "theirs", "old"}, {gvrRB, "t2", "helm", "old"},
	} {
		if got := sa(w.gvr, w.ns, w.name); got != w.want {
			t.Errorf("%s %s/%s names %s, want %s", w.gvr.Resource, w.ns, w.name, got, w.want)
		}
	}
	for _, bad := range [][2]string{{"", "new"}, {"sys", ""}} {
		if _, err := NewRBACInstaller(c).RebindOwned(ctx, ownerA, bad[0], bad[1]); err == nil {
			t.Errorf("%v accepted: every binding would lose its subject", bad)
		}
	}
}
