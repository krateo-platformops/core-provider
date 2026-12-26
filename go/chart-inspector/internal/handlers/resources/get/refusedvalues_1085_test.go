package resources

import (
	"errors"
	"reflect"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/http/response"
	"k8s.io/client-go/rest"
)

// The answer names the refused fields, by a real render, and not the key that this service sets itself.
func TestASchemaRefusalNamesItsFields(t *testing.T) {
	chart := func(schema string) string {
		return serveChart(t, chartArchive(t, chartFile{"top/Chart.yaml", chartYAML("top")}, chartFile{"top/values.schema.json", schema}, chartFile{"top/templates/cm.yaml", configMapTemplate}))
	}
	const props = `"properties":{"size":{"type":"integer"},"name":{"type":"string"}}`
	for name, tc := range map[string]struct {
		schema string
		spec   map[string]any
		want   *response.StatusDetails
	}{
		"two faults": {`{"type":"object",` + props + `}`, map[string]any{"size": "big", "name": int64(1)},
			&response.StatusDetails{Causes: []response.StatusCause{{Type: "wrongType", Field: "/name"}, {Type: "wrongType", Field: "/size"}}}},
		"only the global of this service": {`{"type":"object","additionalProperties":false,` + props + `}`, map[string]any{"size": int64(1)}, nil},
		"a key and the global": {`{"type":"object","additionalProperties":false,` + props + `}`, map[string]any{"other": int64(1)},
			&response.StatusDetails{Causes: []response.StatusCause{{Type: "notAllowed", Field: ""}}}},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := ask(t, &rest.Config{Host: "https://127.0.0.1:1"}, chart(tc.schema), tc.spec, "")
			if b.Reason != string(ReasonValuesSchemaViolation) || !reflect.DeepEqual(b.Details, tc.want) {
				t.Errorf("got %+v %+v, want %+v", b, b.Details, tc.want)
			}
		})
	}
}

func TestRefusedValuesLeavesGlobalOut(t *testing.T) {
	err := &helmconfig.ValuesSchemaError{Err: helmconfig.ErrValuesSchema, Total: 3, Fields: []helmconfig.RefusedField{
		{Path: "/db/global/x", Fault: helmconfig.RefusedWrongType}, {Path: "/global", Fault: helmconfig.RefusedNotAllowed}, {Path: "/globals", Fault: helmconfig.RefusedMissing}}}
	if d := refusedValues(err); d == nil || len(d.Causes) != 1 || d.Causes[0].Field != "/globals" {
		t.Errorf("%+v", d)
	}
	if d := refusedValues(errors.New("x")); d != nil {
		t.Errorf("another error: %+v", d)
	}
}
