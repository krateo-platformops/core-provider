//go:build envtest

// A projected Degraded, against a real apiserver: the STORED Ready (a GET, not the in-memory object)
// and its lastTransitionTime. installer detects a permanently degraded composition by the time since
// Ready's lastTransitionTime, so it must be stamped once, at the True->False transition, and not
// move while the reason stays Degraded, whatever the message does.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use -p path 1.36.0) \
//	go test -tags envtest ./internal/composition/ -run Envtest_Degraded -v
package composition

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestEnvtest_Degraded_LastTransitionTimeIsStampedOnce(t *testing.T) {
	e := start636(t)
	a := e.arm(t, "nsdegraded", getter636{})
	stored := map[string]any{"conditions": []any{map[string]any{
		"type": "Ready", "status": "True", "reason": "Available", "message": "Composition is up-to-date",
		"lastTransitionTime": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
	}}}
	a.create646(stored)

	// pass is one Observe-shaped pass: read the stored object, derive Ready from the projection,
	// write the status back. The handler has no kubeconfig, so the projection decides.
	pass := func(health map[string]any) *metav1.Condition {
		t.Helper()
		u := a.get()
		if health == nil {
			unstructured.RemoveNestedField(u.Object, "status", "health")
		} else if err := unstructured.SetNestedMap(u.Object, health, "status", "health"); err != nil {
			t.Fatal(err)
		}
		h := &handler{}
		if err := h.deriveReadyFromHealth(context.Background(), u,
			&statusManagerOpts{message: readyMessageAvailable, readyBefore: readyBeforePass(u)}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.dyn.Resource(gvr636).Namespace(a.ns).UpdateStatus(e.ctx, u, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		c := condOf(a.get(), "Ready") // the STORED condition
		if c == nil {
			t.Fatal("no stored Ready")
		}
		return c
	}

	first := pass(map[string]any{"ready": false, "reason": "Degraded", "message": "1/2 child pods ready"})
	if first.Status != metav1.ConditionFalse || first.Reason != "Degraded" || first.Message != "1/2 child pods ready" {
		t.Fatalf("stored Ready = %s/%s %q, want False/Degraded with the chart's message", first.Status, first.Reason, first.Message)
	}
	if time.Since(first.LastTransitionTime.Time) > 30*time.Minute {
		t.Fatalf("lastTransitionTime %v was not stamped at the True->False transition", first.LastTransitionTime)
	}

	for _, msg := range []string{"0/2 child pods ready", "1/2 child pods ready", "1/2 child pods ready", "0/2 child pods ready"} {
		time.Sleep(1100 * time.Millisecond) // lastTransitionTime has one-second resolution
		c := pass(map[string]any{"ready": false, "reason": "Degraded", "message": msg})
		if c.Status != metav1.ConditionFalse || c.Reason != "Degraded" || c.Message != msg {
			t.Fatalf("stored Ready = %s/%s %q, want False/Degraded %q", c.Status, c.Reason, c.Message, msg)
		}
		if !c.LastTransitionTime.Equal(&first.LastTransitionTime) {
			t.Fatalf("lastTransitionTime moved from %v to %v on a message-only change (%q): installer measures how long it has been degraded from it",
				first.LastTransitionTime, c.LastTransitionTime, msg)
		}
	}

	// And the way out: the chart recovers, Ready goes True, a new transition is stamped.
	time.Sleep(1100 * time.Millisecond)
	c := pass(map[string]any{})
	if c.Status != metav1.ConditionTrue || c.Reason != "Available" {
		t.Fatalf("stored Ready = %s/%s after the projection was withdrawn, want True/Available", c.Status, c.Reason)
	}
	if !c.LastTransitionTime.After(first.LastTransitionTime.Time) {
		t.Errorf("lastTransitionTime did not move on the False->True transition: %v", c.LastTransitionTime)
	}
}
