package auditrec

import (
	"context"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// #998: the counter of the records WRITTEN moves exactly where a record is emitted: by action and
// outcome, nothing else (no names, no namespaces), and not for a child that gets no record.
func TestRecordsCounterIsIncrementedWhereARecordIsEmitted(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	if MetricRecords != "composition_audit_records_total" {
		t.Fatalf("metric name %q", MetricRecords)
	}
	h := newHarness(t)
	op := Operation{
		Action: ActionUpgrade,
		Objects: []helmconfig.ObjectVerdict{
			child("created", preview, helmconfig.ChangeCreated, "create"),
			child("labels", plain, helmconfig.ChangeMetadataOnly, "patch"), // excluded: no record
			child("kept", preview, helmconfig.ChangeKept, "delete"),
			child("unreadable", gone, helmconfig.ChangeSpec, "patch"),
		},
		Complete:        true,
		ReleaseChildren: 4,
	}
	h.r.Record(context.Background(), op, composition())
	recs := h.rec.Records()
	if len(recs) != 3 {
		t.Fatalf("%d records, want 3", len(recs))
	}
	want := map[[2]string]int64{}
	for _, r := range recs {
		a, _ := attr(r, "krateo.action")
		o, _ := attr(r, "krateo.audit.outcome")
		want[[2]string{a.Emit(), o.Emit()}]++
	}
	var rm metricdata.ResourceMetrics
	if err := h.reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[[2]string]int64{}
	keys := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != MetricRecords {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				a, _ := dp.Attributes.Value("action")
				o, _ := dp.Attributes.Value("outcome")
				got[[2]string{a.AsString(), o.AsString()}] += dp.Value
				for _, kv := range dp.Attributes.ToSlice() {
					keys[string(kv.Key)] = true
				}
			}
		}
	}
	if len(got) != len(want) {
		t.Fatalf("counter %v, records %v", got, want)
	}
	for k, n := range want {
		if got[k] != n {
			t.Errorf("counter %v = %d, want %d (what the records say)", k, got[k], n)
		}
	}
	if len(keys) != 2 || !keys["action"] || !keys["outcome"] {
		t.Errorf("attribute keys %v, want exactly action and outcome", keys)
	}
}
