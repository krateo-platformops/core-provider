package generation

import (
	"fmt"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GeneratedFromChart is the CRD for a chart (#686): crdgen's render of its values.schema.json, with
// every default the schema declares replaced by its values.yaml value, and none added
// (ApplyValuesDefaults), so a Composition and a `helm install` of the chart agree by construction.
//
// It is the ONE function that goes from a read chart to a generated CRD. The CompositionDefinition
// controller calls it at every site that generates a CRD for a definition, and so does the offline
// `crdcheck` subcommand: what crdcheck judges is what the controller writes, not a copy of it.
//
// The chart's values.yaml also goes to crdgen as ValuesDefaults (#962), so the generated rules are
// evaluated against the CR merged with it, as helm does. crdgen validates its output with the
// apiserver's own CRD validation (CEL cost estimate included) before returning it, so an error here is
// what the apiserver would refuse.
//
// A values.yaml that exists and cannot be read is an error, not "no values": reading it as empty
// would strip every default from the CRD.
func GeneratedFromChart(spec chart.SpecSchemaResult, gvk schema.GroupVersionKind) (Generated, []DefaultDifference, error) {
	if spec.ValuesErr != nil {
		return Generated{}, nil, spec.ValuesErr
	}
	g, err := GenerateCRDWithValues(spec.Bytes, spec.Values, gvk)
	if err != nil {
		return Generated{}, nil, err
	}
	return g, ApplyValuesDefaults(g.CRD, spec.Values, spec.Bytes), nil
}

// StatusFieldsFromSpec maps a CompositionDefinition's statusDataTemplate declarations to this package's
// decoupled StatusField list (used to validate and to inject the declared properties into the generated
// CRD's status schema). The controller and `crdcheck` both read the definition through it.
func StatusFieldsFromSpec(cr *v1alpha1.CompositionDefinition) []StatusField {
	fields := make([]StatusField, 0, len(cr.Spec.StatusDataTemplate))
	for i := range cr.Spec.StatusDataTemplate {
		m := &cr.Spec.StatusDataTemplate[i]
		fields = append(fields, StatusField{
			ForPath:               m.ForPath,
			Expression:            m.Expression,
			Type:                  m.Type,
			Schema:                m.Schema,
			PreserveUnknownFields: m.PreserveUnknownFields,
		})
	}
	return fields
}

// ApplyDeclaredStatusFields validates the definition's declared status fields and injects them into crd's
// status schema. It is the one place the controller (Observe, Create, Update) and `crdcheck --definition`
// add a definition's statusDataTemplate to a generated CRD, so the CRD each judges has the same status.
func ApplyDeclaredStatusFields(crd *apiextensionsv1.CustomResourceDefinition, fields []StatusField) error {
	if err := ValidateStatusFields(fields); err != nil {
		return fmt.Errorf("invalid statusDataTemplate: %w", err)
	}
	if err := InjectStatusFields(crd, fields); err != nil {
		return fmt.Errorf("error injecting declared status fields: %w", err)
	}
	return nil
}
