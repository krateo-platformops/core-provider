package composition

import (
	"context"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/chartinspector"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// refusedMessage is a CONSUMER CONTRACT (docs/internals/cdc-events-and-logs.md, #1020), with the keys reason and
// generation, and those the runtime's logger of the pass writes: kind, apiVersion, namespace, name, traceId.
// The condition's message is never on it: it can quote values.
const refusedMessage = "composition refused"

// chartRefusal is what a pass found out about a chart that can't be rendered; the line is written when it ends.
type chartRefusal struct {
	reason string
	// quietUntil: chart-inspector gives no answer, which is normal while it is replaced.
	quietUntil time.Time
}

type chartRefusalKey struct{}

func withChartRefusal(ctx context.Context) (context.Context, *chartRefusal) {
	r := &chartRefusal{}
	return context.WithValue(ctx, chartRefusalKey{}, r), r
}

// noteChartRefused records that this pass set ChartRenderable to False on mg for reason. It does nothing in a
// Delete, which goes on without the chart.
func noteChartRefused(ctx context.Context, mg *unstructured.Unstructured, reason conditionreason.Reason, cause error) {
	r, ok := ctx.Value(chartRefusalKey{}).(*chartRefusal)
	if !ok {
		return
	}
	r.reason = reason.String()
	if !chartinspector.IsNoAssessment(cause) {
		return
	}
	if c := unstructuredtools.GetCondition(mg, reason.Type(), reason.String()); c != nil {
		r.quietUntil = c.LastTransitionTime.Add(inspectorUnreachableGrace)
	}
}

func (r *chartRefusal) log(ctx context.Context, err error, now time.Time) {
	if err == nil || r.reason == "" || now.Before(r.quietUntil) {
		return
	}
	generation, _ := ctx.Value(passGenerationKey{}).(int64)
	xcontext.Logger(ctx).Info(refusedMessage, "reason", r.reason, "generation", generation)
}
