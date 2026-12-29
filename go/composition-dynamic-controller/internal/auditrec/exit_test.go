package auditrec

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/krateo-platformops/audit"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/writegate"
)

var shortLimits = ExitLimits{Settle: 100 * time.Millisecond, Audit: 100 * time.Millisecond, Signal: 100 * time.Millisecond}

// downExport is an export to an endpoint that never answers, with n records in it, and its metrics.
func downExport(t *testing.T, log *capture, n int) (*AuditExport, func(), *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	export := newAuditExport(fakeExporter{errors.New("down")}, "collector:4318/v1/logs", AuditQueueBytes, log.logger(),
		audit.WithQueueMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))))
	emit := emitter(newLoggerProvider(export.queue, "test-service"))
	for range n {
		emit()
	}
	return export, emit, reader
}

// shutdownCount is what the metric of the queue says about records that the shutdown could not send.
func shutdownCount(t *testing.T, reader *sdkmetric.ManualReader) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok || m.Name != audit.MetricQueueNotSent {
				continue
			}
			for _, dp := range sum.DataPoints {
				if v, _ := dp.Attributes.Value(attribute.Key("reason")); v.AsString() == audit.GapShutdown {
					return dp.Value
				}
			}
		}
	}
	return 0
}

// The order of the exit: the Gate is shut, the work that had begun ends and its record still counts, then the audit
// records, then the metrics, which carry the final number, and the line comes last, whatever the others wrote.
func TestExit_Order(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	var log capture
	export, emit, reader := downExport(t, &log, 2)
	gate := writegate.New()
	leave, err := gate.Enter()
	if err != nil {
		t.Fatal(err)
	}
	go func() { // a reconcile that ends after the exit began
		for {
			if l, err := gate.Enter(); err != nil {
				break
			} else {
				l()
			}
			time.Sleep(time.Millisecond)
		}
		emit()
		leave()
	}()
	var order []string
	var atMetrics int64
	step := func(name string) func(context.Context) error {
		return func(context.Context) error {
			order = append(order, name)
			if name == "metrics" {
				atMetrics = shutdownCount(t, reader)
			}
			return errors.New(name + " cannot be sent")
		}
	}
	limits := shortLimits
	limits.Settle = 10 * time.Second
	x := &Exit{Limits: limits, Log: log.logger(), Gate: gate, Audit: export,
		Metrics: step("metrics"), RuntimeMetrics: step("runtime metrics"), Traces: step("traces"), Logs: step("logs")}
	x.Run()
	if want := []string{"metrics", "runtime metrics", "traces", "logs"}; !slices.Equal(order, want) {
		t.Errorf("order %v, want %v", order, want)
	}
	if atMetrics != 3 {
		t.Errorf("the last export of the metrics says %d records not sent, want 3: the audit records must be flushed before it", atMetrics)
	}
	for _, signal := range []string{"metrics", "runtime metrics", "traces"} {
		if got := log.of(t, "Cannot shutdown OpenTelemetry "+signal); len(got) != 1 {
			t.Errorf("%d lines about %s, want 1", len(got), signal)
		}
	}
	checkShutdownLine(t, &log, 3, context.DeadlineExceeded.Error())
}

// Every step has its limit, also when what it calls ignores its context.
func TestExit_EveryStepIsBounded(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	var log capture
	export, _, _ := downExport(t, &log, 1)
	gate := writegate.New()
	if _, err := gate.Enter(); err != nil { // never left
		t.Fatal(err)
	}
	stuck := func(context.Context) error { select {} }
	x := &Exit{Limits: shortLimits, Log: log.logger(), Gate: gate, Audit: export,
		Metrics: stuck, RuntimeMetrics: stuck, Traces: stuck, Logs: stuck}
	done := make(chan struct{})
	start := time.Now()
	go func() { x.Run(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the exit does not end")
	}
	if took := time.Since(start); took < shortLimits.Total() {
		t.Errorf("the exit took %s, less than its stuck steps' %s: a step was left out", took, shortLimits.Total())
	}
	checkShutdownLine(t, &log, 1, context.DeadlineExceeded.Error())
}

// Nothing set up yet, as after an error at the start: the exit has nothing to do and says nothing.
func TestExit_WithNothingToEnd(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	var log capture
	(&Exit{Limits: DefaultExitLimits, Log: log.logger(), Gate: writegate.New()}).Run()
	if log.text() != "" {
		t.Errorf("lines: %s", log.text())
	}
}
