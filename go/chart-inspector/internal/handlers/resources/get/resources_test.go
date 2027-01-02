//go:build integration
// +build integration

package resources

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gobuffalo/flect"
	"github.com/krateo-platformops/chart-inspector/internal/handlers"
	"gotest.tools/v3/assert"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"context"
	"os"

	"github.com/krateo-platformops/plumbing/e2e"
	helmv3 "github.com/krateo-platformops/plumbing/helm/v3"
	"github.com/krateo-platformops/plumbing/http/response"

	xenv "github.com/krateo-platformops/plumbing/env"

	"sigs.k8s.io/e2e-framework/klient/decoder"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/pkg/env"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/envfuncs"
	"sigs.k8s.io/e2e-framework/pkg/features"
	"sigs.k8s.io/e2e-framework/support/kind"
)

var (
	testenv     env.Environment
	clusterName string
	namespace   string
)

const (
	testdataPath = "../../../../testdata"
)

func TestMain(m *testing.M) {
	xenv.SetTestMode(true)

	// Every cluster-starting suite pins KUBECONFIG first: kind writes to AND switches
	// ~/.kube/config otherwise, and DestroyCluster then removes that context again, leaving the
	// developer pointed at nothing. Invisible on CI, where there is no kubeconfig worth
	// clobbering. See e2e.PinKubeconfig.
	restore := e2e.PinKubeconfig("ci-resources")

	namespace = "demo-system"
	altNamespace := "krateo-system"
	clusterName = "krateo"
	testenv = env.New()

	testenv.Setup(
		envfuncs.CreateCluster(kind.NewProvider(), clusterName),
		e2e.CreateNamespace(namespace),
		e2e.CreateNamespace(altNamespace),

		func(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
			r, err := resources.New(cfg.Client().RESTConfig())
			if err != nil {
				return ctx, err
			}

			r.WithNamespace(namespace)

			return ctx, nil
		},
	).Finish(
		envfuncs.DeleteNamespace(namespace),
		envfuncs.DestroyCluster(clusterName),
	)

	code := testenv.Run(m)
	restore() // not deferred: os.Exit does not run defers
	os.Exit(code)
}

