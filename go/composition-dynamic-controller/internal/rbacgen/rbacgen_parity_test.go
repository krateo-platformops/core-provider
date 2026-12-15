package rbacgen

import (
	"context"
	"encoding/json"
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
