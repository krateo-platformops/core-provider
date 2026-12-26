package composition

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/chartinspector"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// chart-inspector without an answer is quiet for its grace, from the moment the condition turned, and also for a
// composition that has no Ready yet.
func TestRefusedLineGrace(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	unreachable := &chartinspector.UnreachableError{Err: errors.New("connection refused")}
	if !chartinspector.IsUnreachable(unreachable) {
		t.Fatal("premise: the error must read as no answer")
	}
	for name, c := range map[string]struct {
		cause error
		since time.Duration
		err   error
		want  bool
	}{
		"no answer, at once":            {unreachable, 0, unreachable, false},
		"no answer, within the grace":   {unreachable, inspectorUnreachableGrace - time.Second, unreachable, false},
		"no answer, after the grace":    {unreachable, inspectorUnreachableGrace, unreachable, true},
		"an answer":                     {errors.New("refused"), 0, errors.New("refused"), true},
		"the pass did not fail on that": {errors.New("refused"), 0, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			var b strings.Builder
			ctx := xcontext.BuildContext(context.Background(), xcontext.WithLogger(logging.NewSlogLogger(slog.New(slog.NewTextHandler(&b, nil)))))
			ctx, r := withChartRefusal(ctx)
			mg := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"conditions": []any{map[string]any{
				"type": ConditionTypeChartRenderable, "status": "False", "reason": conditionreason.ChartInspectorUnavailable.String(), "message": "m", "lastTransitionTime": now.Add(-c.since).Format(time.RFC3339)}}}}}
			noteChartRefused(ctx, mg, conditionreason.ChartInspectorUnavailable, c.cause)
			r.log(ctx, c.err, now)
			if got := strings.Contains(b.String(), refusedMessage); got != c.want {
				t.Errorf("logged %v, want %v: %s", got, c.want, b.String())
			}
		})
	}
	noteChartRefused(context.Background(), nil, conditionreason.ChartInspectorUnavailable, nil) // a Delete: nothing to note
}
