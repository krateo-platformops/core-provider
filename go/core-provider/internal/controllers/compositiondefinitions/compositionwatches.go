package compositiondefinitions

import (
	"context"
	"fmt"
	"sync"

	crdclient "github.com/krateo-platformops/core-provider/internal/tools/crd"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/cache"
)

// Subscribers of the per-version composition metadata watch (#885 d). Each reconciler registers its own
// source.Kind on the same manager cache, so per GVK they all ride ONE metadata informer.
const (
	watchSubscriberApiRefRoles = "apirefroles"
	watchSubscriberScaleToZero = "scaletozero"
	watchSubscriberRBACGranter = "rbacgranter"
)

// compositionWatches owns the per-version composition metadata watches of the three reconcilers that
// start one (apiRefRolesReconciler, scaleToZeroReconciler, rbacGranterReconciler).
//
// WHY ONE OWNER. cache.RemoveInformer closes the informer's stop channel; it cannot detach one handler.
// The three reconcilers share one informer per GVK, so one of them removing it would silently kill the
// other two's watches. Retire therefore removes the informer ONCE and clears EVERY subscriber's
// registration for the GVK, so a later re-serve of the version re-registers all of them.
type compositionWatches struct {
	cache cache.Cache

	mu         sync.Mutex
	registered map[schema.GroupVersionKind]map[string]struct{}
}

func newCompositionWatches(c cache.Cache) *compositionWatches {
	return &compositionWatches{cache: c, registered: map[schema.GroupVersionKind]map[string]struct{}{}}
}

// registries holds one compositionWatches per manager cache: the three Setup functions are called
// separately and must meet in the same owner, and a process that starts more than one manager (the
// package's envtests) must not see one manager's registrations as another's.
var registries sync.Map // cache.Cache -> *compositionWatches

// watchesFor is the owner for c's informers.
func watchesFor(c cache.Cache) *compositionWatches {
	if w, ok := registries.Load(c); ok {
		return w.(*compositionWatches)
	}
	w, _ := registries.LoadOrStore(c, newCompositionWatches(c))
	return w.(*compositionWatches)
}

// Ensure runs start once per (gvk, subscriber). A start that fails is forgotten, so the next call
// tries again. start runs under the lock, so a Retire cannot fall between the registration and the
// source it registers.
func (w *compositionWatches) Ensure(gvk schema.GroupVersionKind, subscriber string, start func() error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.registered[gvk][subscriber]; ok {
		return nil
	}
	if err := start(); err != nil {
		return err
	}
	if w.registered[gvk] == nil {
		w.registered[gvk] = map[string]struct{}{}
	}
	w.registered[gvk][subscriber] = struct{}{}
	return nil
}

// Retire removes gvk's metadata informer ONCE and clears every subscriber's registration for it. When
// the removal fails the registrations stay: the informer is still there and still feeds them.
func (w *compositionWatches) Retire(ctx context.Context, gvk schema.GroupVersionKind) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cache != nil {
		obj := &metav1.PartialObjectMetadata{}
		obj.SetGroupVersionKind(gvk)
		if err := w.cache.RemoveInformer(ctx, obj); err != nil {
			return fmt.Errorf("removing the composition metadata informer for %s: %w", gvk.String(), err)
		}
	}
	delete(w.registered, gvk)
	return nil
}

// Registered reports whether subscriber has a live watch registration for gvk.
func (w *compositionWatches) Registered(gvk schema.GroupVersionKind, subscriber string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.registered[gvk][subscriber]
	return ok
}

// retireCompositionWatches removes the composition watches of the version gvr names when it is retired
// for good. It never fails the retirement: an error is logged at Info and the watches stay (a restart
// clears them).
//
// What keeps a version's watches:
//   - a remote definition (the watches are on the management cluster's cache);
//   - another CompositionDefinition still at this GVK;
//   - the version still present in the live CRD's spec.versions, served or not. That is the rule
//     findLeakedControllers uses for "retired": a held version (instances, a helm release revision, a
//     prune grace not yet run out) stays in the CRD until the prune takes it, and the prune calls this
//     again when it does.
//
// "Could not determine" keeps the watches.
func (e *external) retireCompositionWatches(ctx context.Context, kind string, gvr schema.GroupVersionResource, selfName, selfNamespace string) {
	if e.watches == nil || e.remote || kind == "" || gvr.Version == "" {
		return
	}
	gvk := schema.GroupVersionKind{Group: gvr.Group, Version: gvr.Version, Kind: kind}
	referenced, err := e.versionReferencedByAnotherDefinition(ctx, gvk, selfName, selfNamespace)
	if err != nil {
		e.log.Info("Composition watches kept: could not check the definitions at this version", "gvk", gvk.String(), "error", err.Error())
		return
	}
	if referenced {
		return
	}
	crd, err := crdclient.Get(ctx, e.kube, gvr.GroupResource())
	if err != nil {
		e.log.Info("Composition watches kept: could not read the CRD", "gvk", gvk.String(), "error", err.Error())
		return
	}
	if crd != nil {
		for _, v := range crd.Spec.Versions {
			if v.Name == gvr.Version {
				return // still in the CRD: held, or its prune is yet to come
			}
		}
	}
	if err := e.watches.Retire(ctx, gvk); err != nil {
		e.log.Info("Composition watches not removed; they stay until a restart", "gvk", gvk.String(), "error", err.Error())
		return
	}
	e.log.Debug("Composition watches removed for a retired version", "gvk", gvk.String())
}
