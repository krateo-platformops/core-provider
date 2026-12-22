package auditrec

import (
	"context"
	"testing"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/plumbing/kubeutil/objectclient"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// written reads MetricRecords: by (action, outcome), and the attribute keys of every data point.
func (h *harness) written(t *testing.T) (map[[2]string]int64, map[string]bool) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := h.reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[[2]string]int64{}
	keys := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != MetricRecords {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				a, _ := dp.Attributes.Value("action")
				o, _ := dp.Attributes.Value("outcome")
				out[[2]string{a.AsString(), o.AsString()}] += dp.Value
				for _, kv := range dp.Attributes.ToSlice() {
					keys[string(kv.Key)] = true
				}
			}
		}
	}
	return out, keys
}

// #998: the counter of the records WRITTEN moves exactly where a record is emitted: by action and
// outcome, nothing else (no names, no namespaces), and not for a write that gets no record.
func TestRecordsCounterIsIncrementedWhereARecordIsEmitted(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	if MetricRecords != "core_provider_audit_records_total" {
		t.Fatalf("metric name %q", MetricRecords)
	}
	h := newHarness(t)
	ctx := context.Background()
	h.r.Apply(ctx, ActionRBACApply, roleT, objectclient.ApplyResult{Op: objectclient.ApplyCreated, After: role("u1", "10", "get")}, nil, cause)
	h.r.Apply(ctx, ActionRBACApply, roleT, objectclient.ApplyResult{Op: objectclient.ApplyUpdated, Before: role("u1", "10", "get"), After: role("u1", "11", "get", "list")}, nil, cause)
	h.r.Apply(ctx, ActionRBACApply, roleT, objectclient.ApplyResult{Op: objectclient.ApplyCreated}, forbidden, cause)
	h.r.Apply(ctx, ActionRBACApply, roleT, objectclient.ApplyResult{Op: objectclient.ApplyUnchanged, Before: role("u1", "10", "get"), After: role("u1", "10", "get")}, nil, cause) // excluded: no record
	h.r.Delete(ctx, ActionRBACDelete, roleT, objectclient.UninstallResult{Op: objectclient.UninstallDeleted, Before: role("u1", "10", "get")}, nil, cause)
	h.r.Delete(ctx, ActionRBACDelete, roleT, objectclient.UninstallResult{Op: objectclient.UninstallAbsent}, nil, cause) // no record
	RecordRelease(WithScope(ctx, h.r, cause), ActionRemoteOrphan, Target{Kind: "CompositionDefinition", Namespace: "ns", Name: "cd"}, "uid-cd")

	recs := h.rec.Records()
	want := map[[2]string]int64{}
	for _, r := range recs {
		want[[2]string{str(r, "krateo.action"), str(r, "krateo.audit.outcome")}]++
	}
	got, keys := h.written(t)
	if len(recs) != 5 {
		t.Fatalf("%d records, want 5", len(recs))
	}
	if len(got) != len(want) {
		t.Fatalf("counter %v, records %v", got, want)
	}
	for k, n := range want {
		if got[k] != n {
			t.Errorf("counter %v = %d, want %d (what the records say)", k, got[k], n)
		}
	}
	if got[[2]string{ActionRBACApply, audit.OutcomeFailure}] != 1 || got[[2]string{ActionRemoteOrphan, audit.OutcomeSuccess}] != 1 {
		t.Errorf("counter %v: the refused create and the orphan release must each be one", got)
	}
	if len(keys) != 2 || !keys["action"] || !keys["outcome"] {
		t.Errorf("attribute keys %v, want exactly action and outcome", keys)
	}
}
