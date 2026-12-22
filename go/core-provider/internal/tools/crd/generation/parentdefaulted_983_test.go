package generation

import (
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/plumbing/crdgen"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func parentDefaultedPaths(ws []crdgen.Warning) []string {
	var out []string
	for _, w := range ws {
		if w.Kind == crdgen.KindParentDefaulted {
			out = append(out, w.Path)
		}
	}
	return out
}

// #983: crdgen stamps `default: {}` and warns ParentDefaulted before the values.yaml rule runs, and the rule
// removes the stamp from every object whose nested defaults it removes. GeneratedFromChart, the one
// function the controller and crdcheck both call, keeps the warning only for an object that still has the
// default in the final CRD, and never changes what crdgen's cache holds.
func TestGeneratedFromChart_ParentDefaultedOnlyForSurvivingDefaults(t *testing.T) {
	t.Attr("okf-feature", "schema-defaults-from-values")
	const sch = `{"type":"object","properties":{
 "parentAbsent":{"type":"object","properties":{"ex":{"type":"string","default":"schema"}}},
 "parentPresent":{"type":"object","properties":{"why":{"type":"string","default":"schema"}}}}}`
	gvk := schema.GroupVersionKind{Group: "test.krateo.io", Version: "v1", Kind: "Parent983"}
	spec := chart.SpecSchemaResult{Bytes: []byte(sch), Values: decodeValues(t, `{"parentPresent":{"why":"fromvalues"}}`)}

	// What crdgen reports: both objects.
	raw, err := GenerateCRDWithValues(spec.Bytes, spec.Values, gvk)
	if err != nil {
		t.Fatal(err)
	}
	if got := parentDefaultedPaths(raw.Warnings); len(got) != 2 {
		t.Fatalf("premise: crdgen reports %v, want both objects", got)
	}

	for i := 0; i < 2; i++ { // twice: the second call reads the cache
		g, _, err := GeneratedFromChart(spec, gvk)
		if err != nil {
			t.Fatal(err)
		}
		if got := parentDefaultedPaths(g.Warnings); len(got) != 1 || got[0] != "spec.parentPresent" {
			t.Errorf("call %d: ParentDefaulted = %v, want only spec.parentPresent", i, got)
		}
		props := g.CRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties
		if props["parentAbsent"].Default != nil || props["parentPresent"].Default == nil {
			t.Errorf("premise: final defaults absent=%v present=%v", props["parentAbsent"].Default, props["parentPresent"].Default)
		}
	}
	again, err := GenerateCRDWithValues(spec.Bytes, spec.Values, gvk)
	if err != nil {
		t.Fatal(err)
	}
	if got := parentDefaultedPaths(again.Warnings); len(got) != 2 {
		t.Errorf("the generation cache's warnings were changed: %v", got)
	}
}
