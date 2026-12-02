//go:build envtest

package eventnote_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/krateo-platformops/core-provider/internal/tools/eventnote"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

// capped builds the recorders production builds: eventnote.Create / eventnote.CreateWithThrottle.
func capped(throttled bool) func(t *testing.T, r *rig, lc *logCapture) emitter {
	return func(t *testing.T, r *rig, lc *logCapture) emitter {
		ctx, cancel := context.WithCancel(klog.NewContext(context.Background(), lc.logger()))
		t.Cleanup(cancel)
		create := eventnote.Create
		if throttled {
			create = eventnote.CreateWithThrottle
		}
		rec, err := create(ctx, r.cfg, "regress-793")
		if err != nil {
			t.Fatal(err)
		}
		return func(obj *corev1.ConfigMap, reason, note string) {
			rec.Eventf(obj, nil, corev1.EventTypeWarning, reason, "Regress", "%s", note)
		}
	}
}

// TestCappedRecordersStoreLongNotes793 is the regression. Through the recorders production builds, the
// notes that were refused before (1025 bytes, and 1025 bytes that are 513 runes) are stored, at most
// 1024 BYTES, valid UTF-8, with a marker naming the original size, and no "Server rejected event" line
// is logged. A note at or under the cap is stored byte-for-byte (control: 1024 bytes unchanged).
func TestCappedRecordersStoreLongNotes793(t *testing.T) {
	r := startRig(t)
	cases := append(noteCases(),
		noteCase{"5600 bytes mixed (long error text)", strings.Repeat("ab€é", 800)},
		noteCase{"1025 bytes, a 3-byte rune across the cut", strings.Repeat("a", 1022) + "€"},
	)
	for _, k := range []recorderKind{
		{"eventnote.Create", capped(false)},
		{"eventnote.CreateWithThrottle", capped(true)},
	} {
		for i, c := range cases {
			lc := &logCapture{}
			emit := k.build(t, r, lc)
			reason := fmt.Sprintf("Regress793N%dL%d", i, len(k.name))
			emit(r.object(t, fmt.Sprintf("g-%d-%d", len(k.name), i)), reason, c.note)
			o := observe(t, r, reason, lc)
			if len(o.rejected) != 0 {
				t.Errorf("%s / %s: %d rejected-event log lines: %v", k.name, c.name, len(o.rejected), o.rejected)
			}
			if len(o.stored) != 1 {
				t.Errorf("%s / %s: stored %d Events, want 1", k.name, c.name, len(o.stored))
				continue
			}
			got := o.stored[0]
			if len(got) > eventnote.EventsAPINoteLimit || !utf8.ValidString(got) {
				t.Errorf("%s / %s: stored %d bytes, valid=%v", k.name, c.name, len(got), utf8.ValidString(got))
			}
			if len(c.note) <= eventnote.EventsAPINoteLimit && got != c.note {
				t.Errorf("%s / %s: a note under the cap was changed", k.name, c.name)
			}
			if len(c.note) > eventnote.EventsAPINoteLimit && !strings.HasSuffix(got, fmt.Sprintf("truncated, %d bytes in total)", len(c.note))) {
				t.Errorf("%s / %s: truncated note carries no marker: %q", k.name, c.name, got[len(got)-60:])
			}
			t.Logf("REGRESS | %-30s | %-42s | noteBytes=%d | storedBytes=%d validUTF8=%v | rejectedLogLines=%d", k.name, c.name, len(c.note), len(got), utf8.ValidString(got), len(o.rejected))
		}
	}
}
