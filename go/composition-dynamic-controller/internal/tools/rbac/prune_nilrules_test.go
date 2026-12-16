package rbac

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
)

// An empty `rules` comes back from the apiserver as null (the ClusterRole the platform creates before it
// has a rule). Found by the kind e2e: reading that as "unreadable" held every prune of such an object
// forever. It is no rules.
func TestSettleReadsNullRulesAsNoRules(t *testing.T) {
	cr := mkRole("ClusterRole", "", "rel-krateo-rbac", owned(ownerA), provAnn(ownerA, refA, ""), ruleOld)
	cr.Object["rules"] = nil
	i := NewRBACInstaller(fakeRBACClient(cr))
	out := &outcomes{}
	i.Prune = pcfg(PruneOn, ownerA, refA, nil, out)
	r, err := rulesOf(cr)
	require.NoError(t, err)
	assert.Empty(t, r)
	require.NoError(t, i.Settle(context.Background(), computedFor(ownerA, "ns", ruleWeb)))
	assert.False(t, out.has("held/unreadable_object"), "%v", out.got)
	rules, _ := getRules(t, i, pruneGVRClusterRoles, "", "rel-krateo-rbac")
	assert.Equal(t, []rbacv1.PolicyRule{ruleWeb}, rules, "the empty object is settled to the computed set")
}
