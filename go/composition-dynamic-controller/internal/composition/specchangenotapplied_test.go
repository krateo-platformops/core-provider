package composition

import "testing"

// Ready=False/SpecChangeNotApplied (oasgen #1050, planned oasgen-provider 1.8.1; Diego, 2026-12-01) is a
// dropped spec edit: FAILED and named. Mapped ahead of arrival.
//
// The literal below is pinned by hand. Once oasgen releases it, re-pin it to oasgen's exported
// constant or its reason table (#1045).
func TestSpecChangeNotApplied_Failed(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason string
		want                 childState
		wantDetail           string
	}{
		{"arm", "False", "SpecChangeNotApplied", childFailed, "SpecChangeNotApplied"},
		// CONTROL: no-update kind with no pending edit stays healthy.
		{"UpdateNotDeclared healthy", "True", "UpdateNotDeclared", childHealthy, ""},
		// CONTROL: not a shape the writer emits; the arm is status-sensitive, so True falls to the
		// ordinary True handling (healthy).
		{"True/SpecChangeNotApplied", "True", "SpecChangeNotApplied", childHealthy, ""},
	} {
		ev := krateoEval(childComposition("c", tc.status, tc.reason))
		if ev.state != tc.want || ev.detail != tc.wantDetail {
			t.Errorf("%s: Ready=%s/%s: state %d detail %q; want %d %q", tc.name, tc.status, tc.reason, ev.state, ev.detail, tc.want, tc.wantDetail)
		}
	}
}
