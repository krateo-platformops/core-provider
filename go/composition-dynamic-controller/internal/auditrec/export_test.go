package auditrec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"go.opentelemetry.io/otel"
	logglobal "go.opentelemetry.io/otel/log/global"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/auditrec/otlptest"
)

// What the audit export says about itself (#998). The failure and recovery messages are FIXED TEXT
// that another team alerts on, and the other program writes the same two: this file pins every
// character and every field name.

type line struct {
	level, msg string
	kv         map[string]any
}

type capture struct {
	mu    sync.Mutex
	lines []line
}

func (c *capture) add(level, msg string, args []any) {
	kv := map[string]any{}
	for i := 0; i+1 < len(args); i += 2 {
		kv[fmt.Sprint(args[i])] = args[i+1]
	}
	c.mu.Lock()
	c.lines = append(c.lines, line{level, msg, kv})
	c.mu.Unlock()
}
func (c *capture) Info(msg string, args ...any)  { c.add("INFO", msg, args) }
func (c *capture) Error(msg string, args ...any) { c.add("ERROR", msg, args) }
func (c *capture) all() []line {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]line(nil), c.lines...)
}
func (c *capture) of(msg string) []line {
	var out []line
	for _, l := range c.all() {
		if l.msg == msg {
			out = append(out, l)
		}
	}
	return out
}
func (c *capture) text() string { return fmt.Sprint(c.all()) }

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

type fakeExporter struct{ err error }

func (f *fakeExporter) Export(context.Context, []sdklog.Record) error { return f.err }
func (f *fakeExporter) ForceFlush(context.Context) error              { return nil }
func (f *fakeExporter) Shutdown(context.Context) error                { return nil }

var t0 = time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

func recs(n int) []sdklog.Record { return make([]sdklog.Record, n) }

const testEndpoint = "https://collector.example:4318/v1/logs"

func watched(f *fakeExporter, c *clock, log ExportLogger) *watchedExporter {
	return newAuditPipeline(f, testEndpoint, nil, log, c.now, AuditExportReportInterval).exporter
}

func TestAuditExportMessagesArePinned(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	for got, want := range map[string]string{
		AuditExportFailedMsg:    "audit records are not reaching the OTLP endpoint",
		AuditExportRecoveredMsg: "audit records reach the OTLP endpoint again",
		AuditExportStartedMsg:   "audit records are exported over OTLP",
	} {
		if got != want {
			t.Errorf("message %q, want %q", got, want)
		}
	}
	if AuditExportReportInterval != time.Hour {
		t.Errorf("repeat interval %v, want 1h", AuditExportReportInterval)
	}

	var log capture
	c := &clock{t: t0}
	f := &fakeExporter{err: errors.New("boom")}
	w := watched(f, c, &log)
	_ = w.Export(context.Background(), recs(3))
	c.t = t0.Add(5 * time.Minute)
	f.err = nil
	_ = w.Export(context.Background(), recs(3))

	got := log.all()
	if len(got) != 2 {
		t.Fatalf("%d lines, want the failure and the recovery: %v", len(got), got)
	}
	fail, ok := got[0], got[1]
	if fail.level != "ERROR" || fail.msg != "audit records are not reaching the OTLP endpoint" ||
		len(fail.kv) != 3 || fail.kv["endpoint"] != testEndpoint || fail.kv["error"] != "boom" || fail.kv["since"] != "2026-12-22T10:00:00Z" {
		t.Errorf("failure line = %+v, want ERROR with exactly endpoint, error, since", fail)
	}
	if ok.level != "INFO" || ok.msg != "audit records reach the OTLP endpoint again" ||
		len(ok.kv) != 3 || ok.kv["endpoint"] != testEndpoint || ok.kv["since"] != "2026-12-22T10:00:00Z" || ok.kv["failedExports"] != 1 {
		t.Errorf("recovery line = %+v, want INFO with exactly endpoint, since, failedExports=1", ok)
	}
}

