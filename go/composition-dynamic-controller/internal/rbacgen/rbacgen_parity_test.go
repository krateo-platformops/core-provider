package rbacgen

import (
	"context"
	"encoding/json"
	"math/rand"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/chartinspector"
)

// repoRoot is the repository root: this package is go/composition-dynamic-controller/internal/rbacgen.
const repoRoot = "../../../.."

type parityCase struct {
	Name       string                         `json:"name"`
	Scoped     bool                           `json:"scoped"`
	Resources  []chartinspector.Resource      `json:"resources"`
	Cluster    []rbacv1.PolicyRule            `json:"cluster"`
	Namespaced map[string][]rbacv1.PolicyRule `json:"namespaced"`
}

func loadParity(t *testing.T) []parityCase {
	t.Helper()
	raw, err := os.ReadFile(repoRoot + "/docs/design/rbac-derivation-parity.json")
	require.NoError(t, err)
	var f struct {
		Cases []parityCase `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &f))
	require.NotEmpty(t, f.Cases, "the parity table is empty; this pin reads nothing")
	return f.Cases
}

// The cdc's live writer and core-provider's stage-2 granter derive from the SAME table (#923). The
// granter's twin of this test reads the same file; a rule that differs between the writers reads as a
// shadow-comparison mismatch on every scoped composition.
func TestDerivationMatchesTheParityTable(t *testing.T) {
	for _, c := range loadParity(t) {
		t.Run(c.Name, func(t *testing.T) {
			mi := new(MockChartInspector)
			mi.On("Resources", mock.Anything, mock.Anything).Return(c.Resources, nil)
			g := NewRBACGen("sa", "sa-ns", mi).WithBaseName("base")
			p, err := g.Generate(context.Background(), Parameters{CompositionName: "c", CompositionNamespace: "c-ns"})
			require.NoError(t, err)

			assert.Equal(t, orEmpty(c.Cluster), orEmpty(p.ClusterRole.Rules), "ClusterRole rules")
			require.Len(t, p.Namespaced, len(c.Namespaced))
			for ns, want := range c.Namespaced {
				require.Contains(t, p.Namespaced, ns)
				assert.Equal(t, want, p.Namespaced[ns].Role.Rules, "Role rules in %s", ns)
			}
			if c.Scoped {
				all := slices.Clone(p.ClusterRole.Rules)
				for _, n := range p.Namespaced {
					all = append(all, n.Role.Rules...)
				}
				for _, r := range all {
					assert.NotContains(t, r.Verbs, "*", "a scoped case must not carry a wildcard: %+v", r)
					assert.NotContains(t, r.Verbs, "escalate")
					assert.NotContains(t, r.Verbs, "bind")
				}
			}
		})
	}
}

func orEmpty(r []rbacv1.PolicyRule) []rbacv1.PolicyRule {
	if r == nil {
		return []rbacv1.PolicyRule{}
	}
	return r
}

// Whatever the order of the observations, a name has the verbs of its own observations and no other name's.
func TestEachNameHasTheVerbsOfItsOwnObservations(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	read, all := []string{"get", "list", "watch"}, []string{"*"}
	obs := []observation{
		{resource: "secrets", namespace: "ns", name: "read", verbs: read},
		{resource: "secrets", namespace: "ns", name: "written", verbs: all},
		{resource: "secrets", namespace: "ns", name: "both", verbs: read},
		{resource: "secrets", namespace: "ns", name: "both", verbs: all},
		{resource: "secrets", namespace: "ns", name: "patched", verbs: []string{"patch", "get"}},
		{resource: "secrets", namespace: "ns", name: "patched-in-two", verbs: []string{"patch"}},
		{resource: "secrets", namespace: "ns", name: "patched-in-two", verbs: []string{"get"}},
		{resource: "secrets", namespace: "other-ns", name: "read", verbs: all},
	}
	want := deriveRules(obs)
	got := map[string][]string{} // namespace/name -> verbs of the named rules
	for _, d := range want {
		for _, n := range d.rule.ResourceNames {
			assert.NotContains(t, got, d.key.namespace+"/"+n, "a name is in one named rule")
			got[d.key.namespace+"/"+n] = d.rule.Verbs
		}
	}
	written := []string{"delete", "get", "list", "patch", "update", "watch"}
	assert.Equal(t, map[string][]string{
		"ns/read": read, "ns/written": written, "ns/both": written,
		"ns/patched": {"get", "patch"}, "ns/patched-in-two": {"get", "patch"}, "other-ns/read": written,
	}, got)
	assert.Len(t, want, 6, "create and three named rules in ns, create and one in other-ns")

	r := rand.New(rand.NewSource(1))
	for range 50 {
		r.Shuffle(len(obs), func(i, j int) { obs[i], obs[j] = obs[j], obs[i] })
		assert.Equal(t, want, deriveRules(obs))
	}
}
