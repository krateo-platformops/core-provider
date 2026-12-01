package kubernetestargets

import (
	"context"
	"fmt"
	"strings"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/targetreason"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// A KubernetesTarget that has had a credential Secret projected onto it holds deploy.TargetFinalizer
// (put there by the CompositionDefinition controller BEFORE its first copy is written). The target's
// kubeconfig is the only way to remove those copies, so deleting the target while they are live would
// orphan a registry credential on a cluster nobody can reach any more. The finalizer refuses the
// deletion until the copies are gone, or until the operator abandons them on purpose.

// maxListedCopies caps how many copies a condition message names.
const maxListedCopies = 20

func (r *Reconciler) copies(ctx context.Context, spoke dynamic.Interface) ([]deploy.ProjectedCopy, error) {
	if r.listCopies != nil {
		return r.listCopies(ctx, spoke)
	}
	return deploy.ListProjectedCopies(ctx, spoke)
}

func describeCopies(copies []deploy.ProjectedCopy) string {
	parts := make([]string, 0, len(copies))
	for i, c := range copies {
		if i == maxListedCopies {
			parts = append(parts, fmt.Sprintf("and %d more", len(copies)-maxListedCopies))
			break
		}
		parts = append(parts, c.String())
	}
	return strings.Join(parts, "; ")
}

// recordCredentials writes the ProjectedCredentials condition of a target that holds the finalizer
// (one that never had a credential projected onto it is not listed: no condition, no Secret list).
func (r *Reconciler) recordCredentials(ctx context.Context, kt *compositiondefinitionsv1alpha1.KubernetesTarget, spoke dynamic.Interface) {
	if !controllerutil.ContainsFinalizer(kt, deploy.TargetFinalizer) {
		return
	}
	copies, err := r.copies(ctx, spoke)
	switch {
	case err != nil:
		r.credentialsUnknown(kt, err.Error())
	case len(copies) == 0:
		kt.Status.SetConditions(targetreason.NoProjectedCredentials.Condition(""))
		kt.Status.ProjectedCredentials = projectedStatus(copies)
	default:
		kt.Status.SetConditions(targetreason.ProjectedCredentialsLive.Condition(describeCopies(copies)))
		kt.Status.ProjectedCredentials = projectedStatus(copies)
	}
}

// projectedStatus is status.projectedCredentials for the copies: nil for none (the field is absent
// when the condition is NoProjectedCredentials), else the exact count, the copies sorted and capped,
// and whether the cap cut the list. It is built from the same list the condition's message is.
func projectedStatus(copies []deploy.ProjectedCopy) *compositiondefinitionsv1alpha1.ProjectedCredentialsStatus {
	if len(copies) == 0 {
		return nil
	}
	st := &compositiondefinitionsv1alpha1.ProjectedCredentialsStatus{Count: len(copies)}
	shown := copies
	if len(shown) > compositiondefinitionsv1alpha1.MaxProjectedSecrets {
		shown = shown[:compositiondefinitionsv1alpha1.MaxProjectedSecrets]
		st.Truncated = true
	}
	for _, c := range shown {
		ps := compositiondefinitionsv1alpha1.ProjectedSecret{Namespace: c.Namespace, Name: c.Name}
		for _, d := range c.Definitions {
			ps.Definitions = append(ps.Definitions, compositiondefinitionsv1alpha1.ProjectedSecretDefinition{Namespace: d.Namespace, Name: d.Name})
		}
		st.Secrets = append(st.Secrets, ps)
	}
	return st
}

// credentialsUnknown records that the copies could not be listed. Only for a target holding the
// finalizer.
func (r *Reconciler) credentialsUnknown(kt *compositiondefinitionsv1alpha1.KubernetesTarget, why string) {
	if controllerutil.ContainsFinalizer(kt, deploy.TargetFinalizer) {
		kt.Status.SetConditions(targetreason.ProjectedCredentialsUnknown.Condition(why))
	}
}

// finalize runs while the target is being deleted. It releases the finalizer only when no projected
// credential copy is left, or when the target carries the abandon annotation WITH a reason.
//
// "Could not list" never releases: an unreachable target leaves the finalizer, and the deletion
// waits, because an unreachable target is exactly where a forgotten credential stays forgotten.
func (r *Reconciler) finalize(ctx context.Context, kt *compositiondefinitionsv1alpha1.KubernetesTarget) (reconcile.Result, error) {
	if !controllerutil.ContainsFinalizer(kt, deploy.TargetFinalizer) {
		return reconcile.Result{}, nil
	}
	reason := strings.TrimSpace(kt.Annotations[deploy.AbandonProjectedCredentialsAnnotation])

	var (
		copies  []deploy.ProjectedCopy
		listErr error
	)
	dt := &compositiondefinitionsv1alpha1.DeploymentTarget{
		TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: kt.Name},
	}
	clients, err := clusterkube.Remote(ctx, r.client, kt.Namespace, dt)
	if err != nil {
		listErr = fmt.Errorf("cannot build target clients: %w", err)
	} else {
		copies, listErr = r.copies(ctx, clients.Dynamic)
	}

	switch {
	case listErr == nil && len(copies) == 0:
		kt.Status.SetConditions(targetreason.NoProjectedCredentials.Condition(""))
		kt.Status.ProjectedCredentials = nil
	case reason != "":
		left := "the copies could not be listed (" + listErr2s(listErr) + ")"
		if listErr == nil {
			left = "left on the target: " + describeCopies(copies)
		}
		msg := fmt.Sprintf("deleted under %s: %q; %s", deploy.AbandonProjectedCredentialsAnnotation, reason, left)
		kt.Status.SetConditions(targetreason.ProjectedCredentialsAbandoned.Condition(msg))
		r.log.Info("KubernetesTarget deleted with projected credentials abandoned", "name", kt.Name, "namespace", kt.Namespace, "detail", msg)
		if r.rec != nil {
			r.rec.Event(kt, corev1.EventTypeWarning, targetreason.ProjectedCredentialsAbandoned.Name, msg)
		}
	case listErr != nil:
		kt.Status.SetConditions(targetreason.ProjectedCredentialsUnknown.Condition(
			fmt.Sprintf("deletion refused: %v; fix the target's reachability, or annotate it %s with a reason to leave any copies behind", listErr, deploy.AbandonProjectedCredentialsAnnotation)))
	default:
		kt.Status.SetConditions(targetreason.ProjectedCredentialsLive.Condition(
			fmt.Sprintf("deletion refused, projected credentials are still on the target: %s; remove or retarget the definitions using them, or annotate the target %s with a reason to leave them behind",
				describeCopies(copies), deploy.AbandonProjectedCredentialsAnnotation)))
		kt.Status.ProjectedCredentials = projectedStatus(copies)
	}

	if err := r.client.Status().Update(ctx, kt); err != nil {
		return reconcile.Result{}, err
	}
	// Released when nothing is left, or when the operator abandoned what is; otherwise re-checked, so
	// the deletion completes by itself once the definitions have removed their copies.
	if release := (listErr == nil && len(copies) == 0) || reason != ""; !release {
		return reconcile.Result{RequeueAfter: 30 * time.Second}, nil
	}
	base := kt.DeepCopy()
	controllerutil.RemoveFinalizer(kt, deploy.TargetFinalizer)
	if err := r.client.Patch(ctx, kt, client.MergeFrom(base)); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	return reconcile.Result{}, nil
}

func listErr2s(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
