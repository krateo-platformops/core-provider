package deploy

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Every object Deploy creates for a definition comes back after it is lost: Lookup reports a digest that
// is not Deploy's (and no error, which would end the Observe before the Update), and the next Deploy
// writes the object again. The Role and RoleBinding for the chart credentials were the exception.
func TestALostObjectIsDriftAndComesBack(t *testing.T) {
	root := mountShipped(t, nil)
	dyn := contractCluster()
	ctx := contractCtx()
	want, err := Deploy(ctx, nil, contractDeployOptions(root, dyn))
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if got, err := Lookup(ctx, nil, contractDeployOptions(root, dyn)); err != nil || got != want {
		t.Fatalf("control: with nothing lost Lookup = %q, %v, want %q", got, err, want)
	}
	const controller = "portals-v1-8-127"
	definition := contractDeployOptions(root, dyn).Namespace
	for _, o := range []struct {
		gvr      schema.GroupVersionResource
		ns, name string
	}{
		{roleGVR, "creds", controller + "-secret"},
		{roleBindingGVR, "creds", controller + "-secret"},
		{clusterRoleGVR, "", controller},
		{clusterRoleBindingGVR, "", controller},
		{roleGVR, definition, controller},
		{roleBindingGVR, definition, controller},
		{serviceAccountGVR, "krateo-system", controller},
		{roleGVR, "krateo-system", controller + "-lease"},
		{roleBindingGVR, "krateo-system", controller + "-lease"},
		{configMapGVR, definition, controller + "-jsonschema-configmap"},
		{configMapGVR, "krateo-system", controller + "-configmap"},
		{deploymentGVR, "krateo-system", controller + "-controller"},
		{serviceGVR, "krateo-system", controller + "-controller-service"},
	} {
		t.Run(o.gvr.Resource+"/"+o.name, func(t *testing.T) {
			if err := dyn.Resource(o.gvr).Namespace(o.ns).Delete(ctx, o.name, metav1.DeleteOptions{}); err != nil {
				t.Fatalf("premise: %v", err)
			}
			got, err := Lookup(ctx, nil, contractDeployOptions(root, dyn))
			if err != nil {
				t.Fatalf("Lookup with the object lost: %v", err)
			}
			if got == want {
				t.Fatal("Lookup reports the digest of a complete deployment: the loss goes unnoticed")
			}
			if again, err := Deploy(ctx, nil, contractDeployOptions(root, dyn)); err != nil || again != want {
				t.Fatalf("Deploy = %q, %v, want %q", again, err, want)
			}
			if _, err := dyn.Resource(o.gvr).Namespace(o.ns).Get(ctx, o.name, metav1.GetOptions{}); err != nil {
				t.Fatalf("the object did not come back: %v", err)
			}
		})
	}
}
