package rbacgen

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/chartinspector"
)

// A Namespace goes into the set the controller creates and labels only when the chart RENDERS it. The
// tracer's answer for a rendered object carries the verbs that create it ("*", or none from an older
// chart-inspector); a Namespace that is only looked up is narrowed to get, list, watch.

func nsObs(verbs ...string) chartinspector.Resource {
	return chartinspector.Resource{Version: "v1", Resource: "namespaces", Name: "looked-up", Verbs: verbs}
}

func TestNamespaces_ReadOnlyObservationYieldsItsRuleAndNoNamespace(t *testing.T) {
	p := genVerbs(t, []chartinspector.Resource{nsObs("get", "list", "watch")})
	assert.Empty(t, p.Namespaces, "a Namespace that is only read must not be created or labelled")
	require.Len(t, p.ClusterRole.Rules, 1, "the read rule is still derived")
	assert.Equal(t, []string{"namespaces"}, p.ClusterRole.Rules[0].Resources)
	assert.Equal(t, []string{"looked-up"}, p.ClusterRole.Rules[0].ResourceNames)
	assert.Equal(t, []string{"get", "list", "watch"}, p.ClusterRole.Rules[0].Verbs)
}

func TestNamespaces_ObservationThatMayCreateKeepsTheNamespace(t *testing.T) {
	for name, verbs := range map[string][]string{
		"star":         {"*"},
		"no verbs":     nil,
		"explicit":     {"create", "get"},
		"create alone": {"create"},
	} {
		t.Run(name, func(t *testing.T) {
			p := genVerbs(t, []chartinspector.Resource{nsObs(verbs...)})
			require.Len(t, p.Namespaces, 1)
			assert.Equal(t, "looked-up", p.Namespaces[0].Name)
		})
	}
}

func TestNamespaces_RenderedAndLookedUpUnderOneNameKeepsTheNamespace(t *testing.T) {
	// Whatever order the entries for one name arrive in, the one that may create it decides.
	p := genVerbs(t, []chartinspector.Resource{nsObs("get", "list", "watch"), nsObs("*")})
	require.Len(t, p.Namespaces, 1)
	p = genVerbs(t, []chartinspector.Resource{nsObs("*"), nsObs("get", "list", "watch")})
	require.Len(t, p.Namespaces, 1)
}

func TestNamespaces_MixedNamesOnlyTheRenderedOneIsCreated(t *testing.T) {
	rendered := nsObs("*")
	rendered.Name = "rendered"
	p := genVerbs(t, []chartinspector.Resource{nsObs("get", "list", "watch"), rendered})
	require.Len(t, p.Namespaces, 1)
	assert.Equal(t, "rendered", p.Namespaces[0].Name)
}

func TestNamespaces_CollectionLookupStillCreatesNothing(t *testing.T) {
	p := genVerbs(t, []chartinspector.Resource{{Version: "v1", Resource: "namespaces", Verbs: []string{"*"}}})
	assert.Empty(t, p.Namespaces)
}
