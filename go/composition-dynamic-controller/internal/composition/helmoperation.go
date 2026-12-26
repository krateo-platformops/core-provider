package composition

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	"strings"
	"time"

	"github.com/krateo-platformops/plumbing/env"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// helmOperationInProgress is the Ready condition written BEFORE an install or uninstall starts
// (#410). On krateo-057 a composition's install sat on a hook that could never start for three
// hours with no condition at all, and its deletion waited behind it just as silently. The message
// says what is running, since when, and the bound that applies to each of its hooks and waits.
func helmOperationInProgress(phase string, started time.Time, bound time.Duration) metav1.Condition {
	return conditionreason.HelmOperationInProgress.WithMessage(fmt.Sprintf("helm %s in progress since %s; each hook and each wait must finish within %s, or the operation fails",
		phase, started.UTC().Format(time.RFC3339), bound))
}

// recordHelmOperation writes helmOperationInProgress to mg's status and returns the updated object,
// so the caller's later writes start from the current resourceVersion.
//
// Not for a repair: that runs on a live composition every time something drifts, and Ready would turn
// False and back on every self-heal (#1091). operationRecorder writes only the record then.
//
// A status conflict is returned (the runtime requeues quietly and the next pass writes it), any other
// write failure is logged and the operation goes ahead: the condition is a report, not a gate. Same
// rule as the PendingHelmOperation write (pendingConditionWriteOutcome).
func recordHelmOperation(ctx context.Context, mg *unstructured.Unstructured, phase string, started time.Time,
	opts tools.UpdateOptions, log logging.Logger) (*unstructured.Unstructured, error) {
	cond := helmOperationInProgress(phase, started, helmOperationTimeout)
	if phase == "install" {
		// #636: a first install that keeps failing does not read converging while a retry of it runs.
		if failing, ok := installFailing(mg, "a retry is running: "+cond.Message); ok {
			cond = failing
		}
	}
	unstructuredtools.SetConditions(mg, cond)
	return writeHelmOperationRecord(ctx, mg, phase, started, opts, log)
}

// writeHelmOperationRecord writes status.helmOperation, with whatever condition the caller has set on mg.
func writeHelmOperationRecord(ctx context.Context, mg *unstructured.Unstructured, phase string, started time.Time,
	opts tools.UpdateOptions, log logging.Logger) (*unstructured.Unstructured, error) {
	setHelmOperationRecord(mg, phase, started) // #461: who started it
	// #964: written BEFORE the operation runs, so it is never the write that ends the pass: no echo.
	updated, err := updateStatus(withoutReconcileRequestEcho(ctx), mg, opts)
	if err != nil {
		if werr := pendingConditionWriteOutcome(err); werr != nil {
			return mg, werr
		}
		log.Debug("Could not record the helm operation in progress", "phase", phase, "error", err.Error())
		return mg, nil
	}
	if updated == nil {
		return mg, nil
	}
	return updated, nil
}

// operationClock is when rel's incomplete operation began: helm's Info.Deleted for an uninstalling
// revision (helm stamps it as the uninstall starts), and Info.LastDeployed (rel.Updated) for a
// pending install, upgrade or rollback, where helm writes the pending revision as the operation
// starts. An uninstall never moves LastDeployed, so measuring it from rel.Updated measured from the
// DEPLOY (#497): a release deployed hours ago read as stuck the moment its uninstall began, and the
// operation record, written just before the uninstall, never matched the revision. A zero Deleted
// on an uninstalling revision (a release written before helm stamped it) falls back to Updated.
func operationClock(rel *helmconfig.Release) time.Time {
	if rel.Status == helmconfig.StatusUninstalling && !rel.Deleted.IsZero() {
		return rel.Deleted
	}
	return rel.Updated
}

// podName / podNamespace identify THIS controller pod (POD_NAME / POD_NAMESPACE, from the downward API
// on the cdc Deployment). Empty when unset (tests, an older chart): then no starter is recorded and
// the orphan check never fires, which is today's behaviour.
var (
	podName      = env.String("POD_NAME", "")
	podNamespace = env.String("POD_NAMESPACE", "")
)

