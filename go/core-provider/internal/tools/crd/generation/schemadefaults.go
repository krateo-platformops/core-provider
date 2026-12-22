package generation

import (
	"sort"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// SchemaDefaultsReport is every place the chart's values.schema.json and values.yaml disagree about a
// default (#686), plus the values.yaml values the CRD schema refuses (invalid, the second result of
// GeneratedFromChart), sorted by path. It is the ONE computation behind status.schemaDefaults and the
// SchemaDefaultsMatchValues condition message (the controller) and behind the `schemaDefaults` object
// of `crdcheck`: they cut their lists from this slice, so they name the same paths in the same order.
// Empty means the chart's defaults and its values.yaml agree.
func SchemaDefaultsReport(spec chart.SpecSchemaResult, invalid []DefaultDifference) []DefaultDifference {
	diffs := append(SchemaDefaultDifferences(spec.Bytes, spec.Values), invalid...)
	sort.SliceStable(diffs, func(i, j int) bool { return diffs[i].Path < diffs[j].Path })
	return diffs
}

// SchemaDefaultsStatusOf is the structured form of the first max of diffs (already sorted by
// SchemaDefaultsReport): the value of status.schemaDefaults, the rest counted in Dropped. A caller that
// wants the whole list (crdcheck) passes len(diffs).
func SchemaDefaultsStatusOf(diffs []DefaultDifference, max int) *v1alpha1.SchemaDefaultsStatus {
	listed := diffs
	if len(listed) > max {
		listed = listed[:max]
	}
	st := &v1alpha1.SchemaDefaultsStatus{Differ: make([]v1alpha1.SchemaDefaultDifference, 0, len(listed)), Dropped: len(diffs) - len(listed)}
	for _, d := range listed {
		e := v1alpha1.SchemaDefaultDifference{Path: d.Path}
		switch d.Kind() {
		case KindValuesValueInvalid:
			e.Kind = v1alpha1.SchemaDefaultValuesInvalid
		case KindSchemaDefaultWithoutValuesKey:
			e.Kind = v1alpha1.SchemaDefaultWithoutValuesKey
		default:
			e.Kind = v1alpha1.SchemaDefaultValueDiffers
		}
		if d.Schema != "" {
			e.Schema = &apiextensionsv1.JSON{Raw: []byte(d.Schema)}
		}
		if d.Values != "" {
			e.Values = &apiextensionsv1.JSON{Raw: []byte(d.Values)}
		}
		st.Differ = append(st.Differ, e)
	}
	return st
}
