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
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/version"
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
	UID       types.UID
	Labels    map[string]string
	// ResourceVersion is the object's when it was read, and Owners how many owner references it had.
	ResourceVersion string
	Owners          int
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
	return find(ctx, dyn, func(o metav1.OwnerReference) bool { return o.APIVersion == apiVersion && o.Kind == gvk.Kind })
}

// InGroup is Naming for every kind and version of group.
func InGroup(ctx context.Context, dyn dynamic.Interface, group string) ([]Reference, error) {
	return find(ctx, dyn, func(o metav1.OwnerReference) bool { return strings.HasPrefix(o.APIVersion, group+"/") })
}

func find(ctx context.Context, dyn dynamic.Interface, wanted func(metav1.OwnerReference) bool) ([]Reference, error) {
	var out []Reference
	for _, gvr := range kinds {
		opts := metav1.ListOptions{Limit: pageSize}
		for {
			list, err := dyn.Resource(gvr).List(ctx, opts)
			if err != nil {
				return nil, fmt.Errorf("listing %s for their owner references: %w", gvr.Resource, err)
			}
			for i := range list.Items {
				u := &list.Items[i]
				for k, o := range u.GetOwnerReferences() {
					if wanted(o) {
						out = append(out, Reference{Object: gvr, Namespace: u.GetNamespace(), Name: u.GetName(), UID: u.GetUID(), Labels: u.GetLabels(), ResourceVersion: u.GetResourceVersion(), Owners: len(u.GetOwnerReferences()), Owner: o, index: k})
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

// Preferred is the one of versions that Kubernetes watches a kind through: the first in its order of
// versions. A reference names this one, because the garbage collector knows its owners by it: at any other
// version it has to look the owner up, and it can fail to know that version for as long as this one does
// not change (GarbageCollector.Sync, discovery.ServerPreferredResources). "" when versions is empty.
func Preferred(versions []string) string {
	first := ""
	for _, v := range versions {
		if first == "" || version.CompareKubeAwareVersionStrings(v, first) > 0 {
			first = v
		}
	}
	return first
}

// Delete deletes the object, and fails with a conflict when it is not as it was read any more.
func (r Reference) Delete(ctx context.Context, dyn dynamic.Interface) error {
	err := dyn.Resource(r.Object).Namespace(r.Namespace).Delete(ctx, r.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &r.UID, ResourceVersion: &r.ResourceVersion}})
	if err != nil {
		return fmt.Errorf("deleting %s: %w", r, err)
	}
	return nil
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
