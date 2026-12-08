package composition

import (
	"testing"

	"github.com/krateo-platformops/plumbing/conditions"
)

// #847: krateoEval reads plumbing's shared reason tables instead of one arm per reason. These tests walk the
// tables themselves, so a reason plumbing adds later is checked here with no edit to this file, and a table
// row krateoEval would classify differently fails by name.

// tableClassExceptions are the (status, reason) pairs where the rollup's released class differs from what the
// table says, and what the rollup answers instead. Each is documented at plumbingTableClass. A listed pair that
// no longer differs fails too, so an exception cannot outlive its cause.
var tableClassExceptions = map[[2]string]childState{
	// terminal under any non-True status in plumbing; this rollup claims only Unknown (#851).
	{"False", ReasonChildrenForbidden}: childConverging,
	// deliberate in plumbing, but read as unevaluated here (asserted separately below).
	{"Unknown", "ZeroEvidence"}: childUnevaluated,
}

func TestKrateoEvalClassifiesEveryPlumbingTableEntry(t *testing.T) {
	terminal, deliberate := conditions.TerminalReadyReasons(), conditions.DeliberateReadyReasons()
	if len(terminal) == 0 || len(deliberate) == 0 {
		t.Fatalf("walked %d terminal and %d deliberate entries: the walk is not reading the tables", len(terminal), len(deliberate))
	}
	hit := map[[2]string]bool{}
	check := func(status, reason string, want childState) {
		t.Helper()
		if ex, ok := tableClassExceptions[[2]string{status, reason}]; ok {
			hit[[2]string{status, reason}] = true
			if ex == want {
				t.Errorf("%s/%s is listed as an exception but agrees with the table (%d): remove it", status, reason, want)
			}
			want = ex
		}
		if got := krateoEval(childComposition("c", status, reason)).state; got != want {
			t.Errorf("%s/%s: krateoEval class %d, want %d", status, reason, got, want)
		}
	}
	for _, r := range terminal {
		for _, status := range []string{"False", "Unknown"} {
			want := childConverging
			if conditions.IsTerminalReadyReason(status, r.Reason) {
				want = childFailed
			}
			check(status, r.Reason, want)
		}
		// True is read first and is always healthy.
		check("True", r.Reason, childHealthy)
	}
	for _, r := range deliberate {
		check(r.Status, r.Reason, childHealthy)
	}
	for k := range tableClassExceptions {
		if !hit[k] {
			t.Errorf("exception %v names an entry the tables no longer hold: remove it", k)
		}
	}
}

// The reasons krateoEval answers FAILED that the tables do not list. They keep their own arms and a test, so a
// later plumbing change that adds them is seen as a change, not silently absorbed.
func TestKrateoEvalFailedReasonsOffThePlumbingTables(t *testing.T) {
	for _, reason := range []string{"Unavailable", "DispatchedButNotObserved"} {
		if conditions.IsTerminalReadyReason("False", reason) {
			t.Errorf("%s is now terminal in plumbing: its own arm in krateoEval can go (#847)", reason)
		}
		if got := krateoEval(childComposition("c", "False", reason)).state; got != childFailed {
			t.Errorf("False/%s: class %d, want failed", reason, got)
		}
	}
}

// ZeroEvidence is deliberate in plumbing but unevaluated here: not healthy, and it never affects Ready.
func TestKrateoEvalZeroEvidenceStaysUnevaluatedDespiteTheDeliberateTable(t *testing.T) {
	if !conditions.IsDeliberateReadyReason("Unknown", "ZeroEvidence") {
		t.Skip("ZeroEvidence left plumbing's deliberate table: the exception is moot")
	}
	if got := krateoEval(childComposition("c", "Unknown", "ZeroEvidence")); got.state != childUnevaluated || got.cause != causeNoEvidenceBelow {
		t.Errorf("Unknown/ZeroEvidence: %+v, want unevaluated(noEvidenceBelow)", got)
	}
}

// The detail (the reason the parent names beside a refused child) is not in the tables; it must survive the
// move to the table lookup for every reason that carried it.
func TestKrateoEvalNamesRefusedChildrenByReason(t *testing.T) {
	for reason := range failedNamedBesideChild {
		if got := krateoEval(childComposition("c", "False", reason)); got.state != childFailed || got.detail != reason {
			t.Errorf("False/%s: %+v, want failed with detail %q", reason, got, reason)
		}
	}
	for _, reason := range []string{"CreateFailed", "ChartUnreadable", "Unavailable"} {
		if got := krateoEval(childComposition("c", "False", reason)); got.detail != "" {
			t.Errorf("False/%s carries detail %q, want none", reason, got.detail)
		}
	}
}
