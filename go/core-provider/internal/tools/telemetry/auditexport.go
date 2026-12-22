package telemetry

import (
	"context"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdklog "go.opentelemetry.io/otel/sdk/log"
)

// The audit export reports its own failures (core-provider#998). The OTLP exporter never says
// anything to the process: a batch that the endpoint refuses is returned to the SDK, which hands it
// to the global OpenTelemetry error handler, shared by every signal and silent by default. The audit
// provider's exporter is therefore wrapped (watchedExporter) and the wrapper sees each Export's error.
//
// THE TWO MESSAGES BELOW ARE FIXED TEXT. Another team alerts on them, and the composition controller
// writes the same two: change neither a character nor a field name (a test pins them).
const (
	// AuditExportFailedMsg is the ERROR line: once when the export starts failing, then at most once
	// per AuditExportReportInterval while it lasts, never per record. Fields: endpoint, error, since.
	AuditExportFailedMsg = "audit records are not reaching the OTLP endpoint"
	// AuditExportRecoveredMsg is the INFO line when an export succeeds after failures. Fields:
	// endpoint, since (when the failures began), failedExports (failed Export calls in between).
	AuditExportRecoveredMsg = "audit records reach the OTLP endpoint again"

	// AuditExportStartedMsg is the INFO line at start, when the audit export is on. Field: endpoint.
	AuditExportStartedMsg = "audit records are exported over OTLP"
	// AuditExportShutdownMsg is the ERROR line when records were not delivered by the time the
	// process left. Fields: endpoint, error, notDelivered, timeout.
	AuditExportShutdownMsg = "audit records were not delivered before the process exited"
)

// AuditExportReportInterval is how often the failure line is repeated while the failure lasts.
const AuditExportReportInterval = time.Hour

// ExportLogger is where the export writes its lines: the process's stderr logger (a *slog.Logger
// satisfies it). It must NOT be a logger that feeds the audit provider, or a failing export would
// write records into itself; the audit provider is never installed as the global one, so the
// process's normal logger cannot reach it.
type ExportLogger interface {
	Info(msg string, args ...any)
	Error(msg string, args ...any)
}

// watchedExporter wraps the OTLP exporter and tells the process when it stops delivering and when it
// delivers again. A call that returns an error is a failed export; so is a partial success, which
// otlploghttp returns as an error (the records the receiver rejected are in its message).
type watchedExporter struct {
	inner    sdklog.Exporter
	endpoint string
	secrets  []string
	log      ExportLogger
	now      func() time.Time
	interval time.Duration

	mu            sync.Mutex
	failing       bool
	since         time.Time
	lastReport    time.Time
	failedExports int

	exported atomic.Int64 // records of the Export calls that succeeded
}

