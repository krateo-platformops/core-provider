package rbac

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clienttesting "k8s.io/client-go/testing"
)

var derivedKinds = map[string]struct {
	gvr schema.GroupVersionResource
	ns  string
}{
	"ClusterRole": {gvrCR, ""}, "ClusterRoleBinding": {gvrCRB, ""}, "Role": {gvrRoles, "ns"}, "RoleBinding": {gvrRB, "ns"},
}

// The teardown by name (#300): it deletes what ApplyRBAC created, except an object that a Helm release owns or that is
// marked to be kept, whichever of the four it is.
func TestUninstallRBACLeavesWhatIsNotItsOwn(t *testing.T) {
	t.Attr("okf-feature", "resource-policy-keep")
	ctx := context.Background()
	left := func(t *testing.T, i *RBACInstaller) (out []string) {
		for kind, k := range derivedKinds {
			_, err := i.client(k.gvr, k.ns).Get(ctx, "rel-krateo-rbac", metav1.GetOptions{})
			if err == nil {
				out = append(out, kind)
			} else if !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
		}
		return out
	}
	t.Run("everything it created goes, twice is no error", func(t *testing.T) {
		i := NewRBACInstaller(fakeRBACClient())
		set := computedFor(ownerA, "ns", ruleWeb)
		_, err := i.ApplyRBAC(ctx, set)
		require.NoError(t, err)
		require.Len(t, left(t, i), 4, "control: all four exist")
		require.NoError(t, i.UninstallRBAC(ctx, set))
		assert.Empty(t, left(t, i))
		require.NoError(t, i.UninstallRBAC(ctx, set))
	})
	for name, ann := range map[string]map[string]string{
		"owned by a release":  {helmReleaseNameAnnotation: "other"},
		"keep":                {HelmResourcePolicyAnnotation: "keep"},
		"Keep, as Helm reads": {HelmResourcePolicyAnnotation: " Keep "},
	} {
		for kind, k := range derivedKinds {
			t.Run(name+"/"+kind, func(t *testing.T) {
				i := NewRBACInstaller(fakeRBACClient())
				set := computedFor(ownerA, "ns", ruleWeb)
				_, err := i.ApplyRBAC(ctx, set)
				require.NoError(t, err)
				u, err := i.client(k.gvr, k.ns).Get(ctx, "rel-krateo-rbac", metav1.GetOptions{})
				require.NoError(t, err)
				u.SetAnnotations(ann)
				_, err = i.client(k.gvr, k.ns).Update(ctx, u, metav1.UpdateOptions{})
				require.NoError(t, err)
				require.NoError(t, i.UninstallRBAC(ctx, set), "it does not hold the deletion of the composition")
				assert.Equal(t, []string{kind}, left(t, i))
			})
		}
	}
	t.Run("not read is not deleted", func(t *testing.T) {
		dyn := fakeRBACClient()
		i := NewRBACInstaller(dyn)
		set := computedFor(ownerA, "ns", ruleWeb)
		_, err := i.ApplyRBAC(ctx, set)
		require.NoError(t, err)
		dyn.PrependReactor("get", "roles", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("boom") })
		w := recordWrites(dyn)
		require.Error(t, i.UninstallRBAC(ctx, &RBAC{Namespaced: map[string]Namespaced{"ns": {Role: set.Namespaced["ns"].Role}}}))
		assert.Zero(t, w.count())
	})
	t.Run("what was read is what is deleted", func(t *testing.T) {
		dyn := fakeRBACClient(mkRole("Role", "ns", "rel-krateo-rbac", nil, nil))
		var got *metav1.Preconditions
		dyn.PrependReactor("delete", "roles", func(a clienttesting.Action) (bool, runtime.Object, error) {
			got = a.(clienttesting.DeleteActionImpl).GetDeleteOptions().Preconditions
			return false, nil, nil
		})
		i := NewRBACInstaller(dyn)
		require.NoError(t, i.DeleteRole(ctx, "ns", "rel-krateo-rbac"))
		require.NotNil(t, got)
		assert.Equal(t, types.UID("uid-Role-ns-rel-krateo-rbac"), *got.UID)
		assert.NotNil(t, got.ResourceVersion)
	})
}