// Once when it starts, then at most once an hour while it lasts, never per record or per export.
func TestAuditExportFailureIsReportedOnceThenHourly(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	var log capture
	c := &clock{t: t0}
	w := watched(&fakeExporter{err: errors.New("503")}, c, &log)
	exp := func(after time.Duration) {
		c.t = t0.Add(after)
		_ = w.Export(context.Background(), recs(1000)) // a thousand records in ONE export: one line at most
	}
	exp(0)
	for _, m := range []time.Duration{1, 2, 30, 59} {
		exp(m * time.Minute)
	}
	exp(59*time.Minute + 59*time.Second)
	if n := len(log.of(AuditExportFailedMsg)); n != 1 {
		t.Fatalf("%d failure lines within the first hour, want 1", n)
	}
	exp(time.Hour) // exactly one hour after the last report
	if n := len(log.of(AuditExportFailedMsg)); n != 2 {
		t.Fatalf("%d failure lines at exactly 1h, want 2", n)
	}
	exp(time.Hour + 59*time.Minute)
	if n := len(log.of(AuditExportFailedMsg)); n != 2 {
		t.Fatalf("%d failure lines before the second hour is over, want 2", n)
	}
	exp(2 * time.Hour)
	lines := log.of(AuditExportFailedMsg)
	if len(lines) != 3 {
		t.Fatalf("%d failure lines after 2h, want 3", len(lines))
	}
	for _, l := range lines {
		if l.kv["since"] != "2026-12-22T10:00:00Z" {
			t.Errorf("since = %v: it is when the failure began, on every repeat", l.kv["since"])
		}
	}
}

func TestAuditExportRecoveryIsReportedOnceAndResetsTheEpisode(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	var log capture
	c := &clock{t: t0}
	f := &fakeExporter{err: errors.New("down")}
	w := watched(f, c, &log)
	for i := 0; i < 4; i++ {
		c.t = t0.Add(time.Duration(i) * time.Minute)
		_ = w.Export(context.Background(), recs(2))
	}
	f.err = nil
	c.t = t0.Add(10 * time.Minute)
	_ = w.Export(context.Background(), recs(2))
	_ = w.Export(context.Background(), recs(2)) // a second success says nothing
	rec := log.of(AuditExportRecoveredMsg)
	if len(rec) != 1 || rec[0].kv["failedExports"] != 4 || rec[0].kv["since"] != "2026-12-22T10:00:00Z" {
		t.Fatalf("recovery lines %+v, want one with failedExports=4 and the first failure's time", rec)
	}

	// A second episode starts afresh: its own since, its own count, its own first line at once.
	f.err = errors.New("down again")
	c.t = t0.Add(20 * time.Minute)
	_ = w.Export(context.Background(), recs(1))
	if n := len(log.of(AuditExportFailedMsg)); n != 2 {
		t.Fatalf("%d failure lines after a new episode, want 2", n)
	}
	if last := log.of(AuditExportFailedMsg)[1]; last.kv["since"] != "2026-12-22T10:20:00Z" {
		t.Errorf("second episode since = %v, want 10:20", last.kv["since"])
	}
	f.err = nil
	c.t = t0.Add(21 * time.Minute)
	_ = w.Export(context.Background(), recs(1))
	if rec := log.of(AuditExportRecoveredMsg); len(rec) != 2 || rec[1].kv["failedExports"] != 1 {
		t.Errorf("recovery lines %+v, want the second with failedExports=1 (not carried over)", rec)
	}
}

// A flush with nothing to send succeeds without having asked the endpoint anything.
func TestAuditExportAnEmptyFlushIsNotEvidence(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	var log capture
	c := &clock{t: t0}
	f := &fakeExporter{err: errors.New("down")}
	w := watched(f, c, &log)
	_ = w.Export(context.Background(), recs(1))
	f.err = nil
	_ = w.Export(context.Background(), nil)
	_ = w.Export(context.Background(), recs(0))
	if n := len(log.of(AuditExportRecoveredMsg)); n != 0 {
		t.Fatalf("an export of no records announced a recovery (%d lines)", n)
	}
	if w.exported.Load() != 0 {
		t.Errorf("an export of no records counted %d exported", w.exported.Load())
	}
}

