package composition

import (
	"context"
	"fmt"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// pausedPendingCondition is Ready=Unknown/ReconcileGracefullyPaused. It is NOT a row of
// conditionreason.Table: the table holds one status per reason (TestOneStatusPerReasonAndItMatchesTheRuntime,
// and consumers key on the reason alone), and ReconcileGracefullyPaused is already listed as True.
func pausedPendingCondition(message string) metav1.Condition {
	c := conditionreason.ReconcileGracefullyPaused.WithMessage(message)
	c.Status = metav1.ConditionUnknown
	return c
}

// core-provider#831 (Diego, 2026-12-05): a gracefully paused composition whose spec has changed says so.
//
// Ready stays on the reason ReconcileGracefullyPaused, and only its STATUS depends on the pending change:
// True while nothing waits behind the pause, Unknown while a spec change does. The Unknown is written with
// status.observedGeneration in ONE status write, so a reader that checks freshness reads a terminal verdict
// (a Helm wait returns at once) instead of waiting for a change the pause will not apply, and never sees the
// new generation beside the Ready=True of the old one.
//
// WHAT PENDING MEANS. metadata.generation is ahead of status.observedGeneration, or the stored Ready is
// already this Unknown: the stamp makes the two generations equal, so without the second test the next pass
// would find no pending change and write Ready=True over a change that was never applied. It ends when the
// composition is resumed: Observe then applies the change and stamps Ready from the rollup, and a later
// pause with nothing pending reads True.
//
// THE PAUSE ALREADY IN EFFECT is the only case here. A pause that an Update applied together with the new
// spec (convergedConditionType) judged that generation and stamps as every Update does.

// pausePending says whether a spec change waits behind a graceful pause in effect.
func pausePending(mg *unstructured.Unstructured) bool {
	stored, _, _ := unstructured.NestedInt64(mg.Object, "status", "observedGeneration")
	if mg.GetGeneration() > stored {
		return true
	}
	for _, c := range unstructuredtools.GetConditions(mg) {
		if c.Type == condition.TypeReady && c.Reason == "ReconcileGracefullyPaused" && // plumbing v1.127.0: conditions.ReasonReconcileGracefullyPaused (core-provider#835)
			c.Status == metav1.ConditionUnknown {
			return true
		}
	}
	return false
}

// recordPausePending writes Ready=Unknown/ReconcileGracefullyPaused and the generation the pass read, in one
// status write.
func recordPausePending(ctx context.Context, mg *unstructured.Unstructured, opts tools.UpdateOptions) error {
	stored, _, _ := unstructured.NestedInt64(mg.Object, "status", "observedGeneration")
	msg := fmt.Sprintf("Composition is gracefully paused; its spec change (generation %d, conditions last described generation %d) is pending until it is resumed: remove the pause annotation to apply it.",
		mg.GetGeneration(), stored)
	if err := unstructuredtools.SetConditions(mg, pausedPendingCondition(msg)); err != nil {
		return fmt.Errorf("recording the pending change behind the pause: %w", err)
	}
	if err := stampJudged(ctx, mg); err != nil {
		return fmt.Errorf("recording observedGeneration behind the pause: %w", err)
	}
	if _, err := updateStatus(ctx, mg, opts); err != nil {
		return fmt.Errorf("writing the pending change behind the pause: %w", err)
	}
	return nil
}
