package rbacgrant

import (
	"encoding/json"
	"reflect"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
)

func escalateRule(resource string, names ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{GroupRBAC}, Resources: []string{resource}, ResourceNames: names, Verbs: []string{"escalate"}}
}

// #942: an excepted ClusterRole gives exactly one escalate rule, name scoped, in the ClusterRole.
func TestExceptedClusterRoleGivesOneNameScopedEscalate(t *testing.T) {
	g := ex0(t, `["ClusterRole//portal-admins-read-kyverno/rel"]`).Grant("rel", nil)
	if want := []rbacv1.PolicyRule{escalateRule("clusterroles", "portal-admins-read-kyverno")}; !reflect.DeepEqual(g.Cluster, want) {
		t.Fatalf("cluster rules %v, want %v", g.Cluster, want)
	}
	if len(g.Namespaced) != 0 {
		t.Fatalf("a ClusterRole exception widened a namespace: %v", g.Namespaced)
	}
}

// An excepted Role gives escalate in the Role of its own namespace and nowhere else.
func TestExceptedRoleGivesEscalateInItsNamespace(t *testing.T) {
	g := ex0(t, `["Role/team/r1/rel","Role/team/r2/rel","Role/other/r3/rel"]`).Grant("rel", nil)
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
		g := ex0(t, raw).Grant("rel", nil)
		if len(g.Cluster) != 0 || len(g.Namespaced) != 0 {
			t.Errorf("%s: granted %+v, want nothing", name, g)
		}
	}
}

// The contained rules are never copied: the grant is one escalate rule per scope whatever the role holds
// or the chart observes, and it is independent of the derived grant (it is written to objects of its own).
func TestEscalateNeverCopiesTheContainedRules(t *testing.T) {
	derived := Compute([]Resource{{Group: GroupRBAC, Resource: "clusterroles", Name: "wide", Verbs: []string{"*"}}})
	g := ex0(t, `["ClusterRole//wide/rel"]`).Grant("rel", nil)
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
	g := ex0(t, `["ClusterRole//x/rel"]`).Grant("rel", nil)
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

func bindRule(resource string, names ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{GroupRBAC}, Resources: []string{resource}, ResourceNames: names, Verbs: []string{"bind"}}
}

func binding(resource, ns, name string, ref *RoleRef) Resource {
	return Resource{Group: GroupRBAC, Resource: resource, Namespace: ns, Name: name, Verbs: []string{"*"}, RoleRef: ref}
}

const rbacGroup = "rbac.authorization.k8s.io"

// #942: a listed ClusterRoleBinding gives exactly one bind on its roleRef's ClusterRole, in the ClusterRole.
func TestExceptedClusterRoleBindingGivesOneBind(t *testing.T) {
	res := []Resource{binding("clusterrolebindings", "", "crb", &RoleRef{APIGroup: rbacGroup, Kind: "ClusterRole", Name: "wide"})}
	g := ex0(t, `["ClusterRoleBinding//crb/rel"]`).Grant("rel", res)
	if want := []rbacv1.PolicyRule{bindRule("clusterroles", "wide")}; !reflect.DeepEqual(g.Cluster, want) {
		t.Fatalf("cluster rules %v, want %v", g.Cluster, want)
	}
	if len(g.Namespaced) != 0 {
		t.Fatalf("widened a namespace: %v", g.Namespaced)
	}
}

// A listed RoleBinding to a Role: bind on roles, in the binding's namespace. To a ClusterRole: bind on
// clusterroles, still in the binding's namespace (BindingAuthorized checks the binding's namespace).
func TestExceptedRoleBindingGivesBindInItsNamespace(t *testing.T) {
	res := []Resource{
		binding("rolebindings", "team", "to-role", &RoleRef{Kind: "Role", Name: "r"}),
		binding("rolebindings", "team", "to-cr", &RoleRef{APIGroup: rbacGroup, Kind: "ClusterRole", Name: "cr"}),
		binding("rolebindings", "team", "unlisted", &RoleRef{Kind: "ClusterRole", Name: "other"}),
	}
	g := ex0(t, `["RoleBinding/team/to-role/rel","RoleBinding/team/to-cr/rel"]`).Grant("rel", res)
	if len(g.Cluster) != 0 {
		t.Fatalf("a RoleBinding widened the ClusterRole: %v", g.Cluster)
	}
	want := []rbacv1.PolicyRule{bindRule("clusterroles", "cr"), bindRule("roles", "r")}
	if !reflect.DeepEqual(g.Namespaced["team"], want) || len(g.Namespaced) != 1 {
		t.Fatalf("team rules %v, want %v", g.Namespaced, want)
	}
}

