package composition

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
)

// #842: a pass that is not gracefully paused retracts the cdc's stored pause conditions.

func pauseObj842(ready [2]string, syncedPaused bool, og *int64, annotations map[string]string) *unstructured.Unstructured {
	conds := []any{map[string]any{"type": "Ready", "status": ready[0], "reason": ready[1], "message": "m", "lastTransitionTime": "2026-12-05T10:00:00Z"}}
	if syncedPaused {
		conds = append(conds, map[string]any{"type": "Synced", "status": "False", "reason": "ReconcileGracefullyPaused", "message": "m", "lastTransitionTime": "2026-12-05T10:00:00Z"})
	}
	status := map[string]any{"conditions": conds, "observedAnnotationsDigest": "stale"}
	if og != nil {
		status["observedGeneration"] = *og
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "composition.krateo.io/v1", "kind": "Firework",
		"metadata": map[string]any{"name": "fw", "namespace": "ns", "generation": int64(2)},
		"status":   status,
	}}
	u.SetAnnotations(annotations)
	return u
}

func int64p(v int64) *int64 { return &v }

func condStr842(u *unstructured.Unstructured, typ string) string {
	c := condOf(u, typ)
	if c == nil {
		return "absent"
	}
	return string(c.Status) + "/" + c.Reason
}

// TestResumeReset_842_BothPauseStatusesBecomeNotObservedWithSynced is tests 1 and 2 at the unit level: the
// Unknown (change pending) and the True (nothing pending) pause Ready both become Unknown/NotObserved, and
// Synced=False/ReconcileGracefullyPaused is replaced in the same mutation.
func TestResumeReset_842_BothPauseStatusesBecomeNotObservedWithSynced(t *testing.T) {
	for _, ready := range [][2]string{{"Unknown", "ReconcileGracefullyPaused"}, {"True", "ReconcileGracefullyPaused"}} {
		t.Run(ready[0], func(t *testing.T) {
			u := pauseObj842(ready, true, int64p(2), nil)
			changed, err := applyResumeReset(u)
			if err != nil || !changed {
				t.Fatalf("applyResumeReset = %v, %v; want true, nil", changed, err)
			}
			if got := condStr842(u, "Ready"); got != "Unknown/"+conditionreason.ReadyNotObserved.String() {
				t.Errorf("Ready = %s, want Unknown/NotObserved", got)
			}
			if got := condStr842(u, "Synced"); got != "Unknown/NotObserved" {
				t.Errorf("Synced = %s, want Unknown/NotObserved (it must not stay False/ReconcileGracefullyPaused)", got)
			}
		})
	}
}

// TestResumeReset_842_NoObservedGenerationStamp is test 4: NotObserved is not a verdict, so the reset
// writes no status.observedGeneration, and it removes status.observedAnnotationsDigest.
func TestResumeReset_842_NoObservedGenerationStamp(t *testing.T) {
	u := pauseObj842([2]string{"True", "ReconcileGracefullyPaused"}, true, nil, nil) // generation 2, none stored
	if _, err := applyResumeReset(u); err != nil {
		t.Fatal(err)
	}
	if og, found, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration"); found {
		t.Errorf("status.observedGeneration = %d after the reset, want it absent: NotObserved is not a verdict", og)
	}
	if _, found, _ := unstructured.NestedString(u.Object, "status", "observedAnnotationsDigest"); found {
		t.Error("status.observedAnnotationsDigest survived the reset")
	}
	// A stored stamp is left as it was, neither raised nor lowered.
	u = pauseObj842([2]string{"Unknown", "ReconcileGracefullyPaused"}, true, int64p(1), nil)
	_, _ = applyResumeReset(u)
	if og, _, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration"); og != 1 {
		t.Errorf("stored observedGeneration 1 became %d", og)
	}
}

// TestResumeReset_842_OnlyTheCdcPauseReasonIsReset is test 5: every other Ready is left alone, and a
// composition that is still gracefully paused keeps its pause.
func TestResumeReset_842_OnlyTheCdcPauseReasonIsReset(t *testing.T) {
	for _, r := range conditionreason.Table() {
		if r.Type() != "Ready" || r == conditionreason.ReconcileGracefullyPaused || r == conditionreason.ReconcileGracefullyPausedPending {
			continue
		}
		t.Run(r.String()+"/"+string(r.Status()), func(t *testing.T) {
			u := pauseObj842([2]string{string(r.Status()), r.String()}, true, int64p(2), nil)
			before := condStr842(u, "Ready")
			changed, err := applyResumeReset(u)
			if err != nil || changed {
				t.Fatalf("applyResumeReset = %v, %v; want false, nil for Ready=%s", changed, err, before)
			}
			if got := condStr842(u, "Ready"); got != before {
				t.Errorf("Ready %s became %s", before, got)
			}
			if got := condStr842(u, "Synced"); got != "False/ReconcileGracefullyPaused" {
				t.Errorf("Synced changed to %s without a Ready reset", got)
			}
		})
	}
	t.Run("still gracefully paused", func(t *testing.T) {
		u := pauseObj842([2]string{"Unknown", "ReconcileGracefullyPaused"}, true, int64p(1),
			map[string]string{compositionMeta.AnnotationKeyReconciliationGracefullyPaused: "true"})
		if changed, _ := applyResumeReset(u); changed {
			t.Error("a composition that is gracefully paused was reset")
		}
		if got := condStr842(u, "Ready"); got != "Unknown/ReconcileGracefullyPaused" {
			t.Errorf("Ready = %s", got)
		}
	})
}

