package compositiondefinitions

import (
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	"github.com/stretchr/testify/assert"
	rbacv1 "k8s.io/api/rbac/v1"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// #942 bindings on the exception objects: the bind rules ride the same objects as escalate, written exactly,
// never into the shared <release>-krateo-rbac, removed with their exception, and bound to the same subject.

func inspRef(kind, name string) *rbacgrant.RoleRef {
	return &rbacgrant.RoleRef{APIGroup: rbacgrant.GroupRBAC, Kind: kind, Name: name}
}

// What chart-inspector reports for the chart's bindings: a ClusterRoleBinding (cluster scoped, so no
// namespace), a RoleBinding to a Role and a RoleBinding to a ClusterRole, both in "ns".
var bindRes = []rbacgrant.Resource{
	{Group: rbacgrant.GroupRBAC, Resource: "clusterrolebindings", Name: "crb", Verbs: []string{"*"}, RoleRef: inspRef("ClusterRole", "wide-cr")},
	{Group: rbacgrant.GroupRBAC, Resource: "rolebindings", Namespace: "ns", Name: "rb", Verbs: []string{"*"}, RoleRef: inspRef("Role", "wide-role")},
	{Group: rbacgrant.GroupRBAC, Resource: "rolebindings", Namespace: "ns", Name: "rb2", Verbs: []string{"*"}, RoleRef: inspRef("ClusterRole", "wide-cr2")},
}

const bindList = `"ClusterRoleBinding//crb/rel","RoleBinding/ns/rb/rel","RoleBinding/ns/rb2/rel"`

func assertBindsHeld(t *testing.T, dyn *dynamicfake.FakeDynamicClient, sub rbacv1.Subject) {
	t.Helper()
	assert.True(t, holds(t, dyn, sub, "clusterroles", "bind", "wide-cr"), "bind on wide-cr (ClusterRoleBinding) is not held")
	assert.True(t, holds(t, dyn, sub, "roles", "bind", "wide-role"), "bind on wide-role (RoleBinding to a Role) is not held")
	assert.True(t, holds(t, dyn, sub, "clusterroles", "bind", "wide-cr2"), "bind on wide-cr2 (RoleBinding to a ClusterRole) is not held")
}

func TestBindIsWrittenExactlyIntoTheExceptionObjectsAndNotTheSharedOnes(t *testing.T) {
	dyn := prFake()
	w := prWriter(dyn, rbacgrant.PruneOn, nil, &prOutcomes{})
	exc := excList(t, `["ClusterRole//cr1/rel","Role/ns/r1/rel",`+bindList+`]`).Grant(prRel, bindRes)
	excGrant(t, w, prUIDA, prWant(prCM), exc, excSubject)
	en := rbacgrant.ExceptionsObjectName(prRel)

	cr, _ := prGet(t, w, clusterRolesGVR, "", en)
	assert.Equal(t, []rbacv1.PolicyRule{excRule("clusterroles", "escalate", "cr1"), excRule("clusterroles", "bind", "wide-cr")}, cr)
	// a RoleBinding is checked in ITS namespace, so both of its binds live in the Role of "ns", whatever kind the roleRef is
	r, _ := prGet(t, w, rolesGVR, "ns", en)
	assert.Equal(t, []rbacv1.PolicyRule{excRule("roles", "escalate", "r1"),
		excRule("clusterroles", "bind", "wide-cr2"), excRule("roles", "bind", "wide-role")}, r)

	// the shared objects hold only the derived grant: no escalate, no bind
	scr, _ := prGet(t, w, clusterRolesGVR, "", rbacgrant.ObjectName(prRel))
	assert.Equal(t, []rbacv1.PolicyRule{prCM}, scr, "an exception rule leaked into the shared ClusterRole")
	sr, _ := prGet(t, w, rolesGVR, "ns", rbacgrant.ObjectName(prRel))
	assert.Equal(t, []rbacv1.PolicyRule{prCM}, sr, "an exception rule leaked into the shared Role")
	assertBindsHeld(t, dyn, excSubject)
}

func TestBindIsRemovedWithItsException(t *testing.T) {
	dyn := prFake()
	w := prWriter(dyn, rbacgrant.PruneOn, nil, &prOutcomes{})
	en := rbacgrant.ExceptionsObjectName(prRel)
	step := func(list string) {
		excGrant(t, w, prUIDA, prWant(prCM), excList(t, `[`+list+`]`).Grant(prRel, bindRes), excSubject)
	}
	step(`"Role/ns/r1/rel",` + bindList)
	assert.True(t, holds(t, dyn, excSubject, "roles", "bind", "wide-role"))

	step(`"Role/ns/r1/rel","ClusterRoleBinding//crb/rel","RoleBinding/ns/rb2/rel"`) // rb removed
	assert.False(t, holds(t, dyn, excSubject, "roles", "bind", "wide-role"), "bind survived the removal of its exception")
	assert.True(t, holds(t, dyn, excSubject, "clusterroles", "bind", "wide-cr2"))

	step(`"Role/ns/r1/rel","RoleBinding/ns/rb2/rel"`) // crb removed: the cluster object goes with its last rule
	assert.False(t, existsObj(dyn, clusterRolesGVR, "", en), "the ClusterRole outlived its last exception")
	assert.False(t, holds(t, dyn, excSubject, "clusterroles", "bind", "wide-cr"))

	step(`"Role/ns/r1/rel"`) // rb2 removed: the Role keeps only the escalate rule
	r, _ := prGet(t, w, rolesGVR, "ns", en)
	assert.Equal(t, []rbacv1.PolicyRule{excRule("roles", "escalate", "r1")}, r)

	step(`"RoleBinding/ns/rb/rel"`) // only a binding left, then nothing
	assert.True(t, holds(t, dyn, excSubject, "roles", "bind", "wide-role"))
	step(``)
	assert.False(t, existsObj(dyn, rolesGVR, "ns", en))
	assert.False(t, existsObj(dyn, roleBindingsGVR, "ns", en))
}

func TestBindIsBoundToThePoolServiceAccount(t *testing.T) {
	dyn := prFake()
	w := prWriter(dyn, rbacgrant.PruneOn, nil, &prOutcomes{})
	sa := deploy.PoolServiceAccount("p1", "krateo-system")
	pool := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: sa.Name, Namespace: sa.Namespace}
	excGrant(t, w, prUIDA, prWant(prCM), excList(t, `[`+bindList+`]`).Grant(prRel, bindRes), pool)
	assertBindsHeld(t, dyn, pool)
	assert.False(t, holds(t, dyn, excSubject, "roles", "bind", "wide-role"), "the dedicated ServiceAccount must not hold what was bound to the pool's")
}
