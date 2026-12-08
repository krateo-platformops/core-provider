package deploy

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #812 stage 2, design section 10 assumption 4: the RBAC granter keeps an older controller version's
// ServiceAccount as a subject and ADDS the current one, so a derived binding can carry two subjects. This
// reads what the two existing sweeps do with one, against the shape the granter writes.
//
// Measured, and pinned here so a change to either sweep is seen:
//
//   - FindDanglingControllerBindings (soleServiceAccountSubject) does NOT report a two-subject binding,
//     even when one of the two ServiceAccounts is retired and absent. The safe direction: nothing is
//     removed that another subject still needs. The cost: a retired subject on a two-subject binding stays
//     until the stale-rule follow-up (#814) removes it.
//   - ResubjectDerivedRBAC, run at the retirement of the old version, rewrites the retired subject to the
//     current one WITHOUT checking that the current one is already present, so the binding ends with the
//     current ServiceAccount twice. RBAC accepts duplicate subjects; it grants the same thing. The granter
//     never writes the duplicate (UnionSubjects), only this sweep does.
func TestGranterTwoSubjectBindingAgainstTheDanglingAndResubjectSweeps(t *testing.T) {
	ctx := context.Background()
	retired, current := mgmtNS+"/portals-v1-8-31", mgmtNS+"/portals-v1-8-32"

	t.Run("dangling sweep leaves it alone", func(t *testing.T) {
		dyn := danglingClient(
			dBinding("app-ns", "two", "Role", "two", nil, retired, current),
			dBinding("app-ns", "two-rev", "Role", "two-rev", nil, current, retired),
			// Control: the same retired subject ALONE is found, so the sweep can see this shape at all.
			dBinding("app-ns", "one", "Role", "one", nil, retired),
		)
		found, _, err := FindDanglingControllerBindings(ctx, portalsOpts(dyn))
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != 1 || found[0].Name != "one" {
			t.Errorf("found %v, want only the single-subject control binding", found)
		}
	})

	t.Run("resubject leaves the current subject twice", func(t *testing.T) {
		// The derived suffix is the safety predicate of the sweep, so the fixture carries it. The retired and
		// the current versions are the ones of resubject_test.go.
		dyn := danglingClient(dBinding("app-ns", "two"+DerivedRBACNameSuffix, "Role", "two", nil, mgmtNS+"/"+oldSA, mgmtNS+"/"+newSA))
		repaired, err := ResubjectDerivedRBAC(ctx, ResubjectOptions{DynamicClient: dyn, Namespace: mgmtNS, OldGVR: oldPortalGVR, NewGVR: newPortalGVR})
		if err != nil || repaired != 1 {
			t.Fatalf("repaired %d, err %v, want 1", repaired, err)
		}
		got, err := dyn.Resource(roleBindingGVR).Namespace("app-ns").Get(ctx, "two"+DerivedRBACNameSuffix, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		subjects, _, _ := unstructured.NestedSlice(got.Object, "subjects")
		if len(subjects) != 2 {
			t.Fatalf("subjects = %v", subjects)
		}
		for _, s := range subjects {
			if s.(map[string]any)["name"] != newSA {
				t.Errorf("a subject is %v, want both to be %s (the retired one rewritten onto the one already there)", s, newSA)
			}
		}
	})
}