// No credentials of the endpoint URL or of the headers in any line.
func TestAuditExportLinesCarryNoCredentials(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	env := map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": "https://user:hunter2@collector.example:4318/base/?token=s3cret#frag",
		"OTEL_EXPORTER_OTLP_HEADERS":  "authorization=Bearer abc123xyz,x-api-key=k-98765",
	}
	getenv := func(k string) string { return env[k] }
	endpoint := AuditEndpoint(getenv)
	if endpoint != "https://collector.example:4318/base/v1/logs" {
		t.Errorf("endpoint %q: credentials, query and fragment must go, the path stays", endpoint)
	}
	var log capture
	c := &clock{t: t0}
	err := fmt.Errorf(`failed to send logs to https://user:hunter2@collector.example:4318/base/v1/logs?token=s3cret: 401 Unauthorized, body: bad header Bearer abc123xyz / k-98765`)
	w := newAuditPipeline(&fakeExporter{err: err}, endpoint, auditSecrets(getenv), &log, c.now, AuditExportReportInterval).exporter
	_ = w.Export(context.Background(), recs(1))
	text := log.text()
	for _, secret := range []string{"hunter2", "s3cret", "abc123xyz", "k-98765", "user:"} {
		if strings.Contains(text, secret) {
			t.Errorf("the failure line contains %q: %s", secret, text)
		}
	}
	if !strings.Contains(text, "collector.example:4318") || !strings.Contains(text, "401 Unauthorized") {
		t.Errorf("the line lost what helps: %s", text)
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
		"with userinfo":  {map[string]string{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "http://u:p@logs:2/x?k=v"}, "http://logs:2/x"},
		"without scheme": {map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "otelcol:4318"}, "otelcol:4318/v1/logs"},
	} {
		if got := AuditEndpoint(func(k string) string { return tc.env[k] }); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// pipeline builds the real audit provider against a real receiver and the endpoint from the environment.
func pipeline(t *testing.T, rcv *otlptest.Receiver, log ExportLogger) (emit func(), flush func() error, shutdown func(context.Context) error) {
	t.Helper()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", strings.Replace(rcv.URL(), "http://", "http://user:hunter2@", 1)+"/?token=s3cret")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	if os.Getenv("OTEL_BLRP_SCHEDULE_DELAY") == "" {
		t.Setenv("OTEL_BLRP_SCHEDULE_DELAY", "600000") // only the test's own flush exports
	}
	lp, shutdown, err := NewAuditLoggerProvider(context.Background(), true, "test-service", log)
	if err != nil {
		t.Fatal(err)
	}
	e := audit.New(lp.Logger("test/audit"), audit.WithWriter(audit.WriterController))
	n := 0
	emit = func() {
		n++
		e.Emit(context.Background(), audit.Event{Action: "rbac.apply", Verb: "create", HTTPMethod: "POST", Outcome: audit.OutcomeSuccess,
			Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles", Kind: "Role", Namespace: "ns", ObjectName: fmt.Sprintf("r%d", n),
			Preview: audit.PreviewFalse})
	}
	flush = func() error {
		return lp.(interface{ ForceFlush(context.Context) error }).ForceFlush(context.Background())
	}
	return emit, flush, shutdown
}

