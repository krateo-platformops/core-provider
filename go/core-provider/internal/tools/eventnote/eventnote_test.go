package eventnote

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/runtime"
)

// validPrefix returns the first n bytes of s, backed off to a rune start.
func validPrefix(s string, n int) string {
	for n > 0 && n < len(s) && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func TestTruncate(t *testing.T) {
	for name, unit := range map[string]string{"ascii": "a", "2-byte": "é", "3-byte": "€", "4-byte": "😀", "mixed": "ab€é😀"} {
		for _, max := range []int{1024, 256, 80, 64, 40, 10} {
			// Sizes on both sides of the cap, and sizes that move the marker's digit count.
			for _, n := range []int{max - 1, max, max + 1, max + 2, max + 3, max + 4, max * 3, 99999} {
				s := validPrefix(strings.Repeat(unit, n/len(unit)+4), n)
				got := Truncate(s, max)
				if len(got) > max {
					t.Fatalf("%s max=%d len(in)=%d: out is %d bytes", name, max, len(s), len(got))
				}
				if !utf8.ValidString(got) {
					t.Fatalf("%s max=%d len(in)=%d: out is not valid UTF-8: %q", name, max, len(s), got)
				}
				if len(s) <= max {
					if got != s {
						t.Fatalf("%s max=%d: a fitting input was changed", name, max)
					}
					continue
				}
				marker := fmt.Sprintf("… (truncated, %d bytes in total)", len(s))
				if max <= len(marker) {
					continue
				}
				if !strings.HasSuffix(got, marker) {
					t.Fatalf("%s max=%d len(in)=%d: no marker: %q", name, max, len(s), got)
				}
				if !strings.HasPrefix(s, strings.TrimSuffix(got, marker)) {
					t.Fatalf("%s max=%d: head is not a prefix of the input", name, max)
				}
				// Not over-cut: at most one rune (3 bytes of slack) below the cap.
				if len(got) < max-3 {
					t.Fatalf("%s max=%d len(in)=%d: cut too much, out is %d bytes", name, max, len(s), len(got))
				}
			}
		}
	}
}

// A cut that falls inside a multi-byte rune moves back to the rune's start: the one place a rune
// counter or a byte-index cut without the boundary check gives a different answer.
func TestTruncateDoesNotSplitARune(t *testing.T) {
	const max = 100
	s := strings.Repeat("€", 1100)
	m := fmt.Sprintf("… (truncated, %d bytes in total)", len(s))
	budget := max - len(m)
	if budget%3 == 0 {
		t.Fatalf("setup: budget %d is a multiple of 3, the cut would not fall inside a rune", budget)
	}
	got := Truncate(s, max)
	if !utf8.ValidString(got) || len(got) > max {
		t.Fatalf("got %d bytes valid=%v", len(got), utf8.ValidString(got))
	}
	if head := strings.TrimSuffix(got, m); len(head) != budget-budget%3 {
		t.Fatalf("head is %d bytes, want %d (cut back to the rune start)", len(head), budget-budget%3)
	}
}

func TestTruncateTinyCapHasNoMarker(t *testing.T) {
	got := Truncate(strings.Repeat("€", 50), 10)
	if len(got) != 9 || !utf8.ValidString(got) || strings.Contains(got, "truncated") {
		t.Fatalf("got %q (%d bytes)", got, len(got))
	}
	if Truncate("abc", 0) != "abc" || Truncate("abc", -1) != "abc" {
		t.Fatal("max <= 0 must mean no cap")
	}
}

type spy struct{ fmts, notes []string }

func (s *spy) Eventf(_, _ runtime.Object, _, _, _, note string, args ...interface{}) {
	s.fmts = append(s.fmts, note)
	s.notes = append(s.notes, fmt.Sprintf(note, args...))
}

func TestCapPassesAFittingNoteUnchanged(t *testing.T) {
	s := &spy{}
	r := Cap(s, 1024)
	r.Eventf(nil, nil, "Warning", "R", "A", "100%% of %s", "x")
	r.Eventf(nil, nil, "Warning", "R", "A", "%s", strings.Repeat("a", 1024))
	if s.fmts[0] != "100%% of %s" || s.notes[0] != "100% of x" {
		t.Fatalf("a fitting note was rewritten: %q -> %q", s.fmts[0], s.notes[0])
	}
	if len(s.notes[1]) != 1024 || strings.Contains(s.notes[1], "truncated") {
		t.Fatalf("a 1024-byte note was changed: %d bytes", len(s.notes[1]))
	}
}

func TestCapTruncatesAFormattedNote(t *testing.T) {
	s := &spy{}
	Cap(s, 1024).Eventf(nil, nil, "Warning", "R", "A", "failed: %s 100%%", strings.Repeat("é", 600))
	if len(s.notes[0]) > 1024 || !utf8.ValidString(s.notes[0]) || !strings.HasPrefix(s.notes[0], "failed: ") {
		t.Fatalf("got %d bytes: %q", len(s.notes[0]), s.notes[0])
	}
	// The text goes as an argument of "%s": a percent sign in it is not expanded a second time.
	s2 := &spy{}
	Cap(s2, 200).Eventf(nil, nil, "Warning", "R", "A", "%s", strings.Repeat("100%s ", 100))
	if !strings.HasPrefix(s2.notes[0], "100%s 100%s") {
		t.Fatalf("a percent sign in the text was expanded: %q", s2.notes[0])
	}
	if got := Cap(s, 0); got != s {
		t.Fatal("max 0 must return the recorder unchanged")
	}
}

// The composition-dynamic-controller is a separate module that cannot import this package, so it holds
// a copy; the two must not drift.
func TestCDCCopyIsIdentical(t *testing.T) {
	const peer = "../../../../composition-dynamic-controller/internal/eventnote/eventnote.go"
	a, err := os.ReadFile("eventnote.go")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(peer)
	if err != nil {
		t.Fatalf("the cdc copy must exist (%s): %v", peer, err)
	}
	if !bytes.Equal(a, b) {
		t.Fatalf("%s differs from eventnote.go: copy one over the other", peer)
	}
}
