package composition

import (
	"context"
	"errors"

	helmconfig "github.com/krateo-platformops/plumbing/helm"

	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
// ONE WRITE. observedGeneration is only ever persisted in the same status write as the Ready it describes
// (setStatus and failObserveWithCondition set Ready on the object they then write; recordJudgedGeneration
// sets it too). Two writes would leave a window where a reader sees the new generation beside the OLD
// Ready=True and passes a refused change.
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
// observedGeneration. The stamp goes out in ONE status write WITH the Ready it describes (conds must carry
// a Ready, or nothing is written): observedGeneration is never persisted beside the Ready of an earlier
// generation, where a reader would read a refused change as the old Ready=True. Best effort, like the
// pending-operation write: a lost write persists neither, and the next pass reaches the same verdict.
func recordJudgedGeneration(ctx context.Context, mg *unstructured.Unstructured, conds []metav1.Condition, opts tools.UpdateOptions) {
	if mg == nil || !hasReady(conds) {
		return
	}
	if unstructuredtools.SetConditions(mg, conds...) != nil || stampJudged(ctx, mg) != nil {
		return
	}
	_, _ = updateStatus(ctx, mg, opts)
}

func hasReady(conds []metav1.Condition) bool {
	for _, c := range conds {
		if c.Type == condition.TypeReady {
			return true
		}
	}
	return false
}

// judgedReconcileFailure says whether a failed helm render/apply is a verdict on the spec the pass read.
// An ALLOW-LIST of what plumbing and the API server mark as the chart's or the values' own refusal: a
// values.schema.json violation (helmconfig.ErrValuesSchema), a failure inside the chart's templates
// (helmconfig.ErrTemplateExecution), an API server refusing what the render produced (Forbidden, Invalid).
// Every other failure is not one, among them a chart that could not be FETCHED (the repository, its
// credentials, the network, a version the index does not have): the chart and its version come from the
// CompositionDefinition, not from the composition's spec, so no generation of the composition caused it.
// Not a message match: the markers are plumbing's typed errors.
func judgedReconcileFailure(err error) bool {
	return errors.Is(err, helmconfig.ErrValuesSchema) || errors.Is(err, helmconfig.ErrTemplateExecution) || rbacRefused(err)
}
