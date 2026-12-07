//go:build envtest

// The User-Agent measurement aid, THROUGH THE REAL CHAIN against a REAL apiserver: every Kubernetes request one
// render makes must say, in its User-Agent, whose work it is.
//
// HOW EVERY REQUEST IS SEEN. The handler talks to a recording TLS proxy in front of the envtest
// apiserver, so each request one render makes is recorded with its User-Agent, whichever client made
// it (the dynamic client, helm's kube client, helm's `lookup`, the shared discovery client, the CRD
// informer). The proxy is the only instrument; nothing in the handler is wrapped to help it.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path) \
//	go test -tags envtest ./internal/handlers/resources/get/ -run Envtest_UserAgent -v
package resources

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/krateo-platformops/chart-inspector/internal/envtestreap"
	"github.com/krateo-platformops/chart-inspector/internal/handlers"
	"github.com/krateo-platformops/chart-inspector/internal/useragent"
	helmv3 "github.com/krateo-platformops/plumbing/helm/v3"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

type seenRequest struct{ method, path, ua string }

// recordingProxy forwards to the real apiserver with the credentials of cfg, and records every
// request it forwards. The client under test carries NO credentials: the proxy supplies them.
func recordingProxy(t *testing.T, cfg *rest.Config) (*rest.Config, func() []seenRequest) {
	t.Helper()
	target, err := url.Parse(cfg.Host)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := rest.TransportFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []seenRequest
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.Transport = rt
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, seenRequest{r.Method, r.URL.Path, r.Header.Get("User-Agent")})
		mu.Unlock()
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return &rest.Config{Host: srv.URL, TLSClientConfig: rest.TLSClientConfig{Insecure: true}},
		func() []seenRequest {
			mu.Lock()
			defer mu.Unlock()
			return append([]seenRequest(nil), seen...)
		}
}

func minimalCRD(group, kind, plural, version string) *apiextv1.CustomResourceDefinition {
	preserve := true
	return &apiextv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: plural + "." + group},
		Spec: apiextv1.CustomResourceDefinitionSpec{
			Group: group,
			Names: apiextv1.CustomResourceDefinitionNames{Kind: kind, ListKind: kind + "List", Plural: plural, Singular: strings.ToLower(kind)},
			Scope: apiextv1.NamespaceScoped,
			Versions: []apiextv1.CustomResourceDefinitionVersion{{
				Name: version, Served: true, Storage: true,
				Schema: &apiextv1.CustomResourceValidation{OpenAPIV3Schema: &apiextv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: &preserve,
				}},
			}},
		},
	}
}

const lookupTemplate = `apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-cm
data:
  secret: {{ if lookup "v1" "Secret" "default" "ua-looked-up" }}found{{ else }}none{{ end }}
`

