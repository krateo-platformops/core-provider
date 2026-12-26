package composition

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/auditrec"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// hooksUnverifiedSince is krateo.io/hooks-unverified's value, and whether it is set (#563).
func hooksUnverifiedSince(mg *unstructured.Unstructured) (string, bool) {
	v, ok := mg.GetAnnotations()[compositionMeta.AnnotationKeyHooksUnverified]
	return v, ok
}

// withHooksUnverified makes Ready say the hooks of an interrupted operation may not have run while
// krateo.io/hooks-unverified is set (Diego, 2026-11-17, #563). It outranks every rollup outcome, a
// healthy one included: the children can all be healthy while a post-install hook that rotates a
// password never ran, which is exactly the state the mark exists to keep visible. The rollup's own
// reason and message are kept in the text, so a failing child is not hidden behind it.
func withHooksUnverified(out readyOutcome, mg *unstructured.Unstructured) readyOutcome {
	since, ok := hooksUnverifiedSince(mg)
	if !ok {
		return out
	}
	return readyOutcome{
		reason: conditionreason.ReasonHooksMayNotHaveRun,
		message: fmt.Sprintf("an interrupted or failed helm operation was recovered without a deployed revision to return to, so its hooks may not have run "+
			"(%s=%s): verify what they do, then remove the annotation; the next successful upgrade also clears it. Children: %s: %s",
			compositionMeta.AnnotationKeyHooksUnverified, since, out.reason, out.message),
	}
}

// upgradeRanHooks says a Reconcile ran a real helm install or upgrade, hooks included, and it
// succeeded: the only outcome that clears krateo.io/hooks-unverified on its own (#563).
//
// From plumbing's contract (v1.93.0 helm/v3/reconcile.go:85, "If NOT changed, return Changed:false —
// no Releases write, no hooks"), with every return that has no error enumerated:
//   - Changed=true: an initial install (:116), an upgrade to a changed desired state (:372), or the
//     upgrade after a drift heal (:600). Each ran helm with its hooks.
//   - RetriedFailedRelease: the upgrade retried over a failed latest revision (:600), Changed false
//     when nothing else differed. It ran the UPGRADE hooks. Over a first install that failed, those are
//     not the hooks that did not run (#636): clearHooksUnverifiedAfter does not clear for that upgrade.
//   - DesiredStateHeld (:343) and the steady state (:573): nothing written, no hook ran.
//
// DesiredStateChange alone would miss the drift-heal and retry upgrades.
func upgradeRanHooks(res *helmconfig.ReconcileResult, err error) bool {
	return err == nil && res != nil && !res.DesiredStateHeld && (res.Changed || res.RetriedFailedRelease)
}

// patchHooksUnverified sets krateo.io/hooks-unverified to *value, or removes it when value is nil,
// with a JSON merge patch of that one key. Not tools.Update: a full update carries the
// resourceVersion and 409s under any concurrent writer (an umbrella re-applying the instance, a
// human edit), and the write this makes cannot be retried later by recomputing it. The mark is
// written BEFORE the rollback it describes (see the recovery in Observe), and a lost clear would keep
// a composition failed that a successful upgrade had healed. A merge patch has no precondition and
// touches no other key.
func patchHooksUnverified(ctx context.Context, mg *unstructured.Unstructured, value *string, opts tools.UpdateOptions) (*unstructured.Unstructured, error) {
	return patchAnnotation(ctx, mg, compositionMeta.AnnotationKeyHooksUnverified, value, opts)
}

// patchAnnotation sets one annotation key to *value, or removes it when value is nil, with a JSON
// merge patch of that key alone (no resourceVersion precondition, no other key touched). See
// patchHooksUnverified for why a merge patch and not tools.Update.
func patchAnnotation(ctx context.Context, mg *unstructured.Unstructured, key string, value *string, opts tools.UpdateOptions) (*unstructured.Unstructured, error) {
	if opts.Pluralizer == nil || opts.DynamicClient == nil {
		return mg, fmt.Errorf("patching %s: no pluralizer or dynamic client", key)
	}
	gvr, err := opts.Pluralizer.GVKtoGVR(mg.GroupVersionKind())
	if err != nil {
		return mg, fmt.Errorf("patching %s: %w", key, err)
	}
	var v any // nil removes the key in a merge patch
	if value != nil {
		v = *value
	}
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{key: v}}})
	if err != nil {
		return mg, err
	}
	out, err := opts.DynamicClient.Resource(gvr).Namespace(mg.GetNamespace()).Patch(ctx, mg.GetName(), types.MergePatchType, body, metav1.PatchOptions{})
	if err != nil {
		return mg, fmt.Errorf("patching %s: %w", key, err)
	}
	// #843: the pass's own write of a (possibly listed) key, applied to what the pass judged, not read back from out.
	notePassAnnotationValue(ctx, key, value)
	return out, nil
}

