package composition

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
)

// #851 (owner decision, 2026-12-06): Ready=Unknown/ChildrenForbidden is class FAILED. The status
// stays Unknown and the literal is unchanged. Three facts: stampReady still writes Unknown, the
// published class of the row is failed, and a parent reading a child at it reads childFailed (the
// outcome Unavailable gives), while the sibling ZeroEvidence still reads unevaluated.
func TestChildrenForbiddenReadsFailed(t *testing.T) {
	mg := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "composition.krateo.io/v0-1-0", "kind": "Portal",
		"metadata": map[string]any{"name": "p", "namespace": "ns"},
	}}
	if err := stampReady(mg, readyOutcome{reason: ReasonChildrenForbidden, message: "m"}, true); err != nil {
		t.Fatalf("stampReady: %v", err)
	}
	conds, _, _ := unstructured.NestedSlice(mg.Object, "status", "conditions")
	if len(conds) != 1 || stringField(conds[0].(map[string]any), "status") != "Unknown" {
		t.Fatalf("stampReady wrote %v, want one Ready=Unknown/ChildrenForbidden", conds)
	}
	found := false
	for _, r := range conditionreason.Table() {
		if r.String() == ReasonChildrenForbidden {
			found = true
			if got := rollupVerdict(t, r); got != "failed" {
				t.Errorf("ChildrenForbidden parent verdict = %q, want failed", got)
			}
			if rc := r.Reclassified(); rc == nil || rc.From != conditionreason.Converging {
				t.Errorf("ChildrenForbidden Reclassified = %v, want From converging", rc)
			}
		}
	}
	if !found {
		t.Fatal("control: ChildrenForbidden is not in Table")
	}
	if ev := krateoEval(childComposition("c", "Unknown", ReasonChildrenForbidden)); ev.state != childFailed {
		t.Errorf("a child at Unknown/ChildrenForbidden reads state %d, want childFailed (%d)", ev.state, childFailed)
	}
	if ev := krateoEval(childComposition("c", "False", "Unavailable")); ev.state != childFailed {
		t.Errorf("control: a child at False/Unavailable reads state %d, want childFailed (%d)", ev.state, childFailed)
	}
	if ev := krateoEval(childComposition("c", "Unknown", "ZeroEvidence")); ev.state != childUnevaluated {
		t.Errorf("control: a child at Unknown/ZeroEvidence reads state %d, want childUnevaluated (%d)", ev.state, childUnevaluated)
	}
	if ev := krateoEval(childComposition("c", "Unknown", "ChildrenNotObserved")); ev.state != childConverging {
		t.Errorf("control: a child at Unknown/ChildrenNotObserved reads state %d, want childConverging (%d)", ev.state, childConverging)
	}
}
