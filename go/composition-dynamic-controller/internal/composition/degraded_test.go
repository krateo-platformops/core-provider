package composition

import (
	"context"
	"strings"
	"testing"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A chart projects status.health {ready: false, reason: Degraded}: Ready=False/Degraded for a
// composition that was Ready before, which THE CDC ENFORCES (a chart needs no marker of its own);
// for one that never was, Creating with the chart's message.

// storedReady is a composition whose stored Ready is status/reason, or none when status is "".
func storedReady(status metav1.ConditionStatus, reason string) *unstructured.Unstructured {
	mg := &unstructured.Unstructured{Object: map[string]any{}}
	if status != "" {
		if err := setReadyCondition(mg, conditionreason.Available, "stored", true); err != nil {
			panic(err)
		}
		conds, _, _ := unstructured.NestedSlice(mg.Object, "status", "conditions")
		c := conds[0].(map[string]any)
		c["status"], c["reason"] = string(status), reason
		_ = unstructured.SetNestedSlice(mg.Object, conds, "status", "conditions")
	}
	return mg
}

// once marks mg as having been Ready: status.firstReadyTime set, as the cdc stamps it.
func once(mg *unstructured.Unstructured) *unstructured.Unstructured {
	_ = unstructured.SetNestedField(mg.Object, "2026-12-01T10:00:00Z", "status", statusFirstReadyTime)
	return mg
}

// degradedPass runs one pass through the real chain, deriveReadyFromHealth -> readProjectedHealth ->
// resolveReady -> stampReady, with readiness taken the way Observe takes it: before the pass.
func degradedPass(t *testing.T, mg *unstructured.Unstructured, health map[string]any) (string, string, string) {
	t.Helper()
	if health == nil {
		unstructured.RemoveNestedField(mg.Object, "status", "health")
	} else if err := unstructured.SetNestedMap(mg.Object, health, "status", "health"); err != nil {
		t.Fatal(err)
	}
	h := &handler{} // nil kubeconfig: the rollup is skipped, the projection decides
	opts := &statusManagerOpts{message: readyMessageAvailable}
	if err := h.deriveReadyFromHealth(context.Background(), mg, opts); err != nil {
		t.Fatalf("deriveReadyFromHealth: %v", err)
	}
	return readyCondition(t, mg)
}

func degraded(reason string) map[string]any {
	return map[string]any{"ready": false, "reason": reason, "message": "1/2 parts ready"}
}

func TestDegraded_NeverReadyIsCreating(t *testing.T) {
	t.Attr("okf-feature", "projected-health")
	for name, mg := range map[string]*unstructured.Unstructured{
		"no Ready at all":            storedReady("", ""),
		"Ready=False/Creating":       storedReady(metav1.ConditionFalse, "Creating"),
		"Ready=False/InstallFailing": storedReady(metav1.ConditionFalse, "InstallFailing"),
		"Ready=Unknown/ZeroEvidence": storedReady(metav1.ConditionUnknown, "ZeroEvidence"),
	} {
		t.Run(name, func(t *testing.T) {
			st, reason, msg := degradedPass(t, mg, degraded("Degraded"))
			if st != "False" || reason != "Creating" || msg != "1/2 parts ready" {
				t.Errorf("got %s/%s %q, want False/Creating with the chart's message", st, reason, msg)
			}
		})
	}
}

func TestDegraded_StoredReadyTrueIsDegraded(t *testing.T) {
	t.Attr("okf-feature", "projected-health")
	st, reason, msg := degradedPass(t, storedReady(metav1.ConditionTrue, "Available"), degraded("Degraded"))
	if st != "False" || reason != "Degraded" || msg != "1/2 parts ready" {
		t.Errorf("got %s/%s %q, want False/Degraded with the chart's message", st, reason, msg)
	}
}

func TestDegraded_StaysDegradedAcrossPasses(t *testing.T) {
	mg := once(storedReady(metav1.ConditionFalse, "Degraded"))
	for i := 0; i < 3; i++ {
		if st, reason, _ := degradedPass(t, mg, degraded("Degraded")); st != "False" || reason != "Degraded" {
			t.Fatalf("pass %d: got %s/%s, want False/Degraded", i, st, reason)
		}
	}
}

func TestDegraded_FromReadyThenStaysThenRecovers(t *testing.T) {
	t.Attr("okf-feature", "projected-health")
	mg := storedReady(metav1.ConditionTrue, "Available")
	for i := 0; i < 2; i++ {
		if _, reason, _ := degradedPass(t, mg, degraded("Degraded")); reason != "Degraded" {
			t.Fatalf("pass %d: reason %q, want Degraded", i, reason)
		}
	}
	if st, reason, _ := degradedPass(t, mg, map[string]any{"ready": true}); st != "True" || reason != "Available" {
		t.Errorf("projected ready after Degraded: got %s/%s, want True/Available (the normal rollup)", st, reason)
	}
}

func TestDegraded_WithdrawnFallsBackToTheRollup(t *testing.T) {
	t.Attr("okf-feature", "projected-health")
	for name, health := range map[string]map[string]any{"{}": {}, "ready true": {"ready": true}, "projection removed": nil} {
		t.Run(name, func(t *testing.T) {
			st, reason, _ := degradedPass(t, storedReady(metav1.ConditionFalse, "Degraded"), health)
			if st != "True" || reason != "Available" {
				t.Errorf("got %s/%s, want True/Available: the projection no longer says Degraded", st, reason)
			}
		})
	}
}

func TestDegraded_CaseInsensitive(t *testing.T) {
	for _, spelling := range []string{"Degraded", "degraded", "DEGRADED", "dEgRaDeD"} {
		if _, reason, _ := degradedPass(t, storedReady(metav1.ConditionTrue, "Available"), degraded(spelling)); reason != "Degraded" {
			t.Errorf("%q (was Ready): reason %q, want Degraded", spelling, reason)
		}
		if _, reason, _ := degradedPass(t, storedReady("", ""), degraded(spelling)); reason != "Creating" {
			t.Errorf("%q (never Ready): reason %q, want Creating", spelling, reason)
		}
	}
}

func TestDegraded_NearMissesStayUnavailable(t *testing.T) {
	// The safe direction, as for Creating: a typo is the loud answer, even for a once-Ready composition.
	for _, r := range []string{"Degrade", "Degraded ", "Unhealthy", ""} {
		if _, reason, _ := degradedPass(t, storedReady(metav1.ConditionTrue, "Available"), degraded(r)); reason != "Unavailable" {
			t.Errorf("reason %q: got %q, want Unavailable", r, reason)
		}
	}
}

func TestDegraded_ObservedFailedChildStillWins(t *testing.T) {
	v := healthVerdict{ready: false, reason: "Unavailable", message: "managed children not healthy: Job/ns/migrate",
		failing: []string{"Job/ns/migrate"}, total: 3}
	for _, was := range []bool{true, false} {
		p := projectedHealth{present: true, ready: false, reason: "Degraded", message: "1/2 parts ready", readyBefore: was}
		out := resolveReady(p, readyMessageAvailable, v)
		if out.reason != "Unavailable" || !strings.Contains(out.message, "1/2 parts ready") || !strings.Contains(out.message, "Job/ns/migrate") {
			t.Errorf("readyBefore=%v: got %s %q, want Unavailable naming both the message and the failed child", was, out.reason, out.message)
		}
	}
}

func TestDegraded_ConvergingChildrenDoNotMaskIt(t *testing.T) {
	v := healthVerdict{ready: false, reason: "Creating", message: "1 of 3 not ready", converging: []string{"Deployment/ns/api"}, total: 3}
	p := projectedHealth{present: true, ready: false, reason: "Degraded", message: "1/2 parts ready", readyBefore: true}
	if out := resolveReady(p, readyMessageAvailable, v); out.reason != "Degraded" {
		t.Errorf("got %q, want Degraded: a converging child is not an observed failure", out.reason)
	}
}

// The rollup: a PARENT reads a child at Ready=False/Degraded as converging, never failed. The
// controls are an unmapped False reason (the converging default, today) and Unavailable (failed).
func TestDegraded_RollsUpAsConverging(t *testing.T) {
	child := func(reason string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Ready", "status": "False", "reason": reason}}}}}
	}
	if got := krateoReady(child("Degraded")); got != childConverging {
		t.Errorf("Degraded child reads %v, want childConverging", got)
	}
	if got := krateoReady(child("SomeUnmappedFalseReason")); got != childConverging {
		t.Errorf("control: an unmapped False reason reads %v, want the converging default", got)
	}
	if got := krateoReady(child("Unavailable")); got != childFailed {
		t.Errorf("control: Unavailable reads %v, want childFailed", got)
	}
}

func TestDegraded_RoundTripsToParentConverging(t *testing.T) {
	mg := storedReady(metav1.ConditionTrue, "Available")
	degradedPass(t, mg, degraded("Degraded"))
	if got := krateoReady(mg); got != childConverging {
		t.Errorf("a parent reads the stamped child as %v, want childConverging", got)
	}
}

// THE FAILED-PASS HOLE: a pass that died after writing Ready=False/HelmOperationInProgress and before
// its final write leaves a stored Ready that says nothing about the past. firstReadyTime does.
func TestDegraded_HelmOperationInProgressWithFirstReadyTimeIsDegraded(t *testing.T) {
	mg := once(storedReady(metav1.ConditionFalse, "HelmOperationInProgress"))
	if st, reason, _ := degradedPass(t, mg, degraded("Degraded")); st != "False" || reason != "Degraded" {
		t.Errorf("got %s/%s, want False/Degraded", st, reason)
	}
}

// The control: the same stored Ready without the field is a composition not known to have been Ready.
func TestDegraded_HelmOperationInProgressWithoutFirstReadyTimeIsCreating(t *testing.T) {
	if _, reason, _ := degradedPass(t, storedReady(metav1.ConditionFalse, "HelmOperationInProgress"), degraded("Degraded")); reason != "Creating" {
		t.Errorf("got %q, want Creating", reason)
	}
}

// A composition that is Degraded at the upgrade, with no field, reads Creating until it is next Ready.
func TestDegraded_DegradedWithoutFirstReadyTimeReadsCreating(t *testing.T) {
	mg := storedReady(metav1.ConditionFalse, "Degraded")
	if _, reason, _ := degradedPass(t, mg, degraded("Degraded")); reason != "Creating" {
		t.Errorf("got %q, want Creating", reason)
	}
	if hasFirstReadyTime(mg) {
		t.Error("firstReadyTime was set on a composition that is not Ready")
	}
	if st, reason, _ := degradedPass(t, mg, map[string]any{"ready": true}); st != "True" || reason != "Available" {
		t.Fatalf("got %s/%s, want True/Available", st, reason)
	}
	if !hasFirstReadyTime(mg) {
		t.Error("firstReadyTime not set when Ready=True was written")
	}
	if _, reason, _ := degradedPass(t, mg, degraded("Degraded")); reason != "Degraded" {
		t.Errorf("after the first Ready: got %q, want Degraded", reason)
	}
}

func TestFirstReadyTime(t *testing.T) {
	get := func(mg *unstructured.Unstructured) string {
		v, _, _ := unstructured.NestedString(mg.Object, "status", statusFirstReadyTime)
		return v
	}
	// Stored Ready=True without the field (a composition from before this release): backfilled from the
	// condition's lastTransitionTime, not from now.
	mg := storedReady(metav1.ConditionTrue, "Available")
	conds, _, _ := unstructured.NestedSlice(mg.Object, "status", "conditions")
	conds[0].(map[string]any)["lastTransitionTime"] = "2026-01-02T03:04:05Z"
	_ = unstructured.SetNestedSlice(mg.Object, conds, "status", "conditions")
	stampFirstReadyTime(mg)
	if got := get(mg); got != "2026-01-02T03:04:05Z" {
		t.Errorf("backfill = %q, want the condition's lastTransitionTime", got)
	}
	// Never overwritten.
	conds[0].(map[string]any)["lastTransitionTime"] = "2026-06-06T00:00:00Z"
	_ = unstructured.SetNestedSlice(mg.Object, conds, "status", "conditions")
	stampFirstReadyTime(mg)
	if got := get(mg); got != "2026-01-02T03:04:05Z" {
		t.Errorf("overwritten: %q", got)
	}
	// Not set for anything but Ready=True.
	for _, c := range []*unstructured.Unstructured{storedReady("", ""), storedReady(metav1.ConditionFalse, "Degraded"),
		storedReady(metav1.ConditionUnknown, "ZeroEvidence"), storedReady(metav1.ConditionFalse, "HelmOperationInProgress")} {
		stampFirstReadyTime(c)
		if hasFirstReadyTime(c) {
			t.Errorf("set on %v", c.Object)
		}
	}
}

// Through the real chain: the pass that stores Ready=True for the first time stamps it, once.
func TestFirstReadyTime_StampedByTheFirstReadyAndKept(t *testing.T) {
	mg := storedReady(metav1.ConditionFalse, "Creating")
	degradedPass(t, mg, map[string]any{"ready": false, "message": "x"})
	if hasFirstReadyTime(mg) {
		t.Fatal("set while not Ready")
	}
	degradedPass(t, mg, map[string]any{})
	first, _, _ := unstructured.NestedString(mg.Object, "status", statusFirstReadyTime)
	if first == "" {
		t.Fatal("not stamped by the first Ready=True")
	}
	for _, h := range []map[string]any{degraded("Degraded"), {}, degraded("Degraded"), {"ready": false, "message": "x"}} {
		degradedPass(t, mg, h)
		if got, _, _ := unstructured.NestedString(mg.Object, "status", statusFirstReadyTime); got != first {
			t.Fatalf("firstReadyTime moved: %q -> %q", first, got)
		}
	}
}