// clearHooksUnverifiedAfter removes krateo.io/hooks-unverified when the Reconcile that just returned
// ran a real install or upgrade, hooks included, and it succeeded (#563). It returns the object to
// carry on with.
//
// Not when this pass skipped INSTALL hooks (#636): the upgrade over a first install that failed or was
// interrupted, or the one that follows, in the same pass, such an install's rollback to itself, because
// the values or the chart had moved on. Both ran upgrade hooks, and the mark, set just before them, is
// about the install hooks.
//
// A failed clear does not fail the pass: the upgrade succeeded, and the mark that stays is the
// conservative direction (Ready keeps saying the hooks are unverified, a human can remove it). It is
// said, as a Warning Event and a log line, because nothing will retry it: the next Reconcile is a
// no-op and runs no hook.
func (h *handler) clearHooksUnverifiedAfter(ctx context.Context, mg *unstructured.Unstructured, res *helmconfig.ReconcileResult, err error,
	installHooksSkipped bool, opts tools.UpdateOptions, log logging.Logger, phase event.Action) *unstructured.Unstructured {
	if installHooksSkipped || !upgradeRanHooks(res, err) {
		return mg
	}
	return h.clearHooksUnverified(ctx, mg, opts, log, phase, "a helm upgrade ran the release's hooks")
}

// clearHooksUnverified removes krateo.io/hooks-unverified, if it is set, because ran (what just ran the
// hooks). See clearHooksUnverifiedAfter for why a failed removal does not fail the pass.
func (h *handler) clearHooksUnverified(ctx context.Context, mg *unstructured.Unstructured,
	opts tools.UpdateOptions, log logging.Logger, phase event.Action, ran string) *unstructured.Unstructured {
	since, marked := hooksUnverifiedSince(mg)
	if !marked {
		return mg
	}
	cleared, perr := patchHooksUnverified(ctx, mg, nil, opts)
	if perr != nil {
		log.Info("The release's hooks ran, but krateo.io/hooks-unverified could not be removed; it stays until removed by hand",
			"ran", ran, "since", since, "error", perr.Error())
		h.eventRecorder.Event(mg, event.Warning(reasonHooksUnverifiedNotClear, phase, fmt.Errorf(
			"%s, but %s (set %s) could not be removed, so Ready keeps saying they may not have run: %w",
			ran, compositionMeta.AnnotationKeyHooksUnverified, since, perr)))
		return mg
	}
	h.eventRecorder.Event(cleared, event.Normal(reasonHooksUnverifiedCleared, phase, fmt.Sprintf(
		"%s, so %s (set %s) was removed", ran, compositionMeta.AnnotationKeyHooksUnverified, since)))
	return cleared
}

// markHooksUnverified sets krateo.io/hooks-unverified, with a Warning Event saying why, unless it is set
// already. The callers write it BEFORE what it describes, and stop on its failure.
func (h *handler) markHooksUnverified(ctx context.Context, mg *unstructured.Unstructured, opts tools.UpdateOptions, phase event.Action, why error) (*unstructured.Unstructured, error) {
	if _, marked := hooksUnverifiedSince(mg); marked {
		return mg, nil
	}
	now := time.Now().UTC().Format(time.RFC3339)
	out, err := patchHooksUnverified(ctx, mg, &now, opts)
	if err != nil {
		return mg, err
	}
	h.eventRecorder.Event(out, event.Warning(reasonHooksUnverified, phase, why))
	return out, nil
}

// stuckRecovery is what recoverStuckOperation left.
type stuckRecovery struct {
	// rel is the release to carry on with.
	rel *helmconfig.Release
	// interrupted: rel is an interrupted install this pass settled as failed, to be retried as an install
	// (or, where that is not allowed, upgraded by the failed-install plan).
	interrupted bool
	// hookJobsDeleted: how many hook Jobs of the attempts settling deleted.
	hookJobsDeleted int
	// installHooksSkipped: a proven interrupted first install was rolled back to itself, so its install
	// hooks did not run and no upgrade of this pass runs them (#636).
	installHooksSkipped bool
}

