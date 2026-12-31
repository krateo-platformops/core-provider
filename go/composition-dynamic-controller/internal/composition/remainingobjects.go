package composition

import (
	"context"
	"fmt"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/rbac"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
)

// remainingObjects looks in the cluster for the objects of one Helm release (rbac.Remaining, #1047). It reads
// metadata only, never the content of a Secret.
func remainingObjects(cfg *rest.Config, releaseName, releaseNamespace string) rbac.Remaining {
	return func(ctx context.Context, group, resource, namespace string, names []string) ([]rbac.Object, error) {
		if cfg == nil || releaseName == "" {
			return nil, fmt.Errorf("no cluster or no release to look for %s of", resource)
		}
		dc, err := discovery.NewDiscoveryClientForConfig(cfg)
		if err != nil {
			return nil, err
		}
		gvr, namespaced, err := servedResource(dc, group, resource)
		if err != nil || gvr.Empty() || (!namespaced && namespace != "") {
			return nil, err // a kind that is gone took its objects along, and a Role grants nothing cluster-scoped
		}
		client, err := metadata.NewForConfig(cfg)
		if err != nil {
			return nil, err
		}
		var out []rbac.Object
		add := func(m *metav1.PartialObjectMetadata) {
			a := m.GetAnnotations()
			// Not helmKeeps: an upgrade tries to delete an object with any other value.
			if a[helmReleaseNameAnnotation] == releaseName && a[helmReleaseNamespaceAnnotation] == releaseNamespace && a[helmResourcePolicyAnnotation] != "keep" {
				out = append(out, rbac.Object{Namespace: m.GetNamespace(), Name: m.GetName()})
			}
		}
		list := func(opts metav1.ListOptions) error {
			opts.Limit = 500
			for {
				l, err := client.Resource(gvr).Namespace(namespace).List(ctx, opts)
				if err != nil {
					return fmt.Errorf("listing %s: %w", gvr.GroupResource(), err)
				}
				for i := range l.Items {
					add(&l.Items[i])
				}
				if opts.Continue = l.GetContinue(); opts.Continue == "" {
					return nil
				}
			}
		}
		if len(names) == 0 {
			err := list(metav1.ListOptions{})
			return out, err
		}
		for _, name := range names {
			if namespaced && namespace == "" { // a ClusterRole's rule: the name in every namespace
				if err := list(metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("metadata.name", name).String()}); err != nil {
					return nil, err
				}
				continue
			}
			m, err := client.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) && !pathNotServed(err) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("reading %s %s: %w", gvr.GroupResource(), name, err)
			}
			add(m)
		}
		return out, nil
	}
}

// servedResource finds a version of group that serves resource, and whether it is namespaced. An empty answer
// without an error means that the API server has no such kind; a version it could not ask is an error.
func servedResource(dc *discovery.DiscoveryClient, group, resource string) (schema.GroupVersionResource, bool, error) {
	groups, _, failed, err := dc.GroupsAndMaybeResources()
	if err != nil {
		return schema.GroupVersionResource{}, false, err
	}
	for gv, err := range failed {
		if gv.Group == group {
			return schema.GroupVersionResource{}, false, fmt.Errorf("asking what %s serves: %w", gv, err)
		}
	}
	for _, g := range groups.Groups {
		if g.Name != group {
			continue
		}
		for _, v := range g.Versions {
			l, err := dc.ServerResourcesForGroupVersion(v.GroupVersion)
			if err != nil {
				return schema.GroupVersionResource{}, false, fmt.Errorf("asking what %s serves: %w", v.GroupVersion, err)
			}
			for _, r := range l.APIResources {
				if r.Name == resource {
					return schema.GroupVersionResource{Group: group, Version: v.Version, Resource: resource}, r.Namespaced, nil
				}
			}
		}
	}
	return schema.GroupVersionResource{}, false, nil
}
