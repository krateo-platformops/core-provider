// Package eventnote keeps an Event note inside the size the apiserver accepts (core-provider#793).
//
// The apiserver refuses an events.k8s.io/v1 Event whose note is over 1024 bytes
// (k8s.io/kubernetes pkg/apis/core/validation/events.go, legacyValidateEvent, the branch for an Event
// with EventTime set: len(event.Message) > NoteLengthLimit), and client-go logs "Server rejected
// event (will not retry!)" and drops it: the Event is lost. A legacy core/v1 Event written by
// k8s.io/client-go/tools/record has no EventTime and its message is not validated, so that recorder
// needs no cap; this package is for the tools/events recorders only.
//
// A copy of this file lives in the composition-dynamic-controller module
// (go/composition-dynamic-controller/internal/eventnote); TestCDCCopyIsIdentical keeps them equal.
package eventnote

import (
	"context"
	"fmt"
	"unicode/utf8"

	"github.com/krateo-platformops/plumbing/kubeutil/eventrecorder"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
)

// EventsAPINoteLimit is the apiserver's NoteLengthLimit for an events.k8s.io/v1 Event note, in BYTES.
const EventsAPINoteLimit = 1024

// Truncate returns s unchanged when len(s) <= max. Otherwise it returns a prefix of s, cut on a UTF-8
// boundary, followed by a marker that names the original size, so that the result is at most max BYTES.
// When max is too small to hold the marker, it returns a bare prefix cut on a UTF-8 boundary.
// A max <= 0 means no cap.
func Truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	marker := fmt.Sprintf("… (truncated, %d bytes in total)", len(s))
	keep := max - len(marker)
	if keep <= 0 {
		marker, keep = "", max
	}
	// s[keep] is the first byte dropped; a continuation byte there means keep splits a rune.
	for keep > 0 && !utf8.RuneStart(s[keep]) {
		keep--
	}
	return s[:keep] + marker
}

type capped struct {
	events.EventRecorder
	max int
}

// Cap wraps r so that every note it records is at most max bytes. A max <= 0 returns r unchanged.
// A note that fits is passed through byte-for-byte, format and arguments included.
func Cap(r events.EventRecorder, max int) events.EventRecorder {
	if r == nil || max <= 0 {
		return r
	}
	return &capped{EventRecorder: r, max: max}
}

// Eventf formats the note the way the recorder would, and only when the result is over the cap does
// it replace the note with the truncated text (as an argument of a constant "%s", so a "%" in it is
// not expanded a second time).
func (c *capped) Eventf(regarding, related runtime.Object, eventtype, reason, action, note string, args ...interface{}) {
	msg := fmt.Sprintf(note, args...)
	if len(msg) <= c.max {
		c.EventRecorder.Eventf(regarding, related, eventtype, reason, action, note, args...)
		return
	}
	c.EventRecorder.Eventf(regarding, related, eventtype, reason, action, "%s", Truncate(msg, c.max))
}

// Create is plumbing's eventrecorder.Create (a tools/events recorder over events.k8s.io/v1) with every
// note capped at EventsAPINoteLimit bytes. Every events.k8s.io recorder in core-provider and in the
// composition-dynamic-controller is built here.
func Create(ctx context.Context, rc *rest.Config, recorderName string) (events.EventRecorder, error) {
	r, err := eventrecorder.Create(ctx, rc, recorderName, nil)
	if err != nil {
		return nil, err
	}
	return Cap(r, EventsAPINoteLimit), nil
}

// CreateWithThrottle is plumbing's eventrecorder.CreateWithThrottle with every note capped at
// EventsAPINoteLimit bytes. The cap sits outside the throttle, so the throttle compares the text that
// would be stored.
func CreateWithThrottle(ctx context.Context, rc *rest.Config, recorderName string) (events.EventRecorder, error) {
	r, err := eventrecorder.CreateWithThrottle(ctx, rc, recorderName, nil)
	if err != nil {
		return nil, err
	}
	return Cap(r, EventsAPINoteLimit), nil
}
