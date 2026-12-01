package compositiondefinitions

import (
	"context"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// credentialGrantNeededElsewhere answers deploy.DeployOptions.CredentialGrantNeededElsewhere (#769): does a
// definition other than cr still need the credentials Role and RoleBinding cr's opt-in no longer grants?
//
// Those objects are named per Kind+version in the Secret's namespace, so the definitions that share them
// are the ones on cr's Kind+version and cr's placement (local, or the same KubernetesTarget: a remote definition
// runs its own controller, so two of them may deploy to the same target). Another placement has its own objects. A
// sibling needs the grant when it names the same Secret and its own gate is not determinately denied
// (deploy.SiblingNeedsCredentialGrant), so a Secret that cannot be read counts as needed. A definition
// being deleted does not, and one that has not reconciled yet is matched on its spec like everywhere else
// (targetsVersion).
func (e *external) credentialGrantNeededElsewhere(cr *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		credNS, credName, ok := cr.Spec.Chart.CredentialSecret()
		if !ok {
			return false, nil
		}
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
			if cd.GetDeletionTimestamp() != nil || !samePlacement(cd, cr) {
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
// Role. Two local definitions do. Two remote ones do only when they target the same KubernetesTarget: a
// target is namespaced and resolved in the referencing definition's own namespace, so its identity is
// (definition namespace, targetRef name), not the name alone. Different targets are different clusters
// with their own Roles, and counting one as a sibling would keep the other's revoked grant forever.
func samePlacement(a, b *compositiondefinitionsv1alpha1.CompositionDefinition) bool {
	ra, rb := clusterkube.IsRemote(a.Spec.Deploy), clusterkube.IsRemote(b.Spec.Deploy)
	if ra != rb {
		return false
	}
	if !ra {
		return true
	}
	return a.Namespace == b.Namespace && a.Spec.Deploy.TargetRef != nil && b.Spec.Deploy.TargetRef != nil &&
		a.Spec.Deploy.TargetRef.Name == b.Spec.Deploy.TargetRef.Name
}
