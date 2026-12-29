package telemetry

import (
	"context"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/krateo-platformops/audit"
	sdklog "go.opentelemetry.io/otel/sdk/log"
)

// Audit records leave the process through the audit library's queue (audit.Queue). It sends one request at a time,
// sends a request again until the endpoint has answered it, and counts every record it could not send
// (audit.MetricQueueNotSent). What waits, and since when, is in audit.MetricQueueWaiting and
// audit.MetricQueueWaitingOldestAge. It writes audit.QueueExportFailedMessage when the endpoint cannot be reached
// (again every hour while it lasts) and audit.QueueExportWorksMessage when it can be again.
//
// THE TWO MESSAGES BELOW ARE FIXED TEXT. Alerts read them, and both controllers write the same two: change neither
// a character nor a field name (a test pins them).
const (
	// AuditExportStartedMsg is the INFO line at start, when the audit export is on. Field: endpoint.
	AuditExportStartedMsg = "audit records are exported over OTLP"
	// AuditExportShutdownMsg is the ERROR line when records were not delivered by the time the
	// process left. Fields: endpoint, error, notDelivered, timeout.
	AuditExportShutdownMsg = "audit records were not delivered before the process exited"
)

// The limits of the queue. A record is a few KiB, so a request stays well under what a collector takes.
const (
	auditQueueRecords        = 20000
	auditQueueRequestRecords = 256
	auditQueueRequestBytes   = 1 << 20
	// auditQueueWait is how long a write of a record waits for room in a full queue.
	auditQueueWait = 200 * time.Millisecond
)

// AuditExport is the queue the audit records of this process go through, and what the exit says about it. Its
// methods work on nil: the audit export is off, and there is nothing to send or to say.
type AuditExport struct {
	queue    *audit.Queue
	endpoint string
	log      *slog.Logger

	limit    time.Duration // of the Flush
	flushErr error         // that Flush ended at its limit
}

// newAuditExport puts a queue of at most queueBytes in front of exporter. log is the process's stderr logger, never
// one that feeds the audit provider. opts come last: tests shorten the pauses with them.
func newAuditExport(exporter sdklog.Exporter, endpoint string, queueBytes int, log *slog.Logger, opts ...audit.QueueOption) *AuditExport {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &AuditExport{endpoint: endpoint, log: log, queue: audit.NewQueue(exporter, append([]audit.QueueOption{
		audit.WithQueueLimits(queueBytes, auditQueueRecords),
		audit.WithQueueRequest(auditQueueRequestRecords, auditQueueRequestBytes),
		audit.WithQueueWait(auditQueueWait),
		audit.WithQueueLogger(slog.New(withoutShutdownLine{log.Handler()})),
	}, opts...)...)}
}

// Flush closes the queue: what waits in it is sent, again and again while the endpoint does not take it, for up to d.
// What is left then is counted as not delivered, and so is a record written later. It is the queue that is closed and
// not the LoggerProvider, which would drop a later record without counting it.
func (e *AuditExport) Flush(d time.Duration) {
	if e == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	err := e.queue.Shutdown(ctx)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	e.limit, e.flushErr = d, err
}

// NotDelivered is how many records this process wrote and the endpoint did not take, since the start, for whatever
// reason. After a Flush nothing is waiting any more, so the number is exact. One record can be counted that the
// endpoint did store: when the limit of the Flush cut off a request that had arrived and was not answered yet.
func (e *AuditExport) NotDelivered() int64 {
	if e == nil {
		return 0
	}
	return e.queue.NotSent()
}

// Report writes the one line that says how many records were not delivered, and reports whether there was anything
// to say. Call it once, after Flush.
func (e *AuditExport) Report() bool {
	n := e.NotDelivered()
	if n == 0 {
		return false
	}
	reason := "none"
	if e.flushErr != nil {
		reason = e.flushErr.Error()
	}
	e.log.Error(AuditExportShutdownMsg, "endpoint", e.endpoint, "error", reason, "notDelivered", n, "timeout", e.limit.String())
	return true
}

// withoutShutdownLine drops the queue's own lines about its Shutdown (audit.QueueShutdownMessage): there is one for
// each reason, and Report says the sum in the one line that the alerts read.
type withoutShutdownLine struct{ slog.Handler }

func (h withoutShutdownLine) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == audit.QueueShutdownMessage {
		return nil
	}
	return h.Handler.Handle(ctx, r)
}

func (h withoutShutdownLine) WithAttrs(attrs []slog.Attr) slog.Handler {
	return withoutShutdownLine{h.Handler.WithAttrs(attrs)}
}

func (h withoutShutdownLine) WithGroup(name string) slog.Handler {
	return withoutShutdownLine{h.Handler.WithGroup(name)}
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
