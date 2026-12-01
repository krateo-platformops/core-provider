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
// are the ones on cr's Kind+version and cr's placement (local, or remote: a remote definition runs its own
// controller, so two of them may deploy to the same target). Another placement has its own objects. A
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
			if cd.GetDeletionTimestamp() != nil || clusterkube.IsRemote(cd.Spec.Deploy) != clusterkube.IsRemote(cr.Spec.Deploy) {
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
