package telemetry

import (
	"context"
	"os"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	otellog "go.opentelemetry.io/otel/log"
	logglobal "go.opentelemetry.io/otel/log/global"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
)

// SetupOTLPLogs installs a global OTel LoggerProvider backed by an OTLP/HTTP log exporter, so log
// records emitted through provider-runtime's logging.NewOTelHandler are exported over OTLP alongside
// traces and metrics. Endpoint/headers come from the standard OTEL_EXPORTER_OTLP_* environment (the
// same as the trace exporter). It MUST be called before the log handler is built (the otelslog
// bridge captures the installed provider at construction). When enabled is false it is a no-op
// returning a nil-op shutdown, so callers can wire it unconditionally and gate on their OTEL flag.
func SetupOTLPLogs(ctx context.Context, enabled bool, serviceName string) (func(context.Context) error, error) {
	if !enabled {
		return func(context.Context) error { return nil }, nil
	}
	exporter, err := otlploghttp.New(ctx)
	if err != nil {
		return nil, err
	}
	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(
		attribute.String("service.name", serviceName),
	))
	if err != nil {
		res = resource.Default()
	}
	lp := sdklog.NewLoggerProvider(
		sdklog.WithProcessor(sdklog.NewBatchProcessor(exporter)),
		sdklog.WithResource(res),
	)
	logglobal.SetLoggerProvider(lp)
	return lp.Shutdown, nil
}

// MetricUndelivered is a gauge: the audit records of this process that have not arrived anywhere (#1049). It rises
// while the endpoint is away and comes back to 0; what it keeps afterwards is lost.
const MetricUndelivered = "core_provider_audit_records_undelivered"

// NewAuditLoggerProvider is the OTLP LoggerProvider for controller audit records ONLY (Diego,
// 2026-11-14): OTEL_AUDIT_LOGS_ENABLED. It is NOT installed as the global provider, so the
// application's slog stream (logging.NewOTelHandler's otelslog bridge, which captures the global one)
// never reaches it and stays on stderr. The exporter is the same OTLP/HTTP one, from the standard
// OTEL_EXPORTER_OTLP_* environment, as traces, metrics and OTEL_LOGS_ENABLED logs. When enabled is
// false it returns a nil provider and a no-op shutdown: the audit recorder then uses the global
// provider, which is today's behaviour (OTLP when OTEL_LOGS_ENABLED, a no-op otherwise).
//
// log is where the export says that it works (one INFO line with the endpoint, no credentials), that
// it stopped working and that it recovered (AuditExportFailedMsg, AuditExportRecoveredMsg): the
// process's stderr logger, never one that feeds this provider. The returned shutdown flushes the queue
// within ctx; the caller bounds ctx, and what was not delivered is in the line it logs (#998).
func NewAuditLoggerProvider(ctx context.Context, enabled bool, serviceName string, log ExportLogger) (otellog.LoggerProvider, func(context.Context) error, error) {
	if !enabled {
		return nil, func(context.Context) error { return nil }, nil
	}
	exporter, err := otlploghttp.New(ctx, otlploghttp.WithRetry(auditExportRetry))
	if err != nil {
		return nil, nil, err
	}
	endpoint := AuditEndpoint(os.Getenv)
	pipeline := newAuditPipeline(exporter, endpoint, auditSecrets(os.Getenv), log, time.Now, AuditExportReportInterval)
	if err := pipeline.observe(otel.GetMeterProvider()); err != nil {
		return nil, nil, err
	}
	lp := newLoggerProvider(pipeline.processor, serviceName)
	pipeline.exporter.log.Info(AuditExportStartedMsg, "endpoint", endpoint)
	return lp, func(ctx context.Context) error { return pipeline.shutdown(ctx, lp.Shutdown) }, nil
}

// newLoggerProvider is a LoggerProvider over processor with the service.name resource; the seam the
// audit-only test feeds an in-memory processor through.
func newLoggerProvider(processor sdklog.Processor, serviceName string) *sdklog.LoggerProvider {
	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(
		attribute.String("service.name", serviceName),
	))
	if err != nil {
		res = resource.Default()
	}
	return sdklog.NewLoggerProvider(sdklog.WithProcessor(processor), sdklog.WithResource(res))
}
