package composition

import (
	"context"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"strings"
	"testing"
	"time"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
)

// #258. Observe's paused branch returns before any setStatus, so Ready kept whatever it held —
// and a composition paused while Unavailable went on reporting the FAILURE. Two sessions concluded
// the annotation was inert and halted a live migration on exactly that, and a runbook gate of
// "proceed when it reports ReconcileGracefullyPaused" would have waited forever on the one
// composition that had to be paused.
//
// The sibling TestSetStatus_PausedStampsThePausedConditionAndSkipsProjection covers setStatus's
// routing when it is REACHED. This covers the branch that never reached it.
//
// The load-bearing arm is the FAILING one. A paused composition that was already Available would
// satisfy a naive assertion ("reports True") against the unfixed code, because True/Available is
// already True — so the healthy arm is the control and the overwrite is the subject.

func pausedObj(t *testing.T, name string, existing metav1.Condition) *unstructured.Unstructured {
	t.Helper()
	mg := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "composition.krateo.io/v1-0-0",
		"kind":       "Fireworks",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": "krateo-system",
			"annotations": map[string]interface{}{
				compositionMeta.AnnotationKeyReconciliationGracefullyPaused:     "true",
				compositionMeta.AnnotationKeyReconciliationGracefullyPausedTime: "2026-10-29T23:08:23Z",
			},
		},
	}}
	if existing.LastTransitionTime.IsZero() {
		existing.LastTransitionTime = metav1.Now()
	}
	if err := unstructuredtools.SetConditions(mg, existing); err != nil {
		t.Fatalf("seeding condition: %v", err)
	}
	// PREMISE: both annotations must be read as paused by the runtime's own predicates, or the
	// branch under test is never entered. GetGracefullyPausedTime fails CLOSED on an unparseable
	// time, so a typo here would silently make this test assert nothing.
	if _, ok := compositionMeta.GetGracefullyPausedTime(mg); !ok {
		t.Fatal("premise: the paused-time annotation must parse as RFC3339")
	}
	if !compositionMeta.IsGracefullyPaused(mg) {
		t.Fatal("premise: IsGracefullyPaused must be true")
	}
	return mg
}

func readyOf(t *testing.T, mg *unstructured.Unstructured) metav1.Condition {
	t.Helper()
	// NOTE: unstructuredtools.GetCondition matches Type AND Reason, so GetCondition(type, "")
	// silently returns nil rather than "any reason". Scan by type instead.
	for _, c := range unstructuredtools.GetConditions(mg) {
		if c.Type == "Ready" {
			return c
		}
	}
	t.Fatal("no Ready condition on the object")
	return metav1.Condition{}
}

func TestPausedConditionIsObservable(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing metav1.Condition
		why      string
	}{
		{
			name: "paused while Unavailable — the case that halted a migration",
			existing: metav1.Condition{
				Type: "Ready", Status: metav1.ConditionFalse, Reason: "Unavailable",
				Message: "managed children not healthy: githubproviderkogs/krateo-system/github-provider-kog",
			},
			why: "the failure reason must be REPLACED, or a gate on ReconcileGracefullyPaused never fires",
		},
		{
			name: "paused while Available — the control",
			existing: metav1.Condition{
				Type: "Ready", Status: metav1.ConditionTrue, Reason: "Available",
				Message: "Composition is up-to-date",
			},
			why: "passes trivially if the assertion is merely 'status is True', so it must check the REASON",
		},
		{
			name: "paused while Creating",
			existing: metav1.Condition{
				Type: "Ready", Status: metav1.ConditionFalse, Reason: "Creating",
				Message: "Composition is being created",
			},
			why: "a pause during creation must still be reported as paused",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mg := pausedObj(t, "fireworks-sample", tc.existing)

			if err := setGracefullyPausedCondition(mg, false); err != nil {
				t.Fatalf("setGracefullyPausedCondition: %v", err)
			}

			got := readyOf(t, mg)
			if got.Reason != "ReconcileGracefullyPaused" {
				t.Errorf("Ready reason = %q, want ReconcileGracefullyPaused — %s", got.Reason, tc.why)
			}
			if got.Status != metav1.ConditionTrue {
				t.Errorf("Ready status = %v, want True (a pause is not a failure)", got.Status)
			}
			if got.Message == tc.existing.Message {
				t.Errorf("message still reads %q — the previous state was not replaced", got.Message)
			}

			// Exactly one Ready condition: Upsert keys on Type, so a second would mean the paused
			// condition was appended beside the old one rather than replacing it, and a consumer
			// reading the first match would see whichever came first.
			n := 0
			for _, c := range unstructuredtools.GetConditions(mg) {
				if c.Type == "Ready" {
					n++
				}
			}
			if n != 1 {
				t.Errorf("found %d Ready conditions, want exactly 1", n)
			}
		})
	}
}