// Nothing for: a binding not listed, listed for another release, with no roleRef, a roleRef that is not
// a Role or ClusterRole, another API group, or entries that disagree.
func TestNoBindWithoutAListedBindingAndAKnownRoleRef(t *testing.T) {
	good := &RoleRef{Kind: "ClusterRole", Name: "cr"}
	for name, c := range map[string]struct {
		raw string
		res []Resource
	}{
		"not listed":      {`[]`, []Resource{binding("clusterrolebindings", "", "b", good)}},
		"other release":   {`["ClusterRoleBinding//b/other"]`, []Resource{binding("clusterrolebindings", "", "b", good)}},
		"no roleRef":      {`["ClusterRoleBinding//b/rel"]`, []Resource{binding("clusterrolebindings", "", "b", nil)}},
		"no entry":        {`["ClusterRoleBinding//b/rel"]`, nil},
		"wrong kind":      {`["RoleBinding/n/b/rel"]`, []Resource{binding("rolebindings", "n", "b", &RoleRef{Kind: "ServiceAccount", Name: "x"})}},
		"wrong group":     {`["RoleBinding/n/b/rel"]`, []Resource{binding("rolebindings", "n", "b", &RoleRef{APIGroup: "x.io", Kind: "Role", Name: "x"})}},
		"empty name":      {`["RoleBinding/n/b/rel"]`, []Resource{binding("rolebindings", "n", "b", &RoleRef{Kind: "Role"})}},
		"other namespace": {`["RoleBinding/n/b/rel"]`, []Resource{binding("rolebindings", "m", "b", &RoleRef{Kind: "Role", Name: "x"})}},
		"disagree": {`["ClusterRoleBinding//b/rel"]`, []Resource{binding("clusterrolebindings", "", "b", good),
			binding("clusterrolebindings", "", "b", &RoleRef{Kind: "ClusterRole", Name: "other"})}},
		"CRB to a Role": {`["ClusterRoleBinding//b/rel"]`, []Resource{binding("clusterrolebindings", "", "b", &RoleRef{Kind: "Role", Name: "r"})}},
	} {
		g := ex0(t, c.raw).Grant("rel", c.res)
		if len(g.Cluster) != 0 || len(g.Namespaced) != 0 {
			t.Errorf("%s: granted %+v, want nothing", name, g)
		}
	}
}

// An older inspector's answer has no roleRef key: it decodes, and the binding gets nothing.
func TestOlderInspectorAnswerDecodesAndGrantsNothingForBindings(t *testing.T) {
	var res []Resource
	if err := json.Unmarshal([]byte(`[{"group":"rbac.authorization.k8s.io","version":"v1","resource":"clusterrolebindings","name":"b","namespace":"","verbs":["*"]}]`), &res); err != nil {
		t.Fatal(err)
	}
	if g := ex0(t, `["ClusterRoleBinding//b/rel"]`).Grant("rel", res); len(g.Cluster) != 0 {
		t.Errorf("granted %v", g.Cluster)
	}
	var withRef []Resource
	_ = json.Unmarshal([]byte(`[{"group":"rbac.authorization.k8s.io","resource":"clusterrolebindings","name":"b","namespace":"","roleRef":{"apiGroup":"rbac.authorization.k8s.io","kind":"ClusterRole","name":"cr"}}]`), &withRef)
	if g := ex0(t, `["ClusterRoleBinding//b/rel"]`).Grant("rel", withRef); !reflect.DeepEqual(g.Cluster, []rbacv1.PolicyRule{bindRule("clusterroles", "cr")}) {
		t.Errorf("granted %v", g.Cluster)
	}
}

// #946 with #942. chart-inspector reports a cluster-scoped hook object with NO namespace (it used to default one),
// and a namespaced one with the release namespace. Exceptions.Grant reads a binding's roleRef by exactly those
// two coordinates (roleRefOf: resource and namespace), so a hook ClusterRoleBinding and a hook RoleBinding both
// produce the right bind, in the right scope, with the right resourceNames.
func TestBindForBindingsAsChartInspectorReportsThemAtTheirScope(t *testing.T) {
	var res []Resource
	if err := json.Unmarshal([]byte(`[
	 {"group":"rbac.authorization.k8s.io","version":"v1","resource":"clusterrolebindings","name":"hook-crb","namespace":"","verbs":["*"],
	  "roleRef":{"apiGroup":"rbac.authorization.k8s.io","kind":"ClusterRole","name":"wide-cr"}},
	 {"group":"rbac.authorization.k8s.io","version":"v1","resource":"rolebindings","name":"hook-rb","namespace":"rel-ns","verbs":["*"],
	  "roleRef":{"apiGroup":"rbac.authorization.k8s.io","kind":"ClusterRole","name":"wide-cr2"}},
	 {"group":"rbac.authorization.k8s.io","version":"v1","resource":"rolebindings","name":"hook-rb-role","namespace":"rel-ns","verbs":["*"],
	  "roleRef":{"apiGroup":"rbac.authorization.k8s.io","kind":"Role","name":"wide-role"}}]`), &res); err != nil {
		t.Fatal(err)
	}
	g := ex0(t, `["ClusterRoleBinding//hook-crb/rel","RoleBinding/rel-ns/hook-rb/rel","RoleBinding/rel-ns/hook-rb-role/rel"]`).Grant("rel", res)
	if want := []rbacv1.PolicyRule{bindRule("clusterroles", "wide-cr")}; !reflect.DeepEqual(g.Cluster, want) {
		t.Errorf("cluster rules %v, want %v", g.Cluster, want)
	}
	if want := []rbacv1.PolicyRule{bindRule("clusterroles", "wide-cr2"), bindRule("roles", "wide-role")}; !reflect.DeepEqual(g.Namespaced["rel-ns"], want) || len(g.Namespaced) != 1 {
		t.Errorf("namespaced rules %v, want rel-ns: %v", g.Namespaced, want)
	}
	// The old (pre-#946) spelling of the same cluster-scoped object, with the release namespace defaulted in,
	// is a different coordinate: it grants nothing rather than a bind in the wrong scope.
	old := []Resource{binding("clusterrolebindings", "rel-ns", "hook-crb", &RoleRef{APIGroup: rbacGroup, Kind: "ClusterRole", Name: "wide-cr"})}
	if g := ex0(t, `["ClusterRoleBinding//hook-crb/rel"]`).Grant("rel", old); len(g.Cluster) != 0 || len(g.Namespaced) != 0 {
		t.Errorf("a ClusterRoleBinding reported with a namespace granted %+v", g)
	}
}
