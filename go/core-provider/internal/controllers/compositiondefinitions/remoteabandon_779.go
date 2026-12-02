package compositiondefinitions

import (
	"context"
	"fmt"
	"strings"

	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	clusterkube "github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"k8s.io/client-go/dynamic"
)

// reasonRemoteSeedAbandoned is the Event reason of a remote definition released under
// core.krateo.io/abandon-remote-seed.
const reasonRemoteSeedAbandoned = "RemoteSeedAbandoned"

var compositionDefinitionAuditGVR = schema.GroupVersionResource{Group: "core.krateo.io", Version: "v1alpha1", Resource: "compositiondefinitions"}

func (h remoteSeedHooks) targetIDOf(ctx context.Context, dyn dynamic.Interface) (string, error) {
	if h.targetID != nil {
		return h.targetID(ctx, dyn)
	}
	return deploy.TargetClusterID(ctx, dyn)
}

// abandonRemoteSeedReason is the reason on core.krateo.io/abandon-remote-seed, trimmed. present says
// the annotation is there at all: a present annotation with an empty reason does not count (#779).
func abandonRemoteSeedReason(cr *compositiondefinitionsv1alpha1.CompositionDefinition) (reason string, present bool) {
	v, present := cr.GetAnnotations()[cdreason.AbandonRemoteSeedAnnotation]
	return strings.TrimSpace(v), present
}

// remoteDeleteGate runs first in Observe, for a remote definition being deleted. Teardown deletes on
// the target only what this hub seeded, and it can tell that only by identifying the target (the UID
// of its kube-system Namespace, compared with the hub's: #766). When the target cannot be identified
// the teardown cannot proceed, and retrying alone is not a decision a controller can take for the
// operator, so:
//
//   - without the annotation: Ready=False/TeardownAwaitingDecision, the finalizer held, nothing
//     deleted. Observe's error is marked ReadyAssessed, because the runtime would otherwise replace
//     this Ready with Deleting (it does so on every failed Delete);
//   - with core.krateo.io/abandon-remote-seed and a non-empty reason: an audit record and an Event
//     name the reason, and the definition is reported gone, so the runtime releases the finalizer.
//     Nothing is deleted on the target.
//
// The annotation skips only this wait. When the target can be identified, proceed is true and the
// annotation has no effect: the ownership-checked teardown runs as it does without it.
func (e *external) remoteDeleteGate(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) (proceed bool, obs reconciler.ExternalObservation, err error) {
	if !meta.WasDeleted(cr) || !clusterkube.IsRemote(cr.Spec.Deploy) {
		return true, reconciler.ExternalObservation{}, nil
	}
	idErr := e.targetErr
	if idErr == nil {
		_, idErr = e.remoteHooks.targetIDOf(ctx, e.dynamic)
	}
	if idErr == nil {
		return true, reconciler.ExternalObservation{}, nil
	}

	reason, present := abandonRemoteSeedReason(cr)
	if reason != "" {
		msg := fmt.Sprintf("%s: %q; the remote teardown is skipped and nothing is deleted on the target (the target could not be resolved or identified: %v)",
			cdreason.AbandonRemoteSeedAnnotation, reason, idErr)
		auditrec.RecordAbandon(ctx, auditrec.ActionRemoteSeedAbandon, auditrec.Target{
			GVR: compositionDefinitionAuditGVR, Kind: "CompositionDefinition", Namespace: cr.Namespace, Name: cr.Name,
		}, string(cr.UID))
		if e.rec != nil {
			e.rec.Eventf(cr, nil, corev1.EventTypeWarning, reasonRemoteSeedAbandoned, "AbandonRemoteSeed", "%s", msg)
		}
		e.log.Info("Releasing a remote CompositionDefinition without tearing down its target", "reason", reason, "targetError", idErr.Error())
		cr.SetConditions(cdreason.Deleting.WithMessage(msg))
		return false, reconciler.ExternalObservation{ResourceExists: false}, nil
	}

	msg := fmt.Sprintf("deleting this definition cannot proceed: its target cannot be reached or identified, or its credentials read (%v), so nothing is deleted there and the finalizer is held; "+
		"restore the target, or annotate the definition %s with a reason to release it and leave the target as it is", idErr, cdreason.AbandonRemoteSeedAnnotation)
	if present {
		msg = fmt.Sprintf("deleting this definition cannot proceed: its target cannot be reached or identified, or its credentials read (%v), so nothing is deleted there and the finalizer is held; "+
			"%s is present with an empty value, and a non-empty reason is required to release it", idErr, cdreason.AbandonRemoteSeedAnnotation)
	}
	cr.SetConditions(cdreason.TeardownAwaitingDecision.WithMessage(msg))
	return false, reconciler.ExternalObservation{}, reconciler.ReadyAssessed(fmt.Errorf("remote teardown awaiting a decision: %w", idErr))
}
