package rbacgrant

import (
	"reflect"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
)

func escalateRule(resource string, names ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{GroupRBAC}, Resources: []string{resource}, ResourceNames: names, Verbs: []string{"escalate"}}
}

// #942: an excepted ClusterRole gives exactly one escalate rule, name scoped, in the ClusterRole.
func TestExceptedClusterRoleGivesOneNameScopedEscalate(t *testing.T) {
	g := ex0(t, `["ClusterRole//portal-admins-read-kyverno/rel"]`).Grant("rel")
	if want := []rbacv1.PolicyRule{escalateRule("clusterroles", "portal-admins-read-kyverno")}; !reflect.DeepEqual(g.Cluster, want) {
		t.Fatalf("cluster rules %v, want %v", g.Cluster, want)
	}
	if len(g.Namespaced) != 0 {
		t.Fatalf("a ClusterRole exception widened a namespace: %v", g.Namespaced)
	}
}

// An excepted Role gives escalate in the Role of its own namespace and nowhere else.
func TestExceptedRoleGivesEscalateInItsNamespace(t *testing.T) {
	g := ex0(t, `["Role/team/r1/rel","Role/team/r2/rel","Role/other/r3/rel"]`).Grant("rel")
	if len(g.Cluster) != 0 {
		t.Fatalf("a Role exception widened the ClusterRole: %v", g.Cluster)
	}
	if want := []rbacv1.PolicyRule{escalateRule("roles", "r1", "r2")}; !reflect.DeepEqual(g.Namespaced["team"], want) {
		t.Errorf("team rules %v, want %v", g.Namespaced["team"], want)
	}
	if want := []rbacv1.PolicyRule{escalateRule("roles", "r3")}; !reflect.DeepEqual(g.Namespaced["other"], want) {
		t.Errorf("other rules %v, want %v", g.Namespaced["other"], want)
	}
}

// Nothing is granted for another release, an unlisted object, a binding (roleRef unknown) or a malformed entry.
func TestNoEscalateWithoutAMatchingException(t *testing.T) {
	for name, raw := range map[string]string{
		"none":            `[]`,
		"another release": `["ClusterRole//x/other","Role/team/x/other"]`,
		"binding":         `["RoleBinding/team/b/rel","ClusterRoleBinding//b/rel"]`,
		"malformed":       `["ClusterRole//x","Role//x/rel","ClusterRole/ns/x/rel","a/b/c/d/e"]`,
		"release prefix":  `["ClusterRole//x/rel-2"]`,
	} {
		g := ex0(t, raw).Grant("rel")
		if len(g.Cluster) != 0 || len(g.Namespaced) != 0 {
			t.Errorf("%s: granted %+v, want nothing", name, g)
		}
	}
}

// The contained rules are never copied: the grant is one escalate rule per scope whatever the role holds
// or the chart observes, and it is independent of the derived grant (it is written to objects of its own).
func TestEscalateNeverCopiesTheContainedRules(t *testing.T) {
	derived := Compute([]Resource{{Group: GroupRBAC, Resource: "clusterroles", Name: "wide", Verbs: []string{"*"}}})
	g := ex0(t, `["ClusterRole//wide/rel"]`).Grant("rel")
	if want := []rbacv1.PolicyRule{escalateRule("clusterroles", "wide")}; !reflect.DeepEqual(g.Cluster, want) {
		t.Fatalf("cluster rules %v, want exactly %v", g.Cluster, want)
	}
	for _, r := range derived.Cluster {
		if reflect.DeepEqual(r, escalateRule("clusterroles", "wide")) {
			t.Fatalf("the derived grant carries the escalate rule: it belongs to the exception objects only")
		}
	}
}

// The escalate rule is not a wildcard, so it would never trip the clamp.
func TestEscalateRuleDoesNotTripTheClamp(t *testing.T) {
	g := ex0(t, `["ClusterRole//x/rel"]`).Grant("rel")
	if v, _ := Clamp(g, "rel", Exceptions{}); v != VerdictAllowed {
		t.Errorf("verdict %q, want allowed", v)
	}
}

// The exception objects' names: unambiguous per release, and outside the shared objects' predicate.
func TestExceptionObjectNames(t *testing.T) {
	if got := ExceptionsObjectName("rel"); got != "rel-krateo-rbac-exceptions" {
		t.Fatalf("name %q", got)
	}
	for _, n := range []string{"rel-krateo-rbac-exceptions", "a-krateo-rbac-krateo-rbac-exceptions"} {
		if !OwnedExceptionsName(n) || OwnedName(n) {
			t.Errorf("%q: OwnedExceptionsName=%v OwnedName=%v, want true,false", n, OwnedExceptionsName(n), OwnedName(n))
		}
	}
	for _, n := range []string{"rel-krateo-rbac", "-krateo-rbac-exceptions", "rel", ""} {
		if OwnedExceptionsName(n) {
			t.Errorf("%q must not be an exception object name", n)
		}
	}
	// the shared and the exception name of one release never coincide, nor does one release's exception name
	// equal another release's shared name
	for _, r := range []string{"a", "a-krateo-rbac", "x-exceptions"} {
		if ExceptionsObjectName(r) == ObjectName(r) || OwnedName(ExceptionsObjectName(r)) {
			t.Errorf("release %q: exception name collides with the shared predicate", r)
		}
	}
	if HasExceptionsOwner(map[string]string{OwnerLabelKey("u"): "true"}) {
		t.Error("the shared owner key must not read as an exception owner")
	}
}