// The whole path against a real OTLP/HTTP receiver: the start line, the failure of a collector without
// a logs pipeline, no second line within the hour, the recovery.
func TestAuditExportOverTheWire(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	rcv := otlptest.New(t)
	var log capture
	emit, flush, shutdown := pipeline(t, rcv, &log)
	defer func() { _ = shutdown(context.Background()) }()

	start := log.of(AuditExportStartedMsg)
	if len(start) != 1 || start[0].level != "INFO" || len(start[0].kv) != 1 || start[0].kv["endpoint"] != rcv.URL()+"/v1/logs" {
		t.Fatalf("start line %+v, want one INFO with the endpoint %q and nothing else", start, rcv.URL()+"/v1/logs")
	}

	rcv.SetStatus(404)
	emit()
	if err := flush(); err == nil {
		t.Fatal("the exporter accepted a 404")
	}
	emit()
	_ = flush()
	fails := log.of(AuditExportFailedMsg)
	if len(fails) != 1 {
		t.Fatalf("%d failure lines for two failed exports within the hour, want 1: %v", len(fails), log.all())
	}
	if !strings.Contains(fmt.Sprint(fails[0].kv["error"]), "404") {
		t.Errorf("error %q does not say 404", fails[0].kv["error"])
	}

	rcv.SetStatus(200)
	emit()
	if err := flush(); err != nil {
		t.Fatal(err)
	}
	rec := log.of(AuditExportRecoveredMsg)
	if len(rec) != 1 || rec[0].kv["failedExports"] != 2 {
		t.Fatalf("recovery %+v, want one with failedExports=2", rec)
	}
	if got := rcv.Count(audit.EventName); got != 1 {
		t.Errorf("the receiver counted %d audit records, want the 1 sent after the recovery", got)
	}
	if text := log.text(); strings.Contains(text, "hunter2") || strings.Contains(text, "s3cret") {
		t.Errorf("a credential of the endpoint is in the lines: %s", text)
	}
}

// A partial success the receiver reports is a failure too: the exporter returns it as an error.
func TestAuditExportAPartialSuccessIsAFailure(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	rcv := otlptest.New(t)
	rcv.SetPartial(1)
	var log capture
	emit, flush, shutdown := pipeline(t, rcv, &log)
	defer func() { _ = shutdown(context.Background()) }()
	emit()
	_ = flush()
	fails := log.of(AuditExportFailedMsg)
	if len(fails) != 1 || !strings.Contains(fmt.Sprint(fails[0].kv["error"]), "rejected") {
		t.Fatalf("a partial success left %v, want one failure line naming the rejected records", log.all())
	}
}

