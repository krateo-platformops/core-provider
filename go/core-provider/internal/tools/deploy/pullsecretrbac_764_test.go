package deploy

import (
	"testing"

	definitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// #764: the controller's read grant on a pullSecretRef Secret in ANOTHER namespace is created only after
// the Secret opts in. Before, the Role and RoleBinding were created for any pullSecretRef, so a ref the
// pull refuses still let the controller read the Secret.
func TestDeployGrantsAPullSecretOnlyAfterTheOptIn(t *testing.T) {
	root := mountShipped(t, nil)
	pullSpec := func() *definitionsv1alpha1.ChartInfo {
		return &definitionsv1alpha1.ChartInfo{Url: "oci://example/portal", Version: "1.8.127", Credentials: &definitionsv1alpha1.Credentials{
			PullSecretRef: &definitionsv1alpha1.PullSecretReference{Namespace: "creds", Name: "ghcr-pull"}}}
	}
	grants := func(t *testing.T, dyn *dynamicfake.FakeDynamicClient) (role, binding bool) {
		t.Helper()
		for gvr, out := range map[schema.GroupVersionResource]*bool{roleGVR: &role, roleBindingGVR: &binding} {
			_, err := dyn.Resource(gvr).Namespace("creds").Get(contractCtx(), "portals-v1-8-127-secret", metav1.GetOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
			*out = err == nil
		}
		return
	}
	run := func(t *testing.T, ann map[string]any) (bool, bool) {
		dyn := contractCluster(hubPullSecret("creds", "ghcr-pull", ann))
		o := contractDeployOptions(root, dyn)
		o.Spec = pullSpec()
		if _, err := Deploy(contractCtx(), nil, o); err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		return grants(t, dyn)
	}

	if role, binding := run(t, nil); role || binding {
		t.Fatalf("a pullSecretRef that has not opted in was granted: role=%v binding=%v", role, binding)
	}
	if role, binding := run(t, map[string]any{pullsecret.AllowedNamespacesAnnotation: "other"}); role || binding {
		t.Fatalf("a Secret listing ANOTHER namespace was granted: role=%v binding=%v", role, binding)
	}
	// Control: the opt-in grants, so an absent Role above is the gate and not a broken fixture.
	if role, binding := run(t, map[string]any{pullsecret.AllowedNamespacesAnnotation: "tenant-a"}); !role || !binding {
		t.Fatalf("control: an opted-in pullSecretRef was not granted: role=%v binding=%v", role, binding)
	}
	// A Secret that cannot be read grants nothing.
	dyn := contractCluster()
	o := contractDeployOptions(root, dyn)
	o.Spec = pullSpec()
	if _, err := Deploy(contractCtx(), nil, o); err != nil {
		t.Fatal(err)
	}
	if role, binding := grants(t, dyn); role || binding {
		t.Fatalf("an unreadable Secret was granted: role=%v binding=%v", role, binding)
	}
	// Own namespace needs no opt-in.
	own := contractCluster(hubPullSecret("tenant-a", "ghcr-pull", nil))
	o = contractDeployOptions(root, own)
	o.Spec = &definitionsv1alpha1.ChartInfo{Url: "oci://example/portal", Version: "1.8.127", Credentials: &definitionsv1alpha1.Credentials{
		PullSecretRef: &definitionsv1alpha1.PullSecretReference{Namespace: "tenant-a", Name: "ghcr-pull"}}}
	if _, err := Deploy(contractCtx(), nil, o); err != nil {
		t.Fatal(err)
	}
	if _, err := own.Resource(roleBindingGVR).Namespace("tenant-a").Get(contractCtx(), "portals-v1-8-127-secret", metav1.GetOptions{}); err != nil {
		t.Fatalf("own-namespace pullSecretRef not granted: %v", err)
	}
}