// persistInput842 is a resumed composition's stored object: a pause Ready, the pause Synced, no annotation.
func persistInput842() *unstructured.Unstructured {
	u := srPortal("1", "x")
	_ = unstructured.SetNestedSlice(u.Object, []any{
		map[string]any{"type": "Ready", "status": "True", "reason": "ReconcileGracefullyPaused", "message": "m", "lastTransitionTime": "2026-12-05T10:00:00Z"},
		map[string]any{"type": "Synced", "status": "False", "reason": "ReconcileGracefullyPaused", "message": "m", "lastTransitionTime": "2026-12-05T10:00:00Z"},
	}, "status", "conditions")
	return u
}

// A no-write pass whose persist fails FAILS the pass when the pass had no error of its own, so the queue
// retries instead of leaving the stale pause until the next resync; a pass that already failed keeps its error.
func TestPersistResumeReset_842_AFailedPersistFailsAPassThatHadNoError(t *testing.T) {
	passErr := errors.New("the pass's own error")
	for _, tc := range []struct {
		name     string
		injected error // what the status write answers; nil: it succeeds
		rerr     error
		wrote    bool
		wantErr  func(error) bool
		updates  int
	}{
		{"500 on a pass with no error", apierrors.NewInternalError(errors.New("boom")), nil, false,
			func(e error) bool {
				return e != nil && strings.Contains(e.Error(), "resume reset") && !errors.Is(e, tools.ErrStatusConflict)
			}, 1},
		{"timeout on a pass with no error", apierrors.NewTimeoutError("slow", 1), nil, false,
			func(e error) bool { return e != nil && strings.Contains(e.Error(), "resume reset") }, 1},
		{"500 on a pass that already failed keeps the pass's error", apierrors.NewInternalError(errors.New("boom")), passErr, false,
			func(e error) bool { return e == passErr }, 1},
		{"conflict on a pass with no error stays a conflict (quiet requeue)", apierrors.NewConflict(srGVR.GroupResource(), "portal", errors.New("stale")), nil, false,
			func(e error) bool { return errors.Is(e, tools.ErrStatusConflict) }, 2},
		{"success returns the pass's result", nil, nil, false, func(e error) bool { return e == nil }, 1},
		{"success keeps the pass's error", nil, passErr, false, func(e error) bool { return e == passErr }, 1},
		{"a pass that wrote writes nothing more", apierrors.NewInternalError(errors.New("boom")), nil, true,
			func(e error) bool { return e == nil }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dyn := srFakeDyn(persistInput842())
			updates := 0
			dyn.PrependReactor("update", "portals", func(clienttesting.Action) (bool, runtime.Object, error) {
				updates++
				if tc.injected != nil {
					return true, nil, tc.injected
				}
				return false, nil, nil
			})
			h := &handler{pluralizer: statusRetryPluralizer{}}
			rs := &resumeState{wrote: tc.wrote, dyn: dyn}
			got := h.persistResumeReset(context.Background(), rs, persistInput842(), tc.rerr)
			if !tc.wantErr(got) {
				t.Errorf("returned %v", got)
			}
			if updates != tc.updates {
				t.Errorf("%d status writes, want %d", updates, tc.updates)
			}
		})
	}
}

// A client that cannot be built fails the pass too, when the pass had no error (Observe returned before it
// built its own).
func TestPersistResumeReset_842_AClientThatCannotBeBuiltFailsAPassThatHadNoError(t *testing.T) {
	h := &handler{pluralizer: statusRetryPluralizer{}, kubeconfig: &rest.Config{Host: "http://[::1"}}
	if got := h.persistResumeReset(context.Background(), &resumeState{}, persistInput842(), nil); got == nil || !strings.Contains(got.Error(), "resume reset") {
		t.Fatalf("returned %v, want the resume-reset write error", got)
	}
	passErr := errors.New("own")
	if got := h.persistResumeReset(context.Background(), &resumeState{}, persistInput842(), passErr); got != passErr {
		t.Fatalf("returned %v, want the pass's own error", got)
	}
}

// "wrote" means a write SUCCEEDED: a failed status write leaves it false, so the deferred persist still runs.
func TestUpdateStatus_842_OnlyASuccessfulWriteIsNoted(t *testing.T) {
	for _, injected := range []error{apierrors.NewInternalError(errors.New("boom")), nil} {
		dyn := srFakeDyn(persistInput842())
		dyn.PrependReactor("update", "portals", func(clienttesting.Action) (bool, runtime.Object, error) {
			if injected != nil {
				return true, nil, injected
			}
			return false, nil, nil
		})
		ctx, rs := withResumeState(context.Background())
		_, err := updateStatus(ctx, persistInput842(), tools.UpdateOptions{Pluralizer: statusRetryPluralizer{}, DynamicClient: dyn})
		if (err == nil) != (injected == nil) {
			t.Fatalf("control: err = %v for injected %v", err, injected)
		}
		if rs.wrote != (injected == nil) {
			t.Errorf("wrote = %v after a write that %s", rs.wrote, map[bool]string{true: "succeeded", false: "failed"}[injected == nil])
		}
	}
}

// The reasons are registered as converging-class, unsettled rows, written by the cdc.
func TestResumeReset_842_RowsAreRegistered(t *testing.T) {
	r, s := conditionreason.ReadyNotObserved, conditionreason.SyncedNotObserved
	if r.Type() != "Ready" || r.Status() != "Unknown" || r.String() != "NotObserved" || r.Writer() != conditionreason.WriterCDC {
		t.Errorf("Ready row = %s/%s/%s/%s", r.Type(), r.Status(), r.String(), r.Writer())
	}
	if s.Type() != "Synced" || s.Status() != "Unknown" || s.String() != "NotObserved" {
		t.Errorf("Synced row = %s/%s/%s", s.Type(), s.Status(), s.String())
	}
}
