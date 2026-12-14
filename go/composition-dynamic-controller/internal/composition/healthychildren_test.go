package composition

import (
	"context"
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// #917: status.healthyChildrenCount. These tests READ what the rollup and coverageScalars return;
// they never recompute the count. The count is taken where each child is classified, because a
// failing verdict names no converging children, so a subtraction from the evaluated total would
// count them healthy.

// kids builds n children named prefix0..prefixN-1 and returns their refs and objects.
func kids(prefix string, n int, ready, reason string, hasConds bool) ([]map[string]any, []runtime.Object) {
	var refs []map[string]any
	var objs []runtime.Object
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("%s%d", prefix, i)
		refs = append(refs, krateoRef(name))
		objs = append(objs, namedKrateoCR(name, ready, reason, hasConds))
	}
	return refs, objs
}

type kidSet struct {
	failed, converging, healthy, unevaluated, forbidden int
}

func (k kidSet) run(t *testing.T) (healthVerdict, map[string]int) {
	t.Helper()
	var refs []map[string]any
	var objs []runtime.Object
	add := func(r []map[string]any, o []runtime.Object) { refs = append(refs, r...); objs = append(objs, o...) }
	add(kids("failed", k.failed, "False", "Unavailable", true))
	add(kids("converging", k.converging, "False", "CreateOutcomeUnknown", true))
	add(kids("healthy", k.healthy, "True", "Available", true))
	add(kids("opaque", k.unevaluated, "", "", false))
	var forbidden []string
	for i := 0; i < k.forbidden; i++ {
		name := fmt.Sprintf("refused%d", i)
		forbidden = append(forbidden, name)
		refs = append(refs, krateoRef(name))
	}
	mg := &unstructured.Unstructured{Object: map[string]any{}}
	setManaged(mg, refs...)
	v := (&handler{}).rollupManagedChildren(context.Background(), fakeDynForbidding(forbidden, objs...), mg)
	return v, coverageScalars(v)
}

func TestHealthyChildrenCount(t *testing.T) {
	for _, tc := range []struct {
		name        string
		in          kidSet
		wantHealthy int
		wantTotal   int
		wantEval    int
	}{
		{"all healthy", kidSet{healthy: 6}, 6, 6, 6},
		{"some failing", kidSet{failed: 2, healthy: 4}, 4, 6, 6},
		{"some converging", kidSet{converging: 3, healthy: 4}, 4, 7, 7},
		// The motivating case: a failing verdict does not carry the converging children, so
		// evaluated - failing - converging(carried) would publish 8.
		{"10 children, 2 failed, 3 converging, 5 healthy", kidSet{failed: 2, converging: 3, healthy: 5}, 5, 10, 10},
		{"mix with unevaluated and unreadable", kidSet{failed: 1, converging: 1, healthy: 3, unevaluated: 2, forbidden: 2}, 3, 9, 5},
		{"mix, no failing, with unevaluated and unreadable", kidSet{converging: 1, healthy: 3, unevaluated: 2, forbidden: 2}, 3, 8, 4},
		{"none healthy", kidSet{failed: 2, converging: 2}, 0, 4, 4},
		{"only unevaluated", kidSet{unevaluated: 3}, 0, 3, 0},
		{"only unreadable", kidSet{forbidden: 2}, 0, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, got := tc.in.run(t)
			if got["healthyChildrenCount"] != tc.wantHealthy || v.healthy != tc.wantHealthy {
				t.Errorf("healthyChildrenCount=%d verdict.healthy=%d, want %d", got["healthyChildrenCount"], v.healthy, tc.wantHealthy)
			}
			if got["managedChildrenCount"] != tc.wantTotal || got["healthEvaluatedChildren"] != tc.wantEval {
				t.Errorf("managed=%d evaluated=%d, want %d and %d", got["managedChildrenCount"], got["healthEvaluatedChildren"], tc.wantTotal, tc.wantEval)
			}
			if got["healthyChildrenCount"] > got["healthEvaluatedChildren"] {
				t.Errorf("healthy %d exceeds evaluated %d", got["healthyChildrenCount"], got["healthEvaluatedChildren"])
			}
		})
	}
}

// An absent child (recorded, not found) is converging, so it is not healthy.
func TestHealthyChildrenCount_AbsentChildIsNotHealthy(t *testing.T) {
	mg := &unstructured.Unstructured{Object: map[string]any{}}
	setManaged(mg, krateoRef("good"), krateoRef("gone"))
	v := (&handler{}).rollupManagedChildren(context.Background(), fakeDynWith(namedKrateoCR("good", "True", "Available", true)), mg)
	if got := coverageScalars(v)["healthyChildrenCount"]; got != 1 {
		t.Errorf("healthyChildrenCount=%d, want 1 (the absent child is converging)", got)
	}
}

// Every arm that returns BEFORE the loop publishes 0, and the key is present (0 is written, not omitted).
func TestHealthyChildrenCount_EarlyReturnsPublishZero(t *testing.T) {
	absent := &unstructured.Unstructured{Object: map[string]any{}}
	empty := &unstructured.Unstructured{Object: map[string]any{}}
	_ = unstructured.SetNestedSlice(empty.Object, []any{}, "status", "managed")
	for name, mg := range map[string]*unstructured.Unstructured{"no managed key": absent, "empty managed": empty} {
		v := (&handler{}).rollupManagedChildren(context.Background(), fakeDynWith(), mg)
		got, ok := coverageScalars(v)["healthyChildrenCount"]
		if !ok || got != 0 {
			t.Errorf("%s: healthyChildrenCount=%d present=%v, want 0 present", name, got, ok)
		}
	}
}

// Zero children, directly on the arithmetic, and the clamp.
func TestCoverageScalars_HealthyZeroAndClamp(t *testing.T) {
	if got, ok := coverageScalars(healthVerdict{})["healthyChildrenCount"]; !ok || got != 0 {
		t.Errorf("zero verdict: healthyChildrenCount=%d present=%v, want 0 present", got, ok)
	}
	if got := coverageScalars(healthVerdict{total: 3, healthy: -2})["healthyChildrenCount"]; got != 0 {
		t.Errorf("negative healthy published as %d, want clamped to 0", got)
	}
	if got := coverageScalars(healthVerdict{total: 3, healthy: 3})["healthyChildrenCount"]; got != 3 {
		t.Errorf("healthy 3 published as %d", got)
	}
}
