package compositiondefinitions

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/krateo-platformops/core-provider/internal/tools/crd/ownerref"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// ownedByVersion is what Roles and RoleBindings say about one served version (#1052).
type ownedByVersion struct {
	// move holds each reference whose composition exists.
	move []ownerref.Reference
	// stuck holds the others: no composition with this name and UID, or one that is not at another version.
	// Nothing is changed for them, and the version stays served while there is one. The garbage collector
	// removes the object of a reference whose owner is gone, as long as the version is served.
	stuck []string
}

// ownerReferences reads the references to gvk (its version is the one that is to go) on the cluster dyn
// points to. The compositions are read through gvr, a version that stays.
func ownerReferences(ctx context.Context, dyn dynamic.Interface, gvk schema.GroupVersionKind, gvr schema.GroupVersionResource) (ownedByVersion, error) {
	refs, err := ownerref.Naming(ctx, dyn, gvk)
	if err != nil {
		return ownedByVersion{}, err
	}
	var out ownedByVersion
	for _, r := range refs {
		owner, err := dyn.Resource(gvr).Namespace(r.Namespace).Get(ctx, r.Owner.Name, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return ownedByVersion{}, fmt.Errorf("reading the owner of %s: %w", r, err)
		}
		if err != nil || owner.GetUID() != r.Owner.UID {
			out.stuck = append(out.stuck, r.String())
			continue
		}
		// The label is the version it was last written through.
		if now := owner.GetLabels()[deploy.CompositionVersionLabel]; now == "" || now == gvk.Version {
			out.stuck = append(out.stuck, r.String())
			continue
		}
		out.move = append(out.move, r)
	}
	return out, nil
}

// clusters are the clusters whose copy of the CRD loses the version: the target, and the hub for a remote
// definition.
func (e *external) clusters() []dynamic.Interface {
	if e.remote && e.mgmtDynamic != nil {
		return []dynamic.Interface{e.dynamic, e.mgmtDynamic}
	}
	return []dynamic.Interface{e.dynamic}
}

// heldByOwnerReferences names the Roles and RoleBindings that keep gvk's version served. It writes nothing:
// Observe asks it too.
func (e *external) heldByOwnerReferences(ctx context.Context, gvk schema.GroupVersionKind, gvr schema.GroupVersionResource) ([]string, error) {
	var stuck []string
	for _, dyn := range e.clusters() {
		o, err := ownerReferences(ctx, dyn, gvk, gvr)
		if err != nil {
			return nil, err
		}
		stuck = append(stuck, o.stuck...)
	}
	return stuck, nil
}

// moveOwnerReferences makes every Role and RoleBinding that belongs to a composition of gvk's kind at a
// version in drop name one that live keeps serving. It runs right before those versions leave the CRD, and
// an error means that they must stay.
func (e *external) moveOwnerReferences(ctx context.Context, gvk schema.GroupVersionKind, gvr schema.GroupVersionResource, live *apiextensionsv1.CustomResourceDefinition, drop map[string]bool) error {
	var keep []string
	for _, v := range live.Spec.Versions {
		if v.Served && !drop[v.Name] {
			keep = append(keep, v.Name)
		}
	}
	to := schema.GroupVersion{Group: gvk.Group, Version: ownerref.Preferred(keep)}.String()
	for _, v := range slices.Sorted(maps.Keys(drop)) {
		for _, dyn := range e.clusters() {
			old := schema.GroupVersionKind{Group: gvk.Group, Version: v, Kind: gvk.Kind}
			o, err := ownerReferences(ctx, dyn, old, gvr)
			if err != nil {
				return err
			}
			if len(o.stuck) > 0 {
				return fmt.Errorf("version %s has to stay served: %s", v, someOf(o.stuck))
			}
			if len(o.move) > 0 && len(keep) == 0 {
				return fmt.Errorf("version %s has to stay served: no other is", v)
			}
			for _, r := range o.move {
				if err := r.MoveTo(ctx, dyn, to); err != nil {
					return err
				}
				e.log.Info("Moved an ownerReference before its version is no longer served", "object", r.String(), "composition", r.Namespace+"/"+r.Owner.Name, "from", r.Owner.APIVersion, "to", to)
			}
		}
	}
	return nil
}

// moveLateOwnerReferences moves what was created after moveOwnerReferences had listed and before the versions
// were gone: right away, because the garbage collector takes an owner it can't find under a version it still
// knows for deleted. The versions are gone, so nothing can wait for an error; ownerReferenceRepair tries again.
func (e *external) moveLateOwnerReferences(ctx context.Context, gvk schema.GroupVersionKind, gvr schema.GroupVersionResource, live *apiextensionsv1.CustomResourceDefinition, drop map[string]bool) {
	if err := e.moveOwnerReferences(ctx, gvk, gvr, live, drop); err != nil {
		e.log.Info("An ownerReference still names a version that is gone", "gvk", gvk.String(), "error", err.Error())
	}
}

// someOf is up to three of names, and how many more there are.
func someOf(names []string) string {
	if len(names) <= 3 {
		return fmt.Sprintf("%v", names)
	}
	return fmt.Sprintf("%v and %d more", names[:3], len(names)-3)
}
