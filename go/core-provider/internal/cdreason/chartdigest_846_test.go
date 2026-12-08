package cdreason

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// #846: the digest changes who clears three released rows and adds one. The released-routes guard
// (releasedclearsby_test.go) already fails a route change without Rerouted; these pin what the change IS.

// chartDigestRelease is the release that shipped #846. These rows said Unreleased until the release
// rewrote them (docs/release.md step 2); the pin follows the rewrite.
const chartDigestRelease = "2.13.164"

func TestChartDigestNotEnforceableRow(t *testing.T) {
	r := ChartDigestNotEnforceable
	if r.String() != "ChartDigestNotEnforceable" || r.Status() != metav1.ConditionFalse || r.Type() != "Ready" {
		t.Fatalf("row = %s/%s/%s", r.Type(), r.Status(), r)
	}
	if r.ParentVerdict() != Failed {
		t.Errorf("class = %v, want failed: a controller that would ignore the pin does not clear by itself, and the floor portal's fallback reads Ready=False as failed", r.ParentVerdict())
	}
	u := r.Undetermined()
	if r.ClearsBy() != ClearsByUndetermined || u == nil || !slices.Equal(u.Routes, []ClearsBy{ClearsByOutside, ClearsBySpec}) {
		t.Errorf("clearsBy = %s %+v, want undetermined [outside spec]", r.ClearsBy(), u)
	}
	if r.Since() != chartDigestRelease {
		t.Errorf("since = %s, want %s", r.Since(), chartDigestRelease)
	}
	if !slices.Contains(Table(), r) {
		t.Error("the row is not in Table()")
	}
	if a := r.Action(); a == "" || strings.Contains(a, "spec.chart") {
		t.Errorf("action %q must be plain words", a)
	}
}

func TestChartDigestRerouteOfReleasedRows(t *testing.T) {
	for _, c := range []struct {
		row  Reason
		from string
		to   string
	}{
		{SchemaDefaultContradiction, "outside", "undetermined:outside+spec"},
		{ValuesSchemaMissing, "undetermined:metadata+outside", "undetermined:metadata+outside+spec"},
	} {
		rr := c.row.Rerouted()
		if rr == nil || rr.In != chartDigestRelease || rr.From != c.from {
			t.Errorf("%s: Rerouted = %+v, want {%s %s}", c.row, rr, chartDigestRelease, c.from)
		}
		if got := c.row.Route(); got != c.to {
			t.Errorf("%s: route = %s, want %s", c.row, got, c.to)
		}
	}
	// ChartUnreadable already offered spec and DerivedNameTooLong too: their routes are unchanged, so
	// they carry no Rerouted (only the explanation of DerivedNameTooLong changed).
	for _, r := range []Reason{ChartUnreadable, DerivedNameTooLong} {
		if r.Rerouted() != nil || r.Route() != "undetermined:outside+spec" {
			t.Errorf("%s: route %s, rerouted %+v", r, r.Route(), r.Rerouted())
		}
	}
	if !strings.Contains(DerivedNameTooLong.Undetermined().Why, "digest") {
		t.Error("DerivedNameTooLong's why does not say that a pinned definition also needs a new digest")
	}
}
