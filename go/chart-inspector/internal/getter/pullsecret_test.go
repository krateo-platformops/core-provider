package getter

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	coreprovv1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func pullSecretObj(ns string, ann map[string]any, auths map[string]map[string]any) *unstructured.Unstructured {
	cfg, _ := json.Marshal(map[string]any{"auths": auths})
	md := map[string]any{"namespace": ns, "name": "pull"}
	if ann != nil {
		md["annotations"] = ann
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "metadata": md, "type": "kubernetes.io/dockerconfigjson",
		"data": map[string]any{".dockerconfigjson": base64.StdEncoding.EncodeToString(cfg)},
	}}
}

// chart-inspector renders with the chart credential too; a definition using pullSecretRef must not
// make every render fail on an empty passwordRef.
func TestGetPullSecretCredential(t *testing.T) {
	t.Attr("okf-feature", "chart-credentials")
	auths := map[string]map[string]any{"registry.example": {"auth": base64.StdEncoding.EncodeToString([]byte("svc:tok"))}}
	ref := coreprovv1.PullSecretReference{Name: "pull", Namespace: "krateo-system"}

	c := NewClient(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), pullSecretObj("krateo-system", map[string]any{
		"core.krateo.io/chart-credential-allowed-namespaces": "demo-system"}, auths)))
	cred, err := c.GetPullSecretCredential(ref, "demo-system", "oci://registry.example/charts/x", false)
	if err != nil || cred.Username != "svc" || cred.Password != "tok" {
		t.Fatalf("cred=%+v err=%v", cred, err)
	}
	if _, err := c.GetPullSecretCredential(ref, "other-ns", "oci://registry.example/charts/x", false); err == nil || !strings.Contains(err.Error(), "chart-credential-allowed-namespaces") {
		t.Fatalf("a namespace the Secret does not list must be refused: %v", err)
	}
	if _, err := c.GetPullSecretCredential(ref, "demo-system", "oci://other.example/charts/x", false); err == nil || strings.Contains(err.Error(), "tok") {
		t.Fatalf("a registry with no entry must be refused without a value: %v", err)
	}
}
