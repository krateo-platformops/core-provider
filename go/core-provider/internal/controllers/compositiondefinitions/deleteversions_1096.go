package compositiondefinitions

import (
	"context"
	"fmt"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	contexttools "github.com/krateo-platformops/core-provider/internal/tools/context"
	"github.com/krateo-platformops/core-provider/internal/tools/kube"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Deleting a definition that serves more than one version (#1096).
//
// With upgradePolicy Manual or Paused, compositions stay on the version they were created with, and that
// version's controller keeps running beside the current one. A composition is finalized only by the
// controller of its own version, so Delete works in this order, over every version the definition lists:
//
//  1. ask for the deletion of the compositions, on every version, that nothing takes over;
//  2. wait, by returning an error, until they are gone. Every controller still runs;
//  3. remove the controllers. An older version's stays while a composition is left on it: another
//     definition of the Kind took it over, or it belongs to another definition on a shared target.
//
// Delete runs again until it returns nil, and each step finds what the previous pass left.

// olderVersion is a version of the Kind, other than the current one, that a definition lists in
// status.managed.versionInfo.
type olderVersion struct {
	compositiondefinitionsv1alpha1.VersionDetail
	// at is the endpoint its compositions are read and deleted through: the version's own while it is
	// served. A write through another version drops the spec fields that version does not declare (#188),
	// and the version's controller still has to work with the object. A version that is no longer served has
	// no endpoint, so the current one is used; the version label selects the same objects there.
	at schema.GroupVersionResource
}

// olderVersions returns the versions cr lists besides gvr's. A status that names another Kind (the chart
// was renamed) lists the versions of that Kind, which say nothing about this one: none is returned.
func (e *external) olderVersions(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition, gk schema.GroupKind, gvr schema.GroupVersionResource) ([]olderVersion, error) {
	if m := cr.Status.Managed; m.Group != gk.Group || m.Kind != gk.Kind {
		return nil, nil
	}
	var out []olderVersion
	for _, vi := range cr.Status.Managed.VersionInfo {
		// "vacuum" is the storage placeholder: no composition carries it and no controller runs it.
		if vi.Version == gvr.Version || vi.Version == "vacuum" {
			continue
		}
		out = append(out, olderVersion{VersionDetail: vi, at: gvr})
	}
	if len(out) == 0 {
		return nil, nil
	}
	served, err := e.servedVersions(ctx, gvr)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if served[out[i].Version] {
			out[i].at.Version = out[i].Version
		}
	}
	return out, nil
}

// uninstallOlderVersions is step 1 for the older versions. It returns what Delete has to wait for, one
// entry per version, and nothing for a version whose compositions stay.
//
// Every version is judged by itself, and only when it has compositions. For a local definition they stay
// when another live definition of the Kind takes them over (versionHeir). For a remote one owns says which
// are its own (#802); nil means all of them. An error stops the deletion: it never reads as "none".
func (e *external) uninstallOlderVersions(ctx context.Context, older []olderVersion, gk schema.GroupKind, remote bool, owns func(*unstructured.Unstructured) bool) ([]string, error) {
	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())
	var waiting []string
	for _, v := range older {
		held, err := e.compositionsOn(ctx, v.at, v.Version, owns)
		if err != nil {
			return nil, err
		}
		if len(held.Items) == 0 {
			continue
		}
		if !remote {
			heir, unread, err := e.versionHeir(ctx, gk, v.Version)
			if err != nil {
				return nil, fmt.Errorf("error checking whether another definition takes the compositions on %s over: %w", v.Version, err)
			}
			if heir != nil {
				log.Debug("Compositions on an older version stay: another definition of the Kind takes them over",
					"version", v.Version, "count", len(held.Items), "definition", heir.Namespace+"/"+heir.Name)
				continue
			}
			if err := waitForUnread(unread, held.Items, gk); err != nil {
				return nil, err
			}
		}
		left, err := e.uninstallCompositions(ctx, v.at, v.Version, held, owns)
		if err != nil {
			return nil, err
		}
		waiting = append(waiting, left...)
	}
	return waiting, nil
}

// versionHeir returns the live local definition that takes the compositions labelled version over once the
// definition being deleted is gone, or nil. unread names the definitions that may, but whose chart cannot
// be read (unreadAdopter).
//
// Unlike adopterOfServed it does not ask whether the version is still served. Another live definition of
// the Kind lists every version of the shared CRD, and its own compositions may be on this one too; the
// labels alone do not say whose they are, so none is deleted.
func (e *external) versionHeir(ctx context.Context, gk schema.GroupKind, version string) (heir *compositiondefinitionsv1alpha1.CompositionDefinition, unread []string, err error) {
	cds, err := e.liveDefinitions(ctx)
	if err != nil {
		return nil, nil, err
	}
	if heir := adopterFor(cds, gk, version); heir != nil {
		return heir, nil, nil
	}
	heir, unread = unreadAdopter(ctx, cds, gk, e.chartGroupKind)
	return heir, unread, nil
}

// compositionsOn lists, through at, the compositions labelled version that owns selects (nil: all).
func (e *external) compositionsOn(ctx context.Context, at schema.GroupVersionResource, version string, owns func(*unstructured.Unstructured) bool) (*unstructured.UnstructuredList, error) {
	ul, err := getters.GetCompositionsByVersionLabel(ctx, e.dynamic, at, version)
	if err != nil {
		return nil, fmt.Errorf("error getting compositions on %s: %w", version, err)
	}
	return spokeScope(ul, owns), nil
}

// uninstallCompositions asks for the deletion of ul and returns what is still there afterwards, as one
// entry for Delete's message, or nothing.
func (e *external) uninstallCompositions(ctx context.Context, at schema.GroupVersionResource, version string, ul *unstructured.UnstructuredList, owns func(*unstructured.Unstructured) bool) ([]string, error) {
	log := contexttools.LoggerFromCtx(ctx, logging.NewNopLogger())
	for i := range ul.Items {
		log.Debug("Deleting composition", "name", ul.Items[i].GetName(), "namespace", ul.Items[i].GetNamespace(), "version", version)
		if _, err := kube.Uninstall(ctx, e.dynamic, at, &ul.Items[i], kube.UninstallOptions{}); err != nil {
			return nil, err
		}
	}
	left, err := e.compositionsOn(ctx, at, version, owns)
	if err != nil {
		return nil, err
	}
	if len(left.Items) == 0 {
		return nil, nil
	}
	return []string{fmt.Sprintf("%d left on %s", len(left.Items), version)}, nil
}
