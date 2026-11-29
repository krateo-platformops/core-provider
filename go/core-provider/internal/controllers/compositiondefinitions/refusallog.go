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

// refusalLogged is the one place the line is written: the boundary where the ExternalClient returns to
// the runtime. It wraps every method, so a refusal from Observe, Create or Update (the C2 remote-chart
// refusal is raised from Create and Update) is logged the same way, once, whichever returns it.
type refusalLogged struct {
	reconciler.ExternalClient
	log logging.Logger
}

// withRefusalLog is ext with the refusal line. log must not already carry the namespace, name or
// reconcileID keys: a repeated key would be a second value on the line.
func withRefusalLog(ext reconciler.ExternalClient, log logging.Logger) reconciler.ExternalClient {
	return &refusalLogged{ExternalClient: ext, log: log}
}

func (r *refusalLogged) Observe(ctx context.Context, mg resource.Managed) (reconciler.ExternalObservation, error) {
	obs, err := r.ExternalClient.Observe(ctx, mg)
	r.logRefusal(ctx, mg, err)
	return obs, err
}

func (r *refusalLogged) Create(ctx context.Context, mg resource.Managed) error {
	err := r.ExternalClient.Create(ctx, mg)
	r.logRefusal(ctx, mg, err)
	return err
}

func (r *refusalLogged) Update(ctx context.Context, mg resource.Managed) error {
	err := r.ExternalClient.Update(ctx, mg)
	r.logRefusal(ctx, mg, err)
	return err
}

func (r *refusalLogged) Delete(ctx context.Context, mg resource.Managed) error {
	err := r.ExternalClient.Delete(ctx, mg)
	r.logRefusal(ctx, mg, err)
	return err
}

// logRefusal logs the line when err is a ReadyAssessed error AND the definition's Ready reason is of
// verdict failed in the cdreason registry. Any other error, a ReadyAssessed one with a converging
// reason included, and a nil error, log nothing.
func (r *refusalLogged) logRefusal(ctx context.Context, mg resource.Managed, err error) {
	if err == nil || !reconciler.IsReadyAssessed(err) {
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
	// controller-runtime puts the reconcile's ID on the ctx it hands the reconciler, and the managed
	// reconciler derives every ExternalClient ctx from it: the value is the one on that reconcile's
	// "Reconciler error" line (TestRefusalLineCarriesTheReconcileID).
	logging.WithContext(r.log, ctx).Info(RefusalMessage,
		refusalKeyReason, string(reason),
		refusalKeyVerdict, string(class),
		refusalKeyNamespace, cr.GetNamespace(),
		refusalKeyName, cr.GetName(),
		refusalKeyReconcileID, string(controller.ReconcileIDFromContext(ctx)),
		refusalKeyGeneration, cr.GetGeneration(),
	)
}