// The logger the export writes on is the process's own: with the audit provider NOT global, a failing
// export cannot write its line into itself.
func TestAuditExportLoggerDoesNotFeedTheAuditProvider(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	rcv := otlptest.New(t)
	var stderr bytes.Buffer
	var mu sync.Mutex
	logger := slog.New(logging.NewOTelHandler(slog.LevelInfo, &lockedWriter{&mu, &stderr}, "test-service"))
	globalBefore := logglobal.GetLoggerProvider()
	emit, flush, shutdown := pipeline(t, rcv, logger)
	defer func() { _ = shutdown(context.Background()) }()

	rcv.SetStatus(404)
	emit()
	_ = flush()
	rcv.SetStatus(200)
	emit()
	_ = flush()

	mu.Lock()
	out := stderr.String()
	mu.Unlock()
	t.Logf("stderr of the process, as written by the process's own logger:\n%s", out)
	for _, want := range []string{`"audit records are not reaching the OTLP endpoint"`, `"audit records reach the OTLP endpoint again"`, `"endpoint"`} {
		if !strings.Contains(out, want) {
			t.Errorf("stderr lacks %s:\n%s", want, out)
		}
	}
	if logglobal.GetLoggerProvider() != globalBefore {
		t.Error("the audit provider became the global one: the process's logger would feed it")
	}
	// Only the two audit records written reached the receiver (one failed): no log line came with them.
	for _, r := range rcv.Records() {
		if r.EventName != audit.EventName || strings.Contains(r.Body, "OTLP endpoint") {
			t.Errorf("the receiver got a record that is not an audit record: %+v", r)
		}
	}
	if n := rcv.Count(""); n != 1 {
		t.Errorf("the receiver counted %d records, want 1", n)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// A collector that cannot be reached must not hold the process: the shutdown is bounded, and the line
// it logs says how many records were lost.
func TestAuditExportShutdownIsBoundedAndSaysWhatWasLost(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	rcv := otlptest.New(t)
	rcv.Block()
	var log capture
	emit, _, shutdown := pipeline(t, rcv, &log)
	for i := 0; i < 3; i++ {
		emit()
	}
	done := make(chan error, 1)
	go func() { done <- ShutdownWithin(300*time.Millisecond, shutdown) }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a shutdown that could not deliver returned no error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the shutdown did not return within its bound")
	}
	lost := log.of(AuditExportShutdownMsg)
	if len(lost) != 1 || lost[0].level != "ERROR" || lost[0].kv["notDelivered"] != int64(3) || lost[0].kv["endpoint"] != rcv.URL()+"/v1/logs" {
		t.Fatalf("shutdown lines %+v, want one ERROR with notDelivered=3 and the endpoint", lost)
	}
	if lost[0].kv["timeout"] == "none" || lost[0].kv["error"] == "none" {
		t.Errorf("shutdown line %+v lacks the timeout or the error", lost[0].kv)
	}
	if text := log.text(); strings.Contains(text, "hunter2") || strings.Contains(text, "s3cret") {
		t.Errorf("a credential of the endpoint is in the lines: %s", text)
	}
}

// The SDK's batch processor drops the OLDEST records when its queue is full and tells nobody: it
// returns no count (the only trace is the OpenTelemetry-internal logger and an experimental
// self-observability metric, both off by default). What we can say is how many records we handed it
// that no export carried, at shutdown. The receiver holds the first export, so the queue (4) overflows.
func TestAuditExportAFullQueueDropsSilentlyAndShutdownCountsIt(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	t.Setenv("OTEL_BLRP_MAX_QUEUE_SIZE", "4")
	t.Setenv("OTEL_BLRP_SCHEDULE_DELAY", "600000")
	rcv := otlptest.New(t)
	rcv.Block()
	var log capture
	emit, _, shutdown := pipeline(t, rcv, &log)
	const written = 40
	for i := 0; i < written; i++ {
		emit()
	}
	rcv.Unblock()
	if err := ShutdownWithin(10*time.Second, shutdown); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	got := rcv.Count(audit.EventName)
	if got >= written || got == 0 {
		t.Fatalf("the receiver got %d records of %d written into a queue of 4: the SDK must have dropped some, and delivered some", got, written)
	}
	if n := len(log.of(AuditExportFailedMsg)); n != 0 {
		t.Errorf("a full queue made the exporter fail %d times: the exports all succeeded", n)
	}
	lost := log.of(AuditExportShutdownMsg)
	if len(lost) != 1 || lost[0].kv["notDelivered"] != int64(written-got) {
		t.Fatalf("shutdown lines %+v, want one with notDelivered=%d (written %d - arrived %d)", lost, written-got, written, got)
	}
}

// With nothing lost the shutdown is silent.
func TestAuditExportCleanShutdownIsSilent(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	rcv := otlptest.New(t)
	var log capture
	emit, _, shutdown := pipeline(t, rcv, &log)
	emit()
	emit()
	if err := ShutdownWithin(10*time.Second, shutdown); err != nil {
		t.Fatal(err)
	}
	if got := rcv.Count(audit.EventName); got != 2 {
		t.Errorf("receiver counted %d, want 2", got)
	}
	if n := len(log.of(AuditExportShutdownMsg)); n != 0 {
		t.Errorf("a clean shutdown wrote %d loss lines", n)
	}
}

func TestAuditExportOffWritesNothing(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	var log capture
	lp, shutdown, err := NewAuditLoggerProvider(context.Background(), false, "test-service", &log)
	if err != nil || lp != nil || shutdown(context.Background()) != nil || len(log.all()) != 0 {
		t.Fatalf("off = (%v, %v), lines %v: want nothing", lp, err, log.all())
	}
}

// A collector's pod that is being replaced: the connection is refused for a while. The records written before and
// during the gap arrive once it is back, the failure is said at its beginning and the recovery at its end.
func TestAuditExportWaitsForAReceiverThatIsAway(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	rcv := otlptest.New(t)
	addr := rcv.Server.Listener.Addr().String()
	reader := sdkmetric.NewManualReader()
	before := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(before) })
	undelivered := func() int64 {
		t.Helper()
		var rm metricdata.ResourceMetrics
		if err := reader.Collect(context.Background(), &rm); err != nil {
			t.Fatal(err)
		}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if g, ok := m.Data.(metricdata.Gauge[int64]); ok && m.Name == MetricUndelivered {
					return g.DataPoints[0].Value
				}
			}
		}
		t.Fatalf("no %s", MetricUndelivered)
		return 0
	}
	var log capture
	emit, flush, shutdown := pipeline(t, rcv, &log)
	defer func() { _ = shutdown(context.Background()) }()
	emit()
	if err := flush(); err != nil {
		t.Fatal(err)
	}

	rcv.Server.Close()
	emit()
	flushed := make(chan error, 1)
	go func() { flushed <- flush() }()
	for deadline := time.Now().Add(10 * time.Second); len(log.of(AuditExportFailedMsg)) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the failure was not reported while the receiver was away")
		}
	}
	emit() // written while nobody listens
	if n := undelivered(); n != 2 {
		t.Errorf("%s = %d during the gap, want 2", MetricUndelivered, n)
	}
	select {
	case err := <-flushed:
		t.Fatalf("the batch was given up: %v", err)
	default:
	}

	back := otlptest.NewAt(t, addr)
	if err := <-flushed; err != nil {
		t.Fatalf("the batch did not get through: %v", err)
	}
	if err := flush(); err != nil {
		t.Fatal(err)
	}
	if got := back.Count(audit.EventName); got != 2 {
		t.Errorf("%d records arrived after the gap, want both", got)
	}
	if n := undelivered(); n != 0 {
		t.Errorf("%s = %d after the gap, want 0", MetricUndelivered, n)
	}
	if f, r := log.of(AuditExportFailedMsg), log.of(AuditExportRecoveredMsg); len(f) != 1 || len(r) != 1 || r[0].kv["failedExports"] != 1 {
		t.Errorf("lines %v, want one failure and one recovery with failedExports=1", log.all())
	}
}

