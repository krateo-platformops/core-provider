package composition

import (
	"context"
	"strings"
	"testing"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Diego, 2026-12-05: a child at Ready=False/CreateOutcomeUnknown reads CONVERGING, not failed. His
// 2026-11-15 "failed" rested on "a parent would wait forever on a child that needs a human", and
// unstructured-runtime v1.37.0 (#140) bounds that wait: past CreateOutcomeUnresolvedAfter (15m) the
// runtime escalates the child to CreateOutcomeUnresolved, which stays failed.
//
// Asserted at the parent, through the rollup and the Ready it stamps, because the class is what a
// parent's consumers see: Creating, not Unavailable.
func TestCreateOutcomeUnknownReadsConverging(t *testing.T) {
	h := &handler{}
	for _, tc := range []struct {
		reason     string
		wantReason string
		wantReady  bool
	}{
		{"CreateOutcomeUnknown", "Creating", false},
		// CONTROLS: the escalated and the unanswerable states, and a held delete, keep failing the parent.
		{"CreateOutcomeUnresolved", "Unavailable", false},
		{"CreateOutcomeUnanswerable", "Unavailable", false},
		{"DeletionWaitsOnCreateOutcome", "Unavailable", false},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			child := namedKrateoCR("slowchild", "False", tc.reason, true)
			mg := &unstructured.Unstructured{Object: map[string]any{}}
			setManaged(mg, krateoRef("slowchild"))
			v := h.rollupManagedChildren(context.Background(), fakeDynWith(child), mg)
			if v.reason != tc.wantReason || v.ready != tc.wantReady {
				t.Fatalf("a child at %s: parent reason=%q ready=%v, want %q ready=%v", tc.reason, v.reason, v.ready, tc.wantReason, tc.wantReady)
			}
			out := resolveReady(projectedHealth{}, readyMessageAvailable, v)
			if out.reason != tc.wantReason {
				t.Errorf("the Ready the parent stamps for a child at %s is %q, want %q", tc.reason, out.reason, tc.wantReason)
			}
			if tc.wantReason == "Creating" && !strings.Contains(out.message, "slowchild") {
				t.Errorf("the converging child is not named: %q", out.message)
			}
		})
	}
}

// The published class, from the rollup itself: docs/ready-reasons.md's `parent verdict` for the row.
// The row says it was reclassified, so the release gate (TestReleasedClassesAreUnchanged) sees it.
func TestCreateOutcomeUnknownRowIsConvergingAndReclassified(t *testing.T) {
	found := false
	for _, r := range conditionreason.Table() {
		if r.String() != "CreateOutcomeUnknown" {
			continue
		}
		found = true
		if got := rollupVerdict(t, r); got != "converging" {
			t.Errorf("CreateOutcomeUnknown parent verdict = %q, want converging", got)
		}
		rc := r.Reclassified()
		if rc == nil || rc.From != conditionreason.Failed || rc.In == "" {
			t.Errorf("CreateOutcomeUnknown Reclassified = %+v, want From failed", rc)
		}
	}
	if !found {
		t.Fatal("control: CreateOutcomeUnknown is not in Table")
	}
	for _, r := range conditionreason.Table() {
		if r.String() == "CreateOutcomeUnresolved" {
			if got := rollupVerdict(t, r); got != "failed" {
				t.Errorf("CreateOutcomeUnresolved parent verdict = %q, want failed", got)
			}
			return
		}
	}
	t.Fatal("control: CreateOutcomeUnresolved is not in Table")
}
