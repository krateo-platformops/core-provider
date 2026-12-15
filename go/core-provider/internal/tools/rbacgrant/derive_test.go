package rbacgrant

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
)

type parityCase struct {
	Name       string                         `json:"name"`
	Scoped     bool                           `json:"scoped"`
	Resources  []Resource                     `json:"resources"`
	Cluster    []rbacv1.PolicyRule            `json:"cluster"`
	Namespaced map[string][]rbacv1.PolicyRule `json:"namespaced"`
}

// The granter and the cdc's live writer derive from the SAME table (#923), read from the same file; a
// rule that differs between them reads as a shadow-comparison mismatch on every scoped composition.
// (repoRoot is declared in contract_test.go.)
func TestDerivationMatchesTheParityTable(t *testing.T) {
	raw, err := os.ReadFile(repoRoot + "/docs/design/rbac-derivation-parity.json")
	require.NoError(t, err)
	var f struct {
		Cases []parityCase `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &f))
	require.NotEmpty(t, f.Cases, "the parity table is empty; this pin reads nothing")
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			g := Compute(c.Resources)
			assert.Equal(t, orEmpty(c.Cluster), orEmpty(g.Cluster), "ClusterRole rules")
			require.Len(t, g.Namespaced, len(c.Namespaced))
			for ns, want := range c.Namespaced {
				require.Contains(t, g.Namespaced, ns)
				assert.Equal(t, want, g.Namespaced[ns], "Role rules in %s", ns)
			}
			if c.Scoped {
				all := slices.Clone(g.Cluster)
				for _, rs := range g.Namespaced {
					all = append(all, rs...)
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

// A scoped grant under the stage-2 clamp: a named rbac-kind observation no longer carries a wildcard, so
// the clamp (which refuses a "*" on the rbac and composition groups) has nothing to refuse, and the
// comparison reads resourceNames as part of the atom.
func TestScopedOutputUnderTheClampAndTheComparison(t *testing.T) {
	g := Compute([]Resource{
		{Group: GroupRBAC, Version: "v1", Resource: "roles", Namespace: "ns", Name: "r", Verbs: []string{"*"}},
		{Group: GroupComposition, Version: "v1", Resource: "widgets", Namespace: "ns", Name: "w", Verbs: []string{"*"}},
	})
	v, refusals := Clamp(g, "rel", Exceptions{})
	assert.Equal(t, VerdictAllowed, v)
	assert.Empty(t, refusals)

	// Identical live rules match; a live role that kept the OLD unscoped wildcard is missing the named
	// atoms and holds a wildcard extra (the append-only writers keep old rules until 2b).
	live := Live{ClusterRoleFound: true, Roles: map[string][]rbacv1.PolicyRule{"ns": g.Namespaced["ns"]}}
	assert.Equal(t, "match", Compare(g, live).Class())
	old := Live{ClusterRoleFound: true, Roles: map[string][]rbacv1.PolicyRule{"ns": {
		{APIGroups: []string{GroupRBAC}, Resources: []string{"roles"}, Verbs: []string{"*"}},
		{APIGroups: []string{GroupComposition}, Resources: []string{"widgets"}, Verbs: []string{"*"}},
	}}}
	assert.Equal(t, "missing_extra", Compare(g, old).Class())

	// Same verbs, different names: not a match.
	other := Live{ClusterRoleFound: true, Roles: map[string][]rbacv1.PolicyRule{"ns": slices.Clone(g.Namespaced["ns"])}}
	for i := range other.Roles["ns"] {
		if len(other.Roles["ns"][i].ResourceNames) > 0 {
			other.Roles["ns"][i].ResourceNames = []string{"someone-else"}
		}
	}
	assert.Equal(t, "missing_extra", Compare(g, other).Class())
}
