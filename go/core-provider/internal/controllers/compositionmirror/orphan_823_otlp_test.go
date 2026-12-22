package compositionmirror

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	coretelemetry "github.com/krateo-platformops/core-provider/internal/tools/telemetry"
	"github.com/krateo-platformops/core-provider/internal/tools/telemetry/otlptest"
	"github.com/krateo-platformops/plumbing/managementpolicy"
	"go.opentelemetry.io/otel"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// core-provider#823: an install with tracing off was suspected of losing its orphan audit record
// (composition.remote.orphan). The code has no gate, and the evidence was confounded; this runs the
// release of an orphaned remote definition through the REAL audit export (the OTLP/HTTP exporter of
// the process, the audit-only provider) to a real receiver, with tracing off (no span, the global
// TracerProvider the SDK's no-op) and on (a recording span from a real SDK TracerProvider, installed
// as the global one), and counts what ARRIVES.
func TestOrphanRelease_AuditRecordArrivesWithTracingOffAndOn_823(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	arrived := map[string][]otlptest.Record{}
	for _, tracing := range []bool{false, true} {
		name := map[bool]string{false: "tracing off", true: "tracing on"}[tracing]
		t.Run(name, func(t *testing.T) {
			rcv := otlptest.New(t)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", rcv.URL())
			t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
			lp, shutdown, err := coretelemetry.NewAuditLoggerProvider(context.Background(), true, "core-provider-provider", nil)
			if err != nil {
				t.Fatal(err)
			}
			em := audit.New(lp.Logger(auditrec.Scope), audit.WithWriter(audit.WriterController),
				audit.WithActor("system:serviceaccount:krateo-system:core-provider", audit.ClassController))
			rec, err := auditrec.NewRecorder(em, metricnoop.NewMeterProvider(), func(context.Context, string) (map[string]string, error) { return map[string]string{}, nil })
			if err != nil {
				t.Fatal(err)
			}
			h := newOrphanHarness(t, map[string]string{managementpolicy.DeletionAnnotationKey: "orphan"}, false)
			h.r.audit = rec

			ctx := context.Background()
			if tracing {
				tp := sdktrace.NewTracerProvider()
				prev := otel.GetTracerProvider()
				otel.SetTracerProvider(tp)
				t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })
				var end func()
				ctx, end = startSpan(ctx, tp)
				defer end()
			}
			if _, err := h.r.Reconcile(ctx, reconcileReq("orph", sharedNS)); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if h.finalizerHeld(t) {
				t.Fatal("the finalizer must be released")
			}
			sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := shutdown(sctx); err != nil {
				t.Fatalf("flush: %v", err)
			}
			got := rcv.Count(audit.EventName)
			orphans := 0
			for _, r := range rcv.Records() {
				if r.Attrs["krateo.action"] == auditrec.ActionRemoteOrphan {
					orphans++
				}
			}
			t.Logf("#823 %s: receiver counted %d audit records, %d of them composition.remote.orphan (written by the process: %d)", name, got, orphans, 1)
			if got != 1 || orphans != 1 {
				t.Fatalf("%s: %d audit records arrived (%d orphan), want exactly 1", name, got, orphans)
			}
			arrived[name] = rcv.Records()
		})
	}
	off, on := arrived["tracing off"], arrived["tracing on"]
	if len(off) == 1 && len(on) == 1 {
		var diff []string
		keys := map[string]bool{}
		for k := range off[0].Attrs {
			keys[k] = true
		}
		for k := range on[0].Attrs {
			keys[k] = true
		}
		for k := range keys {
			a, aok := off[0].Attrs[k]
			b, bok := on[0].Attrs[k]
			if a != b || aok != bok {
				diff = append(diff, fmt.Sprintf("%s: off=%q(%v) on=%q(%v)", k, a, aok, b, bok))
			}
		}
		sort.Strings(diff)
		t.Logf("#823 attributes that differ between the two records: %s", strings.Join(diff, "; "))
	}
}

func startSpan(ctx context.Context, tp *sdktrace.TracerProvider) (context.Context, func()) {
	ctx, span := tp.Tracer("core-provider-test").Start(ctx, "reconcile")
	return ctx, func() { span.End() }
}
