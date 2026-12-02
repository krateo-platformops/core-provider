package compositiondefinitions

import (
	"context"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// credentialGrantNeededElsewhere answers deploy.DeployOptions.CredentialGrantNeededElsewhere (#769): does a
// definition other than cr still need the credentials Role and RoleBinding cr's opt-in no longer grants?
//
// Those objects are named per Kind+version in the Secret's namespace, so the definitions that share them
// are the ones on cr's Kind+version and cr's placement (local, or the same target CLUSTER: a remote definition
// runs its own controller, so two of them may deploy to the same cluster). Another placement has its own objects. A
// sibling needs the grant when it names the same Secret and its own gate is not determinately denied
// (deploy.SiblingNeedsCredentialGrant), so a Secret that cannot be read counts as needed. A definition
// being deleted does not, and one that has not reconciled yet is matched on its spec like everywhere else
// (targetsVersion). The Secret asked about is the caller's (the one its grant was for), not cr's current one:
// a definition that dropped or changed its credential no longer names it (#778).
func (e *external) credentialGrantNeededElsewhere(cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind) func(context.Context, string, string) (bool, error) {
	return func(ctx context.Context, credNS, credName string) (bool, error) {
		cds, err := e.liveDefinitions(ctx)
		if err != nil {
			return false, err
		}
		chart := chartRefOf(cr.Spec.Chart)
		for i := range cds {
			cd := &cds[i]
			if cd.GetName() == cr.GetName() && cd.GetNamespace() == cr.GetNamespace() {
				continue
			}
			if cd.GetDeletionTimestamp() != nil || !e.samePlacement(ctx, cd, cr) {
				continue
			}
			if !targetsVersion(cd, gvk, chart) {
				continue
			}
			if deploy.SiblingNeedsCredentialGrant(ctx, e.mgmtDynamic, cd.Spec.Chart, cd.Namespace, credNS, credName) {
				return true, nil
			}
		}
		return false, nil
	}
}

// samePlacement reports whether a and b deploy to the same cluster, so that they share the credentials
// Role. Two local definitions do. Two remote ones do when their KubernetesTargets are the same object, or
// report the same status.clusterID (the target cluster's kube-system Namespace UID): a KubernetesTarget is
// namespaced and resolved in its definition's own namespace, so two objects in different namespaces can
// point at one cluster, and one cluster has one Role. A cluster id that is not known on either side (no
// status yet, the target unresolvable, the last probe could not read it) counts as sharing: "could not
// determine" deletes nothing.
func (e *external) samePlacement(ctx context.Context, a, b *compositiondefinitionsv1alpha1.CompositionDefinition) bool {
	ra, rb := clusterkube.IsRemote(a.Spec.Deploy), clusterkube.IsRemote(b.Spec.Deploy)
	if ra != rb {
		return false
	}
	if !ra {
		return true
	}
	if a.Namespace == b.Namespace && a.Spec.Deploy.TargetRef.Name == b.Spec.Deploy.TargetRef.Name {
		return true
	}
	ida, oka := e.targetClusterID(ctx, a)
	idb, okb := e.targetClusterID(ctx, b)
	if !oka || !okb {
		return true
	}
	return ida == idb
}

// targetClusterID is the status.clusterID of the KubernetesTarget cd deploys to; false when it cannot be
// read or the target has not recorded one.
func (e *external) targetClusterID(ctx context.Context, cd *compositiondefinitionsv1alpha1.CompositionDefinition) (string, bool) {
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{}
	if err := e.mgmt.Get(ctx, client.ObjectKey{Namespace: cd.Namespace, Name: cd.Spec.Deploy.TargetRef.Name}, kt); err != nil {
		return "", false
	}
	return kt.Status.ClusterID, kt.Status.ClusterID != ""
}

// credentialGrantCleanupDeferred answers deploy.DeployOptions.CredentialGrantCleanupDeferred (#778): the
// cleanup of a grant the definition dropped was skipped because the Role list or the sibling answer failed.
// Nothing is deleted then, so a failure that persists would otherwise leave a stale grant with nothing to
// say so: it is a Warning Event on the definition, repeated while it lasts (the recorder aggregates). The
// reason is an Event reason, not a condition reason, so no consumer's reason table is involved.
func (e *external) credentialGrantCleanupDeferred(cr *compositiondefinitionsv1alpha1.CompositionDefinition) func(step string, err error) {
	return func(step string, err error) {
		if e.rec == nil {
			return
		}
		e.rec.Eventf(cr, nil, corev1.EventTypeWarning, "CredentialGrantCleanupDeferred", "CredentialGrantCleanup",
			"The credentials grant this definition dropped was not removed: %s failed: %v. It stays until a reconcile can determine it is unused.", step, err)
	}
}
