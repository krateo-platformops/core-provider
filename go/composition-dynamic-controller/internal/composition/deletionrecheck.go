package composition

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
)

// isBeingDeleted re-reads the composition and reports whether it NOW carries a deletionTimestamp.
//
// #276 defect 1. Observe already refuses to self-heal a composition that is being deleted, at
// composition.go:237 — but that guard is 252 lines upstream of the self-heal apply, with a dynamic
// client build, a package fetch, two helm client builds, an HTTP call to chart-inspector and value
// injection in between. A reconcile that passed the guard before a delete was issued reaches the
// apply while the uninstall is running, and the self-heal's documented job is "creates children
// deleted out-of-band" — which is exactly what a concurrent uninstall looks like from inside it.
//
// Observed on a GKE cluster: six keystone Jobs re-created 16 SECONDS AFTER the composition
// was deleted, carrying the OLD release's version labels and no helm annotations, so nothing would
// ever clean them up. Their creating field manager was "controller", not "helm", at the creation
// instant, which is what attributed them to this path rather than to a helm install.
//
// A metadata read would be cheaper than a full Get, but the dynamic client's typed Get is what
// every other re-read in this package uses (status_update.go), and introducing a second mechanism
// for one call is not worth the divergence. One Get per reconcile against a cached client is not
// the cost that matters here; the 252-line window is.
func isBeingDeleted(ctx context.Context, mg *unstructured.Unstructured, opts tools.UpdateOptions) (bool, error) {
	end, err := overtaken(ctx, mg, opts)
	return end == endDeleting, err
}

// passEnd says why a pass must not write to the release any more; "" when nothing speaks against it.
type passEnd string

const (
	// endDeleting: the composition was deleted; the Delete handler has the release.
	endDeleting passEnd = "the composition was deleted"
	// endMoved: its version label moved; the other version's controller has the release.
	endMoved passEnd = "the composition moved to another version"
)

// overtaken re-reads the composition right before a write to its release: is it deleted (#276), or is it no
// longer this controller's (#1029)?
//
// The version. A controller of a version the definition holds serves its compositions in full, so its pass may
// write. The approval can arrive in the middle of that pass: the label moves and the new version's controller
// has the release. A revision is safe without this check: right before it the pass records the operation in the
// composition's status, the moved label has changed the resourceVersion, and the conflict stops it
// (operationRecorder, #526). This check is for what that does not cover:
//   - drift repair: Reconcile merges first and records only afterwards, so it would put this version's objects
//     back over the new ones;
//   - a status write that fails for another reason than a conflict, which is only logged;
//   - a pass that has patched an annotation: the patch has no precondition and returns the new resourceVersion,
//     so nothing conflicts after it. The recovery of a stuck operation does that.
//
// It makes the window short, it does not close it: between Reconcile's own read of the release and its merge
// nothing looks again (#1032).
//
// The label is what the controllers select by. An object without one says nothing about its version.
func overtaken(ctx context.Context, mg *unstructured.Unstructured, opts tools.UpdateOptions) (passEnd, error) {
	if opts.Pluralizer == nil || opts.DynamicClient == nil {
		return "", fmt.Errorf("no client to re-read the composition")
	}
	gvr, err := opts.Pluralizer.GVKtoGVR(mg.GroupVersionKind())
	if err != nil {
		return "", fmt.Errorf("resolving GVR: %w", err)
	}
	latest, err := opts.DynamicClient.Resource(gvr).
		Namespace(mg.GetNamespace()).
		Get(ctx, mg.GetName(), metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("re-reading composition: %w", err)
	}
	if latest.GetDeletionTimestamp() != nil {
		return endDeleting, nil
	}
	if v := latest.GetLabels()[compositionMeta.CompositionVersionLabel]; v != "" && v != gvr.Version {
		return endMoved, nil
	}
	return "", nil
}
