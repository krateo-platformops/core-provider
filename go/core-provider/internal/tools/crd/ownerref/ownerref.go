// Package ownerref finds and moves the ownerReferences by which Roles and RoleBindings belong to a
// composition (core-provider#1052).
//
// An ownerReference names an API version, and a composition's API versions are chart versions: after an
// update the old one is no longer served. The garbage collector then does one of two wrong things
// (Kubernetes 1.36, pkg/controller/garbagecollector: isDangling, apiResource). It cannot map the version, and
// the object stays for ever, also when the composition is deleted. Or, rarely, its REST mapper still knows the
// version: then the GET of the owner answers 404, which it takes for "the owner is gone", and it deletes the
// object. Rarely, because a version that disappears does not make it look at the object.
//
// Only Roles and RoleBindings: they are what gives somebody access to a composition, and a reference on any
// other kind would need a list of every kind in the cluster.
package ownerref

import (
	"context"
	"encoding/json"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

var kinds = []schema.GroupVersionResource{
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"},
}

const pageSize = 500

// Reference is one ownerReference of one object.
type Reference struct {
	Object    schema.GroupVersionResource
	Namespace string
	Name      string
	// Owner is the reference as it was read.
	Owner metav1.OwnerReference
	index int
}

func (r Reference) String() string {
	return fmt.Sprintf("%s %s/%s", r.Object.Resource, r.Namespace, r.Name)
}

// Naming returns the ownerReferences of Roles and RoleBindings, in every namespace, that name an object of
// gvk. It reads the API server, not a cache: a version is removed on its answer. A failed list is an
// error, never "none".
func Naming(ctx context.Context, dyn dynamic.Interface, gvk schema.GroupVersionKind) ([]Reference, error) {
	apiVersion := gvk.GroupVersion().String()
	var out []Reference
	for _, gvr := range kinds {
		opts := metav1.ListOptions{Limit: pageSize}
		for {
			list, err := dyn.Resource(gvr).List(ctx, opts)
			if err != nil {
				return nil, fmt.Errorf("listing %s for references to %s: %w", gvr.Resource, gvk, err)
			}
			for i := range list.Items {
				u := &list.Items[i]
				for k, o := range u.GetOwnerReferences() {
					if o.APIVersion == apiVersion && o.Kind == gvk.Kind {
						out = append(out, Reference{Object: gvr, Namespace: u.GetNamespace(), Name: u.GetName(), Owner: o, index: k})
					}
				}
			}
			if opts.Continue = list.GetContinue(); opts.Continue == "" {
				break
			}
		}
	}
	return out, nil
}

// MoveTo writes apiVersion into this one reference. It fails when the reference is not the one that was
// read any more. The API server checks nobody's rights for it beyond the update itself: a change of only
// ownerReferences is exempt from the escalation check (pkg/registry/rbac/helpers.go, IsOnlyMutatingGCFields).
func (r Reference) MoveTo(ctx context.Context, dyn dynamic.Interface, apiVersion string) error {
	at := fmt.Sprintf("/metadata/ownerReferences/%d", r.index)
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": at + "/uid", "value": r.Owner.UID},
		{"op": "test", "path": at + "/apiVersion", "value": r.Owner.APIVersion},
		{"op": "replace", "path": at + "/apiVersion", "value": apiVersion},
	})
	if err != nil {
		return err
	}
	if _, err := dyn.Resource(r.Object).Namespace(r.Namespace).Patch(ctx, r.Name, types.JSONPatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("moving the ownerReference of %s to %s: %w", r, apiVersion, err)
	}
	return nil
}
