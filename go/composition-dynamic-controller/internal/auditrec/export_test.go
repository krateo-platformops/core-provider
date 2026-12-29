package auditrec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	otellog "go.opentelemetry.io/otel/log"
	logglobal "go.opentelemetry.io/otel/log/global"
	sdklog "go.opentelemetry.io/otel/sdk/log"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/auditrec/otlptest"
)

// capture is the process's stderr: what a slog JSON handler wrote on it.
type capture struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.Write(p)
}

func (c *capture) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.String()
}

func (c *capture) logger() *slog.Logger { return slog.New(slog.NewJSONHandler(c, nil)) }

// lines are the lines written, decoded; numbers are float64.
func (c *capture) lines(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(c.text()), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("line %q: %v", l, err)
		}
		out = append(out, m)
	}
	return out
}

func (c *capture) of(t *testing.T, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range c.lines(t) {
		if l["msg"] == msg {
			out = append(out, l)
		}
	}
	return out
}

// checkShutdownLine wants exactly one line about undelivered records, the last of all, with the number n, and
// none of the queue's own about its shutdown.
func checkShutdownLine(t *testing.T, c *capture, n int, reason string) {
	t.Helper()
	lines := c.lines(t)
	if len(lines) == 0 {
		t.Fatal("nothing was logged")
	}
	last := lines[len(lines)-1]
	if last["msg"] != AuditExportShutdownMsg || last["level"] != "ERROR" || last["notDelivered"] != float64(n) || last["error"] != reason {
		t.Errorf("last line %v, want ERROR %q with notDelivered=%d and error=%q", last, AuditExportShutdownMsg, n, reason)
	}
	if got := len(c.of(t, AuditExportShutdownMsg)); got != 1 {
		t.Errorf("%d lines %q, want one:\n%s", got, AuditExportShutdownMsg, c.text())
	}
	if got := c.of(t, audit.QueueShutdownMessage); len(got) != 0 {
		t.Errorf("the queue's own lines say it a second time: %v", got)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not within 20s: %s", what)
		}
	}
}

// emitter writes one audit record per call to lp.
func emitter(lp otellog.LoggerProvider) func() {
	e := audit.New(lp.Logger("test/audit"), audit.WithWriter(audit.WriterController))
	n := 0
	return func() {
		n++
		e.Emit(context.Background(), audit.Event{Action: "rbac.apply", Verb: "create", HTTPMethod: "POST", Outcome: audit.OutcomeSuccess,
			Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles", Kind: "Role", Namespace: "ns", ObjectName: fmt.Sprintf("r%d", n),
			Preview: audit.PreviewFalse})
	}
}

// overTheWire is the real audit provider, sending to rcv through the environment, with credentials in it.
func overTheWire(t *testing.T, rcv *otlptest.Receiver, log *slog.Logger) (func(), *AuditExport) {
	t.Helper()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", strings.Replace(rcv.URL(), "http://", "http://user:hunter2@", 1)+"/?token=s3cret")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-api-key=k-98765")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	lp, export, err := NewAuditLoggerProvider(context.Background(), true, "test-service", AuditQueueBytes, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { export.Flush(0) })
	return emitter(lp), export
}

// fakeExporter never delivers while err is set.
type fakeExporter struct{ err error }

func (f fakeExporter) Export(context.Context, []sdklog.Record) error { return f.err }
func (f fakeExporter) ForceFlush(context.Context) error              { return nil }
func (f fakeExporter) Shutdown(context.Context) error                { return nil }

// Alerts read these texts, and the other program writes the same.
func TestAuditExportMessagesArePinned(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	for got, want := range map[string]string{
		AuditExportStartedMsg:          "audit records are exported over OTLP",
		AuditExportShutdownMsg:         "audit records were not delivered before the process exited",
		audit.QueueExportFailedMessage: "OTLP export failed",
		audit.QueueExportWorksMessage:  "OTLP export works again",
	} {
		if got != want {
			t.Errorf("message %q, want %q", got, want)
		}
	}
}

