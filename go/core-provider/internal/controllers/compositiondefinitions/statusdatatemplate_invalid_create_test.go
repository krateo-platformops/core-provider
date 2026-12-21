package compositiondefinitions

// Controller behaviour change pinned (core-provider#971): generatedCRDToWrite, the CRD Observe measures for a
// first create and for a served-version add BEFORE its own statusDataTemplate check, now validates the
// declared status fields before injecting them. Before, a template with a reserved forPath was injected
// unvalidated, Observe answered ResourceExists=false and Create wrote the CRD with it; now Observe errors
// and nothing is written.

import (
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
)

func TestGeneratedCRDToWrite_InvalidStatusDataTemplateIsRefusedBeforeAnyWrite(t *testing.T) {
	spec := chartWith(t, `{"type":"object","properties":{"a":{"type":"string","maxLength":8}}}`, "")
	gvk := gvk962("InvalidTemplate")
	for name, tc := range map[string]struct {
		field v1alpha1.StatusFieldMapping
		want  string
	}{
		"reserved forPath": {v1alpha1.StatusFieldMapping{ForPath: "placement", Expression: "${ .spec }"}, "reserved baseline status field"},
		"empty expression": {v1alpha1.StatusFieldMapping{ForPath: "added"}, "expression is required"},
		"bad jq":           {v1alpha1.StatusFieldMapping{ForPath: "added", Expression: "${ .spec | | }"}, "invalid jq expression"},
	} {
		t.Run(name, func(t *testing.T) {
			cd := &v1alpha1.CompositionDefinition{}
			cd.Spec.StatusDataTemplate = []v1alpha1.StatusFieldMapping{tc.field}
			crd, err := generatedCRDToWrite(cd, spec, gvk)
			if err == nil || !strings.Contains(err.Error(), "invalid statusDataTemplate") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want invalid statusDataTemplate / %q", err, tc.want)
			}
			if crd != nil {
				t.Errorf("a CRD was returned with the invalid template")
			}
		})
	}
	// Control: a valid template still produces the CRD with its field.
	cd := &v1alpha1.CompositionDefinition{}
	cd.Spec.StatusDataTemplate = []v1alpha1.StatusFieldMapping{{ForPath: "added", Expression: "${ .spec }"}}
	crd, err := generatedCRDToWrite(cd, spec, gvk)
	if err != nil || crd == nil {
		t.Fatalf("valid template: %v", err)
	}
	if _, ok := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["added"]; !ok {
		t.Errorf("the declared field is not in the status schema")
	}
}
