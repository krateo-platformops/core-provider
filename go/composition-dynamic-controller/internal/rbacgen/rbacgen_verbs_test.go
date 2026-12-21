package rbacgen

import (
	"context"
	"testing"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/chartinspector"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/rbac"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

func genVerbs(t *testing.T, res []chartinspector.Resource) *rbac.RBAC {
	t.Helper()
	mi := new(MockChartInspector)
	g := NewRBACGen("sa", "sa-ns", mi).WithBaseName("base")
	mi.On("Resources", mock.Anything, mock.Anything).Return(res, nil)
	policy, err := g.Generate(context.Background(), Parameters{CompositionName: "c", CompositionNamespace: "c-ns"})
	assert.NoError(t, err)
	assert.NotNil(t, policy)
	return policy
}

func TestRBACGen_CollectionReadGetsReadVerbs(t *testing.T) {
	p := genVerbs(t, []chartinspector.Resource{
		{Version: "v1", Resource: "nodes", Verbs: []string{"get", "list", "watch"}}, // collection lookup
	})
	assert.Len(t, p.ClusterRole.Rules, 1)
	assert.Equal(t, []string{"get", "list", "watch"}, p.ClusterRole.Rules[0].Verbs)
	assert.Equal(t, []string{"nodes"}, p.ClusterRole.Rules[0].Resources)
}

// #923: a named observation is name-scoped, with create unscoped; no wildcard.
func TestRBACGen_NamedIsNameScoped(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	p := genVerbs(t, []chartinspector.Resource{
		{Group: "apps", Version: "v1", Resource: "deployments", Namespace: "ns", Name: "d", Verbs: []string{"*"}},
	})
	rules := p.Namespaced["ns"].Role.Rules
	assert.Len(t, rules, 2)
	assert.Equal(t, []string{"create"}, rules[0].Verbs)
	assert.Empty(t, rules[0].ResourceNames)
	assert.Equal(t, []string{"d"}, rules[1].ResourceNames)
	assert.Equal(t, []string{"delete", "get", "list", "patch", "update", "watch"}, rules[1].Verbs)
}

// Same GVR seen as a named observation (["*"]) and a collection read (get/list/watch): the read stays
// unscoped (plus create), and the named rule carries only what the read does not (#923).
func TestRBACGen_UnionOfNamedAndCollectionStaysScoped(t *testing.T) {
	p := genVerbs(t, []chartinspector.Resource{
		{Version: "v1", Resource: "services", Namespace: "ns", Verbs: []string{"get", "list", "watch"}},
		{Version: "v1", Resource: "services", Namespace: "ns", Name: "svc", Verbs: []string{"*"}},
	})
	rules := p.Namespaced["ns"].Role.Rules
	assert.Len(t, rules, 2)
	assert.Equal(t, []string{"create", "get", "list", "watch"}, rules[0].Verbs)
	assert.Equal(t, []string{"svc"}, rules[1].ResourceNames)
	assert.Equal(t, []string{"delete", "patch", "update"}, rules[1].Verbs)
}

// An older inspector sends no verbs -> default ["*"] (backward-compatible with today's behavior).
func TestRBACGen_AbsentVerbsDefaultWildcard(t *testing.T) {
	p := genVerbs(t, []chartinspector.Resource{
		{Group: "example.io", Version: "v1", Resource: "widgets", Name: "w"}, // no Verbs field
	})
	assert.Len(t, p.ClusterRole.Rules, 1)
	assert.Equal(t, []string{"*"}, p.ClusterRole.Rules[0].Verbs)
}

// A collection lookup of namespaces (Name=="") yields a cluster read rule but creates NO Namespace.
func TestRBACGen_CollectionNamespacesCreatesNoObject(t *testing.T) {
	p := genVerbs(t, []chartinspector.Resource{
		{Version: "v1", Resource: "namespaces", Verbs: []string{"get", "list", "watch"}},
	})
	assert.Len(t, p.ClusterRole.Rules, 1)
	assert.Equal(t, []string{"get", "list", "watch"}, p.ClusterRole.Rules[0].Verbs)
	assert.Empty(t, p.Namespaces)
}
