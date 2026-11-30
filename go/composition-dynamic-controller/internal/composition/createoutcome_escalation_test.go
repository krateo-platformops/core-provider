package composition

import "testing"

// unstructured-runtime v1.37.0 (#140): a child's CreateOutcomeUnknown that escalates to
// CreateOutcomeUnresolved, and a delete held by the same marker (DeletionWaitsOnCreateOutcome), stay
// FAILED. CONTROLS: the Unknown sibling is failed, Creating stays converging, and a True status with
// the same reason string is not this arm.
func TestRollup_CreateOutcomeEscalationStaysFailed(t *testing.T) {
	for _, tc := range []struct {
		status, reason string
		want           childState
	}{
		{"False", "CreateOutcomeUnknown", childFailed},
		{"False", "CreateOutcomeUnresolved", childFailed},
		{"False", "DeletionWaitsOnCreateOutcome", childFailed},
		{"False", "Creating", childConverging},
		{"True", "CreateOutcomeUnresolved", childHealthy},
	} {
		if ev := krateoEval(childComposition("c", tc.status, tc.reason)); ev.state != tc.want {
			t.Errorf("Ready=%s/%s: state %d; want %d", tc.status, tc.reason, ev.state, tc.want)
		}
	}
}
