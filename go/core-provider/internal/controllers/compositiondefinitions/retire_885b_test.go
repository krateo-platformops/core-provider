package compositiondefinitions

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

// The version-retire path hands the apiRef Roles to the Roles reconciler (#885 b): every
// UndeployOptions it builds (retireController, the leaked-controller reclaim, the relocation and the
// hand-over all go through retiredUndeployOptions) leaves them. Only a teardown of the definition,
// which builds its own options in Delete, removes them (deploy: TestUndeploy_TeardownRemovesTheApiRefRoles).
func TestRetiredUndeployOptionsLeaveTheApiRefRoles(t *testing.T) {
	e := &external{client: kubefake.NewSimpleClientset()}
	cd := planDefinition()
	old := schema.GroupVersionResource{Group: planGVR.Group, Version: "v0-9-0", Resource: planGVR.Resource}
	for _, ns := range []string{"krateo-system", cd.Namespace} {
		o := e.retiredUndeployOptions(cd, cd.Spec.Chart, old, ns)
		if !o.KeepApiRefRoles || !o.ApiRefPerNamespace {
			t.Errorf("retire options for %q = KeepApiRefRoles %v, ApiRefPerNamespace %v; want both true", ns, o.KeepApiRefRoles, o.ApiRefPerNamespace)
		}
	}
}
