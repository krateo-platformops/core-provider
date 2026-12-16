package resources

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
)

// errKindNotServed is the DEFINITIVE answer: the API server answered, and the kind is not served in
// that group version (or the group version itself is 404/NotFound). Any other error from the scoper
// is a failed request, which says nothing about the kind and must not be read as "unresolvable".
var errKindNotServed = errors.New("kind not served")

// discoveryScoper answers "is this Kind namespaced" from the API server's discovery document for the
// kind's group version (APIResource.Namespaced), the same source the pluralizer reads and discards.
// One render builds one, so a group version is fetched at most once per render; the process-wide
// discovery cache (#534) sits under the config's transport.
type discoveryScoper struct {
	dc discovery.DiscoveryInterface

	mu    sync.Mutex
	byGV  map[string]map[string]bool // group/version -> Kind -> namespaced
	errGV map[string]error
}

func newDiscoveryScoper(cfg *rest.Config) (*discoveryScoper, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &discoveryScoper{dc: dc, byGV: map[string]map[string]bool{}, errGV: map[string]error{}}, nil
}

func (d *discoveryScoper) Namespaced(gvk schema.GroupVersionKind) (bool, error) {
	gv := gvk.GroupVersion().String()
	d.mu.Lock()
	defer d.mu.Unlock()
	kinds, ok := d.byGV[gv]
	if !ok {
		if err, failed := d.errGV[gv]; failed {
			return false, err
		}
		list, err := d.dc.ServerResourcesForGroupVersion(gv)
		if err != nil {
			if apierrors.IsNotFound(err) {
				err = fmt.Errorf("%w: %s: %v", errKindNotServed, gv, err)
			}
			d.errGV[gv] = err
			return false, err
		}
		kinds = map[string]bool{}
		for _, r := range list.APIResources {
			if strings.Contains(r.Name, "/") { // a subresource, not the kind's own entry
				continue
			}
			kinds[r.Kind] = r.Namespaced
		}
		d.byGV[gv] = kinds
	}
	n, found := kinds[gvk.Kind]
	if !found {
		return false, fmt.Errorf("%w: %s is not served by %s", errKindNotServed, gvk.Kind, gv)
	}
	return n, nil
}
