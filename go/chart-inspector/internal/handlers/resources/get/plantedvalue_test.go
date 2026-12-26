package resources

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/krateo-platformops/chart-inspector/internal/handlers"
	"k8s.io/client-go/rest"
)

// Values nobody may find again in an answer or in this service's log.
const (
	planted      = "PLANTED-value-7Q"
	plantedField = "PLANTED-key-7Q"
	plantedAddr  = "//user:PLANTED-login-7Q@example.test/x" // no scheme, so not a URI
)

// ask renders chartURL with spec and returns the answer's status together with everything this service
// said: the answer's body and its log, debug lines included.
func ask(t *testing.T, cfg *rest.Config, chartURL string, spec map[string]any, listFile string) (statusBody, string) {
	t.Helper()
	var log bytes.Buffer
	h := realChainFixtureOpts(t, cfg, chartURL, spec, func(o *handlers.HandlerOptions) {
		o.Log = slog.New(slog.NewJSONHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
		o.CheckedChartsFile = listFile
	})
	rec := doRequest(t, h)
	if log.Len() == 0 {
		t.Fatal("VACUOUS: nothing was logged, so the log says nothing about the planted value")
	}
	return decodeStatus(t, rec), rec.Body.String() + "\n" + log.String()
}

func requireNothingPlanted(t *testing.T, said string) {
	t.Helper()
	for _, l := range strings.Split(said, "\n") {
		if strings.Contains(l, "PLANTED") {
			t.Errorf("a typed value is repeated: %.400s", l)
		}
	}
}

// A refusal by values.schema.json has the text of this service.
// A chart on the list is no exception: the list is about the sentences its author wrote.
func TestASchemaRefusalRepeatsNoValue(t *testing.T) {
	const d7 = `"$schema":"http://json-schema.org/draft-07/schema#",`
	for name, tc := range map[string]struct {
		rule, draft string
		value       any
	}{
		"pattern":           {`{"type":"string","pattern":"^[a-z]+$"}`, d7, planted},
		"format email":      {`{"type":"string","format":"email"}`, d7, planted},
		"format uri":        {`{"type":"string","format":"uri"}`, d7, plantedAddr},
		"pattern, login":    {`{"type":"string","pattern":"^[a-z]+$"}`, d7, plantedAddr},
		"pattern in a list": {`{"type":"array","items":{"type":"string","pattern":"^[a-z]+$"}}`, d7, []any{"ok", planted}},
		"pattern in anyOf":  {`{"anyOf":[{"type":"string","pattern":"^[a-z]+$"},{"type":"integer"}]}`, d7, planted},
		"enum":              {`{"enum":["a","b"]}`, d7, planted},
		"const":             {`{"const":"a"}`, d7, planted},
		"unknown key":       {`{"type":"object","additionalProperties":false}`, d7, map[string]any{plantedField: "x"}},
		"propertyNames":     {`{"type":"object","propertyNames":{"pattern":"^[a-z]+$"}}`, d7, map[string]any{plantedField: "x"}},
		"a value's path":    {`{"type":"object","additionalProperties":{"type":"integer"}}`, d7, map[string]any{plantedField: "x"}},
		"pattern, 2020-12":  {`{"type":"string","pattern":"^[a-z]+$"}`, `"$schema":"https://json-schema.org/draft/2020-12/schema",`, planted},
	} {
		schema := fmt.Sprintf(`{%s"type":"object","properties":{"v":%s}}`, tc.draft, tc.rule)
		root := chartArchive(t, chartFile{"top/Chart.yaml", chartYAML("top")}, chartFile{"top/values.schema.json", schema}, chartFile{"top/templates/cm.yaml", configMapTemplate})
		sub := chartArchive(t, chartFile{"top/Chart.yaml", chartYAML("top")}, chartFile{"top/templates/cm.yaml", configMapTemplate},
			chartFile{"top/charts/sub/Chart.yaml", chartYAML("sub")}, chartFile{"top/charts/sub/values.schema.json", schema}, chartFile{"top/charts/sub/templates/cm.yaml", configMapTemplate})
		for where, c := range map[string]struct {
			archive []byte
			spec    map[string]any
		}{
			"the chart's own schema": {root, map[string]any{"v": tc.value}},
			"a subchart's schema":    {sub, map[string]any{"sub": map[string]any{"v": tc.value}}},
		} {
			t.Run(name+", "+where, func(t *testing.T) {
				b, said := ask(t, &rest.Config{Host: "https://127.0.0.1:1"}, serveChart(t, c.archive), c.spec, "")
				if b.Reason != string(ReasonValuesSchemaViolation) {
					t.Fatalf("premise: the schema did not refuse the value: %+v", b)
				}
				requireNothingPlanted(t, said)
			})
		}
	}
}

// The password in the address of a chart that cannot be fetched.
func TestAChartAddressIsNotRepeated(t *testing.T) {
	url := strings.Replace(refusedURL724(t), "://", "://user:"+planted+"@", 1) + "/chart.tgz?token=" + planted
	b, said := ask(t, &rest.Config{Host: "https://127.0.0.1:1"}, url, map[string]any{}, "")
	if b.Code != http.StatusInternalServerError {
		t.Fatalf("premise: %+v", b)
	}
	requireNothingPlanted(t, said)
}

func listFile(t *testing.T, lines string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "list")
	if err := os.WriteFile(p, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
