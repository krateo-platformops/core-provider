package telemetry

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// CountUnlistedKind counts a render that read a kind which chartInspector.kinds.mode "on" would not allow.
func CountUnlistedKind(ctx context.Context, chart, version, group, resource string) {
	c, _ := otel.GetMeterProvider().Meter(meterName).Int64Counter("chartinspector.unlisted_kinds",
		metric.WithDescription("Renders that read a kind which chartInspector.kinds.mode \"on\" would not allow (mode report only), by chart and kind."),
		metric.WithUnit("{render}"))
	c.Add(ctx, 1, metric.WithAttributes(attribute.String("chart", chart), attribute.String("chart_version", version),
		attribute.String("group", group), attribute.String("resource", resource)))
}
