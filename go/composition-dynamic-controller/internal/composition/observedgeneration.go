package composition

import (
	"context"

	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// core-provider#831: status.observedGeneration is the generation the stored conditions DESCRIBE (the
// Kubernetes convention), not "the last generation that succeeded".
//
// A write whose Ready was judged against the spec of a generation stamps that generation, refusals
// included: a reader that checks freshness (observedGeneration < generation reads InProgress) otherwise
// never reaches the terminal Ready=False/Unavailable of a spec this controller refused. A write that did
// not judge the spec does not stamp: a transient infrastructure error (chart-inspector gave no answer), a
// wait behind an operation that is not this spec's, a pause in effect, a pass that failed before it read
// the spec. Each write path and its decision is the table in docs/internals/behavior.md.
//
// WHICH generation: the one of the object the pass READ, taken when the pass starts (withPassGeneration),
// not mg.GetGeneration() at the write. mg is replaced by the stored object across a pass (tools.Update
// returns the server's), and the stored object may carry a newer generation than the spec the pass judged;
// stamping that would claim a judgment nobody made.

type passGenerationKey struct{}

// withPassGeneration records the generation of the object a pass starts from.
func withPassGeneration(ctx context.Context, mg *unstructured.Unstructured) context.Context {
	return context.WithValue(ctx, passGenerationKey{}, mg.GetGeneration())
}

// stampJudged records, on mg, that the conditions it carries were judged against the pass's generation.
// It never lowers a stored value: a generation only grows, so a lower one is a stale read.
func stampJudged(ctx context.Context, mg *unstructured.Unstructured) error {
	gen, ok := ctx.Value(passGenerationKey{}).(int64)
	if !ok {
		gen = mg.GetGeneration()
	}
	if stored, found, _ := unstructured.NestedInt64(mg.Object, "status", "observedGeneration"); found && stored > gen {
		return nil
	}
	return unstructured.SetNestedField(mg.Object, gen, "status", "observedGeneration")
}

// recordJudgedGeneration persists the stamp of a verdict that cannot be written with it: a failed Create
// returns its conditions to the runtime, which writes them, and the runtime has no hook for
// observedGeneration. Best effort, like the pending-operation write: a lost write is redone by the next
// pass, which finds the release absent again and reaches the same verdict.
func recordJudgedGeneration(ctx context.Context, mg *unstructured.Unstructured, opts tools.UpdateOptions) {
	if mg == nil || stampJudged(ctx, mg) != nil {
		return
	}
	_, _ = updateStatus(ctx, mg, opts)
}
