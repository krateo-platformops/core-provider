package composition

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #831: a paused child with a spec change behind the pause (Ready=Unknown) rolls up HEALTHY, as the paused
// child with nothing pending (Ready=True) does. Neither failed nor converging: converging would hold the
// parent at Creating for as long as the child is paused.
func TestKrateoEval_PausedUnknownIsHealthy_831(t *testing.T) {
	for _, c := range []struct {
		name           string
		status, reason string
		want           childState
	}{
		{"graceful pause, change pending", "Unknown", "ReconcileGracefullyPaused", childHealthy},
		{"krateo.io/paused, change pending", "Unknown", "ReconcilePaused", childHealthy},
		{"graceful pause, nothing pending (the True form)", "True", "ReconcileGracefullyPaused", childHealthy},
		// Keyed on the reason, never on bare Unknown: a child that is merely not assessed keeps its own bucket.
		{"Unknown with another reason is not the pause", "Unknown", "SomethingElse", childConverging},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := krateoReady(krateoCR(c.status, c.reason, true)); got != c.want {
				t.Errorf("Ready=%s/%s reads %v, want %v", c.status, c.reason, got, c.want)
			}
		})
	}
}

func pausedObj831(gen int64, stored *int64, readyStatus, readyReason string) *unstructured.Unstructured {
	u := obj831(gen, stored)
	if readyReason != "" {
		_ = unstructured.SetNestedSlice(u.Object, []any{
			map[string]any{"type": "Ready", "status": readyStatus, "reason": readyReason, "lastTransitionTime": "2026-12-05T10:00:00Z"},
		}, "status", "conditions")
	}
	return u
}

// pausePending: generation ahead of what the conditions describe, or the stored Ready is already the
// Unknown (the stamp made the generations equal, and the change is still not applied).
func TestPausePending_831(t *testing.T) {
	t.Attr("okf-feature", "pause-composition")
	i := func(v int64) *int64 { return &v }
	for _, c := range []struct {
		name string
		mg   *unstructured.Unstructured
		want bool
	}{
		{"nothing pending: generations equal, Ready True", pausedObj831(2, i(2), "True", "Available"), false},
		{"nothing pending: the pause already recorded as True", pausedObj831(2, i(2), "True", "ReconcileGracefullyPaused"), false},
		{"a spec change: generation ahead", pausedObj831(3, i(2), "True", "Available"), true},
		{"never reconciled: no observedGeneration", pausedObj831(1, nil, "", ""), true},
		{"already recorded pending: generations equal but Ready Unknown/ReconcileGracefullyPaused", pausedObj831(3, i(3), "Unknown", "ReconcileGracefullyPaused"), true},
		{"Unknown with another reason is not it", pausedObj831(3, i(3), "Unknown", "ZeroEvidence"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := pausePending(c.mg); got != c.want {
				t.Errorf("pausePending = %v, want %v", got, c.want)
			}
		})
	}
}
