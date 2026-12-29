package auditrec

import (
	"context"
	"log/slog"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/writegate"
)

// ExitLimits bounds each step of the exit. The chart's cdc.terminationGracePeriodSeconds holds their sum and the
// drain before them; a test reads it.
type ExitLimits struct {
	Settle time.Duration // for work that had begun when the Gate was shut
	Audit  time.Duration // for the audit records
	Signal time.Duration // for each of the other signals
}

// DefaultExitLimits are the limits of a running controller.
var DefaultExitLimits = ExitLimits{Settle: 5 * time.Second, Audit: 15 * time.Second, Signal: 2 * time.Second}

// Total is the longest the exit takes: the four other signals are each shut down on their own.
func (l ExitLimits) Total() time.Duration { return l.Settle + l.Audit + 4*l.Signal }

// Exit is the end of the process, whatever ended it. A signal that is not set is skipped.
type Exit struct {
	Limits ExitLimits
	Log    *slog.Logger
	Gate   *writegate.Gate
	Audit  *AuditExport

	Metrics, RuntimeMetrics, Traces, Logs func(context.Context) error
}

// Run shuts the Gate and waits for the work that had begun, so nothing is changed and no record is written after it.
// It then sends the audit records, and only then shuts the metrics down, whose last export carries the queue's
// counters. The line about undelivered audit records comes after everything that could write another one; only the
// log signal, which exports that line, is shut down later.
func (x *Exit) Run() {
	x.Gate.Shut()
	if !x.Gate.Wait(x.Limits.Settle) {
		x.Log.Warn("exiting while a reconcile is still running; it can no longer change the cluster", "timeout", x.Limits.Settle.String())
	}
	x.Audit.Flush(x.Limits.Audit)
	x.shutdown("metrics", x.Metrics, true)
	x.shutdown("runtime metrics", x.RuntimeMetrics, true)
	x.shutdown("traces", x.Traces, true)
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
