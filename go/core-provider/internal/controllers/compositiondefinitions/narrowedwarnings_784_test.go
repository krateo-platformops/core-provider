package compositiondefinitions

import (
	"strings"
	"testing"

	"github.com/krateo-platformops/plumbing/crdgen"
)

// #784: a narrowing is surfaced for the log, and only a narrowing.
func TestNarrowedWarnings(t *testing.T) {
	if got := narrowedWarnings([]crdgen.Warning{wDropped, wLoosened, wStamp}); len(got) != 0 {
		t.Fatalf("nothing narrowed, got %v", got)
	}
	got := narrowedWarnings([]crdgen.Warning{wStamp, wNarrowed, wDropped})
	if len(got) != 1 || !strings.HasPrefix(got[0], "spec.u: ") {
		t.Fatalf("want exactly the narrowing, got %v", got)
	}
}
