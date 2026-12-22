//go:build envtest

package composition

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #842, against a real apiserver and the real handler: a composition whose graceful pause was removed.

func (a *arm636) seedPaused842(readyStatus string, pending bool) {
	a.t.Helper()
	if pending {
		a.edit(func(u *unstructured.Unstructured) { u.Object["spec"] = map[string]any{"k": "v2", "hookns": a.ns} })
	}
	u := a.get()
	og := u.GetGeneration()
	if pending {
		og-- // the stamp #836 made when the change arrived: the generation the conditions last described
	}
	u.Object["status"] = map[string]any{
		"observedGeneration": og,
		"conditions": []any{
			map[string]any{"type": "Ready", "status": readyStatus, "reason": "ReconcileGracefullyPaused", "message": "paused", "lastTransitionTime": "2026-12-05T10:00:00Z"},
			map[string]any{"type": "Synced", "status": "False", "reason": "ReconcileGracefullyPaused", "message": "paused", "lastTransitionTime": "2026-12-05T10:00:00Z"},
		},
	}
	if _, err := a.e.dyn.Resource(gvr636).Namespace(a.ns).UpdateStatus(a.e.ctx, u, metav1.UpdateOptions{}); err != nil {
		a.t.Fatal(err)
	}
}

func (a *arm636) assertReset842(og int64, ogFound bool) {
	a.t.Helper()
	u := a.get()
	if got := condStr(condOf(u, "Ready")); got != "Unknown/NotObserved" {
		a.t.Errorf("stored Ready = %s, want Unknown/NotObserved", got)
	}
	if got := condStr(condOf(u, "Synced")); got == "False/ReconcileGracefullyPaused" || got != "Unknown/NotObserved" {
		a.t.Errorf("stored Synced = %s, want Unknown/NotObserved", got)
	}
	gotOg, found, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
	if found != ogFound || gotOg != og {
		a.t.Errorf("observedGeneration = %d (found %v), want %d (found %v): the reset is not a verdict and stamps nothing", gotOg, found, og, ogFound)
	}
}

// Tests 1 and 4: paused with a change pending (Unknown/ReconcileGracefullyPaused, stamp behind generation),
// the annotation never present again, and Observe fails before it stamps a Ready.
func TestEnvtest_842_PendingPauseResumedThenObserveErrors(t *testing.T) {
	e := start636(t)
	a := e.arm(t, "resume-pending", getter636{ann: map[string]string{}})
	a.create646(nil)
	a.seedPaused842("Unknown", true)
	stored := a.get()
	og, _, _ := unstructured.NestedInt64(stored.Object, "status", "observedGeneration")
	a.h.packageInfoGetter = refusedGetter{}
	stop := a.watchWrites831()
	if _, err := a.h.Observe(e.ctx, stored); err == nil {
		t.Fatal("control: Observe was expected to fail before stamping Ready")
	}
	time.Sleep(time.Second) // the watch delivers asynchronously
	writes := stop()
	a.assertReset842(og, true) // test 4: the stamp is exactly what was stored
	if n := countNotObserved842(writes); n != 1 {
		t.Errorf("the reset was written %d times, want exactly one status write (%v)", n, writes)
	}
}

// Test 2: the True branch, nothing pending.
func TestEnvtest_842_TruePauseResumedThenObserveErrors(t *testing.T) {
	t.Attr("okf-feature", "pause-composition")
	e := start636(t)
	a := e.arm(t, "resume-true", getter636{ann: map[string]string{}})
	a.create646(nil)
	a.seedPaused842("True", false)
	og, _, _ := unstructured.NestedInt64(a.get().Object, "status", "observedGeneration")
	a.h.packageInfoGetter = refusedGetter{}
	if _, err := a.h.Observe(e.ctx, a.get()); err == nil {
		t.Fatal("control: Observe was expected to fail before stamping Ready")
	}
	a.assertReset842(og, true)
}

func countNotObserved842(ws []write831) int {
	n := 0
	for _, w := range ws {
		if w.ready == "Unknown/NotObserved" {
			n++
		}
	}
	return n
}

// Test 3: a resumed composition whose pass goes on to stamp a real Ready writes NO intermediate
// NotObserved: every state the apiserver served is read off a watch.
func TestEnvtest_842_AResumedPassThatStampsARealReadyNeverWritesNotObserved(t *testing.T) {
	e := start636(t)
	a := e.arm(t, "resume-stamps", getter636{ann: map[string]string{}})
	a.create646(nil)
	stop := a.run636()
	waitUntil(t, "Ready=True", 120*time.Second, func() bool {
		u := a.get()
		og, ready := reportsReadiness(u)
		return ready != nil && ready.Status == "True" && og == u.GetGeneration() && og >= 1
	})
	stop()
	// What a pause leaves, with the annotation gone.
	u := a.get()
	conds := u.Object["status"].(map[string]any)["conditions"].([]any)
	for _, c := range conds {
		m := c.(map[string]any)
		switch m["type"] {
		case "Ready":
			m["reason"], m["status"] = "ReconcileGracefullyPaused", "True"
		case "Synced":
			m["reason"], m["status"] = "ReconcileGracefullyPaused", "False"
		}
	}
	if _, err := a.e.dyn.Resource(gvr636).Namespace(a.ns).UpdateStatus(a.e.ctx, u, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := condStr(condOf(a.get(), "Ready")); got != "True/ReconcileGracefullyPaused" {
		t.Fatalf("control: Ready = %s", got)
	}
	stopWatch := a.watchWrites831()
	if _, err := a.h.Observe(e.ctx, a.get()); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	time.Sleep(time.Second)
	writes := stopWatch()
	if n := countNotObserved842(writes); n != 0 {
		t.Errorf("Ready=Unknown/NotObserved was written %d times before the real Ready (%v)", n, writes)
	}
	if got := condStr(condOf(a.get(), "Ready")); got != "True/Available" {
		t.Errorf("Ready = %s, want True/Available (writes %v)", got, writes)
	}
}
