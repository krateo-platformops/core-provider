package resources

import (
	"fmt"

	"github.com/krateo-platformops/chart-inspector/internal/handlers/resources"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// fakeScoper answers from the same tiny table a discovery document would: Kind -> namespaced.
// A Kind it does not know is an error, as an unserved kind is for the real resolver.
type fakeScoper map[string]bool

func (f fakeScoper) Namespaced(gvk schema.GroupVersionKind) (bool, error) {
	n, ok := f[gvk.Kind]
	if !ok {
		return false, fmt.Errorf("%w: %s", errKindNotServed, gvk.Kind)
	}
	return n, nil
}

// defaultScoper stands for a cluster serving every Kind the existing tests use as namespaced.
type defaultScoper struct{}

func (defaultScoper) Namespaced(schema.GroupVersionKind) (bool, error) { return true, nil }

func callHooks(h []helmconfig.Hook, ns string) ([]resources.Resource, []renderedKey, []string, error) {
	return hookObjects(h, ns, fakePluralizer{}, fakeScoper{
		"ClusterRoleBinding": false, "Namespace": false, "Job": true,
	})
}
