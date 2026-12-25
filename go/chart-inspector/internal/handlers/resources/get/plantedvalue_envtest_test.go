//go:build envtest

package resources

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/krateo-platformops/chart-inspector/internal/envtestreap"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// What a chart's templates say when they refuse values, through the real chain against a real apiserver
// (helm renders only when it can reach one).
func TestEnvtest_ATemplateRefusalRepeatsNoValue(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })

	const where = ", in top/templates/cm.yaml:1; its own text is not shown here"
	for _, tc := range []struct {
		name, template string
		value          any
		listed         bool
		want           string // of the message; its start
	}{
		{"fail that prints the value", `{{ fail (printf "%s is not a size" .Values.v) }}`, planted, false, "The blueprint refused these values" + where},
		{"fixed sentence, not listed", `{{ fail "choose a size" }}`, planted, false, "The blueprint refused these values" + where},
		{"fixed sentence, listed", `{{ fail "choose a size" }}`, planted, true, "The blueprint refused these values: choose a size (top/templates/cm.yaml:1)"},
		{"required, listed", `{{ required "a size is needed" .Values.none }}`, planted, true, "The blueprint refused these values: a size is needed (top/templates/cm.yaml:1)"},
		{"listed, a value with helm's marker", `{{ fail "choose a size" }}`, "HELM_ERR_START " + planted + " HELM_ERR_END", true, "The blueprint refused these values" + where},
		// The errors of helm's own functions quote what they were given; the list does not open them.
		{"a parser, listed", `{{ (mustFromJson .Values.v).x }}`, planted, true, "The blueprint refused these values; "},
		{"tpl cannot parse, listed", `{{ tpl .Values.v . }}`, "{{ " + planted, true, "The blueprint refused these values; "},
		{"wrong type, listed", `{{ index .Values.v "x" }}`, planted, true, "The blueprint refused these values; "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := serveChart(t, chartArchive(t, chartFile{"top/Chart.yaml", chartYAML("top")}, chartFile{"top/templates/cm.yaml", tc.template + "\n"}))
			restore := chartAddressForTest
			t.Cleanup(func() { chartAddressForTest = restore })
			list := ""
			if tc.listed {
				// The list holds OCI addresses and the test's chart comes from a plain web server.
				chartAddressForTest = "oci://example.test/charts/top"
				list = listFile(t, chartAddressForTest+" >=0.1.0 <=0.1.0\n")
			}
			b, said := ask(t, cfg, url, map[string]any{"v": tc.value}, list)
			if b.Code != http.StatusBadRequest || b.Reason != string(ReasonTemplateRefused) {
				t.Fatalf("premise: the template did not refuse the value: %+v", b)
			}
			if !strings.HasPrefix(b.Message, tc.want) {
				t.Errorf("message = %q, want it to start with %q", b.Message, tc.want)
			}
			requireNothingPlanted(t, said)
		})
	}
}
