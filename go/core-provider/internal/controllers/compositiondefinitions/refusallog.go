package compositiondefinitions

import (
	"context"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	"github.com/krateo-platformops/provider-runtime/pkg/resource"
	"sigs.k8s.io/controller-runtime/pkg/controller"
)

// The "definition refused" log line is a CONSUMER CONTRACT (docs/internals/engine-log-lines.md):
// observability's reconcile-error alert pins the message and the key names, and the reason values are
// docs/cd-ready-reasons.json's. TestRefusalLineContract fails when any of them changes.
//
// It exists because a definition refused with a failed-class Ready reason (ValuesSchemaMissing,
// SchemaDefaultContradiction, DerivedNameTooLong, RemoteChartUnreachable, Unavailable) returns an
// error marked reconciler.ReadyAssessed so that the reason is kept, and the error is requeued with
// backoff: controller-runtime logs "Reconciler error" for each, BY DESIGN, with the reconcileID it
// generated for that reconcile. This line carries the same reconcileID, so an alert can exclude
// exactly those errors, one for one.
//
// Where it is written: refusalHook, installed with reconciler.WithReconcileErrorHook (provider-runtime
// v1.24.0; IsCreateWithheldByPolicy since v1.25.0). The runtime calls it once per Reconcile that returns a non-nil error, just before returning
// and after the status write, so the 1:1 match with "Reconciler error" is the runtime's, not this
// package's. Before it, an ExternalClient wrapper wrote the line at each method's return.
const (
	// RefusalMessage is the line's message.
	RefusalMessage = "definition refused"

	refusalKeyReason      = "reason"
	refusalKeyVerdict     = "verdict"
	refusalKeyNamespace   = "namespace"
	refusalKeyName        = "name"
	refusalKeyReconcileID = "reconcileID"
	refusalKeyGeneration  = "generation"
)

// refusalHookOption is the option Setup passes to reconciler.NewReconciler, and the tests pass the same
// one, so the installation is under test and not only the hook function.
func refusalHookOption(log logging.Logger) reconciler.ReconcilerOption {
	return reconciler.WithReconcileErrorHook(refusalHook(log))
}

// refusalHook is the one place the line is written. It is a reconciler.ReconcileErrorHook: the runtime
// calls it with the reconcile's ctx (which carries the reconcileID controller-runtime generated), the
// managed object as the pass left it (the re-read one under credential-use) and the exact error Reconcile
// returns. log must not already carry the namespace, name or reconcileID keys: a repeated key would be a
// second value on the line.
func refusalHook(log logging.Logger) reconciler.ReconcileErrorHook {
	return func(ctx context.Context, mg resource.Managed, err error) {
		logRefusal(ctx, log, mg, err)
	}
}

// logRefusal logs the line when err is a ReadyAssessed error (or the observe-only
// CreateWithheldByPolicy error, whose Ready reason must then be CreateWithheldByPolicy) AND the definition's Ready reason is of
// verdict failed in the cdreason registry. Any other error, a ReadyAssessed one with a converging
// reason included, logs nothing. (The runtime never calls the hook with a nil error.)
func logRefusal(ctx context.Context, log logging.Logger, mg resource.Managed, err error) {
	// Two errors are in scope. A ReadyAssessed one is core-provider's own refusal. The other is the
	// runtime's observe-only refusal (provider-runtime v1.25.0), which is not marked ReadyAssessed and is
	// recognised by IsCreateWithheldByPolicy; it counts only when Ready really reads CreateWithheldByPolicy
	// too, so a reason kept from an earlier pass cannot make a different error log (the predicate here),
	// and the predicate cannot log a pass whose Ready says something else (the reason check below).
	assessed := err != nil && reconciler.IsReadyAssessed(err)
	withheld := err != nil && reconciler.IsCreateWithheldByPolicy(err)
	if !assessed && !withheld {
		return
	}
	cr, ok := mg.(*compositiondefinitionsv1alpha1.CompositionDefinition)
	if !ok {
		return
	}
	reason := cr.GetCondition(rtv1.TypeReady).Reason
	class, ok := cdreason.ReadyVerdict(string(reason))
	if !ok || class != cdreason.Failed {
		return
	}
	if !assessed && reason != rtv1.ReasonCreateWithheldByPolicy {
		return
	}
	// controller-runtime puts the reconcile's ID on the ctx it hands the reconciler, and the runtime hands
	// the hook that ctx with the reconcile span added: the value is the one on that reconcile's
	// "Reconciler error" line (TestRefusalLineCarriesTheReconcileID).
	logging.WithContext(log, ctx).Info(RefusalMessage,
		refusalKeyReason, string(reason),
		refusalKeyVerdict, string(class),
		refusalKeyNamespace, cr.GetNamespace(),
		refusalKeyName, cr.GetName(),
		refusalKeyReconcileID, string(controller.ReconcileIDFromContext(ctx)),
		refusalKeyGeneration, cr.GetGeneration(),
	)
}
