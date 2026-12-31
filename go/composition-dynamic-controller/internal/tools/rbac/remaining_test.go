package rbac

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func ruleOn(resource string, verbs []string, names ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{resource}, ResourceNames: names, Verbs: verbs}
}

// What a prune keeps of the rules it would remove, by what the cluster says about their objects (#1047).
func TestSettleKeepsTheRightToDeleteWhatIsStillThere(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac-prune")
	all, look := []string{"delete", "get", "patch"}, []string{"get", "list", "watch"}
	current := ruleOn("configmaps", all, "app")
	for name, c := range map[string]struct {
		stale []rbacv1.PolicyRule
		there []Object
		err   error
		keeps []rbacv1.PolicyRule
		held  string
		asks  int
	}{
		"gone":                      {stale: []rbacv1.PolicyRule{ruleOn("configmaps", all, "old")}, asks: 1},
		"still there":               {stale: []rbacv1.PolicyRule{ruleOn("configmaps", all, "old")}, there: []Object{{"ns", "old"}}, keeps: []rbacv1.PolicyRule{ruleOn("configmaps", all, "old")}, held: "held/object_not_deleted/1", asks: 1},
		"one of three, one current": {stale: []rbacv1.PolicyRule{ruleOn("configmaps", all, "app", "gone", "old")}, there: []Object{{"ns", "old"}}, keeps: []rbacv1.PolicyRule{ruleOn("configmaps", all, "old")}, held: "held/object_not_deleted/1", asks: 1},
		"a rule without names": {stale: []rbacv1.PolicyRule{ruleOn("configmaps", []string{"*"})}, there: []Object{{"ns", "old"}, {"ns", "app"}},
			keeps: []rbacv1.PolicyRule{ruleOn("configmaps", []string{"*"}, "old")}, held: "held/object_not_deleted/1", asks: 1},
		"a rule without names, all current": {stale: []rbacv1.PolicyRule{ruleOn("configmaps", []string{"*"})}, there: []Object{{"ns", "app"}}, asks: 1},
		"could not tell":                    {stale: []rbacv1.PolicyRule{ruleOn("configmaps", all, "gone", "old")}, err: errors.New("forbidden"), keeps: []rbacv1.PolicyRule{ruleOn("configmaps", all, "gone", "old")}, held: "held/object_unreadable/1", asks: 1},
		"any resource: could not tell":      {stale: []rbacv1.PolicyRule{ruleOn("*", all)}, keeps: []rbacv1.PolicyRule{ruleOn("*", all)}, held: "held/object_unreadable/1"},
		"it never allowed a deletion":       {stale: []rbacv1.PolicyRule{ruleOn("configmaps", look, "old")}, there: []Object{{"ns", "old"}}},
		"a subresource":                     {stale: []rbacv1.PolicyRule{ruleOn("configmaps/status", all, "old")}, there: []Object{{"ns", "old"}}},
		"all current":                       {stale: []rbacv1.PolicyRule{ruleOn("configmaps", append(all, "update"), "app")}, there: []Object{{"ns", "app"}}},
		"only the stale one of two rules": {stale: []rbacv1.PolicyRule{ruleOn("configmaps", all, "old"), ruleOn("secrets", look, "x")}, there: []Object{{"ns", "old"}},
			keeps: []rbacv1.PolicyRule{ruleOn("configmaps", all, "old")}, held: "held/object_not_deleted/1", asks: 1},
	} {
		t.Run(name, func(t *testing.T) {
			for _, mode := range []PruneMode{PruneOn, PruneReport} {
				before := append([]rbacv1.PolicyRule{current}, c.stale...)
				dyn := fakeRBACClient(mkRole("Role", "ns", "rel-krateo-rbac", owned(ownerA), provAnn(ownerA, refA, "", before...), before...))
				w, out, asks := recordWrites(dyn), &outcomes{}, 0
				i := NewRBACInstaller(dyn)
				i.Prune = pcfg(mode, ownerA, refA, nil, out)
				i.Prune.Remaining = func(_ context.Context, _, _, ns string, _ []string) ([]Object, error) {
					asks++
					assert.Equal(t, "ns", ns)
					return c.there, c.err
				}
				computed := computedFor(ownerA, "ns", current)
				computed.ClusterRole = nil
				require.NoError(t, i.Settle(context.Background(), computed))
				assert.Equal(t, c.asks, asks, "reads")
				if c.held == "" {
					assert.False(t, out.has("held"), "%v", out.got)
				} else {
					assert.True(t, out.has(c.held), "%v", out.got)
				}
				rules, _ := getRules(t, i, pruneGVRRoles, "ns", "rel-krateo-rbac")
				if mode == PruneReport {
					assert.Zero(t, w.count(), "report changes nothing")
					assert.Equal(t, before, rules)
					continue
				}
				want := append([]rbacv1.PolicyRule{current}, c.keeps...)
				assert.Equal(t, want, rules)
				// The next pass, with its apply, finds nothing to do.
				n := w.count()
				_, err := i.ApplyRole(context.Background(), computed.Namespaced["ns"].Role)
				require.NoError(t, err)
				require.NoError(t, i.Settle(context.Background(), computed))
				assert.Equal(t, n, w.count(), "a second pass writes nothing")
			}
		})
	}
}

