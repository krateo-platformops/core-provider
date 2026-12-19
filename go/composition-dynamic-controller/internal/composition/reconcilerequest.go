package composition

import (
	"context"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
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
// WHICH PASSES ECHO, by status write (updateStatus callers; the echo rides on each):
//   - Observe, every path that reaches updateStatus AFTER the deleting and gracefully-paused returns (the token
//     is taken there): the steady-state write, the pending-helm-operation and withheld-recovery waits, the
//     failed-observe condition writes. A steady pass writes status on every reconcile, so the common pass
//     echoes. A gracefully paused pass reconciles nothing, so even its pending-change write (recordPausePending,
//     through updateStatus) echoes nothing.
//   - The resume-reset write an Observe error persists (persistResumeReset): no echo, its ctx predates the
//     token. The retry echoes.
//   - Create and Update: their final status write, and every failure write they make.
//   - Observe/Create/Update errors BEFORE any status write (a chart that cannot be resolved, a helm client
//     that cannot be built): no echo from this pass. The runtime requeues the pass and the retry reads the
//     object again, token still different from the stored echo, so the retry echoes in the status write it
//     makes. The echo waits for the retry; it is not lost.
//   - A status write by the RUNTIME (the Synced condition it patches after a handler error): conditions
//     only, never these fields. Same as the previous case: it waits for the pass that writes through
//     updateStatus.
//   - Delete: runs no echo. withReconcileRequest is not called there, so a ctx without a captured token
//     leaves the fields alone: a deleting composition echoes nothing.
//   - A paused composition: the runtime answers it before any handler is called and patches conditions only,
//     so nothing echoes; Ready already says Paused.
type reconcileRequestKey struct{}

// reconcileRequest is the token a pass read; set records whether the pass captured one at all, so an
// entry point that never captured (Delete) is told apart from a pass that read "no annotation".
type reconcileRequest struct {
	token string
	set   bool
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
	if !rr.set || mg == nil {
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
