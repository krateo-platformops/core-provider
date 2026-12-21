package compositiondefinitions

import (
	"context"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/policy"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var nosGVR = schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v1", Resource: "nsqs"}

// #776: a number|string field whose name CEL cannot address is untyped and not policed. That is said
// in the condition's message, naming the path; it is not silent.
func TestNumberOrStringPolicyCondition_NamesTheFieldsItCannotPolice(t *testing.T) {
	t.Attr("okf-feature", "number-or-string-policy")
	const both = `{"type":"object","properties":{
	  "ok":{"anyOf":[{"type":"number"},{"type":"string"}]},
	  "9bad-name":{"anyOf":[{"type":"number"},{"type":"string"}]},
	  "inOneOf":{"oneOf":[{"type":"object","properties":{"u":{"anyOf":[{"type":"number"},{"type":"string"}]}}},{"type":"null"}]},
	  "pat":{"type":"object","patternProperties":{"^x":{"anyOf":[{"type":"number"},{"type":"string"}]}}}}}`
	e := &external{kube: fake.NewClientBuilder().Build()}
	spec, skipped, err := numberOrStringSpec([]byte(both), nosGVR)
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.EnsureNumberOrString(context.Background(), e.kube, spec); err != nil {
		t.Fatal(err)
	}
	cr := &v1alpha1.CompositionDefinition{}
	if needs, err := e.observeNumberOrStringPolicy(context.Background(), cr, []byte(both), nosGVR); err != nil || needs {
		t.Fatalf("needs=%v err=%v", needs, err)
	}
	c := cr.GetCondition(cdreason.TypeNumberOrStringPolicyChecked)
	want := "2 field(s) accept any value because the policy cannot name where they are: spec.inOneOf (inside oneOf), spec.pat (inside patternProperties)"
	if c.Reason != "Checked" || c.Status != "True" || !strings.Contains(c.Message, want) || !strings.Contains(c.Message, "checks 2 number|string field(s)") {
		t.Fatalf("condition = %s/%s %q, want Checked/True naming %q", c.Status, c.Reason, c.Message, want)
	}
	if got := skippedNote(skipped); got != want {
		t.Errorf("skippedNote = %q, want %q", got, want)
	}

	// Nothing policed at all: still Checked, still naming them.
	const onlyBad = `{"type":"object","properties":{"pat":{"type":"object","patternProperties":{"^x":{"anyOf":[{"type":"number"},{"type":"string"}]}}}}}`
	e2 := &external{kube: fake.NewClientBuilder().Build()}
	cr2 := &v1alpha1.CompositionDefinition{}
	if _, err := e2.observeNumberOrStringPolicy(context.Background(), cr2, []byte(onlyBad), nosGVR); err != nil {
		t.Fatal(err)
	}
	c2 := cr2.GetCondition(cdreason.TypeNumberOrStringPolicyChecked)
	if c2.Reason != "Checked" || !strings.Contains(c2.Message, "1 field(s) accept any value because the policy cannot name where they are: spec.pat (inside patternProperties)") {
		t.Fatalf("condition = %s/%s %q", c2.Status, c2.Reason, c2.Message)
	}

	// No skipped field and no path: no condition at all.
	cr3 := &v1alpha1.CompositionDefinition{}
	if _, err := e2.observeNumberOrStringPolicy(context.Background(), cr3, []byte(`{"type":"object","properties":{"n":{"type":"string"}}}`), nosGVR); err != nil {
		t.Fatal(err)
	}
	if r := cr3.GetCondition(cdreason.TypeNumberOrStringPolicyChecked).Reason; r != "" {
		t.Errorf("a definition with no number|string field got the condition %q", r)
	}
}
