package composition

import (
	"context"
	"strings"
	"testing"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// Diego, 2026-12-05: ZeroEvidence is split. When NO child could be assessed:
//
//	any child unreadable (Forbidden)                 -> Unknown/ChildrenForbidden   (unchanged, outranks)
//	else any child its own controller could not
//	observe (ObserveFailed, #574)                    -> Unknown/ChildrenNotObserved (new)
//	else                                             -> Unknown/ZeroEvidence        (only "nothing to judge")
//
// Owner decision 2026-12-06: a child at NotObserved is CONVERGING, so it is no longer "unassessable": any
// NotObserved child makes the parent False/Creating, and ChildrenNotObserved is reachable only via ObserveFailed.
//
// Asserted through rollupManagedChildren, whose reason is what resolveReady and stampReady act on.
func TestRollup_NothingAssessedSplitsIntoThreeReasons(t *testing.T) {
	h := &handler{}
	opaque := func(n string) *unstructured.Unstructured { return namedKrateoCR(n, "", "", false) } // noReadyCondition
	notObs := func(n string) *unstructured.Unstructured { return namedKrateoCR(n, "Unknown", "NotObserved", true) }
	obsFailed := func(n string) *unstructured.Unstructured { return namedKrateoCR(n, "False", "ObserveFailed", true) }

	for _, tc := range []struct {
		name      string
		forbidden []string
		objs      []*unstructured.Unstructured
		want      string
	}{
		{"all children NotObserved (converging since 2026-12-06)", nil, []*unstructured.Unstructured{notObs("a"), notObs("b")}, "Creating"},
		{"all children ObserveFailed", nil, []*unstructured.Unstructured{obsFailed("a"), obsFailed("b")}, "ChildrenNotObserved"},
		{"all children noReadyCondition", nil, []*unstructured.Unstructured{opaque("a"), opaque("b")}, "ZeroEvidence"},
		{"mixed NotObserved and noReadyCondition", nil, []*unstructured.Unstructured{notObs("a"), opaque("b")}, "Creating"},
		{"mixed ObserveFailed and noReadyCondition", nil, []*unstructured.Unstructured{obsFailed("a"), opaque("b")}, "ChildrenNotObserved"},
		{"mixed Forbidden and ObserveFailed", []string{"a"}, []*unstructured.Unstructured{obsFailed("b")}, "ChildrenForbidden"},
		{"mixed Forbidden, ObserveFailed and noReadyCondition", []string{"a"}, []*unstructured.Unstructured{obsFailed("b"), opaque("c")}, "ChildrenForbidden"},
		{"Forbidden and noReadyCondition", []string{"a"}, []*unstructured.Unstructured{opaque("b")}, "ChildrenForbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mg := &unstructured.Unstructured{Object: map[string]any{}}
			var refs []map[string]any
			for _, n := range tc.forbidden {
				refs = append(refs, krateoRef(n))
			}
			var objs []runtime.Object
			for _, o := range tc.objs {
				refs = append(refs, krateoRef(o.GetName()))
				objs = append(objs, o)
			}
			setManaged(mg, refs...)
			v := h.rollupManagedChildren(context.Background(), fakeDynForbidding(tc.forbidden, objs...), mg)
			if v.ready || v.reason != tc.want {
				t.Fatalf("ready=%v reason=%q, want Unknown/%s", v.ready, v.reason, tc.want)
			}
		})
	}
}

// The reason must reach the condition, not just the rollup (#430's lesson): resolveReady keeps it, the
// message names the children their own controller could not observe, stampReady writes Ready=Unknown, and
// a blueprint's projected ready=true is honoured as for ZeroEvidence.
func TestChildrenNotObservedReachesTheConditionAsUnknownAndNamesTheChildren(t *testing.T) {
	h := &handler{}
	mg := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "composition.krateo.io/v0-1-0",
		"kind": "Portal", "metadata": map[string]any{"name": "p", "namespace": "ns"}}}
	setManaged(mg, krateoRef("stuck-one"), krateoRef("stuck-two"), krateoRef("opaque"))
	v := h.rollupManagedChildren(context.Background(), fakeDynWith(
		namedKrateoCR("stuck-one", "False", "ObserveFailed", true),
		namedKrateoCR("stuck-two", "False", "ObserveFailed", true),
		namedKrateoCR("opaque", "", "", false)), mg)
	if v.reason != ReasonChildrenNotObserved {
		t.Fatalf("rollup reason = %q, want %q", v.reason, ReasonChildrenNotObserved)
	}

	out := resolveReady(projectedHealth{}, readyMessageAvailable, v)
	if out.reason != ReasonChildrenNotObserved {
		t.Fatalf("resolveReady turned ChildrenNotObserved into %q", out.reason)
	}
	for _, n := range []string{"stuck-one", "stuck-two"} {
		if !strings.Contains(out.message, n) {
			t.Errorf("the condition message does not name child %q: %s", n, out.message)
		}
	}
	if strings.Contains(out.message, "opaque") {
		t.Errorf("the message names the child that merely publishes no readiness: %s", out.message)
	}
	if err := stampReady(mg, out, true); err != nil {
		t.Fatal(err)
	}
	conds, _, _ := unstructured.NestedSlice(mg.Object, "status", "conditions")
	cm, _ := conds[0].(map[string]any)
	if stringField(cm, "status") != "Unknown" || stringField(cm, "reason") != ReasonChildrenNotObserved {
		t.Errorf("Ready = %s/%s, want Unknown/ChildrenNotObserved", stringField(cm, "status"), stringField(cm, "reason"))
	}

	// A projected ready=true is evidence, exactly as for ZeroEvidence and ChildrenForbidden: Available.
	out = resolveReady(projectedHealth{present: true, ready: true}, readyMessageAvailable, v)
	if out.reason != "Available" {
		t.Errorf("with ready=true projected: %q, want Available", out.reason)
	}
}