// recoverStuckOperation recovers a release stuck in an incomplete helm operation past its grace
// (Observe), and returns the object and what to carry on with (#563). A rollback's target comes from
// recoveryTarget over the stored history: the last deployed revision, else the pending revision itself
// with krateo.io/hooks-unverified written FIRST. Every read or write it cannot complete returns an error
// before the rollback, never a guessed target.
//
// #629, #636: an interrupted install that is proven never deployed and this controller's is settled as
// failed instead, to be retried as an install (settleInterruptedInstall).
func (h *handler) recoverStuckOperation(ctx context.Context, mg *unstructured.Unstructured, hc helmconfig.Client, rel *helmconfig.Release,
	releaseName string, gate interruptedGate, updateOpts tools.UpdateOptions, log logging.Logger) (*unstructured.Unstructured, stuckRecovery, error) {
	history, err := hc.History(ctx, releaseName, &helmconfig.HistoryConfig{})
	if err != nil {
		return mg, stuckRecovery{}, fmt.Errorf("not rolling back release %s: reading its history to choose the target: %w", releaseName, err)
	}
	plan, err := recoveryTarget(rel, history)
	if err != nil {
		return mg, stuckRecovery{}, fmt.Errorf("not rolling back release %s: %w", releaseName, err)
	}
	verdict, why := interruptedNotProven, "a deployed revision precedes it"
	if plan.hooksUnverified {
		verdict, why = interruptedInstallVerdict(mg, releaseName, gate, rel, history)
	}
	if capped, capWhy := interruptedCapped(mg); capped && verdict == interruptedManual && why == capWhy {
		h.eventRecorder.Event(mg, event.Warning(reasonInterruptedInstallRetryCapped, "Observe", fmt.Errorf(
			"not retrying the interrupted install of revision %d again: %s; its hooks are marked unverified for a human", rel.Revision, capWhy)))
	}
	if verdict == interruptedRetry || (verdict == interruptedManual && rel.Revision > 1) {
		return h.settleInterruptedInstall(ctx, mg, hc, rel, history, releaseName, verdict, why, gate, updateOpts, log)
	}
	log.Info("Recovering a stuck helm operation", "status", string(rel.Status), "revision", rel.Revision,
		"target", plan.revision, "hooksUnverified", plan.hooksUnverified, "why", plan.why, "notRetried", why)
	if plan.hooksUnverified {
		// The mark is written BEFORE the rollback it describes: a rollback that succeeded with
		// the mark lost would leave a deployed release that no later pass can tell was ever
		// interrupted. A failed write stops here, with the release still pending, and the next
		// pass retries both. A rollback that then fails leaves a mark that is still true.
		if _, marked := hooksUnverifiedSince(mg); !marked {
			now := time.Now().UTC().Format(time.RFC3339)
			if mg, err = patchHooksUnverified(ctx, mg, &now, updateOpts); err != nil {
				return mg, stuckRecovery{}, fmt.Errorf("not rolling back release %s: marking its hooks unverified first: %w", releaseName, err)
			}
		}
		h.eventRecorder.Event(mg, event.Warning(reasonHooksUnverified, "Observe", errors.New(plan.why)))
	}
	priorRecord := priorHelmOperationRecord(mg)
	if mg, err = recordHelmOperation(ctx, mg, "rollback", time.Now(), updateOpts, log); err != nil {
		return mg, stuckRecovery{}, err
	}
	rel, err = helmPhase(log, "rollback", releaseName, func() (*helmconfig.Release, error) {
		op, err := hc.Rollback(ctx, releaseName, rollbackConfig(plan.revision))
		h.audit.Record(ctx, auditrec.FromOperation(auditrec.ActionRollback, op, childrenLeft(releaseOf(op), err)), mg)
		h.reportLeftOut(mg, "Observe", releaseName, op, log)
		h.reportSharedAfter(ctx, mg, op)
		return releaseOf(op), err
	})
	markWrote(ctx, writeRollback) // the rollback ran, which writes, whether or not it then failed
	mg = settleHelmOperationRecord(ctx, mg, priorRecord, err, updateOpts, log)
	if err != nil {
		return mg, stuckRecovery{}, fmt.Errorf("rolling back release: %w", err)
	}
	return mg, stuckRecovery{rel: rel, installHooksSkipped: verdict == interruptedManual}, nil
}
