package cdreason

import (
	"regexp"
	"strings"
	"testing"
)

// unfilledPlaceholder matches a release-version placeholder left in a meaning: a TODO, or the bare
// letter V used as a stand-in for a version ("From core-provider V," / "before V it").
var unfilledPlaceholder = regexp.MustCompile(`TODO|core-provider V\b|\bV\b`)

// A row's meaning is published (docs/cd-ready-reasons.*). The Unavailable row shipped in 2.13.162 with
// "core-provider V ... (TODO: write the version number here at release)" in it.
func TestNoMeaningCarriesAnUnfilledPlaceholder(t *testing.T) {
	rows := Table()
	if len(rows) == 0 {
		t.Fatal("Table() returned no rows: the guard would pass vacuously")
	}
	for _, r := range rows {
		if m := unfilledPlaceholder.FindString(r.Meaning()); m != "" {
			t.Errorf("%s/%s/%s: meaning has an unfilled placeholder %q; write the real version number",
				r.Type(), r.Status(), r, m)
		}
		if strings.Contains(r.Meaning(), "TODO") {
			t.Errorf("%s: meaning contains TODO", r)
		}
	}
}
