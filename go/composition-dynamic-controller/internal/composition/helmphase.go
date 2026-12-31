package composition

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/processor"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// helmPhase brackets a long-running helm operation with INFO breadcrumbs.
//
// A composition Update that performs a real helm operation — render, chart pull, apply of a large
// umbrella — can run for many minutes while the cdc logs NOTHING at INFO. Observed live: an
// installer controller went silent for ~27 minutes while it was actively working, the only output
// being the 30s metrics heartbeat (#69).
//
// From outside, that window is indistinguishable from a stalled controller: Synced=False carrying a
// stale message, no reconcile logs, no progress signal. It invites exactly the operator reactions
// the platform's self-healing design forbids — restart the controller, poke the CR — and those
// reactions are how a slow-but-converging reconcile becomes a broken one.
//
// Metrics already time these operations, but a metric answers "how long do upgrades take"; an
// operator staring at a silent controller needs "it is upgrading RIGHT NOW, and has been for 11
// minutes". Only one of those stops someone reaching for kubectl delete pod.
//
// Deliberately INFO on BOTH edges. A start line alone leaves the same ambiguity one step later —
// "it started 20 minutes ago" does not say whether it is still running — and a completion line
// alone is invisible for the entire window that matters. The pair, with elapsed, is what makes a
// long operation legible as progress rather than as a hang.
func helmPhase[T any](log logging.Logger, phase, release string, fn func() (T, error)) (T, error) {
	log.Info("Helm operation starting", "phase", phase, "release", release)

	started := time.Now()
	out, err := fn()
	elapsed := time.Since(started).Truncate(time.Millisecond)

	if w := waitingIn(err); w != nil {
		log.Info("Helm operation not started: the same one failed and its pause is not over", "phase", phase, "release", release, "next", w.last.next.UTC().Format(time.RFC3339))
		return out, err
	}
	if err != nil {
		// INFO, not Error: the caller decides whether this is fatal — several of these call sites
		// tolerate the failure — and logging it as an error here would double-report the ones that
		// are and mis-report the ones that are not. The breadcrumb's job is to close the window it
		// opened, so an operator reading the log never sees a "starting" without its end.
		log.Info("Helm operation failed", "phase", phase, "release", release, "elapsed", elapsed.String(), "error", err.Error())
		return out, err
	}

	log.Info("Helm operation finished", "phase", phase, "release", release, "elapsed", elapsed.String())
	return out, err
}

// helmPhaseErr is helmPhase for operations that return only an error.
func helmPhaseErr(log logging.Logger, phase, release string, fn func() error) error {
	_, err := helmPhase(log, phase, release, func() (struct{}, error) {
		return struct{}{}, fn()
	})
	return err
}

// releaseOf is the release an Install or Upgrade left (plumbing v1.50.0 returns an OperationResult,
// whose per-child verdicts are core-provider#423's to read), or nil when the operation returned
// none: a failed operation can return a result with no release.
func releaseOf(op *helmconfig.OperationResult) *helmconfig.Release {
	if op == nil {
		return nil
	}
	return op.Release
}

// reconcileRelease is the release a Reconcile left, or nil when it returned no result.
func reconcileRelease(res *helmconfig.ReconcileResult) *helmconfig.Release {
	if res == nil {
		return nil
	}
	return res.Release
}

// childrenLeft is how many children rel names, for the audit's unchanged count
// (core-provider#423), or -1 when it is not known: the operation failed, left no release, or its
// manifest could not be decoded. -1 counts nothing unchanged rather than guessing.
func childrenLeft(rel *helmconfig.Release, err error) int {
	if err != nil || rel == nil {
		return -1
	}
	all, _, derr := processor.DecodeMinRelease(rel)
	if derr != nil {
		return -1
	}
	return len(all)
}

// upgradeConfig is the UpgradeConfig every cdc helm upgrade and reconcile sends: ac, the history
// bound, and the audit schema's authorization annotations and labels as content to the verdicts, so a
// child write that changes only who may do what is recorded, not counted metadata_only
// (core-provider#465). One constructor, so no site can omit them.
func upgradeConfig(ac *helmconfig.ActionConfig) *helmconfig.UpgradeConfig {
	return &helmconfig.UpgradeConfig{
		ActionConfig:       ac,
		MaxHistory:         helmMaxHistory,
		ContentAnnotations: audit.AuthorizationAnnotations(),
		ContentLabels:      audit.AuthorizationLabels(),
	}
}

// reconcileConfig is upgradeConfig for a Reconcile, plus the #461 hook: before Reconcile writes a
// revision (and only then; a steady reconcile writes nothing), record which pod started it. The
// recording is best-effort, as plumbing requires: a lost race is logged, never an abort.
//
// hold is set for a retiring controller (retiringController, core-provider#519): Reconcile then heals
// drift but never moves the release to a changed chart or values.
func reconcileConfig(ac *helmconfig.ActionConfig, record func(ctx context.Context) error, hold, writeNothing bool) *helmconfig.UpgradeConfig {
	cfg := upgradeConfig(ac)
	cfg.BeforeRevision = record
	cfg.HoldDesiredStateChange = hold
	// core-provider#597: a withheld update observes the release and writes NOTHING to it (plumbing
	// v1.102.0). upgradeConfig sets none of Force, Wait, WaitForJobs or Atomic, which WriteNothing
	// refuses.
	cfg.WriteNothing = writeNothing
	return cfg
}

// rollbackConfig is the RollbackConfig both cdc rollbacks send (Observe clearing a release stuck
// past the grace, Delete clearing a stuck uninstall): the revision, the history and operation
// bounds, and the authorization annotations and labels as content to the verdicts, as an upgrade
// declares them (core-provider#465, plumbing v1.64.0).
func rollbackConfig(revision int) *helmconfig.RollbackConfig {
	return &helmconfig.RollbackConfig{
		ReleaseVersion:     revision,
		MaxHistory:         helmMaxHistory,
		Timeout:            helmOperationTimeout,
		ContentAnnotations: audit.AuthorizationAnnotations(),
		ContentLabels:      audit.AuthorizationLabels(),
		// An interrupted upgrade may have removed a CompositionDefinition, and its CRD with it, that the
		// revision rolled back to still names. Without this no attempt could ever succeed.
		LeaveOutUnserved: true,
	}
}

// leftOutShown is how many objects the event of a rollback names.
const leftOutShown = 10

// reportLeftOut says which objects a rollback did not touch because the cluster no longer serves their
// kind. The new revision's manifest still names them, so without this nothing would tell.
func (h *handler) reportLeftOut(mg *unstructured.Unstructured, phase event.Action, releaseName string, op *helmconfig.OperationResult, log logging.Logger) {
	if op == nil || len(op.NotServed) == 0 {
		return
	}
	names, more := op.NotServed, ""
	if len(names) > leftOutShown {
		names, more = names[:leftOutShown], fmt.Sprintf(" and %d more", len(names)-leftOutShown)
	}
	log.Info("The rollback left out objects whose kind the cluster no longer serves", "release", releaseName, "count", len(op.NotServed), "objects", op.NotServed)
	h.eventRecorder.Event(mg, event.Warning(reasonObjectsLeftOut, phase, fmt.Errorf(
		"release %s was rolled back without %d objects whose kind or version the cluster no longer serves: %s%s", releaseName, len(op.NotServed), strings.Join(names, ", "), more)))
}
