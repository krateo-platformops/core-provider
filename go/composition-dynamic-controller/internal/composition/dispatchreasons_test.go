package composition

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #857: DispatchedButNotObserved is failed but not a latch. rest-dynamic-controller's observeDispatch
// (oasgen-provider cf01a0ef) keeps observing after the miss count is reached, and a later find goes to
// Available with no edit. The parent fails while the child sits at the reason and recovers on the next
// pass once the same child reads Ready=True/Available.
func TestRollup_DispatchedButNotObservedFailsThenRecovers(t *testing.T) {
	ref := map[string]any{"apiVersion": "composition.krateo.io/v0-1-0", "resource": "portals", "name": "d", "namespace": "ns"}
	h := &handler{}
	mg := &unstructured.Unstructured{Object: map[string]any{}}
	setManaged(mg, ref)

	v := h.rollupManagedChildren(context.Background(), fakeDynWith(childComposition("d", "False", "DispatchedButNotObserved")), mg)
	if v.ready || v.reason != "Unavailable" {
		t.Fatalf("a child at DispatchedButNotObserved must fail the parent: ready=%v reason=%s", v.ready, v.reason)
	}
	if len(v.failing) != 1 || v.failing[0] != "portals/ns/d (DispatchedButNotObserved)" {
		t.Errorf("the parent must name the child and the reason: failing=%v", v.failing)
	}

	if ev := krateoEval(childComposition("d", "True", "Available")); ev.state != childHealthy {
		t.Errorf("the same child at Ready=True/Available must read healthy: state %d", ev.state)
	}
	v = h.rollupManagedChildren(context.Background(), fakeDynWith(childComposition("d", "True", "Available")), mg)
	if !v.ready || v.reason != "Available" || len(v.failing) != 0 {
		t.Fatalf("the parent must recover with no latch: ready=%v reason=%s failing=%v", v.ready, v.reason, v.failing)
	}
}

// A child's Ready=False/DispatchedButNotObserved and CorrelationTokenMissing are FAILED and named by
// reason. Both are rest-dynamic-controller literals with no plumbing constant, so they are pinned here
// with the source they were read from: oasgen-provider tag 1.7.0,
// go/rest-dynamic-controller/internal/controllers/dispatch.go:297 (DispatchedButNotObserved) and :165
// (CorrelationTokenMissing). Each is condition.Unavailable() with its reason overwritten, which is why
// the Unavailable arm misses them. Follow-up: a contract test against oasgen's generated reason table
// replaces these hand-pinned literals.
func TestKrateoEval_DispatchReasonsFailed(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason string
		want                 childState
		wantDetail           string
	}{
		{"oasgen 1.7.0 dispatch.go:297", "False", "DispatchedButNotObserved", childFailed, "DispatchedButNotObserved"},
		{"oasgen 1.7.0 dispatch.go:165", "False", "CorrelationTokenMissing", childFailed, "CorrelationTokenMissing"},
		{"CONTROL existing Unavailable arm", "False", "Unavailable", childFailed, ""},
		{"CONTROL clears on next read", "False", "PartialFieldMergeUnavailable", childConverging, ""},
		{"CONTROL status-sensitive", "True", "DispatchedButNotObserved", childHealthy, ""},
		{"CONTROL status-sensitive", "True", "CorrelationTokenMissing", childHealthy, ""},
	} {
		ev := krateoEval(childComposition("c", tc.status, tc.reason))
		if ev.state != tc.want || ev.detail != tc.wantDetail {
			t.Errorf("%s: Ready=%s/%s: state %d detail %q; want %d %q", tc.name, tc.status, tc.reason, ev.state, ev.detail, tc.want, tc.wantDetail)
		}
	}
}
