package compositiondefinitions

import (
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/restactionrbac"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// #885: a Roles pass applied for one version must not satisfy the definition's own pass for another.
// The digest hashes only the rows, which a chart-version change leaves as they were, so keyed by
// digest alone the new version's Roles were never kicked, and retiring the old version deleted the
// only ones.
func TestNoteObserved885_AVersionChangeWithUnchangedRowsKicks(t *testing.T) {
	oldGVR := planGVR
	newGVR := schema.GroupVersionResource{Group: planGVR.Group, Version: "v1-0-1", Resource: planGVR.Resource}
	def := types.NamespacedName{Namespace: "default", Name: "d"}
	plan := &apiRefPlan{digest: "D"}

	p := newAPIRefPlanner(planDyn(), func() *restactionrbac.Client { return nil })
	var kicks int
	p.kick = func(types.NamespacedName) { kicks++ }

	// The Roles reconciler ran on the stale status: it applied the OLD version's Roles.
	p.markApplied(def, deploy.ApiRefRBACName(oldGVR), plan.digest)

	// Control: the same version with the same rows is applied; nothing to ask.
	p.noteObserved(def, deploy.ApiRefRBACName(oldGVR), plan)
	if kicks != 0 {
		t.Fatalf("same version, same digest kicked %d times; want 0", kicks)
	}
	// The definition's own pass now observes the NEW version with the same rows digest.
	p.noteObserved(def, deploy.ApiRefRBACName(newGVR), plan)
	if kicks != 1 {
		t.Fatalf("new version with the old version's digest kicked %d times; want 1 (its Roles were never written)", kicks)
	}
	// Once the new version's Roles are applied, it settles.
	p.markApplied(def, deploy.ApiRefRBACName(newGVR), plan.digest)
	p.noteObserved(def, deploy.ApiRefRBACName(newGVR), plan)
	if kicks != 1 {
		t.Fatalf("applied for the new version still kicked (%d)", kicks)
	}
	// Bump-revert-bump, rows unchanged: the record follows the LATEST apply, not everything applied. A's
	// first pass is left behind; once B is applied, observing A must kick, and so must B after A.
	kicks = 0
	nameA, nameB := deploy.ApiRefRBACName(oldGVR), deploy.ApiRefRBACName(newGVR)
	p = newAPIRefPlanner(planDyn(), func() *restactionrbac.Client { return nil })
	p.kick = func(types.NamespacedName) { kicks++ }
	p.markApplied(def, nameA, plan.digest) // pass for A
	for i, s := range []struct{ name string }{{nameB}, {nameA}, {nameB}} {
		before := kicks
		p.noteObserved(def, s.name, plan)
		if kicks != before+1 {
			t.Fatalf("step %d: observing %s after another version was applied did not kick", i+1, s.name)
		}
		p.markApplied(def, s.name, plan.digest)
		p.noteObserved(def, s.name, plan)
		if kicks != before+1 {
			t.Fatalf("step %d: %s applied still kicks", i+1, s.name)
		}
	}
	// A changed digest for the same version still kicks.
	before := kicks
	p.noteObserved(def, nameB, &apiRefPlan{digest: "E"})
	if kicks != before+1 {
		t.Fatalf("changed digest did not kick")
	}
}
