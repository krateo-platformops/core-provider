package rbac

import (
	"context"
	"slices"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
)

// #1047: a release can forget an object that is still there. An upgrade keeps what it failed to delete, but Helm's
// rollback does not, nor does an upgrade after a failed one that Helm ran by hand, nor a lost release that is installed
// again. The rule that allows deleting the object is then the last trace of it, and the prune keeps that rule until the
// cluster says that the object is gone.

// Object names one object of a resource; Namespace is empty for a cluster-scoped one.
type Object struct{ Namespace, Name string }

// Remaining lists the objects of the owner's release that are in the cluster, of one resource: in namespace, or
// everywhere when it is empty, and only those named when names has any. Another release's object, one without the
// marks of a release and one that Helm keeps on purpose are not listed. An error is "could not tell".
type Remaining func(ctx context.Context, group, resource, namespace string, names []string) ([]Object, error)

// The reasons a rule is kept although nothing computed needs it.
const (
	HoldNotDeleted       = "object_not_deleted"
	HoldObjectUnreadable = "object_unreadable"
)

func matches(list []string, v string) bool {
	return slices.Contains(list, v) || slices.Contains(list, "*")
}

// allowsDelete reports whether computed allows deleting the object, by the ClusterRole or by its namespace's Role.
func allowsDelete(computed *RBAC, group, resource string, o Object) bool {
	allows := func(r rbacv1.PolicyRule) bool {
		return matches(r.APIGroups, group) && matches(r.Resources, resource) && matches(r.Verbs, "delete") &&
			(len(r.ResourceNames) == 0 || slices.Contains(r.ResourceNames, o.Name))
	}
	if computed.ClusterRole != nil && slices.ContainsFunc(computed.ClusterRole.Rules, allows) {
		return true
	}
	role := computed.Namespaced[o.Namespace].Role
	return o.Namespace != "" && role != nil && slices.ContainsFunc(role.Rules, allows)
}

// stillNeeded returns what must stay of the rules a prune would remove from a role in ns ("" for a ClusterRole),
// and why: each rule reduced to the names of the objects that are still there and that computed does not allow
// deleting, and a rule as it is when that could not be determined.
func (c *PruneConfig) stillNeeded(ctx context.Context, ns string, rules []rbacv1.PolicyRule, computed *RBAC) (keep []rbacv1.PolicyRule, why []string) {
	if c.Remaining == nil {
		return nil, nil
	}
	for _, r := range rules {
		if !matches(r.Verbs, "delete") {
			continue
		}
		var names []string
		unknown := false
		for _, group := range r.APIGroups {
			for _, resource := range r.Resources {
				if strings.Contains(resource, "/") {
					continue // a subresource is not an object
				}
				if group == "*" || resource == "*" {
					unknown = true
					continue
				}
				// Asked first, so an object of the current set costs no read.
				ask := slices.DeleteFunc(slices.Clone(r.ResourceNames), func(n string) bool {
					return allowsDelete(computed, group, resource, Object{Namespace: ns, Name: n})
				})
				if len(r.ResourceNames) > 0 && len(ask) == 0 {
					continue
				}
				left, err := c.Remaining(ctx, group, resource, ns, ask)
				if err != nil {
					unknown = true
					continue
				}
				for _, o := range left {
					if !allowsDelete(computed, group, resource, o) {
						names = append(names, o.Name)
					}
				}
			}
		}
		switch {
		case unknown:
			keep, why = append(keep, *r.DeepCopy()), append(why, HoldObjectUnreadable)
		case len(names) > 0:
			slices.Sort(names)
			kept := *r.DeepCopy()
			kept.ResourceNames = slices.Compact(names)
			keep, why = append(keep, kept), append(why, HoldNotDeleted)
		}
	}
	return keep, why
}

// without returns the rules that now does not hold.
func without(rules, now []rbacv1.PolicyRule) []rbacv1.PolicyRule {
	return slices.DeleteFunc(slices.Clone(rules), func(r rbacv1.PolicyRule) bool { return provRuleHeld(now, r) })
}