// CONTROL: below the all-or-nothing case the verdict does not move. An ObserveFailed child beside an
// assessed healthy one stays Available, and the not-observed child is still named. (A NotObserved child
// no longer does: it is converging, see TestRollup_ANotObservedChildHoldsTheParentAtCreating.)
func TestRollup_AnObserveFailedChildBesideAHealthyOneStaysAvailable(t *testing.T) {
	h := &handler{}
	mg := &unstructured.Unstructured{Object: map[string]any{}}
	setManaged(mg, krateoRef("stuck"), krateoRef("good"))
	v := h.rollupManagedChildren(context.Background(), fakeDynWith(
		namedKrateoCR("stuck", "False", "ObserveFailed", true),
		namedKrateoCR("good", "True", "Available", true)), mg)
	if !v.ready || v.reason != "Available" {
		t.Fatalf("ready=%v reason=%q, want Available", v.ready, v.reason)
	}
	if len(v.unobservable) != 1 {
		t.Errorf("unobservable = %v, want the stuck child", v.unobservable)
	}
}

// A PARENT reading a child composition at Unknown/ChildrenNotObserved reads it converging: the default
// arm, like ChildrenForbidden. Not unevaluated (which would roll up as healthy and let the gate pass),
// and not failed. CONTROL: the sibling ZeroEvidence reads unevaluated, so the two are told apart.
func TestParentReadsAChildAtChildrenNotObservedAsConverging(t *testing.T) {
	if ev := krateoEval(childComposition("c", "Unknown", "ChildrenNotObserved")); ev.state != childConverging {
		t.Errorf("a child at Unknown/ChildrenNotObserved reads state %d, want childConverging (%d)", ev.state, childConverging)
	}
	if ev := krateoEval(childComposition("c", "Unknown", "ChildrenForbidden")); ev.state != childConverging {
		t.Errorf("control: a child at Unknown/ChildrenForbidden reads state %d, want childConverging (%d)", ev.state, childConverging)
	}
	if ev := krateoEval(childComposition("c", "Unknown", "ZeroEvidence")); ev.state != childUnevaluated {
		t.Errorf("control: a child at Unknown/ZeroEvidence reads state %d, want childUnevaluated (%d)", ev.state, childUnevaluated)
	}
	// And the published class says so.
	for _, r := range conditionreason.Table() {
		if r.String() == "ChildrenNotObserved" {
			if got := rollupVerdict(t, r); got != "converging" {
				t.Errorf("ChildrenNotObserved parent verdict = %q, want converging", got)
			}
			if r.Since() != conditionreason.Unreleased || r.Reclassified() != nil {
				t.Errorf("ChildrenNotObserved is a new row: Since=%q Reclassified=%v", r.Since(), r.Reclassified())
			}
			return
		}
	}
	t.Fatal("control: ChildrenNotObserved is not in Table")
}

// Owner decision 2026-12-06: a child at Ready=Unknown/NotObserved is CONVERGING, whoever wrote it. A healthy
// sibling does not change that: the parent is held at False/Creating until a pass judges the child.
func TestRollup_ANotObservedChildHoldsTheParentAtCreating(t *testing.T) {
	h := &handler{}
	mg := &unstructured.Unstructured{Object: map[string]any{}}
	setManaged(mg, krateoRef("stuck"), krateoRef("good"))
	v := h.rollupManagedChildren(context.Background(), fakeDynWith(
		notObservedChild(t, "stuck"),
		namedKrateoCR("good", "True", "Available", true)), mg)
	if v.ready || v.reason != "Creating" {
		t.Fatalf("ready=%v reason=%q, want False/Creating", v.ready, v.reason)
	}
	if len(v.unobservable) != 0 {
		t.Errorf("unobservable = %v: a NotObserved child is converging, not unevaluated", v.unobservable)
	}
}

// The arm itself: NotObserved reads converging, in every status and for a composition child as for any other;
// ObserveFailed and ZeroEvidence are exactly as before (unevaluated, with their causes).
func TestKrateoEval_NotObservedIsConverging_ObserveFailedUnchanged(t *testing.T) {
	for _, status := range []string{"Unknown", "False"} {
		if ev := krateoEval(namedKrateoCR("c", status, "NotObserved", true)); ev.state != childConverging {
			t.Errorf("a child at Ready=%s/NotObserved reads state %d, want childConverging (%d)", status, ev.state, childConverging)
		}
	}
	if ev := krateoEval(childComposition("c", "Unknown", "NotObserved")); ev.state != childConverging {
		t.Errorf("a composition child at Unknown/NotObserved reads state %d, want childConverging", ev.state)
	}
	if ev := krateoEval(namedKrateoCR("c", "False", "ObserveFailed", true)); ev.state != childUnevaluated || ev.cause != causeNotObserved {
		t.Errorf("ObserveFailed reads %+v, want unevaluated/notObserved (unchanged)", ev)
	}
	if ev := krateoEval(namedKrateoCR("c", "Unknown", "ZeroEvidence", true)); ev.state != childUnevaluated || ev.cause != causeNoEvidenceBelow {
		t.Errorf("ZeroEvidence reads %+v, want unevaluated/noEvidenceBelow (unchanged)", ev)
	}
}
