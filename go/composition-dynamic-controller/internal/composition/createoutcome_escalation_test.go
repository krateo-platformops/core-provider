package composition

import "testing"

// unstructured-runtime v1.37.0 (#140): a child's CreateOutcomeUnknown that escalates to
// CreateOutcomeUnresolved, a delete held by the same marker (DeletionWaitsOnCreateOutcome), and
// (v1.40.0, #154) the unanswerable state CreateOutcomeUnanswerable, stay FAILED.
// CONTROLS: the Unknown sibling is CONVERGING (its wait is bounded by the escalation), Creating stays converging, and a True status with the same
// reason string is not this arm.
func TestRollup_CreateOutcomeEscalationStaysFailed(t *testing.T) {
	for _, tc := range []struct {
		status, reason string
		want           childState
	}{
		{"False", "CreateOutcomeUnknown", childConverging}, // reclassified failed -> converging, 2026-12-05: see TestCreateOutcomeUnknownReadsConverging
		{"False", "CreateOutcomeUnanswerable", childFailed},
		{"False", "CreateOutcomeUnresolved", childFailed},
		{"False", "DeletionWaitsOnCreateOutcome", childFailed},
		{"False", "Creating", childConverging},
		{"True", "CreateOutcomeUnresolved", childHealthy},
		{"True", "CreateOutcomeUnanswerable", childHealthy},
	} {
		if ev := krateoEval(childComposition("c", tc.status, tc.reason)); ev.state != tc.want {
			t.Errorf("Ready=%s/%s: state %d; want %d", tc.status, tc.reason, ev.state, tc.want)
		}
	}
}
