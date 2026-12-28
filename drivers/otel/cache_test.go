package otel_test

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/AlexGalhardo/vukem"
	"github.com/AlexGalhardo/vukem/cache"
	"github.com/AlexGalhardo/vukem/config"
	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/drivers/otel"
	"github.com/AlexGalhardo/vukem/queue"
)

func TestObserver_Cache(t *testing.T) {
	t.Parallel()

	tp, sr := newRecorder(t)
	mp, reader := newMeter(t)
	ob := otel.NewObserver(tp, otel.WithMeterProvider(mp))

	ctx, parent := tp.Tracer("test").Start(t.Context(), "request")
	ob.ObserveCache(ctx, cache.Event{Op: cache.OpGet, Key: "user:ana@example.com", Hit: true, Duration: time.Millisecond})
	ob.ObserveCache(ctx, cache.Event{Op: cache.OpGet, Key: "user:ana@example.com"})
	ob.ObserveCache(ctx, cache.Event{Op: cache.OpPut, Key: "user:ana@example.com", Err: errors.New("down: secret")})
	parent.End()

	spans := sr.Ended()
	if len(spans) != 4 {
		t.Fatalf("ended spans = %d, want 4", len(spans))
	}

	got := []map[string]string{attrs(spans[0]), attrs(spans[1]), attrs(spans[2])}
	want := []map[string]string{
		{"vukem.cache.operation": "get", "vukem.cache.hit": "true"},
		{"vukem.cache.operation": "get", "vukem.cache.hit": "false"},
		{"vukem.cache.operation": "put", "error.type": "_OTHER"},
	}

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("span attributes (-want +got):\n%s", diff)
	}

	if name := spans[0].Name(); name != "cache get" {
		t.Errorf("span name = %q, want cache get", name)
	}

	if spans[0].SpanContext().TraceID() != parent.SpanContext().TraceID() {
		t.Error("the cache span left the trace of its context")
	}

	status := spans[2].Status()
	if status.Code != codes.Error || status.Description != "cache operation failed" {
		t.Errorf("status = %+v, want a generic error", status)
	}

	lookups := points(t, reader, otel.MetricCacheLookups)
	hits := map[string]int64{}

	for _, p := range lookups {
		hits[p.Attrs["vukem.cache.hit"]] += p.N
	}

	if diff := cmp.Diff(map[string]int64{"true": 1, "false": 1}, hits); diff != "" {
		t.Errorf("lookups (-want +got):\n%s", diff)
	}

	var operations int64
	for _, p := range points(t, reader, otel.MetricCacheDuration) {
		operations += p.N
	}

	if operations != 3 {
		t.Errorf("cache durations = %d, want 3", operations)
	}
}

// Cache keys and baggage may hold personal data: neither leaves the process
// unless the app asks.
func TestSecurity_A09_TracingKeepsCacheKeysAndBaggageOut(t *testing.T) {
	t.Parallel()

	for _, optIn := range []bool{false, true} {
		tp, sr := newRecorder(t)

		var opts []otel.Option
		if optIn {
			opts = append(opts, otel.WithCacheKeys())
		}

		otel.NewObserver(tp, opts...).ObserveCache(t.Context(), cache.Event{Op: cache.OpForget, Key: "posts:count"})

		if got, ok := attrs(onlySpan(t, sr))["vukem.cache.key"]; ok != optIn {
			t.Errorf("WithCacheKeys %v: vukem.cache.key = %q, %v", optIn, got, ok)
		}
	}

	member, err := baggage.NewMember("session", "secret")
	if err != nil {
		t.Fatal(err)
	}

	bag, err := baggage.New(member)
	if err != nil {
		t.Fatal(err)
	}

	ctx := trace.ContextWithSpanContext(baggage.ContextWithBaggage(t.Context(), bag),
		trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}}))

	v, ok := otel.TracePropagator().Extract(ctx)
	if !ok || strings.Contains(v, "secret") {
		t.Errorf("Extract() = %q, %v, want a trace context without baggage", v, ok)
	}
}

func TestTracePropagator(t *testing.T) {
	t.Parallel()

	p := otel.TracePropagator()
	if !p.Optional || p.Scope {
		t.Errorf("Optional, Scope = %v, %v, want a best-effort value", p.Optional, p.Scope)
	}

	if v, ok := p.Extract(t.Context()); ok {
		t.Errorf("Extract(no span) = %q, want nothing", v)
	}

	state, err := trace.ParseTraceState("vendor=a;b")
	if err != nil {
		t.Fatal(err)
	}

	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, TraceFlags: trace.FlagsSampled, TraceState: state,
	})

	v, ok := p.Extract(trace.ContextWithSpanContext(t.Context(), sc))
	if !ok {
		t.Fatal("Extract() = nothing")
	}

	got := trace.SpanContextFromContext(p.Inject(t.Context(), v))
	if !got.Equal(sc.WithRemote(true)) {
		t.Errorf("Inject() = %+v, want %+v", got, sc.WithRemote(true))
	}

	// A stored value that is not a trace context leaves the job alone.
	for _, bad := range []string{"", "nonsense", "00-zz-zz-01\nvendor=x"} {
		if sc := trace.SpanContextFromContext(p.Inject(t.Context(), bad)); sc.IsValid() {
			t.Errorf("Inject(%q) = %+v, want no span context", bad, sc)
		}
	}
}

