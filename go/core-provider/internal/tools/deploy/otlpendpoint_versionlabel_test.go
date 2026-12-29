package deploy

import (
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/objects"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

// controllerDeployments is the dedicated and the pool Deployment that core-provider makes of a rendered chart.
func controllerDeployments(t *testing.T, manifests map[string]string) map[string]appsv1.Deployment {
	t.Helper()
	gvr := schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v1-0-0", Resource: "pages"}
	nn := types.NamespacedName{Namespace: "krateo-system", Name: resourceNamer(gvr.Resource, gvr.Version)}
	var dedicated, pool appsv1.Deployment
	if err := objects.CreateK8sObject(&dedicated, gvr, getCDCDeploymentNN(nn),
		mountedTemplate(t, manifests, "cdc-deployment.yaml", "deployment.yaml"), deploymentIdentityValues(nn.Name, "")...); err != nil {
		t.Fatalf("rendering the Deployment: %v", err)
	}
	po := PoolOptions{Namespace: "krateo-system", Assets: PoolAssets{AuthnURL: "http://authn"}}
	if err := objects.CreateK8sObject(&pool, schema.GroupVersionResource{}, types.NamespacedName{Namespace: po.Namespace, Name: PoolNames("general").Workload},
		mountedTemplate(t, manifests, "cdc-deployment.yaml", "pool-deployment.yaml"),
		poolDeploymentValues(po, "general", `{"limits":{}}`, map[string]string{"A": "b"})...); err != nil {
		t.Fatalf("rendering the pool Deployment: %v", err)
	}
	return map[string]appsv1.Deployment{"dedicated": dedicated, "pool": pool}
}

// The endpoint a controller sends to can be read from its pod: an env entry with a value, for the endpoint of
// otel.endpoint and for the one of cdc.env, which wins over every other. Without an endpoint there is no entry.
func TestControllerOTLPEndpointIsAnEnvEntry(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	const name, node = "OTEL_EXPORTER_OTLP_ENDPOINT", "http://$(HOST_IP):4318"
	const chart, own = "http://collector.example:4318", "http://own.example:4318"
	ownEnv := map[string]any{"env": map[string]any{name: own}}
	for _, tc := range []struct {
		name   string
		values map[string]any
		want   string // "": no entry
	}{
		{"telemetry off", nil, ""},
		{"telemetry off, an endpoint that nothing uses", map[string]any{"otel": map[string]any{"endpoint": chart}}, ""},
		{"node-local", map[string]any{"otel": map[string]any{"enabled": true}}, node},
		{"otel.endpoint", map[string]any{"otel": map[string]any{"enabled": true, "endpoint": chart}}, chart},
		{"cdc.env over otel.endpoint", map[string]any{"otel": map[string]any{"enabled": true, "endpoint": chart}, "cdc": ownEnv}, own},
		{"cdc.env over node-local", map[string]any{"otel": map[string]any{"enabled": true}, "cdc": ownEnv}, own},
		{"cdc.env alone", map[string]any{"cdc": ownEnv}, own},
		{"an empty one in cdc.env", map[string]any{"otel": map[string]any{"enabled": true, "endpoint": chart}, "cdc": map[string]any{"env": map[string]any{name: ""}}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for kind, dep := range controllerDeployments(t, renderShippedChart(t, tc.values)) {
				var got []corev1.EnvVar
				hostIP := false
				for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
					if e.Name == name {
						got = append(got, e)
					}
					hostIP = hostIP || e.Name == "HOST_IP"
				}
				switch {
				case tc.want == "" && len(got) != 0:
					t.Errorf("%s: %+v, want no entry", kind, got)
				case tc.want != "" && (len(got) != 1 || got[0].Value != tc.want):
					t.Errorf("%s: %+v, want one entry with the value %s", kind, got, tc.want)
				}
				if hostIP != (tc.want == node) {
					t.Errorf("%s: HOST_IP present = %v, and the endpoint is %q", kind, hostIP, tc.want)
				}
			}
		})
	}
}

// The version label is the chart's app version, made valid as a label value. The selector never carries it.
func TestControllerVersionLabel(t *testing.T) {
	t.Attr("okf-feature", "per-version-controller")
	for version, want := range map[string]string{
		"2.13.201":                     "2.13.201",
		"0.0.0-pr.12+abc.DEF":          "0.0.0-pr.12_abc.DEF",
		"-1.0.0+":                      "1.0.0",
		strings.Repeat("a", 62) + "+b": strings.Repeat("a", 62),
	} {
		t.Run(version, func(t *testing.T) {
			chrt := loadChartWithVersions(t, shippedChart)
			chrt.Metadata.AppVersion = version
			caps := chartutil.DefaultCapabilities.Copy()
			caps.KubeVersion = chartutil.KubeVersion{Version: "v1.36.0", Major: "1", Minor: "36"}
			vals, err := chartutil.ToRenderValues(chrt, nil, chartutil.ReleaseOptions{Name: "core-provider", Namespace: "krateo-system", IsInstall: true}, caps)
			if err != nil {
				t.Fatal(err)
			}
			manifests, err := engine.Render(chrt, vals)
			if err != nil {
				t.Fatal(err)
			}
			for kind, dep := range controllerDeployments(t, manifests) {
				got := dep.Spec.Template.Labels[controllerVersionLabel]
				if got != want {
					t.Errorf("%s: label %q, want %q", kind, got, want)
				}
				if errs := validation.IsValidLabelValue(got); len(errs) > 0 {
					t.Errorf("%s: label %q: %v", kind, got, errs)
				}
				if _, ok := dep.Spec.Selector.MatchLabels[controllerVersionLabel]; ok {
					t.Errorf("%s: the selector carries the version", kind)
				}
			}
		})
	}
}
