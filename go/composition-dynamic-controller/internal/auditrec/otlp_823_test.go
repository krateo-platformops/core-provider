package auditrec

import (
	"context"
	"testing"
	"time"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/auditrec/otlptest"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"go.opentelemetry.io/otel"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// core-provider#823, for the composition controller: the audit records of a helm operation reach a
// real OTLP/HTTP receiver through the process's real audit export (the audit-only provider and the
// OTLP exporter) the same with tracing off (no span; the global TracerProvider the SDK's no-op) and on
// (a recording span from a real SDK TracerProvider, installed as the global one). What arrives is
// counted at the receiver and compared with what the recorder wrote.
func TestAuditRecordsArriveWithTracingOffAndOn_823(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	for _, tracing := range []bool{false, true} {
		name := map[bool]string{false: "tracing off", true: "tracing on"}[tracing]
		t.Run(name, func(t *testing.T) {
			rcv := otlptest.New(t)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", rcv.URL())
			t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
			lp, shutdown, err := NewAuditLoggerProvider(context.Background(), true, "composition-dynamic-controller", nil)
			if err != nil {
				t.Fatal(err)
			}
			em := audit.New(lp.Logger(Scope), audit.WithWriter(audit.WriterController), audit.WithActor(actor, audit.ClassController))
			r, err := NewRecorder("exampleapps", em, metricnoop.NewMeterProvider(), func(context.Context, string) (map[string]string, error) { return map[string]string{}, nil })
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if tracing {
				tp := sdktrace.NewTracerProvider()
				prev := otel.GetTracerProvider()
				otel.SetTracerProvider(tp)
				t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })
				c, sp := tp.Tracer("cdc-test").Start(ctx, "reconcile")
				ctx = c
				defer sp.End()
			}
			op := Operation{
				Action: ActionUpgrade,
				Objects: []helmconfig.ObjectVerdict{
					child("created", plain, helmconfig.ChangeCreated, "create"),
					child("kept", plain, helmconfig.ChangeKept, "delete"),
					child("changed", plain, helmconfig.ChangeSpec, "patch"),
				},
				Complete:        true,
				ReleaseChildren: 3,
			}
			r.Record(ctx, op, composition())
			sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := shutdown(sctx); err != nil {
				t.Fatalf("flush: %v", err)
			}
			got := rcv.Count(audit.EventName)
			t.Logf("#823 %s: receiver counted %d audit records of the 3 the operation wrote", name, got)
			if got != 3 {
				t.Fatalf("%s: %d audit records arrived, want 3", name, got)
			}
		})
	}
}
