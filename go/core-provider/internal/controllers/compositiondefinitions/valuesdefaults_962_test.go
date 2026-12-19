package compositiondefinitions

// core-provider#962: the chart's values.yaml goes to crdgen as Options.ValuesDefaults, so the generated
// rules are evaluated against the CR merged with values.yaml, as helm does. These tests judge the
// generated CRD with the apiserver's own structural and CEL validators, on the krateo-llm-usage-writer
// shape: an if/then inside a root allOf member whose `then` requires a key values.yaml supplies.

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"testing/fstest"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	chartpkg "github.com/krateo-platformops/core-provider/internal/tools/chart"
	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	celvalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
)

// usageWriterSchema is krateo-llm-usage-writer 0.3.1's shape: when enabled is true, showback is required.
const usageWriterSchema = `{"type":"object",
 "properties":{"enabled":{"type":"boolean"},
  "showback":{"type":"object","properties":{"url":{"type":"string"},"org":{"type":"string"},"audience":{"type":"string"}}}},
 "allOf":[{"if":{"properties":{"enabled":{"const":true}},"required":["enabled"]},"then":{"required":["showback"]}}]}`

const usageWriterValues = "enabled: false\nshowback:\n  url: https://showback.example\n  org: krateo\n  audience: showback\n"

// celJudge validates a spec against a generated CRD's schema with the apiserver's libraries, the way a
// create does (no old object): the OpenAPI schema first, then the CEL rules.
func celJudge962(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition) func(spec map[string]any) field.ErrorList {
	t.Helper()
	v1 := crd.Spec.Versions[0].Schema
	internal := &apiextensions.CustomResourceValidation{}
	if err := apiextensionsv1.Convert_v1_CustomResourceValidation_To_apiextensions_CustomResourceValidation(v1, internal, nil); err != nil {
		t.Fatal(err)
	}
	structural, err := structuralschema.NewStructural(internal.OpenAPIV3Schema)
	if err != nil {
		t.Fatal(err)
	}
	if errs := structuralschema.ValidateStructural(nil, structural); len(errs) > 0 {
		t.Fatalf("the generated schema is not structural: %v", errs.ToAggregate())
	}
	sv, _, err := apiservervalidation.NewSchemaValidator(internal.OpenAPIV3Schema)
	if err != nil {
		t.Fatal(err)
	}
	cel := celvalidation.NewValidator(structural, true, celconfig.PerCallLimit)
	return func(spec map[string]any) field.ErrorList {
		obj := map[string]any{"apiVersion": "x/v1", "kind": "K", "metadata": map[string]any{"name": "a"}, "spec": spec}
		errs := apiservervalidation.ValidateCustomResource(nil, obj, sv)
		if len(errs) > 0 {
			return errs
		}
		celErrs, _ := cel.Validate(context.Background(), nil, structural, obj, nil, celconfig.RuntimeCELCostBudget)
		return celErrs
	}
}

func gvk962(kind string) schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v0-3-1", Kind: kind}
}

// A chart whose values.yaml supplies showback: {enabled: true} is a Composition helm renders, so the CRD
// accepts it. Fails without the wiring: the rule is generated on the raw CR and refuses it at spec.
func TestValuesDefaults_962_CRDAcceptsWhatValuesYamlSupplies(t *testing.T) {
	spec := chartWith(t, usageWriterSchema, usageWriterValues)
	g, _, err := generatedFromChart(spec, gvk962("UsageA"))
	if err != nil {
		t.Fatal(err)
	}
	judge := celJudge962(t, g.CRD)
	if errs := judge(map[string]any{"enabled": true}); len(errs) != 0 {
		t.Fatalf("{enabled: true} is refused although values.yaml supplies showback: %v", errs)
	}
	if errs := judge(map[string]any{}); len(errs) != 0 {
		t.Fatalf("{} is refused: %v", errs)
	}

	// CONTROLS. The same schema generated WITHOUT values refuses {enabled: true}, so the judge fires
	// on this input and the acceptance above is the values, not a judge that accepts everything.
	raw, err := crdutils.GenerateCRD([]byte(usageWriterSchema), gvk962("UsageRaw"))
	if err != nil {
		t.Fatal(err)
	}
	if errs := celJudge962(t, raw)(map[string]any{"enabled": true}); len(errs) == 0 {
		t.Fatal("control: the CRD generated without values accepts {enabled: true}, so this test cannot tell the wiring from its absence")
	}
	// A chart whose values.yaml does NOT supply showback still refuses it: the rule is dropped for the
	// key values.yaml supplies, not for every chart.
	other := chartWith(t, usageWriterSchema, "enabled: false\nunrelated: 1\n")
	og, _, err := generatedFromChart(other, gvk962("UsageOther"))
	if err != nil {
		t.Fatal(err)
	}
	if errs := celJudge962(t, og.CRD)(map[string]any{"enabled": true}); len(errs) == 0 {
		t.Fatal("control: a chart whose values.yaml has no showback accepted {enabled: true}; the requirement was dropped without values supplying it")
	}
	// And the rule still enforces where nothing supplies the key: enabled with showback given is fine,
	// and a wrongly typed showback is refused by the schema.
	if errs := judge(map[string]any{"enabled": true, "showback": "oops"}); len(errs) == 0 {
		t.Fatal("control: a string showback was accepted")
	}
}

