package composition

import (
	"context"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/metrics"
)

// childReadKey identifies a managed child the way status.managed does (core-provider#697, step c):
// the plural resource, the namespace ("" for a cluster-scoped kind, the release namespace for a
// namespaced one that rendered none) and the name. populateManagedResources writes the entry and
// childEvalOf reads it back with the same three parts.
type childReadKey struct {
	gvr       schema.GroupVersionResource
	namespace string
	name      string
}

// childReads is what the rollup may reuse instead of a GET, plus the tally of how it read each
// child. A nil *childReads reuses nothing and counts nothing, which is how every caller that has no
// Reconcile result (Create, Update, every test that builds a rollup directly) reads: it GETs each
// child, as before.
//
// The objects hold Secret data when a child is a Secret. They are classified and dropped: never
// logged, never put in an error, never serialized. The tally carries counts only.
type childReads struct {
	objs   map[childReadKey]*unstructured.Unstructured
	reused int
	gotten int
}

// reconcileReadsOf is the ONE rule under which the rollup reuses what Reconcile read.
//
// It returns the reusable reads only when ALL of these hold:
//   - Reconcile returned a non-nil result and no error (an error, even a partial apply, GETs);
//   - result.Changed is false. Changed is plumbing's "this pass reached step 7": a real Upgrade
//     runs AFTER Reads is taken, so on a Changed pass Reads holds the merge's state, not the
//     post-upgrade state, and the Upgrade can still write (plumbing v1.114.0, ReconcileResult.Reads);
//   - result.Reads is non-nil. It is nil on helm's upgrade, retry and install paths and was never
//     collected under WriteNothing, whose responses are dry runs and not live state.
//
// Anything else returns nil and every child is GOTTEN. A child that is missing from a non-nil map is
// GOTTEN too (childEvalOf): absence is never read as healthy or as gone.
func reconcileReadsOf(res *helmconfig.ReconcileResult, err error) *childReads {
	if err != nil || res == nil || res.Changed || res.Reads == nil {
		return nil
	}
	objs := make(map[childReadKey]*unstructured.Unstructured, len(res.Reads))
	for _, r := range res.Reads {
		if r.Object == nil {
			continue
		}
		objs[childReadKey{gvr: r.GVR, namespace: r.Namespace, name: r.Name}] = r.Object
	}
	return &childReads{objs: objs}
}

// lookup returns the reusable object for a child, or nil when it must be GOTTEN.
func (r *childReads) lookup(gvr schema.GroupVersionResource, namespace, name string) *unstructured.Unstructured {
	if r == nil {
		return nil
	}
	return r.objs[childReadKey{gvr: gvr, namespace: namespace, name: name}]
}

func (r *childReads) countReused() {
	if r != nil {
		r.reused++
	}
}

func (r *childReads) countGotten() {
	if r != nil {
		r.gotten++
	}
}

// report publishes the tally: a counter by source (composition_health_rollup_reads_total) so an
// audit-log re-measurement can attribute the rollup's reads, and one Debug line with the two counts.
// Counts only; nothing of any object.
func (r *childReads) report(ctx context.Context) {
	if r == nil {
		return
	}
	m := metrics.FromContext(ctx)
	m.AddHealthRollupReads(ctx, "reused", r.reused)
	m.AddHealthRollupReads(ctx, "get", r.gotten)
	xcontext.Logger(ctx).Debug("child health: rollup reads", "reused", r.reused, "get", r.gotten)
}
