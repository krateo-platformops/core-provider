//go:build envtest

// A chart that looks up one Secret by a name from its values, against a real API server. The
// controller writes its rights from this answer BEFORE the upgrade (rbac_ordering_test.go there), so
// the name must be in it at the first render, whether the Secret exists or not, and read-only.
package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"testing"

	"github.com/krateo-platformops/chart-inspector/internal/envtestreap"
	types "github.com/krateo-platformops/chart-inspector/internal/handlers/resources"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestEnvtest_ALookedUpNameIsInTheFirstAnswer(t *testing.T) {
	t.Attr("okf-feature", "chart-inspector-render")
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	if _, err := kubernetes.NewForConfigOrDie(cfg).CoreV1().Secrets("default").Create(context.Background(),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "present"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	chart := chartArchive(t,
		chartFile{"seen/Chart.yaml", chartYAML("seen")},
		chartFile{"seen/values.yaml", "secret: \"\"\n"},
		chartFile{"seen/templates/cm.yaml", `apiVersion: v1
kind: ConfigMap
metadata:
  name: seen
data:
  found: "{{ if .Values.secret }}{{ if lookup "v1" "Secret" "default" .Values.secret }}yes{{ else }}no{{ end }}{{ end }}"
`},
	)
	url := serveChart(t, chart)
	for name, secret := range map[string]string{"no name yet": "", "the Secret exists": "present", "the Secret is missing": "absent"} {
		t.Run(name, func(t *testing.T) {
			rec := doRequest(t, realChainFixtureAt(t, cfg, url, map[string]any{"secret": secret}))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			var all, secrets []types.Resource
			if err := json.Unmarshal(rec.Body.Bytes(), &all); err != nil {
				t.Fatal(err)
			}
			for _, r := range all {
				if r.Resource == "secrets" && (r.Name == "present" || r.Name == "absent") {
					secrets = append(secrets, r)
				}
			}
			if secret == "" {
				if len(all) == 0 || len(secrets) != 0 {
					t.Fatalf("want the ConfigMap and no looked-up Secret, got %+v", all)
				}
				return
			}
			if len(secrets) != 1 || secrets[0].Name != secret || secrets[0].Namespace != "default" {
				t.Fatalf("want exactly default/%s, got %+v", secret, secrets)
			}
			if !slices.Equal(secrets[0].Verbs, []string{"get", "list", "watch"}) {
				t.Errorf("verbs %v, want read-only: the chart only looks", secrets[0].Verbs)
			}
		})
	}
}