func TestResourcesHandler(t *testing.T) {
	os.Setenv("DEBUG", "1")
	tests := []struct {
		name                  string
		compositionDefinition string
		composition           string
		expectedStatus        int
		expectedReason        response.StatusReason // of an error answer
		expectedMessage       string                // a part of an error answer's message
		expectedBody          string                // the whole answer
	}{
		{
			name:                  "fireworks app - renders kinds the cluster does not serve",
			compositionDefinition: "fireworksapp.yaml",
			composition:           "fireworksapp.yaml",
			expectedStatus:        http.StatusUnprocessableEntity,
			expectedReason:        "UnprocessableEntity",
			expectedMessage:       "NoKindMatchError",
		},
		{
			name:                  "focus - should succeed",
			compositionDefinition: "focus.yaml",
			composition:           "focus.yaml",
			expectedStatus:        http.StatusOK,
			expectedBody:          `[{"group":"finops.krateo.io","version":"v1alpha1","resource":"datapresentationazures","name":"focus-1-focus-data-presentation-azure","namespace":"krateo-system","verbs":["*"]},{"group":"finops.krateo.io","version":"v1alpha1","resource":"datapresentationazures","name":"focus-1-focus-data-presentation-azure","namespace":"krateo-system","verbs":["*"]}]`,
		},
	}

	f := features.New("Setup").
		Setup(e2e.Logger("test")).
		Setup(func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			r, err := resources.New(cfg.Client().RESTConfig())
			if err != nil {
				t.Fatal("Failed to create resources client:", err)
			}
			r.WithNamespace(namespace)

			err = decoder.ApplyWithManifestDir(ctx, r, filepath.Join(testdataPath, "crds", "next"), "*.yaml", nil)
			if err != nil {
				t.Fatal("Failed to apply CRDs:", err)
			}

			err = decoder.ApplyWithManifestDir(ctx, r, filepath.Join(testdataPath, "crds"), "*.yaml", nil)
			if err != nil {
				t.Fatal("Failed to apply test data:", err)
			}

			time.Sleep(5 * time.Second) // Wait for CRDs to be ready

			return ctx
		}).
		Assess("Testing Resources Endpoint", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
			cfg := c.Client().RESTConfig()
			copyCfg := rest.CopyConfig(cfg)
			helmClient, err := helmv3.NewClient(copyCfg,
				helmv3.WithCRDInformer(copyCfg, 30*time.Minute),
			)
			if err != nil {
				t.Fatal("Failed to create helm client:", err)
			}
			defer helmClient.Close()

			r, err := resources.New(copyCfg)
			if err != nil {
				t.Fatal("Failed to create resources client:", err)
			}
			r.WithNamespace(namespace)

			dynamic := dynamic.NewForConfigOrDie(copyCfg)

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					composition := &unstructured.Unstructured{}
					err := decoder.DecodeFile(os.DirFS(filepath.Join(testdataPath, "compositions")), tt.composition, composition)
					if err != nil {
						t.Fatal("Error decoding Composition:", err)
					}

					err = decoder.ApplyWithManifestDir(ctx, r, filepath.Join(testdataPath, "compositions"), tt.composition, nil)
					if err != nil {
						t.Fatal("Error applying Composition:", err)
					}

					cd := &unstructured.Unstructured{}
					err = decoder.DecodeFile(os.DirFS(filepath.Join(testdataPath, "compositiondefinitions")), tt.compositionDefinition, cd)
					if err != nil {
						t.Fatal("Error decoding CompositionDefinition:", err)
					}

					err = decoder.ApplyWithManifestDir(ctx, r, filepath.Join(testdataPath, "compositiondefinitions"), tt.compositionDefinition, nil)
					if err != nil {
						t.Fatal("Error applying CompositionDefinition:", err)
					}

					requireChartDownload(t, cd)

					time.Sleep(5 * time.Second) // Wait for resources to be created

					// Create new URL path following RESTful pattern
					req := httptest.NewRequest(http.MethodGet, "/resources/", nil)

					// Add required query parameters for composition definition and resource details

					values := req.URL.Query()
					values.Add("compositionDefinitionName", cd.GetName())
					values.Add("compositionDefinitionNamespace", cd.GetNamespace())
					values.Add("compositionVersion", composition.GroupVersionKind().Version)                                 // Add required version
					values.Add("compositionResource", flect.Pluralize(strings.ToLower(composition.GroupVersionKind().Kind))) // Add required resource
					values.Add("compositionName", composition.GetName())
					values.Add("compositionNamespace", composition.GetNamespace())
					values.Add("releaseName", composition.GetLabels()["krateo.io/release-name"])
					req.URL.RawQuery = values.Encode()

					rec := httptest.NewRecorder()
					h := GetResources(handlers.HandlerOptions{
						Log:             slog.Default(),
						DynamicClient:   dynamic,
						KrateoNamespace: "test-system",
						Plurarizer:      &mockPluralizer{},
						RestConfig:      cfg,
						HelmClient:      helmClient,
					})

					h.ServeHTTP(rec, req)

					if rec.Code != tt.expectedStatus {
						requireChartDownload(t, cd) // the address may have gone away since the first look
						t.Fatalf("status = %d, want %d. body: %s", rec.Code, tt.expectedStatus, rec.Body.String())
					}
					if tt.expectedStatus != http.StatusOK {
						requireErrorAnswer(t, rec, tt.expectedReason, tt.expectedMessage)
						return
					}
					assert.Equal(t, tt.expectedBody, strings.TrimSpace(rec.Body.String()), "unexpected response body")
				})
			}

			return ctx
		}).Feature()

	testenv.Test(t, f)
}

func TestResourcesHandlerErrorCases(t *testing.T) {
	f := features.New("Error Cases").
		Setup(e2e.Logger("test")).
		Assess("Testing Resources Endpoint Error Cases", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
			dynamic := dynamic.NewForConfigOrDie(c.Client().RESTConfig())

			// Every parameter is here, and the composition does not exist. A case leaves out the one
			// parameter it is about, so nothing else can be the reason of its answer.
			complete := url.Values{
				"compositionDefinitionName":      {"test"},
				"compositionDefinitionNamespace": {"demo-system"},
				"compositionVersion":             {"v1alpha1"},
				"compositionResource":            {"compositions"},
				"compositionName":                {"nonexistent"},
				"compositionNamespace":           {"demo-system"},
				"releaseName":                    {"nonexistent-abcdefgh"},
			}

			tests := []struct {
				name            string
				missing         string
				expectedStatus  int
				expectedReason  response.StatusReason
				expectedMessage string
			}{
				{
					name:            "missing composition definition name",
					missing:         "compositionDefinitionName",
					expectedStatus:  http.StatusBadRequest,
					expectedReason:  "BadRequest",
					expectedMessage: "missing required query parameters",
				},
				{
					name:            "missing composition version",
					missing:         "compositionVersion",
					expectedStatus:  http.StatusBadRequest,
					expectedReason:  "BadRequest",
					expectedMessage: "missing required query parameters",
				},
				{
					// Reaches the composition GET and fails there, which is what this case is
					// about — so it must carry releaseName, or the 400 added in #329 short-circuits
					// it and the case stops testing the lookup.
					name:            "non-existent composition",
					expectedStatus:  http.StatusInternalServerError,
					expectedReason:  "InternalError",
					expectedMessage: "reading the composition: compositions demo-system/nonexistent failed: 404 NotFound",
				},
				{
					// #329. The parameter that used to be re-derived from the composition's
					// krateo.io/release-name label, which is not the caller's resolved name on an
					// adoption path. Every other field is present, so a 400 here can only be
					// about this one.
					//
					// 400 and not 500: an absent caller parameter is the CALLER's error, and the
					// 500 it used to answer is what sent core-provider into a permanent retry loop
					// — a 500 is the one class a caller is entitled to read as "not my fault,
					// retry later", and no amount of retrying could supply a missing parameter.
					name:            "missing releaseName",
					missing:         "releaseName",
					expectedStatus:  http.StatusBadRequest,
					expectedReason:  "BadRequest",
					expectedMessage: `missing required query parameter "releaseName"`,
				},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					values := maps.Clone(complete)
					if tt.missing != "" {
						if !values.Has(tt.missing) {
							t.Fatalf("the case leaves out %q, which is not a parameter of the complete request", tt.missing)
						}
						values.Del(tt.missing)
					}
					req := httptest.NewRequest(http.MethodGet, "/resources?"+values.Encode(), nil)
					rec := httptest.NewRecorder()

					h := GetResources(handlers.HandlerOptions{
						Log:             slog.Default(),
						DynamicClient:   dynamic,
						RestConfig:      c.Client().RESTConfig(),
						Plurarizer:      &mockPluralizer{},
						KrateoNamespace: "test-system",
					})

					h.ServeHTTP(rec, req)

					if rec.Code != tt.expectedStatus {
						t.Fatalf("status = %d, want %d. body: %s", rec.Code, tt.expectedStatus, rec.Body.String())
					}
					requireErrorAnswer(t, rec, tt.expectedReason, tt.expectedMessage)
				})
			}

			return ctx
		}).Feature()

	testenv.Test(t, f)
}