func TestAuditEndpoint(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"base":           {map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://otelcol:4318/"}, "http://otelcol:4318/v1/logs"},
		"logs endpoint":  {map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://a:1", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "http://logs:2/x"}, "http://logs:2/x"},
		"default":        {nil, "localhost:4318/v1/logs"},
		"with userinfo":  {map[string]string{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "http://u:p@logs:2/x?k=v#f"}, "http://logs:2/x"},
		"without scheme": {map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "otelcol:4318"}, "otelcol:4318/v1/logs"},
	} {
		if got := AuditEndpoint(func(k string) string { return tc.env[k] }); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// The whole path against a real receiver that goes away and comes back: the start line, one line when it is away and
// one when it is back, every record delivered, nothing to say at the end, and no credentials anywhere.
func TestAuditExportWaitsForAReceiverThatIsAway(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	rcv := otlptest.New(t)
	addr := rcv.Server.Listener.Addr().String()
	var log capture
	emit, export := overTheWire(t, rcv, log.logger())
	if start := log.of(t, AuditExportStartedMsg); len(start) != 1 || start[0]["level"] != "INFO" || start[0]["endpoint"] != rcv.URL()+"/v1/logs" {
		t.Fatalf("start lines %v, want one INFO with the endpoint %q", start, rcv.URL()+"/v1/logs")
	}
	emit()
	eventually(t, "the first record arrives", func() bool { return rcv.Count(audit.EventName) == 1 })

	rcv.Server.Close()
	emit()
	eventually(t, "the failure is said", func() bool { return len(log.of(t, audit.QueueExportFailedMessage)) == 1 })
	emit() // written while nobody listens
	if w := export.queue.Waiting(); w.Records != 2 || export.NotDelivered() != 0 {
		t.Errorf("%d records wait and %d are given up, want 2 and 0", w.Records, export.NotDelivered())
	}

	back := otlptest.NewAt(t, addr)
	eventually(t, "both records arrive", func() bool { return back.Count(audit.EventName) == 2 })
	export.Flush(10 * time.Second)
	if export.Report() {
		t.Errorf("everything was delivered, and yet: %s", log.text())
	}
	if f, w := log.of(t, audit.QueueExportFailedMessage), log.of(t, audit.QueueExportWorksMessage); len(f) != 1 || len(w) != 1 {
		t.Errorf("lines %v and %v, want one that it failed and one that it works again", f, w)
	}
	for _, secret := range []string{"hunter2", "s3cret", "k-98765", "user:"} {
		if strings.Contains(log.text(), secret) {
			t.Errorf("a line contains %q:\n%s", secret, log.text())
		}
	}
}

// A receiver that stays away does not hold the process longer than the limit, and the number is exact.
func TestAuditExportFlushIsBoundedAndCounts(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	rcv := otlptest.New(t)
	rcv.Server.Close()
	var log capture
	emit, export := overTheWire(t, rcv, log.logger())
	for range 7 {
		emit()
	}
	start := time.Now()
	export.Flush(200 * time.Millisecond)
	if took := time.Since(start); took < 200*time.Millisecond || took > 10*time.Second {
		t.Errorf("the flush took %s, want its limit of 200ms used and kept", took)
	}
	if !export.Report() {
		t.Error("Report says that there is nothing to say")
	}
	checkShutdownLine(t, &log, 7, context.DeadlineExceeded.Error())
	if got := log.of(t, AuditExportShutdownMsg)[0]; got["timeout"] != "200ms" || got["endpoint"] != rcv.URL()+"/v1/logs" {
		t.Errorf("line %v, want timeout=200ms and the endpoint", got)
	}
}

// A full queue: what found no room and what was still waiting at the end are one number.
func TestAuditExportCountsWhatAFullQueueRefused(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	var log capture
	export := newAuditExport(fakeExporter{errors.New("down")}, "collector:4318/v1/logs", AuditQueueBytes, log.logger(),
		audit.WithQueueLimits(1<<20, 3), audit.WithQueueWait(0))
	emit := emitter(newLoggerProvider(export.queue, "test-service"))
	for range 5 {
		emit()
	}
	if got := export.NotDelivered(); got != 2 {
		t.Fatalf("%d records found no room, want 2 of 5 in a queue of 3", got)
	}
	export.Flush(20 * time.Millisecond)
	export.Report()
	checkShutdownLine(t, &log, 5, context.DeadlineExceeded.Error())
	if full, shut := export.queue.NotSentBy(audit.GapQueueFull), export.queue.NotSentBy(audit.GapShutdown); full != 2 || shut != 3 {
		t.Errorf("by reason: queue_full %d, shutdown %d, want 2 and 3", full, shut)
	}
}

// The limits of the queue: 20,000 records, whatever they weigh, and the bytes the caller gives.
func TestAuditExportLimits(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	fill := func(queueBytes int) (int64, int64) {
		export := newAuditExport(fakeExporter{errors.New("down")}, "", queueBytes, nil, audit.WithQueueWait(0))
		defer export.Flush(0)
		l := newLoggerProvider(export.queue, "test-service").Logger("test")
		for export.NotDelivered() == 0 {
			var r otellog.Record
			l.Emit(context.Background(), r)
		}
		w := export.queue.Waiting()
		return w.Records, w.Bytes
	}
	if records, _ := fill(1 << 30); records != 20000 {
		t.Errorf("the queue took %d records, want 20000", records)
	}
	if _, size := fill(1 << 20); size > 1<<20 || size < 1<<20-1024 {
		t.Errorf("the queue took %d bytes, want just under the limit of %d", size, 1<<20)
	}
}

// An answer that refuses a request is final: it is not repeated, and its records are in the number.
func TestAuditExportCountsRefusals(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	t.Run("a receiver without a logs pipeline", func(t *testing.T) {
		rcv := otlptest.New(t)
		rcv.SetStatus(404)
		var log capture
		emit, export := overTheWire(t, rcv, log.logger())
		emit()
		eventually(t, "the refusal is counted", func() bool { return export.NotDelivered() == 1 })
		if got := rcv.Requests(); got != 1 {
			t.Errorf("%d requests, want 1", got)
		}
		rcv.SetStatus(200)
		emit()
		export.Flush(10 * time.Second)
		export.Report()
		if got := rcv.Count(audit.EventName); got != 1 {
			t.Errorf("%d records arrived, want the second one", got)
		}
		checkShutdownLine(t, &log, 1, "none")
	})
	t.Run("a partial success", func(t *testing.T) {
		rcv := otlptest.New(t)
		var log capture
		emit, export := overTheWire(t, rcv, log.logger())
		emit()
		eventually(t, "the first record arrives", func() bool { return rcv.Count(audit.EventName) == 1 })
		rcv.SetPartial(1)
		rcv.Block()
		for range 4 {
			emit()
		}
		rcv.Unblock()
		export.Flush(10 * time.Second)
		export.Report()
		checkShutdownLine(t, &log, rcv.Requests()-1, "none") // one of each request after the first
	})
}

// A record that is written after the flush is not sent any more, and is counted.
func TestAuditExportCountsALateRecord(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	rcv := otlptest.New(t)
	var log capture
	emit, export := overTheWire(t, rcv, log.logger())
	emit()
	export.Flush(10 * time.Second)
	emit()
	export.Report()
	if got := rcv.Count(audit.EventName); got != 1 {
		t.Errorf("%d records arrived, want 1", got)
	}
	checkShutdownLine(t, &log, 1, "none")
}

// The logger the export writes on is the process's own: with the audit provider NOT global, its lines cannot
// become records of the same export.
func TestAuditExportLoggerDoesNotFeedTheAuditProvider(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	rcv := otlptest.New(t)
	addr := rcv.Server.Listener.Addr().String()
	rcv.Server.Close()
	var stderr capture
	globalBefore := logglobal.GetLoggerProvider()
	emit, export := overTheWire(t, rcv, slog.New(logging.NewOTelHandler(slog.LevelInfo, &stderr, "test-service")))
	emit()
	eventually(t, "the failure is said", func() bool { return strings.Contains(stderr.text(), audit.QueueExportFailedMessage) })
	back := otlptest.NewAt(t, addr)
	eventually(t, "the recovery is said", func() bool { return strings.Contains(stderr.text(), audit.QueueExportWorksMessage) })
	export.Flush(10 * time.Second)
	if logglobal.GetLoggerProvider() != globalBefore {
		t.Error("the audit provider became the global one: the process's logger would feed it")
	}
	if all, records := back.Count(""), back.Count(audit.EventName); all != 1 || records != 1 {
		t.Errorf("the receiver got %d records, %d of them audit records, want the one that was written", all, records)
	}
}

// Off: no provider, no line, and an export whose methods do nothing.
func TestAuditExportOffWritesNothing(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	var log capture
	lp, export, err := NewAuditLoggerProvider(context.Background(), false, "test-service", AuditQueueBytes, log.logger())
	if err != nil || lp != nil || export != nil {
		t.Fatalf("off = (%v, %v, %v), want nothing", lp, export, err)
	}
	export.Flush(time.Second)
	if export.Report() || log.text() != "" {
		t.Errorf("lines although the audit export is off: %s", log.text())
	}
}
