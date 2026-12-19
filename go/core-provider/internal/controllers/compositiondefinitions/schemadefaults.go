package compositiondefinitions

import (
	"fmt"
	"sort"
	"strings"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// maxDefaultDifferencesInMessage bounds the SchemaDefaultsMatchValues message.
const maxDefaultDifferencesInMessage = 10

// generatedFromChart is the CRD for a chart (#686): crdgen's render of its values.schema.json, with
// every default the schema declares replaced by its values.yaml value, and none added
// (crdutils.ApplyValuesDefaults), so a Composition and a `helm install` of the chart agree by
// construction. Every place that generates a CRD for a
// definition goes through here, so the served CRD, the one Create applies and the one Update applies
// cannot disagree about defaults.
//
// The chart's values.yaml also goes to crdgen as ValuesDefaults (#962), so the generated rules are
// evaluated against the CR merged with it, as helm does. It is the one input every generation shares:
// schemaContradiction passes the same, so all callers read one cache entry and cannot disagree.
//
// A values.yaml that exists and cannot be read is an error, not "no values": reading it as empty
// would strip every default from the CRD.
func generatedFromChart(spec chart.SpecSchemaResult, gvk schema.GroupVersionKind) (crdutils.Generated, []crdutils.DefaultDifference, error) {
	if spec.ValuesErr != nil {
		return crdutils.Generated{}, nil, spec.ValuesErr
	}
	g, err := crdutils.GenerateCRDWithValues(spec.Bytes, spec.Values, gvk)
	if err != nil {
		return crdutils.Generated{}, nil, err
	}
	return g, crdutils.ApplyValuesDefaults(g.CRD, spec.Values, spec.Bytes), nil
}

// crdFromChart is generatedFromChart for the callers that need only the CRD.
func crdFromChart(spec chart.SpecSchemaResult, gvk schema.GroupVersionKind) (*apiextensionsv1.CustomResourceDefinition, error) {
	g, _, err := generatedFromChart(spec, gvk)
	if err != nil {
		return nil, err
	}
	return g.CRD, nil
}

// generatedCRDToWrite is the CRD Create and Update write for gvk: crdFromChart with the definition's declared
// status fields injected. Observe measures the write on it (#494, #880), so the size checked is the size sent.
func generatedCRDToWrite(cr *v1alpha1.CompositionDefinition, spec chart.SpecSchemaResult, gvk schema.GroupVersionKind) (*apiextensionsv1.CustomResourceDefinition, error) {
	crd, err := crdFromChart(spec, gvk)
	if err != nil {
		return nil, err
	}
	if crd == nil {
		return nil, fmt.Errorf("crd is nil")
	}
	if err := crdutils.InjectStatusFields(crd, statusFieldsFromSpec(cr)); err != nil {
		return nil, fmt.Errorf("error injecting declared status fields: %w", err)
	}
	return crd, nil
}

// schemaDefaultsCondition says whether the chart's values.schema.json defaults agree with its
// values.yaml, which the generated CRD follows (#686), and returns the same differences as the
// structured status.schemaDefaults (nil when Aligned). Informational: Ready does not read it. The
// differences are sorted once and BOTH the message and the status list are cut from that one slice, so
// they name the same paths in the same order and an unchanged chart produces an unchanged result.
func schemaDefaultsCondition(spec chart.SpecSchemaResult, invalid []crdutils.DefaultDifference) (rtv1.Condition, *v1alpha1.SchemaDefaultsStatus) {
	diffs := append(crdutils.SchemaDefaultDifferences(spec.Bytes, spec.Values), invalid...)
	if len(diffs) == 0 {
		return cdreason.SchemaDefaultsAligned.WithMessage("every default in the chart's values.schema.json equals the value in its values.yaml"), nil
	}
	sort.SliceStable(diffs, func(i, j int) bool { return diffs[i].Path < diffs[j].Path })
	cond := cdreason.SchemaDefaultsDiffer.WithMessage(fmt.Sprintf("%s: %s",
		schemaDefaultsHeader(diffs), crdutils.DescribeDifferences(diffs, maxDefaultDifferencesInMessage)))
	return cond, schemaDefaultsStatus(diffs, maxDefaultDifferencesInMessage)
}

// schemaDefaultsHeader counts diffs per kind and names each non-zero part, joined by "; ". A
// values.yaml value the CRD schema refuses is not a disagreement about a default, so it is not
// counted with them (#776: the old single sentence called it one).
func schemaDefaultsHeader(diffs []crdutils.DefaultDifference) string {
	var differ, withoutKey, invalid int
	for _, d := range diffs {
		switch d.Kind() {
		case crdutils.KindValuesValueInvalid:
			invalid++
		case crdutils.KindSchemaDefaultWithoutValuesKey:
			withoutKey++
		default:
			differ++
		}
	}
	var parts []string
	if differ+withoutKey > 0 {
		parts = append(parts, fmt.Sprintf("%d default(s) in the chart's values.schema.json disagree with its values.yaml; the generated CRD uses values.yaml's, as helm does", differ+withoutKey))
	}
	if invalid > 0 {
		parts = append(parts, fmt.Sprintf("%d values.yaml value(s) are not valid against the CRD schema generated from values.schema.json, so they are not made defaults", invalid))
	}
	return strings.Join(parts, "; ")
}

// schemaDefaultsStatus is the structured form of the first max of diffs (already sorted).
func schemaDefaultsStatus(diffs []crdutils.DefaultDifference, max int) *v1alpha1.SchemaDefaultsStatus {
	listed := diffs
	if len(listed) > max {
		listed = listed[:max]
	}
	st := &v1alpha1.SchemaDefaultsStatus{Differ: make([]v1alpha1.SchemaDefaultDifference, 0, len(listed)), Dropped: len(diffs) - len(listed)}
	for _, d := range listed {
		e := v1alpha1.SchemaDefaultDifference{Path: d.Path}
		switch d.Kind() {
		case crdutils.KindValuesValueInvalid:
			e.Kind = v1alpha1.SchemaDefaultValuesInvalid
		case crdutils.KindSchemaDefaultWithoutValuesKey:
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

// schemaDefaultsOwnedElsewhereCondition is the follower's: it does not generate the CRD.
func schemaDefaultsOwnedElsewhereCondition(ownerNamespace, ownerName string) rtv1.Condition {
	return cdreason.SchemaDefaultsOwnedElsewhere.WithMessage(
		fmt.Sprintf("the CRD is generated by CompositionDefinition %s/%s; see its %s condition", ownerNamespace, ownerName, cdreason.TypeSchemaDefaultsMatchValues))
}
