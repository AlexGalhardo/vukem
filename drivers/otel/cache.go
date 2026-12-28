package otel

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/AlexGalhardo/vukem/cache"
)

// Metrics of the cache. The hit ratio is the share of MetricCacheLookups
// whose vukem.cache.hit attribute is true.
const (
	MetricCacheDuration = "vukem.cache.operation.duration"
	MetricCacheLookups  = "vukem.cache.lookups"
)

// Attributes of a cache span.
const (
	CacheOperationKey = attribute.Key("vukem.cache.operation")
	CacheHitKey       = attribute.Key("vukem.cache.hit")
	CacheKeyKey       = attribute.Key("vukem.cache.key")
)

// WithCacheKeys records the key (vukem.cache.key) on cache spans. It is off
// by default: keys often hold ids, e-mail addresses or other personal data.
// Metrics never carry it.
func WithCacheKeys() Option {
	return func(o *options) { o.cacheKeys = true }
}

var _ cache.Observer = (*Observer)(nil)

// ObserveCache implements cache.Observer: one client span per operation
// ("cache get"), a vukem.cache.operation.duration sample and, for a get, a
// vukem.cache.lookups count by hit. Values are never recorded, and keys only
// with WithCacheKeys.
func (ob *Observer) ObserveCache(ctx context.Context, e cache.Event) {
	end := time.Now()
	attrs := []attribute.KeyValue{CacheOperationKey.String(string(e.Op))}

	if e.Op == cache.OpGet && e.Err == nil {
		attrs = append(attrs, CacheHitKey.Bool(e.Hit))
		ob.inst.cacheLookups.Add(ctx, 1, metric.WithAttributes(attrs...))
	}

	spanAttrs := attrs
	if ob.o.cacheKeys && e.Key != "" {
		spanAttrs = append([]attribute.KeyValue{CacheKeyKey.String(e.Key)}, attrs...)
	}

	_, span := ob.tracer.Start(ctx, "cache "+string(e.Op),
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithTimestamp(end.Add(-e.Duration)),
		trace.WithAttributes(spanAttrs...),
	)

	if e.Err != nil {
		attrs = append(attrs, semconv.ErrorTypeOther)
		span.SetAttributes(semconv.ErrorTypeOther)
		// The error text may quote the key, so it stays out of the span.
		span.SetStatus(codes.Error, "cache operation failed")
	}

	span.End(trace.WithTimestamp(end))
	ob.inst.cacheDuration.Record(ctx, e.Duration.Seconds(), metric.WithAttributes(attrs...))
}