// A ClusterRole's rule can be for an object in any namespace, which that namespace's Role may allow deleting now.
func TestSettleLooksForAClusterRolesObjectsInEveryNamespace(t *testing.T) {
	all := []string{"delete", "get"}
	stale := ruleOn("configmaps", all, "a")
	dyn := fakeRBACClient(mkRole("ClusterRole", "", "rel-krateo-rbac", owned(ownerA), nil, stale))
	i := NewRBACInstaller(dyn)
	i.Prune = pcfg(PruneOn, ownerA, refA, nil, &outcomes{})
	there := []Object{{"ns", "a"}, {"other", "a"}}
	i.Prune.Remaining = func(_ context.Context, _, _, ns string, _ []string) ([]Object, error) {
		assert.Empty(t, ns)
		return there, nil
	}
	computed := computedFor(ownerA, "ns", stale)
	computed.ClusterRole.Rules = nil
	require.NoError(t, i.Settle(context.Background(), computed))
	rules, _ := getRules(t, i, pruneGVRClusterRoles, "", "rel-krateo-rbac")
	assert.Equal(t, []rbacv1.PolicyRule{stale}, rules, "nothing else allows deleting other/a")
	there = there[:1]
	require.NoError(t, i.Settle(context.Background(), computed))
	rules, _ = getRules(t, i, pruneGVRClusterRoles, "", "rel-krateo-rbac")
	assert.Empty(t, rules, "the Role in ns allows deleting ns/a")
}

// A role that the computed set no longer mentions stays with its binding, reduced to what is still needed, and the
// binding names the controller of now.
func TestSettleKeepsAnUnmentionedRoleWithItsBinding(t *testing.T) {
	all := []string{"delete", "get"}
	old := ruleOn("configmaps", all, "old")
	binding := mkRole("RoleBinding", "old-ns", "rel-krateo-rbac", owned(ownerA), nil)
	delete(binding.Object, "rules")
	binding.Object["subjects"] = []any{map[string]any{"kind": "ServiceAccount", "name": "before", "namespace": "sys"}}
	dyn := fakeRBACClient(mkRole("Role", "old-ns", "rel-krateo-rbac", owned(ownerA), nil, old, ruleSvc), binding)
	i := NewRBACInstaller(dyn)
	i.Prune = pcfg(PruneOn, ownerA, refA, nil, &outcomes{})
	i.Prune.ServiceAccountNamespace, i.Prune.ServiceAccountName = "sys", "now"
	there := []Object{{"old-ns", "old"}}
	i.Prune.Remaining = func(context.Context, string, string, string, []string) ([]Object, error) { return there, nil }
	require.NoError(t, i.Settle(context.Background(), computedFor(ownerA, "ns", ruleJobs)))
	rules, _ := getRules(t, i, pruneGVRRoles, "old-ns", "rel-krateo-rbac")
	assert.Equal(t, []rbacv1.PolicyRule{old}, rules)
	b, err := i.client(pruneGVRRoleBindings, "old-ns").Get(context.Background(), "rel-krateo-rbac", metav1.GetOptions{})
	require.NoError(t, err, "the role means nothing without its binding")
	assert.Equal(t, []any{map[string]any{"kind": "ServiceAccount", "name": "now", "namespace": "sys"}}, b.Object["subjects"])

	there = nil
	require.NoError(t, i.Settle(context.Background(), computedFor(ownerA, "ns", ruleJobs)))
	for _, gvr := range []string{"roles", "rolebindings"} {
		l, err := i.client(pruneGVRRoles.GroupVersion().WithResource(gvr), "old-ns").List(context.Background(), metav1.ListOptions{})
		require.NoError(t, err)
		assert.Empty(t, l.Items, strings.ToUpper(gvr)+" goes with the object")
	}
}
