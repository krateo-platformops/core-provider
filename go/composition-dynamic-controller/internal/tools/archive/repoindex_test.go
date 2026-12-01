package archive

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// A credentialed Helm repository whose index names the chart on ANOTHER host: Get refuses, with the
// named error, and that host receives nothing. Control: the same host is accepted and carries Auth.
func TestGet_CredentialedRepoIndexOnAnotherHostIsRefused(t *testing.T) {
	var mu sync.Mutex
	otherHits := 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		otherHits++
		mu.Unlock()
	}))
	defer other.Close()

	repo := func(chartURL func(self string) string) *httptest.Server {
		var self string
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if u, p, ok := r.BasicAuth(); !ok || u != "svc" || p != plantedToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = fmt.Fprintf(w, "apiVersion: v1\nentries:\n  app:\n  - apiVersion: v2\n    name: app\n    version: 1.0.0\n    urls:\n    - %s\ngenerated: \"2026-01-01T00:00:00Z\"\n", chartURL(self))
		}))
		self = s.URL
		return s
	}
	evil := repo(func(string) string { return other.URL + "/app-1.0.0.tgz" })
	defer evil.Close()
	good := repo(func(self string) string { return self + "/app-1.0.0.tgz" })
	defer good.Close()

	get := func(repoURL string) (*Info, error) {
		cd := &unstructured.Unstructured{}
		cd.SetAPIVersion("core.krateo.io/v1alpha1")
		cd.SetKind("CompositionDefinition")
		cd.SetName("fireworks-app")
		cd.SetNamespace("demo-system")
		_ = unstructured.SetNestedField(cd.Object, repoURL, "spec", "chart", "url")
		_ = unstructured.SetNestedField(cd.Object, "app", "spec", "chart", "repo")
		_ = unstructured.SetNestedField(cd.Object, "1.0.0", "spec", "chart", "version")
		_ = unstructured.SetNestedField(cd.Object, "svc", "spec", "chart", "credentials", "username")
		_ = unstructured.SetNestedStringMap(cd.Object, map[string]string{"name": "pw", "namespace": "demo-system", "key": "pw"}, "spec", "chart", "credentials", "passwordRef")
		_ = unstructured.SetNestedField(cd.Object, "composition.krateo.io/v1-0-0", "status", "apiVersion")
		_ = unstructured.SetNestedField(cd.Object, "FireworksApp", "status", "kind")
		sec := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"namespace": "demo-system", "name": "pw"},
			"data": map[string]any{"pw": b64s(plantedToken)}}}
		dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			cdGVR: "CompositionDefinitionList", {Version: "v1", Resource: "secrets"}: "SecretList",
		}, cd, sec)
		g := &dynamicGetter{dynamicClient: dyn, logger: logging.NewNopLogger(), pluralizer: locatePluralizer{}}
		comp := &unstructured.Unstructured{}
		comp.SetAPIVersion("composition.krateo.io/v1-0-0")
		comp.SetKind("FireworksApp")
		comp.SetName("probe")
		comp.SetNamespace("demo-system")
		comp.SetLabels(map[string]string{
			compositionMeta.CompositionDefinitionGroupLabel:     cdGVR.Group,
			compositionMeta.CompositionDefinitionVersionLabel:   cdGVR.Version,
			compositionMeta.CompositionDefinitionResourceLabel:  cdGVR.Resource,
			compositionMeta.CompositionDefinitionNameLabel:      "fireworks-app",
			compositionMeta.CompositionDefinitionNamespaceLabel: "demo-system",
			compositionMeta.CompositionVersionLabel:             "v1-0-0",
		})
		return g.Get(comp)
	}

	if _, err := get(evil.URL); err == nil || !strings.Contains(err.Error(), "is on a different host than the credentialed repo") {
		t.Fatalf("err = %v, want the named refusal", err)
	}
	mu.Lock()
	if otherHits != 0 {
		t.Fatalf("the other host received %d request(s)", otherHits)
	}
	mu.Unlock()
	info, err := get(good.URL)
	if err != nil || info.Auth == nil || info.Auth.Password != plantedToken {
		t.Fatalf("control (same host): %+v, %v", info, err)
	}
}