// nil values is the old behaviour, byte for byte: the same chart through generatedFromChart with
// Values nil equals the generation from the schema alone.
func TestValuesDefaults_962_NilValuesIsTheOldOutput(t *testing.T) {
	withValues := chartWith(t, usageWriterSchema, usageWriterValues)
	noValues := chartWith(t, usageWriterSchema, "")
	if noValues.Values != nil {
		t.Fatalf("fixture: a chart without values.yaml has Values %v, want nil", noValues.Values)
	}
	gvk := gvk962("UsageNil")
	new0, _, err := generatedFromChart(noValues, gvk)
	if err != nil {
		t.Fatal(err)
	}
	old, err := crdutils.GenerateCRD([]byte(usageWriterSchema), gvk)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(new0.CRD.Spec, old.Spec) {
		t.Fatalf("nil values changed the generated CRD:\n%s\nvs\n%s", mustJSON962(t, new0.CRD.Spec), mustJSON962(t, old.Spec))
	}
	// The same generation WITH values differs, and it is generated AFTER the nil one in this process,
	// so a cache keyed without the values would hand back the nil CRD here.
	with, _, err := generatedFromChart(withValues, gvk)
	if err != nil {
		t.Fatal(err)
	}
	if reflect.DeepEqual(with.CRD.Spec, old.Spec) {
		t.Fatal("control: values.yaml changed nothing, so the nil case proves nothing")
	}
}

// Observe, Create and Update agree: Observe compares generatedFromChart, Create and Update write
// generatedCRDToWrite (crdFromChart plus the declared status fields), and schemaContradiction runs the
// generation first on every pass. All four must read the same CRD for a chart with values, or a
// definition would flap between the served schema and the one written.
func TestValuesDefaults_962_ObserveAndUpdateGenerateTheSameCRD(t *testing.T) {
	spec := chartWith(t, usageWriterSchema, usageWriterValues)
	gvk := gvk962("UsageSame")

	// schemaContradiction is the first generation on a pass; it must populate the entry the others read.
	cr := &v1alpha1.CompositionDefinition{}
	if _, _, stop := schemaContradiction(cr, spec, gvk); stop {
		t.Fatal("schemaContradiction stopped a chart with no contradiction")
	}
	observe, _, err := generatedFromChart(spec, gvk)
	if err != nil {
		t.Fatal(err)
	}
	if observe.Fresh {
		t.Fatal("Observe's generation was not a cache hit after schemaContradiction's: the two generate from different inputs")
	}
	update, err := crdFromChart(spec, gvk)
	if err != nil {
		t.Fatal(err)
	}
	write, err := generatedCRDToWrite(cr, spec, gvk)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(observe.CRD.Spec, update.Spec) {
		t.Fatalf("Observe and Update generate different CRDs:\n%s\nvs\n%s", mustJSON962(t, observe.CRD.Spec), mustJSON962(t, update.Spec))
	}
	if !reflect.DeepEqual(observe.CRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"], write.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]) {
		t.Fatal("Observe and the CRD Create/Update write differ at spec")
	}
	// The shared output is the values-aware one (not two equal raw CRDs).
	if errs := celJudge962(t, write)(map[string]any{"enabled": true}); len(errs) != 0 {
		t.Fatalf("the CRD Create/Update write refuses {enabled: true}: %v", errs)
	}
	// A values.yaml that cannot be read still generates nothing from the pair.
	bad := spec
	bad.ValuesErr = errBadValues962
	if _, _, err := generatedFromChart(bad, gvk); err == nil {
		t.Fatal("generatedFromChart generated from a chart whose values.yaml could not be read")
	}
}

var errBadValues962 = errors.New("values.yaml cannot be read")

// An inferred schema (no values.schema.json) gets the values as well. Inference writes defaults and
// types, no if/then or required, so crdgen has no generated rule to evaluate: the output is the same
// with and without values, and the values reach crdgen all the same.
func TestValuesDefaults_962_InferredSchemaIsUnchanged(t *testing.T) {
	spec, err := chartpkg.SpecSchema(inferredFS962(), "c", true)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Source != chartpkg.SchemaInferred || spec.Values == nil {
		t.Fatalf("fixture: source %v values %v, want an inferred schema with values", spec.Source, spec.Values)
	}
	gvk := gvk962("Inferred")
	// Compared at the crdgen call: generatedFromChart's later #686 step replaces defaults from values
	// and would differ for a nil Values for a reason that is not #962.
	with, err := crdutils.GenerateCRDWithValues(spec.Bytes, spec.Values, gvk)
	if err != nil {
		t.Fatal(err)
	}
	without, err := crdutils.GenerateCRDWithValues(spec.Bytes, nil, gvk)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := mustJSON962(t, with.CRD.Spec), mustJSON962(t, without.CRD.Spec); a != b {
		t.Fatalf("values changed the CRD generated from an inferred schema:\n%s\nvs\n%s", a, b)
	}
}

func inferredFS962() fstest.MapFS {
	return fstest.MapFS{
		"c/Chart.yaml":  {Data: []byte("apiVersion: v2\nname: c\nversion: 0.1.0\n")},
		"c/values.yaml": {Data: []byte("enabled: true\nshowback:\n  url: https://x\n  org: o\nreplicas: 2\n")},
	}
}

func mustJSON962(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
