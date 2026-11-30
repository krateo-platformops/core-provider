package composition

import "testing"

// A child's Ready=False/DispatchedButNotObserved and CorrelationTokenMissing are FAILED and named by
// reason. Both are rest-dynamic-controller literals with no plumbing constant, so they are pinned here
// with the source they were read from: oasgen-provider tag 1.7.0,
// go/rest-dynamic-controller/internal/controllers/dispatch.go:297 (DispatchedButNotObserved) and :165
// (CorrelationTokenMissing). Each is condition.Unavailable() with its reason overwritten, which is why
// the Unavailable arm misses them. Follow-up: a contract test against oasgen's generated reason table
// replaces these hand-pinned literals.
func TestKrateoEval_DispatchReasonsFailed(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason string
		want                 childState
		wantDetail           string
	}{
		{"oasgen 1.7.0 dispatch.go:297", "False", "DispatchedButNotObserved", childFailed, "DispatchedButNotObserved"},
		{"oasgen 1.7.0 dispatch.go:165", "False", "CorrelationTokenMissing", childFailed, "CorrelationTokenMissing"},
		{"CONTROL existing Unavailable arm", "False", "Unavailable", childFailed, ""},
		{"CONTROL clears on next read", "False", "PartialFieldMergeUnavailable", childConverging, ""},
		{"CONTROL status-sensitive", "True", "DispatchedButNotObserved", childHealthy, ""},
		{"CONTROL status-sensitive", "True", "CorrelationTokenMissing", childHealthy, ""},
	} {
		ev := krateoEval(childComposition("c", tc.status, tc.reason))
		if ev.state != tc.want || ev.detail != tc.wantDetail {
			t.Errorf("%s: Ready=%s/%s: state %d detail %q; want %d %q", tc.name, tc.status, tc.reason, ev.state, ev.detail, tc.want, tc.wantDetail)
		}
	}
}