// processID identifies THIS process, distinct across container restarts in the same pod. The pod name
// alone could not tell them apart: a controller that lost its ownership Lease exits by design, the
// kubelet restarts the container IN THE SAME POD, and the new process read its dead predecessor's
// record as "started by this pod", so a release left pending by the dead process waited the full
// pendingOperationGrace (16m) instead of the orphan fast path (openstack r067: gnocchi, 08:27:48 ->
// 08:44:30, after an API-server outage crossed the Lease renew deadline).
var processID = newProcessID()

func newProcessID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand does not fail on supported platforms; a constant here would only make every
		// process look like the same one, which is today's behaviour, never a false orphan.
		return ""
	}
	return hex.EncodeToString(b)
}

// orphanWindow bounds how long before the pending revision's LastDeployed a record may have been
// written and still be ITS record (#461). The cdc writes the record immediately before calling helm,
// and both timestamps come from the same starter pod's clock, so the real gap is the record write
// plus helm's start: well under a minute. A record outside the window belongs to some other
// operation and is never acted on.
const orphanWindow = time.Minute

// setHelmOperationRecord writes status.helmOperation (#461): the phase, when, and which pod. It is
// written in the same status write as the HelmOperationInProgress condition, before helm runs.
func setHelmOperationRecord(mg *unstructured.Unstructured, phase string, started time.Time) {
	rec := map[string]any{"phase": phase, "startedAt": started.UTC().Format(time.RFC3339Nano)}
	if podName != "" && podNamespace != "" {
		rec["startedBy"] = podNamespace + "/" + podName
		if processID != "" {
			rec["startedByProcess"] = processID
		}
	}
	_ = unstructured.SetNestedMap(mg.Object, rec, "status", "helmOperation")
}

// markHelmOperationReturned stamps status.helmOperation.returnedAt (#497): this controller's call for
// the recorded operation RETURNED with an error, and helm's lock (e.g. uninstalling) was left behind.
// Nothing is in flight any more, which the record alone could not say: "started by this pod" was
// read as "maybe still running", so the next Delete waited the full pending grace (16m) for a call
// that had already returned. No-op without a record.
func markHelmOperationReturned(mg *unstructured.Unstructured, returned time.Time) {
	if _, found, _ := unstructured.NestedStringMap(mg.Object, "status", "helmOperation"); !found {
		return
	}
	_ = unstructured.SetNestedField(mg.Object, returned.UTC().Format(time.RFC3339Nano), "status", "helmOperation", "returnedAt")
}

// helmOperationRecordKeys is every key this file writes under status.helmOperation. The composition
// CRD's status schema is CLOSED there (core-provider statics/status.schema.json), so a key missing
// from it is pruned by the apiserver on every write and the behaviour built on it silently never
// engages. helmoperation_schema_test.go holds the two together.
var helmOperationRecordKeys = []string{"phase", "startedAt", "startedBy", "startedByProcess", "returnedAt"}

// returnedOperation reports whether rel's lock was left by a recorded operation whose call has
// RETURNED (#497, Diego 2026-11-14), so it can be cleared now instead of after the pending grace.
// ALL must hold, and anything else is false (keep the grace):
//   - status.helmOperation exists, for the given phase, and its startedAt is within orphanWindow
//     BEFORE operationClock(rel), so the record is THIS operation's (the same test as orphanedOperation);
//   - it carries returnedAt, at or after startedAt.
//
// A record from a controller that predates returnedAt, or one an older CRD pruned it from, carries
// none: the grace applies, which is the behaviour before #497.
func returnedOperation(mg *unstructured.Unstructured, rel *helmconfig.Release, phase string) (bool, string) {
	if rel == nil {
		return false, "no release"
	}
	rec, found, err := unstructured.NestedStringMap(mg.Object, "status", "helmOperation")
	if err != nil || !found {
		return false, "no operation recorded"
	}
	if rec["phase"] != phase {
		return false, fmt.Sprintf("the recorded operation is %q, not %q", rec["phase"], phase)
	}
	started, err := time.Parse(time.RFC3339Nano, rec["startedAt"])
	if err != nil {
		return false, "unreadable startedAt"
	}
	if gap := operationClock(rel).Sub(started); gap < 0 || gap > orphanWindow {
		return false, fmt.Sprintf("the record is not this revision's (recorded %s before it)", gap)
	}
	if rec["returnedAt"] == "" {
		return false, "the call has not been recorded as returned"
	}
	returned, err := time.Parse(time.RFC3339Nano, rec["returnedAt"])
	if err != nil {
		return false, "unreadable returnedAt"
	}
	if returned.Before(started) {
		return false, "returnedAt precedes startedAt"
	}
	return true, "this operation's call returned at " + rec["returnedAt"]
}

