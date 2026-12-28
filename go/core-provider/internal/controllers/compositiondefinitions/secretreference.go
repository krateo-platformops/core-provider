package compositiondefinitions

import (
	"context"
	"fmt"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/resolvers"
	"github.com/krateo-platformops/core-provider/internal/tools/secretreference"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Where a definition's Secret may be and what it may be used for (pkg/pullsecret/reference.go). The readers
// refuse; this file says it on the definition.

// refuseReference is Ready for a reference that is refused: False/SecretReferenceRefused, with an error marked
// assessed so that the runtime keeps it. Nothing is generated or applied, and a definition that worked before
// keeps what it has. Never for a definition being deleted: a deletion needs no chart, and one whose target cannot
// be used is remoteDeleteGate's.
func (e *external) refuseReference(cr *compositiondefinitionsv1alpha1.CompositionDefinition, message string) error {
	cr.SetConditions(cdreason.SecretReferenceRefused.WithMessage(message))
	e.markSpecJudged()
	return reconciler.ReadyAssessed(fmt.Errorf("%s", message))
}

// refuseChartReference is refusePin for a chart fetch that ended at a refused Secret reference. The pass never
// gets to Deploy and to the remote seed, which remove a grant and a copy that were made while the reference was
// accepted, so both are asked here.
func (e *external) refuseChartReference(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, err error, log logging.Logger) (reconciler.ExternalObservation, error, bool) {
	refusal := pullsecret.AsRefusal(err)
	if refusal == nil {
		return reconciler.ExternalObservation{}, nil, false
	}
	message := refusal.Error()
	if werr := e.withdrawChartSecret(ctx, cr); werr != nil {
		log.Warn("Could not remove the access to a Secret whose reference is refused; the next pass tries again", "error", werr.Error())
		message += "; the access given before could not be removed yet"
	}
	return reconciler.ExternalObservation{}, e.refuseReference(cr, message), true
}

// withdrawChartSecret removes what the definition's controller got to read the chart's Secret: the Role and
// RoleBinding, and on a remote target the copy. Each keeps what another definition still needs. A paused or
// observe-only definition writes nothing.
func (e *external) withdrawChartSecret(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition) error {
	if !observeMayWriteSelfMapping(cr) {
		return nil
	}
	if gvr, ok := statusGVR(cr); ok {
		if err := deploy.RevokeRefusedCredentialGrant(ctx, deploy.DeployOptions{
			RBACFolderPath:                 CDCrbacConfigFolder,
			GVR:                            gvr,
			Namespace:                      cr.Namespace,
			ControllerNamespace:            controllerNamespace(cr),
			DynClient:                      e.dynamic,
			HubDynClient:                   e.mgmtDynamic,
			Spec:                           cr.Spec.Chart,
			Pool:                           poolOf(cr),
			Pools:                          e.poolOptions(cr),
			CredentialGrantNeededElsewhere: e.credentialGrantNeededElsewhere(cr, cr.Status.CurrentGVK()),
			CredentialGrantCleanupDeferred: e.credentialGrantCleanupDeferred(cr),
			DefinitionName:                 cr.Name,
		}); err != nil {
			return err
		}
	}
	if !clusterkube.IsRemote(cr.Spec.Deploy) {
		return nil
	}
	// The projection itself: refused, it removes this definition's copy and returns the refusal.
	if err := e.remoteHooks.projectCredentialFn()(ctx, e.mgmtDynamic, e.dynamic, cr.Namespace, cr.Name, cr.Spec.Chart); err != nil && !onlyRefusal(err) {
		return err
	}
	if err := e.remoteHooks.projectPullSecretFn()(ctx, e.mgmtDynamic, e.dynamic, cr.Namespace, cr.Name, cr.Spec.Chart); err != nil && !onlyRefusal(err) {
		return err
	}
	return nil
}

// onlyRefusal: err is the refusal itself, not a refusal beside a removal that failed.
func onlyRefusal(err error) bool {
	_, ok := err.(*pullsecret.Refusal)
	return ok
}

// refuseAuthnURL is Ready at the end of a pass whose target has a refused spec.authnUrl. The pass itself runs to its
// end, unlike for the other references: the target can be used, and the controller there must be given its new
// settings, without the URL. before is Ready as stored, whose transition time is kept while nothing changes: the
// pass has written its own Ready in between. A failure the pass found itself is said first.
func (e *external) refuseAuthnURL(cr *compositiondefinitionsv1alpha1.CompositionDefinition, before rtv1.Condition) {
	now := string(cr.GetCondition(rtv1.TypeReady).Reason)
	if class, ok := cdreason.ReadyVerdict(now); ok && class == cdreason.Failed && now != cdreason.ReasonSecretReferenceRefused {
		return
	}
	c := cdreason.SecretReferenceRefused.WithMessage(fmt.Sprintf("KubernetesTarget %s/%s: %s; the controller on the target uses the authn there",
		cr.Namespace, cr.Spec.Deploy.TargetRef.Name, e.authnURLRefusal.Error()))
	if before.Equal(c) {
		c.LastTransitionTime = before.LastTransitionTime
	}
	cr.SetConditions(c)
	e.markSpecJudged()
}

// reportReferences says what the rules in pullsecret.ModeReport would refuse of the chart's Secret reference: a Warning
// event and a log line per rule when that changes. Each rule is judged by itself, since each can be turned on alone. A
// Secret that cannot be read is not judged, and one that NamespaceRule refuses already is not read. What a
// KubernetesTarget names is reported on the KubernetesTarget.
func (e *external) reportReferences(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, log logging.Logger) {
	for _, rule := range pullsecret.Rules() {
		if !rule.Reporting() {
			continue
		}
		if rule == pullsecret.ServerRule {
			if r, _ := resolvers.ChartReferenceRefusal(ctx, e.mgmtDynamic, pullsecret.NamespaceRule, cr.Spec.Chart, cr.Namespace); r.IfOn() != nil {
				continue
			}
		}
		refusal, err := resolvers.ChartReferenceRefusal(ctx, e.mgmtDynamic, rule, cr.Spec.Chart, cr.Namespace)
		if err != nil {
			continue
		}
		for _, field := range []string{pullsecret.RefPassword, pullsecret.RefPullSecret} {
			r := refusal
			if r != nil && r.Reference != field {
				r = nil
			}
			e.notices.Say(client.ObjectKeyFromObject(cr), rule, field, r,
				func(text string) {
					if e.rec != nil {
						e.rec.Eventf(cr, nil, corev1.EventTypeWarning, secretreference.EventReason, "CheckSecretReference", "%s", text)
					}
					log.Warn("A Secret reference would be refused", "reference", field, "setting", rule.Setting, "detail", text)
				},
				func() {
					log.Info("A Secret reference would no longer be refused", "reference", field, "setting", rule.Setting)
				})
		}
	}
}
