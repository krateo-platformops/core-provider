package composition

import (
	"context"
	"fmt"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// pausePending says whether a spec change waits behind a graceful pause in effect.
func pausePending(mg *unstructured.Unstructured) bool {
	stored, _, _ := unstructured.NestedInt64(mg.Object, "status", "observedGeneration")
	if mg.GetGeneration() > stored {
		return true
	}
	for _, c := range unstructuredtools.GetConditions(mg) {
		if c.Type == condition.TypeReady && c.Reason == conditionreason.ReconcileGracefullyPausedPending.String() &&
			c.Status == conditionreason.ReconcileGracefullyPausedPending.Status() {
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
	if err := unstructuredtools.SetConditions(mg, conditionreason.ReconcileGracefullyPausedPending.WithMessage(msg)); err != nil {
		return fmt.Errorf("recording the pending change behind the pause: %w", err)
	}
	if err := stampJudged(ctx, mg); err != nil {
		return fmt.Errorf("recording observedGeneration behind the pause: %w", err)
	}
	markVerdict(ctx, mg) // #843: a pause is a verdict reached with the annotations in view
	if _, err := updateStatus(ctx, mg, opts); err != nil {
		return fmt.Errorf("writing the pending change behind the pause: %w", err)
	}
	return nil
}