// priorHelmOperationRecord is a copy of status.helmOperation as it is now (nil when absent): what a
// recordHelmOperation about to run would replace, kept so a refused call can put it back.
func priorHelmOperationRecord(mg *unstructured.Unstructured) map[string]interface{} {
	rec, found, err := unstructured.NestedMap(mg.Object, "status", "helmOperation")
	if err != nil || !found {
		return nil
	}
	return rec
}

// settleHelmOperationRecord decides what status.helmOperation says once a helm call has returned
// (core-provider#520), in memory; the next status write persists it.
//
// A call helm REFUSED because another operation holds the release (ErrOperationInProgress) never
// started, so the record it wrote is false: the one it replaced, prior, is put back. That record
// names the process whose operation actually holds the lock, which is the evidence
// orphanedOperation needs to clear it at once when that process is gone. Clearing it instead is
// what made installer-platform on krateo-057 wait out the full 16m grace: the draining old
// controller's upgrade held the release, the new pod's refused upgrade erased its record, and
// orphanedOperation then found "no operation recorded" (2026-11-15).
//
// Any other outcome means this pod's operation ran and returned, and only this pod's record is
// cleared. A record naming another pod is left: whatever it describes is not this pod's to forget.
//
// The restore is WRITTEN at once, not left for a later status write: a refused call returns an error,
// and on Create and Update the runtime then records its conditions on an object it fetches afresh,
// which still carries this pod's false record. The clear is in memory, as before.
func settleHelmOperationRecord(ctx context.Context, mg *unstructured.Unstructured, prior map[string]interface{}, callErr error,
	opts tools.UpdateOptions, log logging.Logger) *unstructured.Unstructured {
	if !errors.Is(callErr, helmconfig.ErrOperationInProgress) {
		clearOwnHelmOperationRecord(mg)
		return mg
	}
	if prior == nil {
		unstructured.RemoveNestedField(mg.Object, "status", "helmOperation")
	} else {
		_ = unstructured.SetNestedMap(mg.Object, prior, "status", "helmOperation")
	}
	updated, err := updateStatus(ctx, mg, opts)
	if err != nil {
		log.Debug("Could not restore the helm operation record a refused call replaced", "error", err.Error())
		return mg
	}
	if updated == nil {
		return mg
	}
	return updated
}

// clearOwnHelmOperationRecord removes status.helmOperation when this pod wrote it, or when it names
// no starter (written by a pod that did not know its own identity).
func clearOwnHelmOperationRecord(mg *unstructured.Unstructured) {
	rec, found, err := unstructured.NestedStringMap(mg.Object, "status", "helmOperation")
	if err != nil || !found {
		return
	}
	if by := rec["startedBy"]; by != "" && by != podNamespace+"/"+podName {
		return
	}
	// Same pod, earlier process: not this process's record to clear (orphanedOperation owns it).
	if p := rec["startedByProcess"]; p != "" && processID != "" && p != processID {
		return
	}
	unstructured.RemoveNestedField(mg.Object, "status", "helmOperation")
}

// podLookup reports a pod's existence: nil if it exists, a NotFound error if it does not, any other
// error if that could not be determined.
type podLookup func(ctx context.Context, namespace, name string) error

func podLookupFrom(dyn dynamic.Interface) podLookup {
	return func(ctx context.Context, namespace, name string) error {
		_, err := dyn.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).
			Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		return err
	}
}

