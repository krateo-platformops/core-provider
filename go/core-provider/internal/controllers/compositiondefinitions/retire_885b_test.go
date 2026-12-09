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
func TestDeleteUndeployOptionsRemoveTheApiRefRoles(t *testing.T) {
	e := &external{client: kubefake.NewSimpleClientset()}
	cd := planDefinition()
	gvr := schema.GroupVersionResource{Group: planGVR.Group, Version: "v0-9-0", Resource: planGVR.Resource}
	// Both of Delete's calls (a coexisting old version, with SkipCRD, and the current one) build their
	// options here.
	for _, skipCRD := range []bool{true, false} {
		o := e.deleteUndeployOptions(cd, cd.Spec.Chart, gvr, skipCRD, false)
		if o.KeepApiRefRoles {
			t.Errorf("skipCRD=%v: the teardown of a definition must remove its apiRef Roles (KeepApiRefRoles=true leaves them behind for good)", skipCRD)
		}
		if !o.ApiRefPerNamespace || o.SkipCRD != skipCRD || o.GVR != gvr {
			t.Errorf("skipCRD=%v: options = %+v", skipCRD, o)
		}
	}
	if o := e.deleteUndeployOptions(cd, cd.Spec.Chart, gvr, true, true); o.ApiRefPerNamespace || o.KeepApiRefRoles {
		t.Errorf("a remote definition has no per-namespace Roles and keeps none: %+v", o)
	}
}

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
