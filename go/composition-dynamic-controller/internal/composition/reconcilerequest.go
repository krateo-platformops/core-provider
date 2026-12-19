package composition

import (
	"context"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #964: on-demand reconcile. A person sets krateo.io/reconcile-requested-at to a new token; the watch
// (manager.watchedAnnotations) starts a pass at once; the pass echoes the token it READ in
// status.lastReconcileRequest and its own write time in status.lastReconcileRequestTime.
//
// THE ECHO IS THE PASS'S OWN STATUS WRITE. It is applied in updateStatus, the funnel every status the
// handler writes goes through, so a request adds no API write. It is applied only when the token differs
// from the stored echo, so a steady state sends back what is stored and the apiserver records nothing. A
// status write changes no annotation, so the echo cannot start another pass.
//
// THE TOKEN IS READ FROM THE OBJECT THE PASS FETCHED, once, when the entry point starts
// (withReconcileRequest), never re-read at the write: a request written after the fetch is echoed by the
// pass that fetched it, so the echo describes exactly the pass whose result is being written. A main-resource
// update in the middle of a pass replaces mg with the stored object, which may already carry a newer token;
// reading it there would claim a pass nobody ran.
//
// THE ECHO GOES IN THE STATUS WRITE THAT ENDS THE PASS. A pass is Observe alone, or Observe and then the
// Create or Update the runtime queues from it (unstructured-runtime v1.51.1 handleObserve: Create when the
// release is absent and the policy allows create, Update when it reports drift and the policy allows update;
// otherwise the pass ends in Observe). Each of those is a separate dispatch that fetches the object again, so
// an echo written by Observe would be read as stored by the Update and skipped: the page would show "done"
// before the repair ran, with Observe's time. So:
//   - Observe echoes only when it ENDS the pass: its rollup write (observeStatusWrite) is held when
//     observeHandsOver (drift reported and update allowed) and echoes otherwise: up to date, or drift under a
//     withheld update, where the runtime dispatches nothing. Without that second case an observe-only
//     composition would never echo. The pending-helm-operation and withheld-recovery writes return up to date
//     and echo. The decision is made before the write from what Observe already computed; it adds no write.
//   - Writes made BEFORE an operation runs (recordHelmOperation's start record, recordInstallRecovery) are
//     never the write that ends the pass: withoutReconcileRequestEcho, in every entry point.
//   - Create and Update echo in their final status write and in every failure write they make.
//   - Error before any status write: no echo from that pass. The runtime requeues, the retry fetches the
//     object again, sees a token different from the stored echo, and echoes in the write it makes.
//   - The runtime's own writes (Synced after a handler error, the krateo.io/paused patch): conditions only,
//     never these fields. The resume-reset write an Observe error persists predates the capture: no echo.
//   - Delete: no capture, so no echo (a deleting composition). A gracefully paused pass captures nothing
//     either: Observe takes the token after the deleting and gracefully-paused returns.
//   - Absent release: Observe returns before any status write; the Create it hands over to echoes.
type reconcileRequestKey struct{}

// reconcileRequest is the token a pass read; set records whether the pass captured one at all, so an
// entry point that never captured (Delete) is told apart from a pass that read "no annotation".
type reconcileRequest struct {
	token string
	set   bool
	// held: a write made under this ctx does not echo. It is not the write that ends the pass.
	held bool
}

// withReconcileRequest records, on ctx, the request token of the object a pass starts from.
func withReconcileRequest(ctx context.Context, mg *unstructured.Unstructured) context.Context {
	return context.WithValue(ctx, reconcileRequestKey{}, reconcileRequest{
		token: mg.GetAnnotations()[meta.AnnotationKeyReconcileRequestedAt],
		set:   true,
	})
}

// applyReconcileRequestEcho puts the pass's token on mg's in-memory status, when it differs from the stored
// echo. It never writes: updateStatus sends it with everything else. An absent annotation clears both fields
// when an echo is stored (a later request is a new token and echoes again).
func applyReconcileRequestEcho(ctx context.Context, mg *unstructured.Unstructured, now time.Time) {
	rr, _ := ctx.Value(reconcileRequestKey{}).(reconcileRequest)
	if !rr.set || rr.held || mg == nil {
		return
	}
	stored, _, _ := unstructured.NestedString(mg.Object, "status", "lastReconcileRequest")
	if rr.token == stored {
		return
	}
	if rr.token == "" {
		unstructured.RemoveNestedField(mg.Object, "status", "lastReconcileRequest")
		unstructured.RemoveNestedField(mg.Object, "status", "lastReconcileRequestTime")
		return
	}
	// The error cannot happen: status is a map or absent, and both values are strings.
	_ = unstructured.SetNestedField(mg.Object, rr.token, "status", "lastReconcileRequest")
	_ = unstructured.SetNestedField(mg.Object, now.UTC().Format(time.RFC3339), "status", "lastReconcileRequestTime")
}

// withoutReconcileRequestEcho is ctx for a write that does not end the pass: it neither sets nor clears the echo.
func withoutReconcileRequestEcho(ctx context.Context) context.Context {
	rr, _ := ctx.Value(reconcileRequestKey{}).(reconcileRequest)
	rr.held = true
	return context.WithValue(ctx, reconcileRequestKey{}, rr)
}

// observeDrifted says whether Observe reports the composition not up to date: a self-heal changed something,
// a change is withheld by the policy, the recorded set is stale, or a recorded child is absent. It is the
// condition of the four ResourceUpToDate:false returns at the end of Observe, taken before the status write.
func observeDrifted(selfHealed, withheldChange, staleInventory, absentChildren bool) bool {
	return selfHealed || withheldChange || staleInventory || absentChildren
}

// observeHandsOver says whether the runtime dispatches an Update after an Observe that found the release
// (unstructured-runtime v1.51.1 worker.go handleObserve): only when it reports drift AND the management
// policy allows update. Up to date ends the pass; so does drift under a withheld update (the runtime's
// updateWithheld branch dispatches nothing). Create is not asked: Observe only gets here with the release
// found, and an absent release returns before any status write.
func observeHandsOver(drifted, updateWithheld bool) bool {
	return drifted && !updateWithheld
}

// observeStatusWrite is Observe's rollup write. It echoes only when Observe ENDS the pass; when it hands over
// to Update, the echo is Update's (its final write, or any failure write it makes), so the page never reads
// "done" before the repair ran and the time is the time the pass wrote its result.
func observeStatusWrite(ctx context.Context, mg *unstructured.Unstructured, opts tools.UpdateOptions, drifted, updateWithheld bool) error {
	if observeHandsOver(drifted, updateWithheld) {
		ctx = withoutReconcileRequestEcho(ctx)
	}
	_, err := updateStatus(ctx, mg, opts)
	return err
}
