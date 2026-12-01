package composition

import (
	"os"
	"strings"
	"testing"
)

// Ready=False/SpecChangeNoUpdateVerb and Ready=False/SpecChangeOutsideCompareScope (oasgen #1050,
// shipped in oasgen-provider 1.8.1; Diego, 2026-12-01) are a dropped spec edit: FAILED and named by
// reason. They are the split of the single SpecChangeNotApplied this package mapped ahead of arrival.
func TestSpecChangeReasons_Failed(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason string
		want                 childState
		wantDetail           string
	}{
		{"NoUpdateVerb", "False", "SpecChangeNoUpdateVerb", childFailed, "SpecChangeNoUpdateVerb"},
		{"OutsideCompareScope", "False", "SpecChangeOutsideCompareScope", childFailed, "SpecChangeOutsideCompareScope"},
		// CONTROL: no-update kind with no pending edit stays healthy.
		{"UpdateNotDeclared healthy", "True", "UpdateNotDeclared", childHealthy, ""},
		// CONTROL: not a shape the writer emits; the arm is status-sensitive, so True falls to the
		// ordinary True handling (healthy).
		{"True/NoUpdateVerb", "True", "SpecChangeNoUpdateVerb", childHealthy, ""},
		{"True/OutsideCompareScope", "True", "SpecChangeOutsideCompareScope", childHealthy, ""},
	} {
		ev := krateoEval(childComposition("c", tc.status, tc.reason))
		if ev.state != tc.want || ev.detail != tc.wantDetail {
			t.Errorf("%s: Ready=%s/%s: state %d detail %q; want %d %q", tc.name, tc.status, tc.reason, ev.state, ev.detail, tc.want, tc.wantDetail)
		}
	}
}

// The pre-split literal is gone from oasgen-provider 1.8.1 with no alias, so a child can no longer
// carry it and the rollup must not recognise it: it falls to the default for an unknown
// Ready=False reason, which is converging. This makes the removal visible.
func TestSpecChangeNotAppliedIsNoLongerRecognised(t *testing.T) {
	ev := krateoEval(childComposition("c", "False", "SpecChangeNotApplied"))
	if ev.state != childConverging || ev.detail != "" {
		t.Errorf("Ready=False/SpecChangeNotApplied: state %d detail %q; want the unknown-reason default childConverging (%d) with no detail", ev.state, ev.detail, childConverging)
	}
}

// The arm's literals must equal the ones copied from oasgen-provider 1.8.1. A future re-split or
// rename upstream is a test failure here, to be fixed by updating the pin and the arm together.
func TestSpecChangeReasonsMatchOasgenPin(t *testing.T) {
	raw, err := os.ReadFile("testdata/oasgen-1.8.1-specchange-reasons.txt")
	if err != nil {
		t.Fatal(err)
	}
	var pinned []string
	for _, l := range strings.Split(string(raw), "\n") {
		l = strings.TrimSpace(l)
		if l != "" && !strings.HasPrefix(l, "#") {
			pinned = append(pinned, l)
		}
	}
	want := []string{reasonSpecChangeNoUpdateVerb, reasonSpecChangeOutsideCompareScope}
	if len(pinned) != len(want) {
		t.Fatalf("pin file lists %d reasons %v, arm has %d %v", len(pinned), pinned, len(want), want)
	}
	for i := range want {
		if pinned[i] != want[i] {
			t.Errorf("pin[%d] = %q, arm constant = %q", i, pinned[i], want[i])
		}
	}
}
