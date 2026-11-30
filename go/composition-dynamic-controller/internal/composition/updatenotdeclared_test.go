package composition

import (
	"testing"

	"github.com/krateo-platformops/plumbing/managementpolicy"
)

// The literal krateoEval matches is plumbing's managementpolicy.ReasonUpdateNotDeclared, the string
// rest-dynamic-controller writes (oasgen-provider#1044).
func TestUpdateNotDeclared_LiteralIsPlumbingsContract(t *testing.T) {
	if managementpolicy.ReasonUpdateNotDeclared != "UpdateNotDeclared" {
		t.Fatalf("plumbing managementpolicy.ReasonUpdateNotDeclared = %q, but krateoEval matches \"UpdateNotDeclared\"", managementpolicy.ReasonUpdateNotDeclared)
	}
	if managementpolicy.ReasonCreateNotDeclared != "CreateNotDeclared" {
		t.Fatalf("plumbing managementpolicy.ReasonCreateNotDeclared = %q, but krateoEval matches \"CreateNotDeclared\"", managementpolicy.ReasonCreateNotDeclared)
	}
}

// A child's Ready=True/UpdateNotDeclared (drift, no update verb declared) is healthy, with no detail:
// the API-side twin of UpdateWithheldByPolicy. CONTROL: AssumedUpToDate is still unevaluated.
// Ready=False/UpdateNotDeclared is not a shape the writer emits; the arm is status-sensitive, so it
// falls to the converging default.
func TestUpdateNotDeclared_ChildVerdict(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason string
		want                 childState
	}{
		{"True/UpdateNotDeclared", "True", "UpdateNotDeclared", childHealthy},
		{"CONTROL True/UpdateWithheldByPolicy", "True", "UpdateWithheldByPolicy", childHealthy},
		{"CONTROL True/AssumedUpToDate", "True", "AssumedUpToDate", childUnevaluated},
		{"False/UpdateNotDeclared", "False", "UpdateNotDeclared", childConverging},
	} {
		ev := krateoEval(childComposition("c", tc.status, tc.reason))
		if ev.state != tc.want || ev.detail != "" {
			t.Errorf("%s: state %d detail %q; want %d and no detail", tc.name, ev.state, ev.detail, tc.want)
		}
	}
}

// oasgen-provider#1044: the runtime's create gate fires before RDC's own, so a kind declaring no create
// verb reads Ready=False/CreateNotDeclared. FAILED and named, the twin of NoCreateVerbDeclared (failed,
// unnamed). CONTROLS: Creating stays converging; True/CreateNotDeclared is not a shape the writer
// emits and the arm is status-sensitive, so it falls to the generic True arm (healthy).
func TestCreateNotDeclared_ChildVerdict(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason, detail string
		want                         childState
	}{
		{"False/CreateNotDeclared", "False", "CreateNotDeclared", "CreateNotDeclared", childFailed},
		{"CONTROL False/NoCreateVerbDeclared", "False", "NoCreateVerbDeclared", "", childFailed},
		{"CONTROL False/Creating", "False", "Creating", "", childConverging},
		{"True/CreateNotDeclared", "True", "CreateNotDeclared", "", childHealthy},
	} {
		ev := krateoEval(childComposition("c", tc.status, tc.reason))
		if ev.state != tc.want || ev.detail != tc.detail {
			t.Errorf("%s: state %d detail %q; want %d %q", tc.name, ev.state, ev.detail, tc.want, tc.detail)
		}
	}
}
