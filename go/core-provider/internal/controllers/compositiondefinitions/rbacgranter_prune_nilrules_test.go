package compositiondefinitions

import (
	"context"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/types"
)

// An empty `rules` is read back from the apiserver as null (a ClusterRole created before it has a rule). The
// cdc's kind e2e found that reading it as "unreadable" held every prune of such an object forever; it is no
// rules.
func TestGranterSettleReadsNullRulesAsNoRules(t *testing.T) {
	name := rbacgrant.ObjectName(prRel)
	cr := prObj("ClusterRole", "", name, []types.UID{prUIDA}, prProv(prUIDA, prRefA, ""), prOld)
	cr.Object["rules"] = nil
	out := &prOutcomes{}
	w := prWriter(prFake(cr), rbacgrant.PruneOn, nil, out)
	r, err := rulesOfObject(cr)
	require.NoError(t, err)
	assert.Empty(t, r)
	want := prWant(prWeb)
	want.Namespaced = nil
	require.NoError(t, w.settle(context.Background(), settleInput{release: prRel, own: ownerRef{uid: prUIDA, ref: prRefA}, want: want, digest: prDigest}))
	assert.False(t, out.has("held/unreadable_object"), "%v", out.got)
	rules, _ := prGet(t, w, clusterRolesGVR, "", name)
	assert.Equal(t, []rbacv1.PolicyRule{prWeb}, rules)
}
