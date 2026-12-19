package manager

import (
	"testing"

	"github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	ctrlevent "github.com/krateo-platformops/unstructured-runtime/pkg/controller/event"
)

// The annotations this controller adds to unstructured-runtime's own four. unstructured-runtime
// ignores an annotation-only update (same spec, new resourceVersion) unless the annotation is watched,
// so dropping one of these makes a person's edit wait for the next resync again (see
// TestEnvtest_AnnotationOnlyEditsReachTheReconciler for the behaviour, against the real runtime).
//
// The runtime's four are not asserted here because the runtime keeps them in an unexported option;
// the envtest asserts that its Observe-on-any ones still fire next to these.
func TestWatchedAnnotations_NamesTheUnwatchedCompositionAnnotations(t *testing.T) {
	want := map[string]ctrlevent.AnnotationEvent{
		"krateo.io/gracefully-paused":            {EventType: ctrlevent.Observe, Annotation: meta.AnnotationKeyReconciliationGracefullyPaused, OnAction: ctrlevent.OnAny},
		"krateo.io/hooks-unverified":             {EventType: ctrlevent.Observe, Annotation: meta.AnnotationKeyHooksUnverified, OnAction: ctrlevent.OnAny},
		"krateo.io/interrupted-install-recovery": {EventType: ctrlevent.Observe, Annotation: meta.AnnotationKeyInterruptedInstallRecovery, OnAction: ctrlevent.OnAny},
		"krateo.io/reconcile-requested-at":       {EventType: ctrlevent.Observe, Annotation: meta.AnnotationKeyReconcileRequestedAt, OnAction: ctrlevent.OnAny},
	}
	got := watchedAnnotations()
	if len(got) != len(want) {
		t.Fatalf("watchedAnnotations() = %+v, want exactly %d entries", got, len(want))
	}
	for _, g := range got {
		w, ok := want[g.Annotation]
		if !ok || g != w {
			t.Errorf("unexpected entry %+v", g)
		}
		delete(want, g.Annotation)
	}
	for k := range want {
		t.Errorf("annotation %s is not watched: an edit of it would be seen only at the next resync", k)
	}
}
