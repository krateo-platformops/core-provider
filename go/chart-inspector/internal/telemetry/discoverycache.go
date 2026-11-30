package telemetry

import (
	"context"
	"log/slog"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// DiscoveryCacheObserver counts discovery-cache hits, misses and invalidations (core-provider#534)
// on the global meter provider, which is a no-op when telemetry is off, and logs every
// invalidation at Debug. It satisfies discoverycache.Observer.
type DiscoveryCacheObserver struct {
	log           *slog.Logger
	requests      metric.Int64Counter
	invalidations metric.Int64Counter
}

// NewDiscoveryCacheObserver builds the observer. log may be nil.
func NewDiscoveryCacheObserver(log *slog.Logger) *DiscoveryCacheObserver {
	meter := otel.GetMeterProvider().Meter(meterName)
	requests, _ := meter.Int64Counter("chartinspector.discovery_cache.requests",
		metric.WithDescription("Discovery GETs served from (hit) or sent through (miss) the discovery cache."),
		metric.WithUnit("{request}"))
	invalidations, _ := meter.Int64Counter("chartinspector.discovery_cache.invalidations",
		metric.WithDescription("Times the discovery cache was emptied, by reason."),
		metric.WithUnit("{event}"))
	return &DiscoveryCacheObserver{log: log, requests: requests, invalidations: invalidations}
}

func (o *DiscoveryCacheObserver) Hit() {
	o.requests.Add(context.Background(), 1, metric.WithAttributes(attribute.String("result", "hit")))
}

func (o *DiscoveryCacheObserver) Miss() {
	o.requests.Add(context.Background(), 1, metric.WithAttributes(attribute.String("result", "miss")))
}

func (o *DiscoveryCacheObserver) Invalidate(reason string) {
	o.invalidations.Add(context.Background(), 1, metric.WithAttributes(attribute.String("reason", reason)))
	if o.log != nil {
		o.log.Debug("discovery cache invalidated", slog.String("reason", reason))
	}
}
