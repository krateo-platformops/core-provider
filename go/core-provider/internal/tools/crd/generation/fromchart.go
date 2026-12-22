package generation

import (
	"fmt"
	"strings"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/plumbing/crdgen"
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
	invalid := ApplyValuesDefaults(g.CRD, spec.Values, spec.Bytes)
	g.Warnings = withoutStaleParentDefaulted(g.Warnings, g.CRD)
	return g, invalid, nil
}

// withoutStaleParentDefaulted drops the ParentDefaulted warnings that are no longer true. crdgen reports
// "given default {} so its nested defaults apply when it is omitted" while it renders, before the
// values.yaml rule (ApplyValuesDefaults) runs, and that rule removes the `default: {}` of every object
// whose nested defaults it removes (#983). A warning stays only for an object that still has
// `default: {}` in the FINAL CRD. Every other kind is kept as crdgen reported it. It returns a new
// slice: warnings may be shared with the generation cache.
func withoutStaleParentDefaulted(warnings []crdgen.Warning, crd *apiextensionsv1.CustomResourceDefinition) []crdgen.Warning {
	final := map[string]bool{}
	for i := range crd.Spec.Versions {
		v := &crd.Spec.Versions[i]
		if v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
			continue
		}
		if spec, ok := v.Schema.OpenAPIV3Schema.Properties["spec"]; ok {
			collectDefaultedObjects(&spec, "spec", final)
		}
	}
	out := make([]crdgen.Warning, 0, len(warnings))
	for _, w := range warnings {
		if w.Kind == crdgen.KindParentDefaulted && !final[w.Path] {
			continue
		}
		out = append(out, w)
	}
	return out
}

// collectDefaultedObjects records the path (crdgen's spelling: ".name", "[*]" for items) of every object
// schema under n that has a `default: {}`.
func collectDefaultedObjects(n *apiextensionsv1.JSONSchemaProps, path string, out map[string]bool) {
	if n == nil {
		return
	}
	if n.Default != nil && strings.TrimSpace(string(n.Default.Raw)) == "{}" {
		out[path] = true
	}
	for name, p := range n.Properties {
		p := p
		collectDefaultedObjects(&p, path+"."+name, out)
	}
	if n.Items != nil {
		collectDefaultedObjects(n.Items.Schema, path+"[*]", out)
	}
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
