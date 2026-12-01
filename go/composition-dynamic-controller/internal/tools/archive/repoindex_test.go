package archive

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/plumbing/helm/getter"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// A credentialed Helm repository whose index names the chart on ANOTHER origin. The credential belongs
// to the repository's origin (scheme+host+port) only: the chart download on the other origin goes
// WITHOUT it (Helm's --pass-credentials semantics, plumbing#254). That rule is in plumbing's getter,
// which every cdc pull goes through (the helm client and the derived-RBAC scan); this test pins that the
// cdc's Info, pulled with the real getter, gets it. It fails on plumbing releases before the fix.
// Control: a chart on the repository's own origin is pulled with the credential.
func TestGet_CredentialedRepoSendsNoCredentialToAnotherOrigin(t *testing.T) {
	var mu sync.Mutex
	otherHits, otherAuth := 0, 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		otherHits++
		if r.Header.Get("Authorization") != "" {
			otherAuth++
		}
		mu.Unlock()
		_, _ = w.Write([]byte("tgz-from-other-origin"))
	}))
	defer other.Close()

	repo := func(chartURL func(self string) string) *httptest.Server {
		var self string
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if u, p, ok := r.BasicAuth(); !ok || u != "svc" || p != plantedToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.URL.Path == "/app-1.0.0.tgz" {
				_, _ = w.Write([]byte("tgz-from-repo"))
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

	pull := func(repoURL string) string {
		info, err := get(repoURL)
		if err != nil || info.Auth == nil || info.Auth.Password != plantedToken {
			t.Fatalf("Get: %+v, %v", info, err)
		}
		rd, _, err := getter.Get(context.Background(), info.URL,
			getter.WithRepo(info.Repo), getter.WithVersion(info.Version), getter.WithCredentials(info.Auth.Username, info.Auth.Password))
		if err != nil {
			t.Fatalf("pull: %v", err)
		}
		b, _ := io.ReadAll(rd)
		return string(b)
	}

	// The repository is addressed as localhost:<port>, and the chart is on 127.0.0.1:<other port>.
	u, _ := url.Parse(evil.URL)
	if body := pull("http://localhost:" + u.Port()); body != "tgz-from-other-origin" {
		t.Fatalf("body = %q", body)
	}
	mu.Lock()
	if otherHits == 0 || otherAuth != 0 {
		t.Fatalf("the other origin received %d request(s) and %d Authorization header(s); want the download with no credential", otherHits, otherAuth)
	}
	mu.Unlock()

	if body := pull(good.URL); body != "tgz-from-repo" {
		t.Fatalf("control (same origin): %q", body)
	}
}
