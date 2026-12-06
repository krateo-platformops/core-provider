package composition

import (
	"context"
	"errors"
	"fmt"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

// #842. The cdc writes its own pause Ready (ReconcileGracefullyPaused, True, or Unknown with a spec change
// pending) and Synced=False/ReconcileGracefullyPaused. Nothing retracted them when krateo.io/gracefully-paused
// went away, so any pass that returned before stamping a Ready left a deliberate-looking pause beside
// observedGeneration == generation, and a reader that does not read the annotation saw a settled state while
// nothing reconciled.
//
// The rule: on a pass that is NOT gracefully paused, a stored Ready carrying a cdc pause reason (either
// status) becomes Ready=Unknown/NotObserved, and a stored Synced=False/ReconcileGracefullyPaused becomes
// Synced=Unknown/NotObserved, in the pass's ONE status write. NotObserved is not a verdict, so
// status.observedGeneration is not stamped, and status.observedAnnotationsDigest (#843) is removed.
//
// Applied at the chokepoint every status write goes through (updateStatus), so a pass that goes on to
// stamp a real Ready writes no intermediate NotObserved: the stamp replaces the pause Ready first and the
// reset finds nothing to do. A pass that returns WITHOUT any status write is covered by
// persistResumeReset, deferred in Observe.

// resumeResetMessage is Ready=Unknown/NotObserved's message.
const resumeResetMessage = "Composition was resumed (krateo.io/gracefully-paused is gone) and has not been judged since: the pause condition was retracted, and the next pass that observes it stamps Ready."

// pauseReadyStored says whether mg's stored Ready carries a cdc pause reason, either status.
func pauseReadyStored(mg *unstructured.Unstructured) bool {
	for _, c := range unstructuredtools.GetConditions(mg) {
		if c.Type == condition.TypeReady && c.Reason == conditionreason.ReconcileGracefullyPaused.String() {
			return true
		}
	}
	return false
}

// resumeResetDue says whether applyResumeReset would change mg.
func resumeResetDue(mg *unstructured.Unstructured) bool {
	return mg != nil && !compositionMeta.IsGracefullyPaused(mg) && pauseReadyStored(mg)
}

// applyResumeReset applies the rule to mg in memory and reports whether it changed anything.
func applyResumeReset(mg *unstructured.Unstructured) (bool, error) {
	if !resumeResetDue(mg) {
		return false, nil
	}
	conds := []metav1.Condition{conditionreason.ReadyNotObserved.WithMessage(resumeResetMessage)}
	for _, c := range unstructuredtools.GetConditions(mg) {
		if c.Type == condition.TypeSynced && c.Reason == conditionreason.SyncedGracefullyPaused.String() &&
			c.Status == conditionreason.SyncedGracefullyPaused.Status() {
			conds = append(conds, conditionreason.SyncedNotObserved.WithMessage(resumeResetMessage))
		}
	}
	if err := unstructuredtools.SetConditions(mg, conds...); err != nil {
		return false, fmt.Errorf("resetting the pause conditions of a resumed composition: %w", err)
	}
	unstructured.RemoveNestedField(mg.Object, "status", "observedAnnotationsDigest")
	return true, nil
}

// resumeState records, for one Observe pass, whether a status write succeeded, and the pass's client.
type resumeState struct {
	// wrote says a status write SUCCEEDED in this pass.
	wrote bool
	// dyn is the dynamic client Observe built for the pass, reused by the deferred write; nil until then.
	dyn dynamic.Interface
}

type resumeStateKey struct{}

func withResumeState(ctx context.Context) (context.Context, *resumeState) {
	rs := &resumeState{}
	return context.WithValue(ctx, resumeStateKey{}, rs), rs
}

// noteStatusWrite is called by updateStatus after a write succeeded.
func noteStatusWrite(ctx context.Context) {
	if rs, ok := ctx.Value(resumeStateKey{}).(*resumeState); ok {
		rs.wrote = true
	}
}

// persistResumeReset is Observe's deferred half: a pass that returned without writing status (an error
// returned to the runtime, an early return) still persists the reset. It writes the reset onto the object
// the pass STARTED from, never onto the pass's half-computed copy, so it changes the pause conditions and
// nothing else. A conflict is answered by one re-read of the stored object, to which the same reset is
// applied (the reset is computed from what is stored, so a newer read cannot make it stale).
//
// A FAILED PERSIST FAILS THE PASS when the pass had no error of its own: returning nil would requeue
// nothing, and the stale pause conditions would stay until the next resync. The error is wrapped, so it
// says it is the resume-reset write, and a conflict in it stays an ErrStatusConflict (a quiet requeue).
// When the pass already failed, its own error is kept (it requeues already) and the persist error is
// logged beside it.
func (h *handler) persistResumeReset(ctx context.Context, rs *resumeState, input *unstructured.Unstructured, rerr error) error {
	if rs.wrote || !resumeResetDue(input) {
		return rerr
	}
	perr := h.writeResumeReset(ctx, rs, input)
	if perr == nil {
		return rerr
	}
	if rerr != nil {
		xcontext.Logger(ctx).Info("Could not persist the pause reset of a resumed composition; the pass's own error is returned", "error", perr.Error())
		return rerr
	}
	return fmt.Errorf("writing the resume reset (Ready=Unknown/NotObserved) of a resumed composition: %w", perr)
}

func (h *handler) writeResumeReset(ctx context.Context, rs *resumeState, input *unstructured.Unstructured) error {
	dyn := rs.dyn
	if dyn == nil { // Observe returned before it built its client (a composition being deleted)
		var err error
		if dyn, err = dynamic.NewForConfig(h.kubeconfig); err != nil {
			return fmt.Errorf("creating dynamic client: %w", err)
		}
	}
	opts := tools.UpdateOptions{Pluralizer: h.pluralizer, DynamicClient: dyn}
	_, perr := updateStatus(ctx, input.DeepCopy(), opts)
	if !errors.Is(perr, tools.ErrStatusConflict) {
		return perr
	}
	gvr, err := h.pluralizer.GVKtoGVR(input.GroupVersionKind())
	if err != nil {
		return err
	}
	fresh, err := dyn.Resource(gvr).Namespace(input.GetNamespace()).Get(ctx, input.GetName(), metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("re-reading after a conflict: %w", err)
	}
	if !resumeResetDue(fresh) {
		return nil
	}
	_, perr = updateStatus(ctx, fresh, opts)
	return perr
}
