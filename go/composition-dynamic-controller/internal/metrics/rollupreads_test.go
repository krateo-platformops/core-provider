package metrics

import (
	"context"
	"testing"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// core-provider#697 step c: composition_health_rollup_reads_total{source} is how an audit-log
// re-measurement attributes the rollup's reads. A zero adds nothing, so a pass that GETs none
// leaves no "get" point rather than a zero one.
func TestAddHealthRollupReads_CountsBySource(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	m, err := newMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"), logging.NewNopLogger(), "ctrl")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	m.AddHealthRollupReads(ctx, "reused", 4)
	m.AddHealthRollupReads(ctx, "get", 0)
	m.AddHealthRollupReads(ctx, "reused", 3)
	m.AddHealthRollupReads(ctx, "get", 2)
	(*Metrics)(nil).AddHealthRollupReads(ctx, "get", 1) // nil is safe

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatal(err)
	}
	by := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, mt := range sm.Metrics {
			if mt.Name != "composition_health_rollup_reads_total" {
				continue
			}
			for _, p := range mt.Data.(metricdata.Sum[int64]).DataPoints {
				s, _ := p.Attributes.Value("source")
				by[s.AsString()] += p.Value
			}
		}
	}
	if by["reused"] != 7 || by["get"] != 2 || len(by) != 2 {
		t.Fatalf("reads by source = %v, want reused 7, get 2", by)
	}
}
