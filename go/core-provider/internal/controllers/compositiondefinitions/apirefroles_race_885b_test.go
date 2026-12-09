package compositiondefinitions

import (
	"context"
	"sync/atomic"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// The definition's status can move to another version while the Roles reconciler applies the one it read
// at the start of its pass. The definition's own pass decides whether to kick from what was last APPLIED,
// and until the pass marks it, that is the previous version: it can read "same" and send no kick, and
// nothing else would wake the reconciler for the new version. So the pass looks again at the end and
// comes back at once when the version differs. (This is what made TestApiRefRoles885Envtest fail "A->B
// again: the Role ... was never written" about once in six runs once the pass grew a prune step.)
func TestRolesReconcilerComesBackWhenTheVersionMovedDuringThePass(t *testing.T) {
	p := partialPlanner(t, newPartialSnowplow(t), "a/c1")
	moved := schema.GroupVersionResource{Group: planGVR.Group, Version: "v1-0-1", Resource: planGVR.Resource}

	cd := planDefinition()
	setStatus := func(c *compositiondefinitionsv1alpha1.CompositionDefinition, g schema.GroupVersionResource) {
		c.Status.ApiVersion, c.Status.Kind, c.Status.Resource = g.GroupVersion().String(), planGVK.Kind, g.Resource
	}
	setStatus(cd, planGVR)
	var gets atomic.Int32
	kube := clientfake.NewClientBuilder().WithScheme(scheme885b(t)).WithObjects(cd).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			// The first read of the definition is the start of the pass; every later one is after it applied
			// the Roles, by which time the definition's status has moved.
			if live, ok := obj.(*compositiondefinitionsv1alpha1.CompositionDefinition); ok && gets.Add(1) > 1 {
				setStatus(live, moved)
			}
			return nil
		}}).Build()

	crb := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRoleBinding",
		"metadata": map[string]any{"name": deploy.ApiRefRBACName(planGVR)},
		"subjects": []any{map[string]any{"kind": "Group", "name": "krateo:cdc:fireworksapps", "apiGroup": "rbac.authorization.k8s.io"}}}}
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		roleGVR: "RoleList", roleBindingGVR: "RoleBindingList"}, crb)
	r := &apiRefRolesReconciler{kube: kube, dyn: dyn, planner: p, log: logging.NewNopLogger()}
	_ = watchesFor(r.cache).Ensure(planGVK, watchSubscriberApiRefRoles, func() error { return nil })

	res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "d"}})
	if err != nil {
		t.Fatal(err)
	}
	// Calibration: the pass did apply the version it read, so the requeue below is about the move, not a skip.
	if got, _ := dyn.Resource(roleGVR).Namespace("a").Get(context.Background(), deploy.ApiRefRBACName(planGVR), metav1.GetOptions{}); got == nil {
		t.Fatal("control: the pass did not apply the Role of the version it read")
	}
	if !res.Requeue {
		t.Fatalf("the definition's version moved during the pass and the reconciler did not come back (result %+v): the new version's Roles would never be written", res)
	}
}
