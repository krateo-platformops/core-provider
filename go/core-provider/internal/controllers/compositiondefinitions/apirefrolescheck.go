package compositiondefinitions

import (
	"context"
	"fmt"
	"sort"
	"strings"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	crdclient "github.com/krateo-platformops/core-provider/internal/tools/crd"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// maxNamedNamespaces caps the namespaces a RolesPending message names.
const maxNamedNamespaces = 5

// roleSeen is one Role or RoleBinding that EXISTS: the namespace it is in and the plan digest it was
// stamped with (deploy.ApiRefRBACDigestAnnotation; empty when it carries none, as one written before
// the annotation existed).
type roleSeen struct{ namespace, digest string }

// rolesState is what the cluster holds, for one version's apiRef Roles, against one plan (#885 b).
// ApiRefRBACComplete is computed from this, never from what this process applied (apiRefPlanner.applied
// is a record of what a process did, and is empty after a restart).
type rolesState struct {
	// planned is how many namespaces the plan wants a Role in.
	planned int
	// lacking are the planned namespaces without BOTH a Role and a RoleBinding carrying the plan's
	// digest, sorted.
	lacking []string
	// err is a failed read. It is not "absent": nothing is concluded from it.
	err error
}

func (s *rolesState) complete() bool { return s != nil && s.err == nil && len(s.lacking) == 0 }

// evaluateRoles compares what exists with the plan: every planned namespace must hold a Role AND a
// RoleBinding carrying digest. Pure, so the same rule decides the condition and the prune.
func evaluateRoles(planned []string, roles, bindings []roleSeen, digest string) *rolesState {
	has := func(seen []roleSeen) map[string]bool {
		m := map[string]bool{}
		for _, r := range seen {
			if r.digest == digest {
				m[r.namespace] = true
			}
		}
		return m
	}
	haveRole, haveBinding := has(roles), has(bindings)
	st := &rolesState{planned: len(planned)}
	for _, ns := range planned {
		if !haveRole[ns] || !haveBinding[ns] {
			st.lacking = append(st.lacking, ns)
		}
	}
	sort.Strings(st.lacking)
	return st
}

// readRolesCached lists the Roles and RoleBindings labelled with name through kube, which in
// production is the manager's client and so the cache (main.go restricts its Role and RoleBinding
// informers to the objects carrying deploy.ApiRefRBACLabel).
func readRolesCached(ctx context.Context, kube client.Reader, name string) (roles, bindings []roleSeen, err error) {
	var rl rbacv1.RoleList
	if err := kube.List(ctx, &rl, client.MatchingLabels{deploy.ApiRefRBACLabel: name}); err != nil {
		return nil, nil, fmt.Errorf("listing the apiRef Roles: %w", err)
	}
	var bl rbacv1.RoleBindingList
	if err := kube.List(ctx, &bl, client.MatchingLabels{deploy.ApiRefRBACLabel: name}); err != nil {
		return nil, nil, fmt.Errorf("listing the apiRef RoleBindings: %w", err)
	}
	for i := range rl.Items {
		roles = append(roles, roleSeen{rl.Items[i].Namespace, rl.Items[i].Annotations[deploy.ApiRefRBACDigestAnnotation]})
	}
	for i := range bl.Items {
		bindings = append(bindings, roleSeen{bl.Items[i].Namespace, bl.Items[i].Annotations[deploy.ApiRefRBACDigestAnnotation]})
	}
	return roles, bindings, nil
}

var (
	roleGVR        = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}
	roleBindingGVR = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}
)

// readRolesLive is readRolesCached against the apiserver itself. The Roles reconciler confirms with it
// before it deletes anything, so what it has just written is what it reads, not what a cache has caught
// up to.
func readRolesLive(ctx context.Context, dyn dynamic.Interface, name string) (roles, bindings []roleSeen, err error) {
	sel := metav1.ListOptions{LabelSelector: deploy.ApiRefRBACLabel + "=" + name}
	for _, k := range []struct {
		gvr schema.GroupVersionResource
		out *[]roleSeen
	}{{roleGVR, &roles}, {roleBindingGVR, &bindings}} {
		list, err := dyn.Resource(k.gvr).Namespace(metav1.NamespaceAll).List(ctx, sel)
		if err != nil {
			return nil, nil, fmt.Errorf("listing the apiRef %s: %w", k.gvr.Resource, err)
		}
		for i := range list.Items {
			*k.out = append(*k.out, roleSeen{list.Items[i].GetNamespace(), list.Items[i].GetAnnotations()[deploy.ApiRefRBACDigestAnnotation]})
		}
	}
	return roles, bindings, nil
}