// Nobody comes back: the shutdown doesn't wait for the end of the patience, and says what is lost.
func TestAuditExportShutdownEndsTheWaiting(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	rcv := otlptest.New(t)
	var log capture
	emit, flush, shutdown := pipeline(t, rcv, &log)
	rcv.Server.Close()
	emit()
	go func() { _ = flush() }()
	for deadline := time.Now().Add(10 * time.Second); len(log.of(AuditExportFailedMsg)) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the failure was not reported")
		}
	}
	start := time.Now()
	_ = ShutdownWithin(30*time.Second, shutdown)
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("the shutdown took %s although nobody listens", took)
	}
	if lost := log.of(AuditExportShutdownMsg); len(lost) != 1 || lost[0].kv["notDelivered"] != int64(1) {
		t.Errorf("shutdown lines %+v, want one with notDelivered=1", lost)
	}
}

// An answer is final, whatever it says: only silence is worth another attempt.
func TestAuditExportARefusalIsNotRepeated(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	rcv := otlptest.New(t)
	rcv.SetStatus(404)
	var log capture
	emit, flush, shutdown := pipeline(t, rcv, &log)
	defer func() { _ = shutdown(context.Background()) }()
	emit()
	if err := flush(); err == nil {
		t.Fatal("control: the export must fail")
	}
	if got := rcv.Requests(); got != 1 {
		t.Errorf("%d requests, want 1", got)
	}
}

type deadlineExporter struct {
	fakeExporter
	left time.Duration
}

func (d *deadlineExporter) Export(ctx context.Context, _ []sdklog.Record) error {
	if at, ok := ctx.Deadline(); ok {
		d.left = time.Until(at)
	}
	return nil
}

// The SDK ends an export after 30 seconds by default, about what the replacement of a collector's pod takes.
func TestAuditExportHasTheWholePatience(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	d := &deadlineExporter{}
	p := newAuditPipeline(d, testEndpoint, nil, &capture{}, time.Now, AuditExportReportInterval).processor
	if err := p.OnEmit(context.Background(), &sdklog.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := p.ForceFlush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d.left < AuditExportPatience-time.Minute {
		t.Errorf("an export has %s, want %s", d.left, AuditExportPatience)
	}
	if !auditExportRetry.Enabled || auditExportRetry.MaxElapsedTime < AuditExportPatience {
		t.Errorf("a receiver that answers 503 is given up earlier than one that is away: %+v", auditExportRetry)
	}
}
