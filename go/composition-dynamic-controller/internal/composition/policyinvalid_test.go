package composition

import "testing"

// A child's Ready=False/ManagementPolicyInvalid and DeletionPolicyInvalid (written by provider-runtime
// when krateo.io/management-policy or krateo.io/deletion-policy does not parse; terminal in plumbing)
// are FAILED and named by reason. Calls the real krateoEval.
func TestKrateoEval_PolicyInvalidFailed(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason string
		want                 childState
		wantDetail           string
	}{
		{"management policy", "False", "ManagementPolicyInvalid", childFailed, "ManagementPolicyInvalid"},
		{"deletion policy", "False", "DeletionPolicyInvalid", childFailed, "DeletionPolicyInvalid"},
		{"CONTROL True healthy", "True", "ManagementPolicyInvalid", childHealthy, ""},
		{"CONTROL True healthy", "True", "DeletionPolicyInvalid", childHealthy, ""},
		{"CONTROL Unknown not failed", "Unknown", "ManagementPolicyInvalid", childConverging, ""},
		{"CONTROL Unknown not failed", "Unknown", "DeletionPolicyInvalid", childConverging, ""},
		{"CONTROL unrecognised False stays converging", "False", "SomeUnknownReason", childConverging, ""},
	} {
		ev := krateoEval(childComposition("c", tc.status, tc.reason))
		if ev.state != tc.want || ev.detail != tc.wantDetail {
			t.Errorf("%s: Ready=%s/%s: state %d detail %q; want %d %q", tc.name, tc.status, tc.reason, ev.state, ev.detail, tc.want, tc.wantDetail)
		}
	}
}