// orphanedOperation reports whether rel's incomplete operation was started by a controller pod that
// no longer exists (#461, Diego 2026-11-13), so the lock can be cleared now instead of after the
// pending grace. ALL must hold, and anything else is false (keep the grace):
//   - status.helmOperation exists and its startedAt is within orphanWindow BEFORE operationClock(rel) (the
//     revision's LastDeployed), so the record is THIS operation's and not a stale one a live pod failed
//     to overwrite;
//   - it names a starter pod, and that pod is not this one;
//   - looking that pod up returns NotFound. Any other error is "could not determine", never "dead".
//
// The reason is for the log line.
func orphanedOperation(ctx context.Context, mg *unstructured.Unstructured, rel *helmconfig.Release, lookup podLookup) (bool, string) {
	if rel == nil || lookup == nil {
		return false, "no release or no lookup"
	}
	rec, found, err := unstructured.NestedStringMap(mg.Object, "status", "helmOperation")
	if err != nil || !found {
		return false, "no operation recorded"
	}
	started, err := time.Parse(time.RFC3339Nano, rec["startedAt"])
	if err != nil {
		return false, "unreadable startedAt"
	}
	if gap := operationClock(rel).Sub(started); gap < 0 || gap > orphanWindow {
		return false, fmt.Sprintf("the record is not this revision's (recorded %s before it)", gap)
	}
	ns, name, ok := strings.Cut(rec["startedBy"], "/")
	if !ok || ns == "" || name == "" {
		return false, "no starter recorded"
	}
	if ns == podNamespace && name == podName {
		// The same pod, but is it the same PROCESS? A record from an earlier process of this pod (the
		// container restarted) is orphaned: that process is gone, whatever the pod's name says. A
		// record with no process identity (written by an older controller) keeps the old answer, the
		// conservative one: wait the grace rather than guess.
		if p := rec["startedByProcess"]; p != "" && processID != "" && p != processID {
			return true, "started by an earlier process of this pod (the container restarted), which is gone"
		}
		return false, "started by this process"
	}
	switch lerr := lookup(ctx, ns, name); {
	case lerr == nil:
		return false, "the starter pod " + rec["startedBy"] + " is alive"
	case apierrors.IsNotFound(lerr):
		return true, "the starter pod " + rec["startedBy"] + " no longer exists"
	default:
		return false, "could not look up the starter pod: " + lerr.Error()
	}
}

// isRepair says whether a reconcile of mg can only be bringing back what something else changed: this generation was
// judged already, and the release runs the chart version that is wanted ("" when the definition pins none).
func isRepair(mg *unstructured.Unstructured, installed, wanted string) bool {
	judged, found, err := unstructured.NestedInt64(mg.Object, "status", "observedGeneration")
	return err == nil && found && judged == mg.GetGeneration() && installed != "" && (wanted == "" || installed == wanted)
}

// operationRecorder is the BeforeRevision hook both reconciles pass to plumbing (#461): it records
// the operation, as this pod's, just before Reconcile writes a revision, keeping the record it
// replaces in *prior for settleHelmOperationRecord (#520).
//
// A record that did not land is returned, and plumbing then aborts the revision (#526): a helm
// operation must not start unrecorded. recordHelmOperation returns a lost race (a status computed
// from a stale read); the next pass recomputes from the current object. A draining controller ran an
// upgrade past exactly that conflict, the drain cancelled it, and the release sat pending with no
// record for the full grace (krateo-057, installer-platform, 2026-11-15). Other write failures are
// not returned by recordHelmOperation (a report must not gate the operation), as on Create.
//
// repair: the operation brings nothing new, so Ready stays what it is (#1091).
func operationRecorder(mg **unstructured.Unstructured, prior *map[string]interface{}, repair bool, opts tools.UpdateOptions, log logging.Logger) func(context.Context) error {
	return func(ctx context.Context) error {
		*prior = priorHelmOperationRecord(*mg)
		record := recordHelmOperation
		if repair {
			record = writeHelmOperationRecord
		}
		updated, err := record(ctx, *mg, "reconcile", time.Now(), opts, log)
		*mg = updated
		if err != nil {
			log.Info("Could not record the reconcile's helm operation; not starting it", "error", err.Error())
			return err
		}
		return nil
	}
}