func TestEnvtest_UserAgentOnEveryRequestOfARender(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{}
	adminCfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })

	if _, err := envtest.InstallCRDs(adminCfg, envtest.CRDInstallOptions{CRDs: []*apiextv1.CustomResourceDefinition{
		minimalCRD("core.krateo.io", "CompositionDefinition", "compositiondefinitions", "v1alpha1"),
		minimalCRD("composition.krateo.io", "Firework", "fireworks", "v1-0-0"),
	}}); err != nil {
		t.Fatal(err)
	}

	chart := chartArchive(t,
		chartFile{"ua/Chart.yaml", chartYAML("ua")},
		chartFile{"ua/values.yaml", "replicas: 1\n"},
		chartFile{"ua/templates/cm.yaml", lookupTemplate},
	)
	chartURL := serveChart(t, chart)

	// Fixtures go straight to the apiserver, NOT through the proxy: they are not the render.
	admin := dynamic.NewForConfigOrDie(adminCfg)
	create := func(gvr schema.GroupVersionResource, obj map[string]any) {
		t.Helper()
		if _, err := admin.Resource(gvr).Namespace("default").Create(context.Background(),
			&unstructured.Unstructured{Object: obj}, metav1.CreateOptions{}); err != nil {
			t.Fatalf("creating %s: %v", gvr.Resource, err)
		}
	}
	create(schema.GroupVersionResource{Group: "core.krateo.io", Version: "v1alpha1", Resource: "compositiondefinitions"}, map[string]any{
		"apiVersion": "core.krateo.io/v1alpha1", "kind": "CompositionDefinition",
		"metadata": map[string]any{"name": "fireworksapp", "namespace": "default"},
		"spec":     map[string]any{"chart": map[string]any{"url": chartURL, "version": "0.1.0"}},
	})
	create(schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v1-0-0", Resource: "fireworks"}, map[string]any{
		"apiVersion": "composition.krateo.io/v1-0-0", "kind": "Firework",
		"metadata": map[string]any{"name": "fw", "namespace": "default"},
		"spec":     map[string]any{},
	})
	create(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, map[string]any{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"name": "ua-looked-up", "namespace": "default"},
		"data":     map[string]any{"k": "dg=="},
	})

	// helm away from the developer's kubeconfig; release storage in memory.
	t.Setenv("KUBECONFIG", t.TempDir()+"/absent")
	t.Setenv("HELM_DRIVER", "memory")
	t.Setenv("HELM_CACHE_HOME", t.TempDir())
	t.Setenv("HELM_CONFIG_HOME", t.TempDir())
	t.Setenv("HELM_DATA_HOME", t.TempDir())

	const version = "9.9.9-test"
	proxied, recorded := recordingProxy(t, adminCfg)

	// EXACTLY main.go's construction: one startup config labelled (shared), from which the dynamic
	// client, the helm client, its shared discovery client and mapper, and the CRD informer are built.
	shared := rest.CopyConfig(proxied)
	shared.QPS = -1
	shared.UserAgent = useragent.Shared(version)
	startupDyn, err := dynamic.NewForConfig(shared)
	if err != nil {
		t.Fatal(err)
	}
	hc, err := helmv3.NewClient(shared, helmv3.WithCRDInformer(shared, 30*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hc.Close() })

	h := GetResources(handlers.HandlerOptions{
		Log:             slog.Default(),
		DynamicClient:   startupDyn,
		KrateoNamespace: "krateo-system",
		Plurarizer:      stubPluralizer{},
		RestConfig:      shared,
		HelmClient:      hc,
		Version:         version,
		DynamicFor:      func(c *rest.Config) (dynamic.Interface, error) { return dynamic.NewForConfig(c) },
	})

	render := func(forCDC string) {
		t.Helper()
		q := "/resources?compositionName=fw&compositionNamespace=default" +
			"&compositionDefinitionName=fireworksapp&compositionDefinitionNamespace=default" +
			"&compositionVersion=v1-0-0&compositionResource=fireworks&releaseName=fw-abcdefgh"
		if forCDC != "" {
			q += "&for=" + url.QueryEscape(forCDC)
		}
		req := httptest.NewRequest(http.MethodGet, q, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("render with for=%q answered %d, so the requests recorded are not a whole render: %s", forCDC, rec.Code, rec.Body.String())
		}
	}

	// 1st render: the shared discovery cache is COLD, so discovery really happens and belongs to the
	// (shared) class. 2nd render is the control: no `for`, from "an older cdc".
	render("mariadb-v0-3-28-controller/2.13.149")
	withFor := recorded()
	render("")
	all := recorded()
	controlReqs := all[len(withFor):]

	for i, r := range all {
		t.Logf("req %2d %s %s UA=%s", i, r.method, r.path, r.ua)
	}
	wantComp := "composition=composition.krateo.io/fireworks/default/fw"
	wantShared := useragent.Shared(version)
	check := func(label string, reqs []seenRequest, wantFor string) (sharedN, compN int) {
		t.Helper()
		var bad []string
		for _, r := range reqs {
			switch {
			case r.ua == wantShared:
				sharedN++
			case strings.HasPrefix(r.ua, "chart-inspector/"+version+" (") &&
				strings.Contains(r.ua, wantComp+"; for="+wantFor+")") && strings.HasSuffix(r.ua, ")"):
				compN++
			default:
				bad = append(bad, fmt.Sprintf("  %s %s  UA=%q", r.method, r.path, r.ua))
			}
		}
		if len(bad) > 0 {
			sort.Strings(bad)
			t.Errorf("%s: %d of %d requests carry neither the (shared) nor the composition User-Agent:\n%s",
				label, len(bad), len(reqs), strings.Join(bad, "\n"))
		}
		return
	}

	sharedN, compN := check("render with for=", withFor, "mariadb-v0-3-28-controller/2.13.149")
	t.Logf("render with for=: %d requests checked: (shared)=%d composition=%d", len(withFor), sharedN, compN)
	if len(withFor) == 0 || sharedN == 0 || compN == 0 {
		t.Fatalf("VACUOUS: requests=%d shared=%d composition=%d; every class must be non-empty", len(withFor), sharedN, compN)
	}

	// Each named path must be among the composition-class requests, so "every request carries it" is
	// not satisfied by a render that quietly skipped one of them.
	must := []struct{ name, path string }{
		{"composition GET", "/apis/composition.krateo.io/v1-0-0/namespaces/default/fireworks/fw"},
		{"CompositionDefinition GET", "/apis/core.krateo.io/v1alpha1/namespaces/default/compositiondefinitions/fireworksapp"},
		{"lookup of a Secret", "/api/v1/namespaces/default/secrets/ua-looked-up"},
	}
	for _, m := range must {
		found := false
		for _, r := range withFor {
			if r.method == http.MethodGet && r.path == m.path {
				found = true
				if r.ua == wantShared || !strings.Contains(r.ua, wantComp) {
					t.Errorf("%s (%s) carries User-Agent %q, want the composition one", m.name, m.path, r.ua)
				}
			}
		}
		if !found {
			t.Errorf("%s: no GET %s among the %d requests recorded; the test did not see that request", m.name, m.path, len(withFor))
		}
	}
	// helm's capability check (action.go getCapabilities) Invalidates the process-shared discovery
	// client and refetches /version, /api and /apis on EVERY render, through the client built at
	// startup. That client cannot carry a per-render User-Agent (plumbing's RESTClientGetter returns
	// the shared one and ignores the per-render config), so these are (shared). They are NOT
	// "independent of renders": there are three per render. /api/v1 and the per-group lists come from
	// helm's `lookup`, which builds its own discovery client from the per-render config, so they carry
	// the composition.
	discovery := 0
	for _, r := range withFor {
		if r.method == http.MethodGet && (r.path == "/version" || r.path == "/api" || r.path == "/apis") && r.ua == wantShared {
			discovery++
		}
		if r.path == "/api" || r.path == "/apis" {
			if r.ua != wantShared {
				t.Errorf("shared discovery request GET %s carries %q, want %q", r.path, r.ua, wantShared)
			}
		}
	}
	t.Logf("shared discovery requests checked: %d (GET /version, /api, /apis), each (shared)", discovery)
	if discovery == 0 {
		t.Fatal("VACUOUS: no discovery request was recorded on a cold cache, so the (shared) assertion on discovery proved nothing")
	}

	// CONTROL: a request from a cdc that sends no `for` is labelled for=unknown, not empty or malformed.
	cs, cc := check("render without for=", controlReqs, useragent.Unknown)
	t.Logf("render without for= (control): %d requests checked: (shared)=%d composition=%d", len(controlReqs), cs, cc)
	if cc == 0 {
		t.Fatalf("VACUOUS control: no composition-class request in the render without `for` (requests=%d)", len(controlReqs))
	}

	// Nothing may leave with the client-go default, which is what the render sent before the User-Agent labelling.
	for _, r := range all {
		if strings.Contains(r.ua, "webservice") || strings.HasPrefix(r.ua, "Go-http-client") {
			t.Errorf("%s %s carries the unlabelled default User-Agent %q", r.method, r.path, r.ua)
		}
	}
}
