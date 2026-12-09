package deploy

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// apiRefRolesCluster is a version's controller with the apiRef Role and RoleBinding the Roles
// reconciler wrote for it in two namespaces.
func apiRefRolesCluster() *fake.FakeDynamicClient {
	objs := []runtime.Object{
		keepSharedObj("rbac.authorization.k8s.io/v1", "ClusterRole", "", keepSharedName),
		keepSharedObj("rbac.authorization.k8s.io/v1", "ClusterRoleBinding", "", keepSharedName),
		keepSharedObj("v1", "ServiceAccount", keepSharedOldNS, keepSharedName),
		keepSharedObj("apps/v1", "Deployment", keepSharedOldNS, keepSharedName+"-controller"),
		keepSharedObj("v1", "ConfigMap", keepSharedOldNS, keepSharedName+"-configmap"),
	}
	for _, ns := range []string{"team-a", "team-b"} {
		for _, kind := range []string{"Role", "RoleBinding"} {
			u := keepSharedObj("rbac.authorization.k8s.io/v1", kind, ns, ApiRefRBACName(guardGVR))
			u.SetLabels(map[string]string{ApiRefRBACLabel: ApiRefRBACName(guardGVR)})
			objs = append(objs, u)
		}
	}
	return fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		guardGVR: "FireworksAppList", roleGVR: "RoleList", roleBindingGVR: "RoleBindingList"}, objs...)
}

func undeployApiRefRoles(t *testing.T, dyn *fake.FakeDynamicClient, keepRoles bool) {
	t.Helper()
	err := Undeploy(context.Background(), nil, UndeployOptions{
		KubeClient:             clientfake.NewClientBuilder().Build(),
		DynamicClient:          dyn,
		GVR:                    guardGVR,
		Namespace:              keepSharedOldNS,
		ControllerNamespace:    keepSharedOldNS,
		SkipCRD:                true,
		ApiRefPerNamespace:     true,
		KeepApiRefRoles:        keepRoles,
		RBACFolderPath:         "testdata",
		DeploymentTemplatePath: "testdata/deploy.yaml",
		ConfigmapTemplatePath:  "testdata/cm.yaml",
		JsonSchemaTemplatePath: "testdata/configmap_jsonschema.yaml",
		ServiceTemplatePath:    "testdata/service.yaml",
	})
	if err != nil {
		t.Fatalf("Undeploy(KeepApiRefRoles=%v): %v", keepRoles, err)
	}
}

// (g) Full teardown removes every apiRef Role and RoleBinding of the version: there is no successor
// to wait for.
func TestUndeploy_TeardownRemovesTheApiRefRoles(t *testing.T) {
	dyn := apiRefRolesCluster()
	// Calibration: the fixture holds what the assertions below look for.
	for _, ns := range []string{"team-a", "team-b"} {
		for _, gvr := range []schema.GroupVersionResource{roleGVR, roleBindingGVR} {
			if !keepSharedExists(t, dyn, gvr, ns, ApiRefRBACName(guardGVR)) {
				t.Fatalf("fixture: %s %s/%s missing before the teardown", gvr.Resource, ns, ApiRefRBACName(guardGVR))
			}
		}
	}
	undeployApiRefRoles(t, dyn, false)
	for _, ns := range []string{"team-a", "team-b"} {
		for _, gvr := range []schema.GroupVersionResource{roleGVR, roleBindingGVR} {
			if keepSharedExists(t, dyn, gvr, ns, ApiRefRBACName(guardGVR)) {
				t.Errorf("%s %s/%s survived the definition's teardown", gvr.Resource, ns, ApiRefRBACName(guardGVR))
			}
		}
	}
}

// The version-retire path leaves them: the Roles reconciler removes them once the current version's
// are confirmed. The controller itself is still retired.
func TestUndeploy_RetireLeavesTheApiRefRoles(t *testing.T) {
	dyn := apiRefRolesCluster()
	undeployApiRefRoles(t, dyn, true)
	for _, ns := range []string{"team-a", "team-b"} {
		for _, gvr := range []schema.GroupVersionResource{roleGVR, roleBindingGVR} {
			if !keepSharedExists(t, dyn, gvr, ns, ApiRefRBACName(guardGVR)) {
				t.Errorf("%s %s/%s was deleted by the retire path: until the current version's Roles are confirmed it is the only grant", gvr.Resource, ns, ApiRefRBACName(guardGVR))
			}
		}
	}
	if keepSharedExists(t, dyn, deploymentGVR, keepSharedOldNS, keepSharedName+"-controller") {
		t.Error("the retired version's controller Deployment was left running")
	}
}