type ping struct{}

func (ping) Kind() string { return "ping" }

// processSpan is the consumer span of the job among spans.
func processSpan(t *testing.T, spans []sdktrace.ReadOnlySpan) sdktrace.ReadOnlySpan {
	t.Helper()

	for _, s := range spans {
		if s.SpanKind() == trace.SpanKindConsumer {
			return s
		}
	}

	t.Fatal("no consumer span")

	return nil
}

func TestJobSharesTheTraceOfItsDispatchOnTheDatabaseDriver(t *testing.T) {
	t.Parallel()

	db, err := database.Open(t.Context(), "file:"+filepath.Join(t.TempDir(), "q.db"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	d, err := queue.NewDatabase(db, queue.DatabaseOptions{})
	if err != nil {
		t.Fatal(err)
	}

	if err := d.CreateTables(t.Context()); err != nil {
		t.Fatal(err)
	}

	tp, sr := newRecorder(t)

	var inHandler trace.SpanContext

	q := queue.New(d, slog.New(slog.DiscardHandler))
	if err := q.Register(queue.Handle(func(ctx context.Context, _ ping) error {
		inHandler = trace.SpanContextFromContext(ctx)
		return nil
	})); err != nil {
		t.Fatal(err)
	}

	if err := q.Propagate(otel.TracePropagator()); err != nil {
		t.Fatal(err)
	}

	q.AddObserver(otel.NewObserver(tp))

	ctx, request := tp.Tracer("test").Start(t.Context(), "request")
	if err := q.Dispatch(ctx, ping{}); err != nil {
		t.Fatal(err)
	}

	request.End()

	// The worker has its own context, with no trace.
	if err := q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
		t.Fatal(err)
	}

	job := processSpan(t, sr.Ended())
	if job.Parent().SpanID() != request.SpanContext().SpanID() ||
		job.SpanContext().TraceID() != request.SpanContext().TraceID() {
		t.Errorf("job span parent = %v in trace %v, want the request span %v",
			job.Parent().SpanID(), job.SpanContext().TraceID(), request.SpanContext().SpanID())
	}

	if inHandler.TraceID() != request.SpanContext().TraceID() {
		t.Errorf("handler trace = %v, want %v", inHandler.TraceID(), request.SpanContext().TraceID())
	}
}

// The provider traces the cache and links jobs without any code in the app.
func TestProvider_TracesCacheAndLinksJobs(t *testing.T) {
	t.Parallel()

	exp := keepExporter{tracetest.NewInMemoryExporter()}
	p := otel.New(otel.Config{Exporter: exp})

	app, err := vukem.New(
		vukem.WithSource(config.MapSource(map[string]string{
			"APP_KEY": config.GenerateKey(), "APP_ENV": "development", "QUEUE_CONNECTION": "memory",
		})),
		vukem.WithLogger(slog.New(slog.DiscardHandler)),
		vukem.WithProviders(p),
		vukem.WithJobs(queue.Handle(func(context.Context, ping) error { return nil })),
	)
	if err != nil {
		t.Fatal(err)
	}

	ctx, request := p.TracerProvider().Tracer("test").Start(t.Context(), "request")

	c, err := app.Cache()
	if err != nil {
		t.Fatal(err)
	}

	if err := c.Put(ctx, "a", 1, 0); err != nil {
		t.Fatal(err)
	}

	q, err := app.Queue()
	if err != nil {
		t.Fatal(err)
	}

	if err := q.Dispatch(ctx, ping{}); err != nil {
		t.Fatal(err)
	}

	request.End()

	if err := q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
		t.Fatal(err)
	}

	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	names := map[string]bool{}

	for _, s := range exp.GetSpans() {
		if s.SpanContext.TraceID() == request.SpanContext().TraceID() {
			names[s.Name] = true
		}
	}

	want := map[string]bool{"request": true, "cache put": true, "send default": true, "process default": true}
	if diff := cmp.Diff(want, names); diff != "" {
		t.Errorf("spans of the trace (-want +got):\n%s", diff)
	}
}
