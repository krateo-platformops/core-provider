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

// The contained rules are never copied: the grant is the same whatever the role holds, and the merge with
// the derived grant adds only the escalate rule.
func TestEscalateNeverCopiesTheContainedRules(t *testing.T) {
	derived := Compute([]Resource{{Group: GroupRBAC, Resource: "clusterroles", Name: "wide", Verbs: []string{"*"}}})
	merged := derived.Merge(ex0(t, `["ClusterRole//wide/rel"]`).Grant("rel"))
	if len(merged.Cluster) != len(derived.Cluster)+1 {
		t.Fatalf("merged %d cluster rules from %d derived, want exactly one more", len(merged.Cluster), len(derived.Cluster))
	}
	for _, r := range merged.Cluster {
		if reflect.DeepEqual(r, escalateRule("clusterroles", "wide")) {
			continue
		}
		found := false
		for _, d := range derived.Cluster {
			found = found || reflect.DeepEqual(r, d)
		}
		if !found {
			t.Errorf("rule %v is neither derived nor the escalate rule", r)
		}
	}
	// Idempotent: merging twice adds nothing.
	if again := merged.Merge(ex0(t, `["ClusterRole//wide/rel"]`).Grant("rel")); !reflect.DeepEqual(again, merged) {
		t.Errorf("a second merge changed the grant: %v", again)
	}
}

// The escalate rule is not a wildcard, so it never trips the clamp.
func TestEscalateRuleDoesNotTripTheClamp(t *testing.T) {
	g := Grant{}.Merge(ex0(t, `["ClusterRole//x/rel"]`).Grant("rel"))
	if v, _ := Clamp(g, "rel", Exceptions{}); v != VerdictAllowed {
		t.Errorf("verdict %q, want allowed", v)
	}
}
