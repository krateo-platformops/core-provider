package composition

import (
	"context"
	"testing"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/audit/audittest"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/auditrec"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// auditHarness records what the handler writes to the audit trail, and what it counts instead.
type auditHarness struct {
	rec    *audittest.Recorder
	reader *sdkmetric.ManualReader
	r      *auditrec.Recorder
}

func newAuditHarness(t *testing.T) *auditHarness {
	t.Helper()
	h := &auditHarness{rec: audittest.NewRecorder(t), reader: sdkmetric.NewManualReader()}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(h.reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	e := audit.New(h.rec.Logger(auditrec.Scope), audit.WithWriter(audit.WriterController),
		audit.WithActor("system:serviceaccount:krateo-system:c", audit.ClassController), audit.WithMeterProvider(mp))
	r, err := auditrec.NewRecorder("fireworks", e, mp, func(context.Context, string) (map[string]string, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	h.r = r
	return h
}

// deletions are the delete records so far: "resource/name uid outcome status" each, in order.
func (h *auditHarness) deletions() []string {
	var out []string
	for _, rec := range h.rec.Records() {
		m := map[string]string{}
		for _, kv := range audittest.Attributes(rec) {
			m[string(kv.Key)] = kv.Value.Emit()
		}
		if m[audit.KeyVerb] != "delete" {
			continue
		}
		out = append(out, m[audit.KeyObjectResource]+"/"+m[audit.KeyObjectName]+" "+m[audit.KeyObjectUID]+" "+m[audit.KeyOutcome]+" "+m["http.response.status_code"]+" "+m[audit.KeyAction]+" cause="+m[audit.KeyCauseUID]+"@"+m[audit.KeyCauseGeneration])
	}
	return out
}

func (h *auditHarness) excluded(t *testing.T, reason string) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := h.reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var n int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok && m.Name == auditrec.MetricExcluded {
				for _, dp := range sum.DataPoints {
					if v, _ := dp.Attributes.Value(attribute.Key("reason")); v.AsString() == reason {
						n += dp.Value
					}
				}
			}
		}
	}
	return n
}
