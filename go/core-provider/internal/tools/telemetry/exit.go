package telemetry

import (
	"context"
	"log/slog"
	"time"

	"github.com/krateo-platformops/core-provider/internal/tools/writegate"
)

// ExitLimits bounds each step of the exit. The chart's terminationGracePeriodSeconds holds their sum and the
// drain before them; a test reads it.
type ExitLimits struct {
	Settle time.Duration // for changes that had begun when the Gate was shut
	Audit  time.Duration // for the audit records
	Signal time.Duration // for metrics and traces together, and for logs
}

// DefaultExitLimits are the limits of a running core-provider.
var DefaultExitLimits = ExitLimits{Settle: 5 * time.Second, Audit: 15 * time.Second, Signal: 4 * time.Second}

// Total is the longest the exit takes: metrics and traces are shut down in one call, logs in another.
func (l ExitLimits) Total() time.Duration { return l.Settle + l.Audit + 2*l.Signal }

// Exit is the end of the process, whatever ended it. A signal that is not set is skipped.
type Exit struct {
	Limits ExitLimits
	Log    *slog.Logger
	Gate   *writegate.Gate
	Audit  *AuditExport

	Metrics, Logs func(context.Context) error // Metrics: and traces
}

// Run shuts the Gate and waits for the changes that had begun, so nothing is changed after it.
// It then sends the audit records, and only then shuts the metrics down, whose last export carries the queue's
// counters. The line about undelivered audit records comes after everything that could write another one; only the
// log signal, which exports that line, is shut down later.
func (x *Exit) Run() {
	x.Gate.Shut()
	if !x.Gate.Wait(x.Limits.Settle) {
		x.Log.Warn("exiting while a change is still being answered", "timeout", x.Limits.Settle.String())
	}
	x.Audit.Flush(x.Limits.Audit)
	x.shutdown("metrics and traces", x.Metrics, true)
	reported := x.Audit.Report()
	x.shutdown("logs", x.Logs, !reported)
}

// shutdown ends one signal within the limit, also when stop does not look at its context. say is false when no line
// may follow: every log record is on stderr too.
func (x *Exit) shutdown(signal string, stop func(context.Context) error, say bool) {
	if stop == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), x.Limits.Signal)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- stop(ctx) }()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil && say {
		x.Log.Error("Cannot shutdown OpenTelemetry "+signal, "error", err.Error())
	}
}
