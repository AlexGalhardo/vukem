package vukem

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/cache"
	"github.com/AlexGalhardo/vukem/queue"
)

type cacheHook struct{ ops []cache.Operation }

func (h *cacheHook) ObserveCache(_ context.Context, e cache.Event) { h.ops = append(h.ops, e.Op) }

func TestInstrumentCache(t *testing.T) {
	t.Parallel()

	app := newTestApp(t, WithSource(testSource(nil)))
	first, second := &cacheHook{}, &cacheHook{}

	for _, h := range []*cacheHook{first, second} {
		if err := app.Instrument(Instrumentation{Cache: h}); err != nil {
			t.Fatal(err)
		}
	}

	c, err := app.Cache()
	if err != nil {
		t.Fatal(err)
	}

	if err := c.Put(t.Context(), "a", 1, 0); err != nil {
		t.Fatal(err)
	}

	for _, h := range []*cacheHook{first, second} {
		if diff := cmp.Diff([]cache.Operation{cache.OpPut}, h.ops); diff != "" {
			t.Errorf("hook (-want +got):\n%s", diff)
		}
	}

	err = app.Instrument(Instrumentation{Cache: &cacheHook{}})
	if !errors.Is(err, ErrInstrumentTooLate) {
		t.Errorf("Instrument() after Cache() = %v, want ErrInstrumentTooLate", err)
	}
}

// valueKey keys the value the propagator of the test carries.
type valueKey struct{}

func hintPropagator() queue.Propagator {
	return queue.Propagator{
		Key:      "hint",
		Optional: true,
		Extract: func(ctx context.Context) (string, bool) {
			v, ok := ctx.Value(valueKey{}).(string)
			return v, ok
		},
		Inject: func(ctx context.Context, v string) context.Context { return context.WithValue(ctx, valueKey{}, v) },
	}
}

// An instrumentation library carries its context to jobs through the hooks.
func TestInstrumentPropagators(t *testing.T) {
	t.Parallel()

	var got string

	app := newTestApp(t,
		WithSource(testSource(map[string]string{"QUEUE_CONNECTION": "memory"})),
		WithJobs(queue.Handle(func(ctx context.Context, _ pingJob) error {
			got, _ = ctx.Value(valueKey{}).(string)
			return nil
		})),
	)
	if err := app.Instrument(Instrumentation{Propagators: []queue.Propagator{hintPropagator()}}); err != nil {
		t.Fatal(err)
	}

	q, err := app.Queue()
	if err != nil {
		t.Fatal(err)
	}

	if err := q.Dispatch(context.WithValue(t.Context(), valueKey{}, "h-1"), pingJob{N: 1}); err != nil {
		t.Fatal(err)
	}

	if err := q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
		t.Fatal(err)
	}

	if got != "h-1" {
		t.Errorf("job saw %q, want h-1", got)
	}

	err = app.Instrument(Instrumentation{Propagators: []queue.Propagator{hintPropagator()}})
	if !errors.Is(err, ErrInstrumentTooLate) {
		t.Errorf("Instrument() after Queue() = %v, want ErrInstrumentTooLate", err)
	}
}