// checkApiRefRoles reads what exists for the version name and compares it with plan. It is called from
// planApiRef, in Observe, right after the plan resolves: the plan is in hand there, and a pass that
// cannot resolve one returns before it, so a RolesPending can only ever follow a resolved read-set.
func (e *external) checkApiRefRoles(ctx context.Context, name string, plan *apiRefPlan) *rolesState {
	roles, bindings, err := readRolesCached(ctx, e.kube, name)
	if err != nil {
		return &rolesState{err: err}
	}
	return evaluateRoles(plan.namespaces(), roles, bindings, plan.digest)
}

// recordApiRef records what a Deploy or Lookup learned about the apiRef's read-set (recordApiRefRBAC),
// and then holds the two True reasons to what exists: a resolved read-set whose Roles are not all there
// with the plan's digest reads RolesPending, and a read that failed reads RolesNotDetermined.
//
// ONLY A TRUE IS WITHHELD. A failure recordApiRefRBAC reports (snowplow, a refused composition, an
// unresolvable stage) keeps its own reason: it names what is wrong, and the Roles are only a
// consequence of it. The condition still does not feed Ready.
func (e *external) recordApiRef(cr *compositiondefinitionsv1alpha1.CompositionDefinition, err error) {
	recordApiRefRBAC(cr, err)
	if err != nil || e.roles == nil {
		return
	}
	c := cr.GetCondition(conditionTypeApiRefRBACComplete)
	if c.Status != metav1.ConditionTrue {
		return
	}
	switch {
	case e.roles.err != nil:
		cr.SetConditions(cdreason.ApiRefRolesNotDetermined.WithMessage(
			"the Roles and RoleBindings that exist could not be read, so whether the plan's Roles are there is not known: " + e.roles.err.Error()))
	case !e.roles.complete():
		cr.SetConditions(cdreason.ApiRefRolesPending.WithMessage(rolesPendingMessage(e.roles)))
	}
}

func rolesPendingMessage(s *rolesState) string {
	named := s.lacking
	more := ""
	if len(named) > maxNamedNamespaces {
		more = fmt.Sprintf(" +%d more", len(named)-maxNamedNamespaces)
		named = named[:maxNamedNamespaces]
	}
	return fmt.Sprintf("the read-set is resolved, but %d of %d namespaces do not yet hold a Role and a RoleBinding with the current plan's digest: %s%s; the Roles reconciler has been asked to write them",
		len(s.lacking), s.planned, strings.Join(named, ", "), more)
}

// pruneRetiredVersionRoles removes the Roles and RoleBindings this definition wrote for versions that
// are gone (#885 b), AFTER the current version's are confirmed to exist with the plan's digest in every
// planned namespace (read from the apiserver, not a cache). It is the only place a retired version's
// apiRef Roles are removed on a version change: the retire path leaves them (UndeployOptions.
// KeepApiRefRoles), so until the new Roles exist the old ones still grant the group.
//
// "Gone" is the rule retireCompositionWatches and findLeakedControllers use: the version is not in the
// live CRD's spec.versions (a held version stays there until the prune takes it) and no definition is
// at it. Anything that cannot be determined keeps the Roles: a failed CRD read, no CRD, a failed LIST
// of definitions, an unconfirmed current version. An additive plan keeps them too: its rows are not
// all known, and the Roles are only added to while it lasts.
func (r *apiRefRolesReconciler) pruneRetiredVersionRoles(ctx context.Context,
	gvr schema.GroupVersionResource, key client.ObjectKey, name string, plan *apiRefPlan) error {
	if plan.additive() {
		return nil
	}
	roles, bindings, err := readRolesLive(ctx, r.dyn, name)
	if err != nil {
		return err // a failed LIST confirms nothing and deletes nothing
	}
	if st := evaluateRoles(plan.namespaces(), roles, bindings, plan.digest); !st.complete() {
		return nil // not confirmed yet: the old Roles stay
	}
	crd, err := crdclient.Get(ctx, r.kube, gvr.GroupResource())
	if err != nil {
		return fmt.Errorf("reading the CRD to tell which versions are gone: %w", err)
	}
	if crd == nil {
		return nil
	}
	keep := map[string]bool{name: true}
	for _, v := range crd.Spec.Versions {
		keep[deploy.ApiRefRBACName(schema.GroupVersionResource{Group: gvr.Group, Version: v.Name, Resource: gvr.Resource})] = true
	}
	var all compositiondefinitionsv1alpha1.CompositionDefinitionList
	if err := r.kube.List(ctx, &all); err != nil {
		return fmt.Errorf("listing the definitions to tell which versions are in use: %w", err)
	}
	for i := range all.Items {
		if g, ok := statusGVR(&all.Items[i]); ok && g.Group == gvr.Group && g.Resource == gvr.Resource {
			keep[deploy.ApiRefRBACName(g)] = true
		}
	}
	n, err := deploy.PruneOtherVersionsApiRefRoles(ctx, r.dyn, key, keep)
	if n > 0 {
		r.log.Info("apiRef Roles of retired versions removed after the current version's were confirmed",
			"definition", key.String(), "current", name, "removed", n)
	}
	return err
}
