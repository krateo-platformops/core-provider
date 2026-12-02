package compositiondefinitions

import (
	"strings"
	"testing"

	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
)

// #776: the header counts per kind. A values.yaml value the CRD schema refuses is not "a default in
// values.schema.json that disagrees with values.yaml"; the old single sentence called it one.
func TestSchemaDefaultsHeader_PerKind(t *testing.T) {
	differs := crdutils.DefaultDifference{Path: "a", Schema: "1", Values: "2"}
	noKey := crdutils.DefaultDifference{Path: "b", Schema: "1"}
	invalid := crdutils.DefaultDifference{Path: "c", Values: "0.8", Invalid: true, SchemaType: "string"}

	const disagree = "default(s) in the chart's values.schema.json disagree with its values.yaml; the generated CRD uses values.yaml's, as helm does"
	const notValid = "values.yaml value(s) are not valid against the CRD schema generated from values.schema.json, so they are not made defaults"

	cases := []struct {
		name string
		in   []crdutils.DefaultDifference
		want string
	}{
		{"differs and no-key share the first sentence", []crdutils.DefaultDifference{differs, noKey}, "2 " + disagree},
		{"invalid only: no mention of disagreeing defaults", []crdutils.DefaultDifference{invalid, invalid}, "2 " + notValid},
		{"both parts, joined by '; '", []crdutils.DefaultDifference{differs, invalid}, "1 " + disagree + "; 1 " + notValid},
	}
	for _, c := range cases {
		if got := schemaDefaultsHeader(c.in); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
	if got := schemaDefaultsHeader([]crdutils.DefaultDifference{invalid}); strings.Contains(got, "disagree") {
		t.Errorf("an invalid-only header must not say the defaults disagree: %s", got)
	}
}

// End to end through the condition: a values.yaml value the schema refuses names valuesValueInvalid's
// sentence, the generated type and a bounded value; krateo-observability's numbers on a number|string
// field are no longer in the list at all.
func TestSchemaDefaultsCondition_InvalidEntryMessage(t *testing.T) {
	spec := chartWith(t, `{"type":"object","properties":{"replicas":{"type":"integer"}}}`, "replicas: "+strings.Repeat("x", 200)+"\n")
	_, invalid, err := generatedFromChart(spec, novaGVK)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := schemaDefaultsCondition(spec, invalid)
	if strings.Contains(c.Message, "disagree") {
		t.Errorf("message calls an invalid value a disagreeing default: %s", c.Message)
	}
	for _, want := range []string{"1 values.yaml value(s) are not valid against the CRD schema generated from values.schema.json", "whose generated type is integer", "bytes)"} {
		if !strings.Contains(c.Message, want) {
			t.Errorf("message %q does not contain %q", c.Message, want)
		}
	}
	if len(c.Message) > 450 {
		t.Errorf("the 200-byte value was not truncated (%d bytes): %s", len(c.Message), c.Message)
	}
}

func TestSchemaDefaultsCondition_NumberOrStringNumbersAreAligned(t *testing.T) {
	spec := chartWith(t, `{"type":"object","properties":{"threshold":{"anyOf":[{"type":"number"},{"type":"string"}],"default":0.8}}}`, "threshold: 0.8\n")
	_, invalid, err := generatedFromChart(spec, novaGVK)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := schemaDefaultsCondition(spec, invalid)
	if c.Reason != "Aligned" {
		t.Fatalf("a number on a number|string field must not differ: %s/%s", c.Reason, c.Message)
	}
}