// Idempotence: the paused Observe runs every resync (60s on the fleet), so a second call must not
// rewrite the condition. setReadyCondition's skip compares Type AND Reason AND Message AND Status;
// if any of those drifted between calls it would churn lastTransitionTime and the resourceVersion
// on every tick, for every paused composition, forever.
func TestPausedConditionDoesNotChurnOnRepeat(t *testing.T) {
	mg := pausedObj(t, "fireworks-sample", metav1.Condition{
		Type: "Ready", Status: metav1.ConditionFalse, Reason: "Unavailable", Message: "boom",
	})

	if err := setGracefullyPausedCondition(mg, false); err != nil {
		t.Fatalf("first call: %v", err)
	}
	first := readyOf(t, mg)

	// Force a distinguishable timestamp so a rewrite is detectable rather than assumed.
	first.LastTransitionTime = metav1.NewTime(first.LastTransitionTime.Add(-time.Hour))
	if err := unstructuredtools.SetConditions(mg, first); err != nil {
		t.Fatalf("backdating: %v", err)
	}
	backdated := readyOf(t, mg).LastTransitionTime

	if err := setGracefullyPausedCondition(mg, false); err != nil {
		t.Fatalf("second call: %v", err)
	}
	after := readyOf(t, mg).LastTransitionTime

	if !after.Equal(&backdated) {
		t.Errorf("lastTransitionTime moved on an unchanged repeat (%v -> %v): every paused "+
			"composition would churn its resourceVersion once per resync", backdated, after)
	}
}

// THE WIRING. The two tests above exercise setGracefullyPausedCondition directly, and a mutant
// that removes the call from Observe's paused branch SURVIVES them — which is precisely the gap
// that let #258 ship: the mechanism was covered and the call site was not. The same shape as
// TestProcessItem_DeleteOrphan driving the wrong event type, and as the stale-mapper retry that
// existed only in Install.
//
// So this drives the real h.Observe. The paused branch sits before the helm client is built, and
// dynamic client construction is lazy, so no apiserver is contacted.
func TestObserve_PausedBranchMakesThePauseObservable(t *testing.T) {
	t.Attr("okf-feature", "pause-composition")

	mg := pausedObj(t, "fireworks-sample", metav1.Condition{
		Type: "Ready", Status: metav1.ConditionFalse, Reason: "Unavailable",
		Message: "managed children not healthy",
	})

	rec := events.NewFakeRecorder(10)
	h := &handler{
		kubeconfig:    &rest.Config{Host: "https://api.example.invalid:6443"},
		eventRecorder: *event.NewAPIRecorder(rec),
	}

	obs, err := h.Observe(context.Background(), mg)
	if err != nil {
		t.Fatalf("Observe on a paused composition must not error: %v", err)
	}

	// The short-circuit itself: claiming up-to-date is what stops the runtime calling Update, and
	// therefore what stops the helm upgrade and the self-heal. If this regressed, the pause would
	// be reported and ineffective — worse than unreported and effective.
	if !obs.ResourceExists || !obs.ResourceUpToDate {
		t.Errorf("observation = %+v, want {exists:true upToDate:true}: a paused Observe must "+
			"report up-to-date or the runtime calls Update and the pause does nothing", obs)
	}

	// RETURNED, not written: Observe deep-copies its argument, so asserting on mg would assert
	// nothing. The runtime applies observation.Conditions after its re-fetch — covered end to end
	// by unstructured-runtime's TestObservationConditionsAreApplied, which reads back from a
	// cluster. Here we assert the handler hands over the right condition.
	// BOTH HALVES, because readiness and liveness are different axes (#241). This asserted exactly
	// ONE condition until the Synced half was added; the count is kept as an assertion rather than
	// relaxed to ">= 1" so that a third condition appearing here has to be a deliberate decision.
	if len(obs.Conditions) != 2 {
		t.Fatalf("returned %d conditions, want exactly 2 (the paused Ready AND the paused Synced)",
			len(obs.Conditions))
	}

	byType := map[string]metav1.Condition{}
	for _, cc := range obs.Conditions {
		byType[cc.Type] = cc
	}

	// The LIVENESS half. #241 asked whether a paused composition should hold back its dependents;
	// the answer was to leave Ready alone and say "nothing is converging this" on Synced, which is
	// the shape the runtime's own annotation pause already uses.
	synced, ok := byType["Synced"]
	if !ok {
		t.Fatal("no Synced condition returned: a `deps:` edge means \"wait until converged\", and a " +
			"paused composition is not converging. Without this, the only signal is a reason string " +
			"on Ready, which is what #241 declined to make consumers match on (#241)")
	}
	if synced.Status != metav1.ConditionFalse {
		t.Errorf("Synced status = %v, want False — nothing is reconciling a paused composition",
			synced.Status)
	}
	if synced.Reason != "ReconcileGracefullyPaused" {
		t.Errorf("Synced reason = %q, want ReconcileGracefullyPaused", synced.Reason)
	}

	c, ok := byType["Ready"]
	if !ok {
		t.Fatal("no Ready condition returned")
	}
	if c.Reason != "ReconcileGracefullyPaused" {
		t.Errorf("condition reason = %q, want ReconcileGracefullyPaused. A runbook gate on this "+
			"reason waits forever without it (#258).", c.Reason)
	}
	if c.Status != metav1.ConditionTrue {
		t.Errorf("condition status = %v, want True — a pause is an operator action, not a failure, "+
			"and keeping it True leaves readiness-gating consumers unaffected", c.Status)
	}

	select {
	case ev := <-rec.Events:
		if !strings.Contains(ev, "ReconciliationGracefullyPaused") {
			t.Errorf("event = %q, want ReconciliationGracefullyPaused", ev)
		}
	default:
		t.Error("no event emitted: the event is the observable both sessions ended up gating on")
	}
}
