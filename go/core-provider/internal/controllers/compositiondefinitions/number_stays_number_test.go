package compositiondefinitions

import "testing"

// acmp's chart on the demo cluster: a values.schema.json number with a draft-6 exclusiveMinimum and a
// default, and the same default in values.yaml.
const (
	numberChartSchema = `{"type":"object","properties":{"credits":{"type":"object","properties":{
  "trialUsd":{"type":"number","exclusiveMinimum":0,"default":7.5},
  "standardMonthlyUsd":{"type":"number","exclusiveMinimum":0,"default":40}}}}}`
	numberChartValues = "credits:\n  trialUsd: 7.5\n  standardMonthlyUsd: 40\n"
)

// SchemaDefaultsMatchValues reads True (reason Aligned) for acmp's chart. With the number->string
// rewrite the generated CRD dropped both defaults, so the condition read False.
func TestSchemaDefaultsCondition_NumberDefaultsAreAligned(t *testing.T) {
	spec := chartWith(t, numberChartSchema, numberChartValues)
	g, invalid, err := generatedFromChart(spec, novaGVK)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := schemaDefaultsCondition(spec, invalid)
	if c.Reason != "Aligned" {
		t.Fatalf("acmp's number defaults must align: %s/%s", c.Reason, c.Message)
	}
	credits := g.CRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["credits"]
	for name, want := range map[string]string{"trialUsd": "7.5", "standardMonthlyUsd": "40"} {
		n := credits.Properties[name]
		if n.Type != "number" || n.Default == nil || string(n.Default.Raw) != want {
			t.Errorf("%s: want type number with default %s, got type %q default %v", name, want, n.Type, n.Default)
		}
	}
}
