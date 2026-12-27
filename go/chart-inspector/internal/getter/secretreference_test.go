package getter

import (
	"testing"

	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestGetPassword_EveryCombination(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	t.Cleanup(func() {
		pullsecret.NamespaceRule.Set(pullsecret.ModeOff)
		pullsecret.ServerRule.Set(pullsecret.ModeOff)
	})
	secret := func(ns, registry string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret",
			"metadata": map[string]any{"namespace": ns, "name": "pw"}, "data": map[string]any{"token": "dG9r"}}} // "tok"
		if registry != "" {
			u.SetAnnotations(map[string]string{pullsecret.ChartRegistryAnnotation: registry})
		}
		return u
	}
	for _, namespace := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
		for _, server := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
			for _, tc := range []struct{ ns, registry string }{{"team", "registry.example"}, {"team", ""}, {"other", "registry.example"}, {"other", ""}} {
				pullsecret.NamespaceRule.Set(namespace)
				pullsecret.ServerRule.Set(server)
				var want *pullsecret.Rule
				if tc.registry == "" && server == pullsecret.ModeOn {
					want = pullsecret.ServerRule
				}
				if tc.ns != "team" && namespace == pullsecret.ModeOn {
					want = pullsecret.NamespaceRule
				}
				c := NewClient(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), secret(tc.ns, tc.registry)))
				got, err := c.GetPassword(rtv1.SecretKeySelector{Namespace: tc.ns, Name: "pw", Key: "token"}, "team", "oci://registry.example/c", false)
				r := pullsecret.AsRefusal(err)
				if want == nil && (err != nil || got != "tok") || want != nil && (r == nil || r.Rule != want || got != "") {
					t.Errorf("namespace=%s server=%s %+v: %q, %v", namespace, server, tc, got, err)
				}
			}
		}
	}
}