// requireErrorAnswer compares the reason of an error answer and a part of its message.
func requireErrorAnswer(t *testing.T, rec *httptest.ResponseRecorder, reason response.StatusReason, message string) {
	t.Helper()
	var st response.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("the error answer is not a Status: %v. body: %s", err, rec.Body.String())
	}
	if st.Reason != reason {
		t.Errorf("reason = %q, want %q. body: %s", st.Reason, reason, rec.Body.String())
	}
	if message == "" || !strings.Contains(st.Message, message) {
		t.Errorf("message = %q, want %q in it", st.Message, message)
	}
}

// requireChartDownload stops the test when the chart of a definition cannot be downloaded. The charts
// of this test come from the internet, and an address that is down would otherwise read as a wrong
// answer of the handler.
func requireChartDownload(t *testing.T, cd *unstructured.Unstructured) {
	t.Helper()
	repo, _, _ := unstructured.NestedString(cd.Object, "spec", "chart", "url")
	name, _, _ := unstructured.NestedString(cd.Object, "spec", "chart", "repo")
	version, _, _ := unstructured.NestedString(cd.Object, "spec", "chart", "version")

	client := &http.Client{Timeout: 30 * time.Second}
	get := func(address string) []byte {
		var b []byte
		resp, err := client.Get(address)
		if err == nil {
			defer resp.Body.Close()
			b, err = io.ReadAll(resp.Body)
			if err == nil && resp.StatusCode != http.StatusOK {
				err = errors.New(resp.Status)
			}
		}
		if err != nil {
			t.Fatalf("CHART NOT DOWNLOADED: this test needs the chart %s %s from %s, and %s failed: %v. "+
				"This says nothing about the handler's answer.", name, version, repo, address, err)
		}
		return b
	}

	var index struct {
		Entries map[string][]struct {
			Version string   `json:"version"`
			URLs    []string `json:"urls"`
		} `json:"entries"`
	}
	address := strings.TrimSuffix(repo, "/") + "/index.yaml"
	if err := yaml.Unmarshal(get(address), &index); err != nil {
		t.Fatalf("CHART NOT DOWNLOADED: %s is not a chart index: %v", address, err)
	}
	for _, e := range index.Entries[name] {
		if e.Version == version && len(e.URLs) > 0 {
			base, err := url.Parse(address)
			if err != nil {
				t.Fatal(err)
			}
			chart, err := base.Parse(e.URLs[0])
			if err != nil {
				t.Fatal(err)
			}
			get(chart.String())
			return
		}
	}
	t.Fatalf("CHART NOT DOWNLOADED: %s does not list the chart %s %s", address, name, version)
}

type mockPluralizer struct{}

func (m *mockPluralizer) GVKtoGVR(gvk schema.GroupVersionKind) (schema.GroupVersionResource, error) {
	return schema.GroupVersionResource{
		Group:    gvk.Group,
		Version:  gvk.Version,
		Resource: flect.Pluralize(strings.ToLower(gvk.Kind)),
	}, nil
}
