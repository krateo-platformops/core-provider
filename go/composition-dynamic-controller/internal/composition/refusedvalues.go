package composition

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/chartinspector"
)

const (
	refusedValuesField = "refusedValues"
	maxRefusedValues   = 20
)

// setRefusedValues writes status.refusedValues (#1085): the fields that the chart's schema refused, for a page that marks
// them in a form. It goes with ChartRenderable=False/ValuesSchemaViolation, and is removed for every other err. It is
// also absent when no field can be named: an empty list would read as "nothing refused".
func setRefusedValues(mg *unstructured.Unstructured, err error) {
	var refused []chartinspector.RefusedValue
	if se, ok := chartinspector.AsStatusError(err); ok {
		refused = se.RefusedValues()
	}
	if len(refused) == 0 {
		unstructured.RemoveNestedField(mg.Object, "status", refusedValuesField)
		return
	}
	fields := make([]any, 0, maxRefusedValues)
	for _, f := range refused[:min(len(refused), maxRefusedValues)] {
		fields = append(fields, map[string]any{"path": f.Path, "fault": f.Fault})
	}
	_ = unstructured.SetNestedMap(mg.Object, map[string]any{"total": int64(len(refused)), "fields": fields}, "status", refusedValuesField)
}

func hasRefusedValues(mg *unstructured.Unstructured) bool {
	_, found, _ := unstructured.NestedFieldNoCopy(mg.Object, "status", refusedValuesField)
	return found
}
