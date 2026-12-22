//go:build envtest

package compositiondefinitions

import (
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
)

// Through the reconciler on a real apiserver (core-provider#971): a definition with a reserved forPath in its
// statusDataTemplate and no CRD yet is refused by Observe, and no CRD is ever written. A control with a valid
// template is created.
func TestEnvtest_InvalidStatusDataTemplateFirstCreateWritesNothing(t *testing.T) {
	t.Attr("okf-feature", "status-projection")
	e := start644(t)
	e.charts.add(t, "badtemplate", "1.0.0", `{"type":"object"}`)
	d := e.define(t, "badtemplate", "badtemplate", func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Spec.StatusDataTemplate = []compositiondefinitionsv1alpha1.StatusFieldMapping{{ForPath: "placement", Expression: "${ .spec }"}}
	})
	var last error
	for i := 0; i < 3; i++ {
		_, last = d.pass()
	}
	if last == nil || !strings.Contains(last.Error(), "invalid statusDataTemplate") {
		t.Errorf("last pass error = %v, want invalid statusDataTemplate", last)
	}
	if got := compositionCRDsOf(t, e.c.cl, "badtemplate"); len(got) != 0 {
		t.Errorf("the CRD was written: %d found", len(got))
	}

	e.charts.add(t, "goodtemplate", "1.0.0", `{"type":"object"}`)
	e.define(t, "goodtemplate", "goodtemplate", func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Spec.StatusDataTemplate = []compositiondefinitionsv1alpha1.StatusFieldMapping{{ForPath: "added", Expression: "${ .spec }"}}
	}).rest(6)
	if got := compositionCRDsOf(t, e.c.cl, "goodtemplate"); len(got) != 1 {
		t.Fatalf("control: %d CRDs, want 1", len(got))
	}
}
