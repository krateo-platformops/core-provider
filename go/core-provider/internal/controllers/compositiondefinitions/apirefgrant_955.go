package compositiondefinitions

import (
	"context"
	"fmt"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/restactionrbac"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// grantApiRefRolesBeforeMove writes, for the version gvr, the per-namespace apiRef Roles and
// RoleBindings of every instance that is ABOUT to be relabelled onto it, together with those already
// on it, before the first of them is moved (#955).
//
// WHY BEFORE: the Roles reconciler plans from the instances that carry the version's label
// (getters.GetCompositions) and runs asynchronously (kick or watch). Relabelling is what makes an
// instance "on" the version, so the grant used to follow the move by the reconciler's latency (38 s
// measured), and the version's controller answered Forbidden on every apiRef stage meanwhile.
//
// WHAT IS GRANTED IS UNCHANGED: the same planner, the same Compose, the same ApplyApiRefRoles. Only
// the set of compositions differs: a superset of what the reconciler plans (every instance on the
// version, whichever definition owns it, plus this definition's moving ones), so ApplyApiRefRoles's
// prune of namespaces the plan no longer names removes nothing the reconciler would keep. The
// reconciler's own pass afterwards finds these Roles and, with the instances now on the version,
// plans the same namespaces.
//
// Nothing is marked applied: the planner's applied record belongs to the reconciler.
//
// A failure, including a Deploy that has not yet written the binding the Roles bind, is returned
// and nothing is moved: relabelling without the grant is the defect. The next Update retries.
func (p *apiRefPlanner) grantApiRefRolesBeforeMove(ctx context.Context, dyn dynamic.Interface,
	cd *compositiondefinitionsv1alpha1.CompositionDefinition, gvr schema.GroupVersionResource,
	fromVersions []string, owner getters.DefinitionRef) error {
	onVersion, err := getters.GetCompositions(ctx, dyn, gvr)
	if err != nil {
		return fmt.Errorf("listing the instances on %s to grant their apiRef Roles: %w", gvr.Version, err)
	}
	items := append([]unstructured.Unstructured{}, onVersion.Items...)
	moving := 0
	for _, v := range fromVersions {
		ul, err := getters.GetOwnedCompositionsByVersionLabel(ctx, dyn, gvr, v, owner)
		if err != nil {
			return fmt.Errorf("listing the instances moving from %s to grant their apiRef Roles: %w", v, err)
		}
		moving += len(ul.Items)
		items = append(items, ul.Items...)
	}
	if moving == 0 {
		return nil
	}
	group, found, err := deploy.ApiRefRBACGroup(ctx, dyn, gvr)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("the apiRef binding of %s is not written yet: %d instance(s) are not moved until their Roles can be granted", gvr.Version, moving)
	}
	plan, err := p.planOver(ctx, cd, items)
	if err != nil {
		return err
	}
	name := deploy.ApiRefRBACName(gvr)
	composed := restactionrbac.Compose(nil, plan.Compositions, group, name)
	return deploy.ApplyApiRefRoles(ctx, dyn, gvr, client.ObjectKeyFromObject(cd), composed, plan.additive(), plan.digest)
}