func (w *watchedExporter) Export(ctx context.Context, records []sdklog.Record) error {
	err := w.inner.Export(ctx, records)
	if len(records) == 0 {
		// A flush with nothing in it proves nothing about the endpoint.
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	if err == nil {
		w.exported.Add(int64(len(records)))
		if w.failing {
			w.log.Info(AuditExportRecoveredMsg,
				"endpoint", w.endpoint,
				"since", stamp(w.since),
				"failedExports", w.failedExports)
			w.failing, w.failedExports = false, 0
		}
		return nil
	}
	w.failedExports++
	if !w.failing {
		w.failing, w.since, w.lastReport = true, now, now
		w.reportFailure(err)
	} else if now.Sub(w.lastReport) >= w.interval {
		w.lastReport = now
		w.reportFailure(err)
	}
	return err
}

func (w *watchedExporter) reportFailure(err error) {
	w.log.Error(AuditExportFailedMsg,
		"endpoint", w.endpoint,
		"error", redact(err.Error(), w.secrets),
		"since", stamp(w.since))
}

func (w *watchedExporter) ForceFlush(ctx context.Context) error { return w.inner.ForceFlush(ctx) }
func (w *watchedExporter) Shutdown(ctx context.Context) error   { return w.inner.Shutdown(ctx) }

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// countedProcessor counts the records the provider hands to the batch processor.
type countedProcessor struct {
	sdklog.Processor
	accepted atomic.Int64
}

func (p *countedProcessor) OnEmit(ctx context.Context, r *sdklog.Record) error {
	p.accepted.Add(1)
	return p.Processor.OnEmit(ctx, r)
}

// auditPipeline is the audit provider's batch processor, its watched exporter and what the shutdown
// needs to say.
type auditPipeline struct {
	processor *countedProcessor
	exporter  *watchedExporter
}

// newAuditPipeline wraps exporter in a watchedExporter and the SDK's batch processor around that.
func newAuditPipeline(exporter sdklog.Exporter, endpoint string, secrets []string, log ExportLogger, now func() time.Time, interval time.Duration) *auditPipeline {
	if log == nil {
		log = nopExportLogger{}
	}
	w := &watchedExporter{inner: exporter, endpoint: endpoint, secrets: secrets, log: log, now: now, interval: interval}
	return &auditPipeline{processor: &countedProcessor{Processor: sdklog.NewBatchProcessor(w)}, exporter: w}
}

// notDelivered is the number of records the provider accepted that no successful Export has carried:
// still queued, failed, or dropped by the SDK's full queue (the SDK offers no count of its own). After
// a shutdown nothing is queued any more. A partial success counts all its records as not delivered,
// which makes this an upper bound.
func (p *auditPipeline) notDelivered() int64 {
	return p.processor.accepted.Load() - p.exporter.exported.Load()
}

// shutdown flushes and stops the provider within ctx and says so when records did not get out.
func (p *auditPipeline) shutdown(ctx context.Context, stop func(context.Context) error) error {
	timeout := "none"
	if dl, ok := ctx.Deadline(); ok {
		timeout = time.Until(dl).Round(100 * time.Millisecond).String()
	}
	err := stop(ctx)
	if n := p.notDelivered(); err != nil || n > 0 {
		e := "none"
		if err != nil {
			e = redact(err.Error(), p.exporter.secrets)
		}
		p.exporter.log.Error(AuditExportShutdownMsg, "endpoint", p.exporter.endpoint, "error", e, "notDelivered", n, "timeout", timeout)
	}
	return err
}

// AuditEndpoint is where the audit exporter sends, from the standard OTEL_EXPORTER_OTLP_* variables
// the exporter reads itself, without credentials, query or fragment.
func AuditEndpoint(getenv func(string) string) string {
	if e := getenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"); e != "" {
		return stripURL(e)
	}
	if e := getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); e != "" {
		return strings.TrimRight(stripURL(e), "/") + "/v1/logs"
	}
	return "localhost:4318/v1/logs"
}

// auditSecrets are the header values of the exporter's configuration: they must never reach a log
// line, whatever an error message happens to quote.
func auditSecrets(getenv func(string) string) []string {
	var out []string
	for _, name := range []string{"OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_LOGS_HEADERS"} {
		for _, kv := range strings.Split(getenv(name), ",") {
			if _, v, ok := strings.Cut(kv, "="); ok {
				if v = strings.TrimSpace(v); v != "" {
					out = append(out, v)
					if u, err := url.QueryUnescape(v); err == nil && u != v {
						out = append(out, u)
					}
				}
			}
		}
	}
	return out
}

var urlInText = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)

// stripURL drops the userinfo, query and fragment of a URL; a text that is not a URL is returned as
// it is.
func stripURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return s
	}
	u.User, u.RawQuery, u.Fragment, u.RawFragment = nil, "", "", ""
	return u.String()
}

// redact removes what must not appear in a log line from an error message: the credentials, query
// and fragment of any URL in it, and every configured header value.
func redact(msg string, secrets []string) string {
	msg = urlInText.ReplaceAllStringFunc(msg, stripURL)
	for _, s := range secrets {
		msg = strings.ReplaceAll(msg, s, "<redacted>")
	}
	return msg
}

type nopExportLogger struct{}

func (nopExportLogger) Info(string, ...any)  {}
func (nopExportLogger) Error(string, ...any) {}

// ShutdownWithin runs shutdown with a context that ends after d, so a collector that cannot be reached
// does not use up the pod's grace period (#998). The audit shutdown logs what it could not deliver.
func ShutdownWithin(d time.Duration, shutdown func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return shutdown(ctx)
}
