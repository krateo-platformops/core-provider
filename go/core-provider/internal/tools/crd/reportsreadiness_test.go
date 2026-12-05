package crd

import (
	"reflect"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	"github.com/krateo-platformops/plumbing/conditions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// A composition CRD created before krateo.io/reports-readiness existed differs from the generated one
// in nothing but that label. ProjectWrite, the function that computes every CRD write, must call that a
// difference (or a cluster upgraded from an older version never gets the label), and the write must
// change the label and nothing else.
func TestProjectWrite_AMissingReadinessLabelIsAWrittenDifference(t *testing.T) {
	desired := pwCRD("v1-0-0", apiextensionsv1.JSONSchemaProps{Type: "string"})
	generation.StampReportsReadiness(desired)

	live := pwCRD("v1-0-0", apiextensionsv1.JSONSchemaProps{Type: "string"})
	live.Labels = map[string]string{"keep": "me"}
	before := live.DeepCopy()

	// CONTROL: with the label already on live there is nothing to write, so the difference below is
	// the label and not something else ProjectWrite finds.
	same := live.DeepCopy()
	same.Labels[conditions.LabelReportsReadiness] = conditions.LabelReportsReadinessValue
	if _, mutated, err := ProjectWrite(same, desired, nil); err != nil || mutated {
		t.Fatalf("control: a labelled live CRD must be no write, got mutated=%v err=%v", mutated, err)
	}

	out, mutated, err := ProjectWrite(live, desired, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !mutated {
		t.Fatal("a live CRD without the readiness label was reported as no difference")
	}
	if !reflect.DeepEqual(live, before) {
		t.Error("ProjectWrite modified the live object it was given")
	}
	if out.Labels[conditions.LabelReportsReadiness] != conditions.LabelReportsReadinessValue || out.Labels["keep"] != "me" {
		t.Errorf("projected labels = %v", out.Labels)
	}
	delete(out.Labels, conditions.LabelReportsReadiness)
	if !reflect.DeepEqual(out, before) {
		t.Errorf("the write changed something besides the label:\n got  %+v\n want %+v", out, before)
	}
}
