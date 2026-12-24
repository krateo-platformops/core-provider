package composition

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// A composition that moved to another chart version still has managedFields entries at the old one, and the API
// server converts the object to the version of every entry before a server-side apply. For a custom resource that
// fails for good, forced or not, once the object has a field the old version doesn't declare ("field not declared
// in schema") or the old version is removed ("request to convert CR to an invalid group/version"). Every other
// write keeps working, so nothing here noticed: only whoever applies the composition with server-side apply did.
//
// So the entries come to the version the composition is at. The CRD of a composition has no conversion webhook: a
// field has the same name in every version, and everybody keeps exactly what they own.
//
// It is done on every pass and not once in the migration, because the previous version's controller may write a
// last status after the move. A pass without such an entry costs nothing.

// atOwnVersion returns mg with its managedFields at its own version, and stores that. It never fails a pass: the
// composition works without it, and the next pass tries again.
func (h *handler) atOwnVersion(ctx context.Context, mg *unstructured.Unstructured) *unstructured.Unstructured {
	log := xcontext.Logger(ctx).WithValues("name", mg.GetName(), "namespace", mg.GetNamespace())
	entries, err := entriesAt(mg.GetManagedFields(), mg.GroupVersionKind().GroupVersion())
	if err == nil && entries == nil {
		return mg
	}
	var live *unstructured.Unstructured
	if err == nil {
		live, err = h.storeManagedFields(ctx, mg, entries)
	}
	if err != nil {
		log.Info("The managed fields of the composition stay at an older version for now", "error", err.Error())
		return mg
	}
	log.Info("Moved the managed fields of the composition to its version", "version", mg.GroupVersionKind().Version)
	out := mg.DeepCopy()
	out.SetResourceVersion(live.GetResourceVersion())
	out.SetManagedFields(live.GetManagedFields())
	return out
}

func (h *handler) storeManagedFields(ctx context.Context, mg *unstructured.Unstructured, entries []metav1.ManagedFieldsEntry) (*unstructured.Unstructured, error) {
	dyn, err := dynamic.NewForConfig(h.kubeconfig)
	if err != nil {
		return nil, err
	}
	gvr, err := h.pluralizer.GVKtoGVR(mg.GroupVersionKind())
	if err != nil {
		return nil, err
	}
	// The resourceVersion makes it a conflict if anybody wrote in between.
	patch, err := json.Marshal([]map[string]any{
		{"op": "replace", "path": "/metadata/managedFields", "value": entries},
		{"op": "replace", "path": "/metadata/resourceVersion", "value": mg.GetResourceVersion()},
	})
	if err != nil {
		return nil, err
	}
	return dyn.Resource(gvr).Namespace(mg.GetNamespace()).Patch(ctx, mg.GetName(), types.JSONPatchType, patch, metav1.PatchOptions{})
}

// entriesAt is entries with every one of gv's group at gv's version; nil when they already are. Entries that become
// the same one hold the fields of both: the API server would keep only the last.
func entriesAt(entries []metav1.ManagedFieldsEntry, gv schema.GroupVersion) ([]metav1.ManagedFieldsEntry, error) {
	type identity struct{ manager, operation, subresource, apiVersion string }
	at := map[identity]int{}
	var out []metav1.ManagedFieldsEntry
	changed := false
	for _, e := range entries {
		if was, err := schema.ParseGroupVersion(e.APIVersion); err == nil && was.Group == gv.Group && was.Version != gv.Version {
			e.APIVersion, changed = gv.String(), true
		}
		id := identity{e.Manager, string(e.Operation), e.Subresource, e.APIVersion}
		i, twice := at[id]
		if !twice {
			at[id] = len(out)
			out = append(out, e)
			continue
		}
		both, err := unionOf(out[i].FieldsV1, e.FieldsV1)
		if err != nil {
			return nil, fmt.Errorf("the managed fields of %s: %w", e.Manager, err)
		}
		out[i].FieldsV1 = both
		if out[i].Time == nil || e.Time != nil && out[i].Time.Before(e.Time) {
			out[i].Time = e.Time
		}
	}
	if !changed {
		return nil, nil
	}
	return out, nil
}

func unionOf(a, b *metav1.FieldsV1) (*metav1.FieldsV1, error) {
	all := &fieldpath.Set{}
	for _, f := range []*metav1.FieldsV1{a, b} {
		if f == nil {
			continue
		}
		s := &fieldpath.Set{}
		if err := s.FromJSON(bytes.NewReader(f.Raw)); err != nil {
			return nil, err
		}
		all = all.Union(s)
	}
	raw, err := all.ToJSON()
	if err != nil {
		return nil, err
	}
	return &metav1.FieldsV1{Raw: raw}, nil
}
