package archive

import (
	"os"
	"strings"
	"testing"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/pullsecret"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8stesting "k8s.io/client-go/testing"

	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// passwordGetter is pullGetter with username + passwordRef in namespace secretNS instead.
func passwordGetter(t *testing.T, url, secretNS, registry string, refused bool) (*dynamicGetter, *unstructured.Unstructured) {
	t.Helper()
	sec := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"namespace": secretNS, "name": "pw"}, "data": map[string]any{"token": b64s(plantedToken)}}}
	if registry != "" {
		sec.SetAnnotations(map[string]string{pullsecret.ChartRegistryAnnotation: registry})
	}
	g, comp := pullGetter(t, url, map[string]string{"name": "x", "namespace": "x"}, false, logging.NewNopLogger(), sec)
	cds := g.dynamicClient.Resource(cdGVR).Namespace("demo-system")
	cd, err := cds.Get(t.Context(), "fireworks-app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedMap(cd.Object, map[string]any{"username": "u",
		"passwordRef": map[string]any{"name": "pw", "namespace": secretNS, "key": "token"}}, "spec", "chart", "credentials")
	if refused {
		_ = unstructured.SetNestedSlice(cd.Object, []any{map[string]any{"type": "Ready", "status": "False", "reason": reasonSecretReferenceRefused}}, "status", "conditions")
	}
	if _, err := cds.Update(t.Context(), cd, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	return g, comp
}

// withRules sets both rules for one test.
func withRules(t *testing.T, namespace, server pullsecret.Mode) {
	t.Helper()
	pullsecret.NamespaceRule.Set(namespace)
	pullsecret.ServerRule.Set(server)
	t.Cleanup(func() {
		pullsecret.NamespaceRule.Set(pullsecret.ModeOff)
		pullsecret.ServerRule.Set(pullsecret.ModeOff)
	})
}

func withMode(t *testing.T, m pullsecret.Mode) {
	t.Helper()
	withRules(t, m, m)
}

// The controller's own reading of the chart's password follows the rule, and Locate, which an uninstall uses,
// reads no Secret and is never refused.
func TestGet_PasswordRefPerMode(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	const oci = "oci://registry.example/charts/fireworks-app"
	for _, tc := range []struct {
		name, url, ns, registry string
		readsRefused            bool // the definition reads SecretReferenceRefused
		mode                    pullsecret.Mode
		refused                 bool
	}{
		{"off, elsewhere", oci, "krateo-system", "", false, pullsecret.ModeOff, false},
		{"report, elsewhere", oci, "krateo-system", "", false, pullsecret.ModeReport, false},
		{"on, elsewhere", oci, "krateo-system", "registry.example", false, pullsecret.ModeOn, true},
		{"on, own, not named", oci, "demo-system", "", false, pullsecret.ModeOn, true},
		{"on, own, named", oci, "demo-system", "registry.example", false, pullsecret.ModeOn, false},
		{"on, http", "http://registry.example/c.tgz", "demo-system", "registry.example", false, pullsecret.ModeOn, true},
		{"off here, refused by core-provider", oci, "krateo-system", "", true, pullsecret.ModeOff, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withMode(t, tc.mode)
			g, comp := passwordGetter(t, tc.url, tc.ns, tc.registry, tc.readsRefused)
			info, err := g.Get(comp)
			if tc.refused {
				if pullsecret.AsRefusal(err) == nil || strings.Contains(err.Error(), plantedToken) {
					t.Errorf("Get: %v, want a refusal", err)
				}
			} else if err != nil || info.Auth == nil || info.Auth.Password != plantedToken {
				t.Errorf("Get: %+v, %v; want the password", info, err)
			}
			dyn := g.dynamicClient.(*dynamicfake.FakeDynamicClient)
			dyn.ClearActions()
			if _, err := g.Locate(comp); err != nil {
				t.Errorf("Locate: %v, want no refusal: an uninstall needs no chart", err)
			}
			for _, a := range dyn.Actions() {
				if get, ok := a.(k8stesting.GetAction); ok && get.GetResource().Resource == "secrets" {
					t.Errorf("Locate read a Secret: %v", a)
				}
			}
		})
	}
}

// Every combination of the two settings, with a password of the own namespace that names no registry, for a chart on
// http, and with one of another namespace.
func TestGet_PasswordRefEveryCombination(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	for _, namespace := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
		for _, server := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
			for _, ns := range []string{"demo-system", "krateo-system"} {
				withRules(t, namespace, server)
				g, comp := passwordGetter(t, "http://registry.example/c.tgz", ns, "", false)
				info, err := g.Get(comp)
				var want *pullsecret.Rule
				if server == pullsecret.ModeOn {
					want = pullsecret.ServerRule
				}
				if ns != "demo-system" && namespace == pullsecret.ModeOn {
					want = pullsecret.NamespaceRule
				}
				at := "namespace=" + string(namespace) + " server=" + string(server) + ", Secret in " + ns
				if want == nil {
					if err != nil || info.Auth == nil || info.Auth.Password != plantedToken {
						t.Errorf("%s: %+v, %v; want the password", at, info, err)
					}
				} else if r := pullsecret.AsRefusal(err); r == nil || r.Rule != want {
					t.Errorf("%s: %v, want a refusal by %s", at, err, want.Setting)
				}
			}
		}
	}
}

// The reason this module compares with is the one core-provider writes.
func TestRefusedReasonIsCoreProviders(t *testing.T) {
	b, err := os.ReadFile("../../../../core-provider/internal/cdreason/cdreason.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `ReasonSecretReferenceRefused = "`+reasonSecretReferenceRefused+`"`) {
		t.Errorf("core-provider has no reason %s", reasonSecretReferenceRefused)
	}
}
