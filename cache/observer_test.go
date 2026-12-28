package cache_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/cache"
)

// seenEvent is what the tests compare of a cache.Event.
type seenEvent struct {
	Op     cache.Operation
	Key    string
	Hit    bool
	Failed bool
}

type recorder struct {
	mu     sync.Mutex
	events []seenEvent
}

func (r *recorder) ObserveCache(_ context.Context, e cache.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.events = append(r.events, seenEvent{Op: e.Op, Key: e.Key, Hit: e.Hit, Failed: e.Err != nil})
}

func (r *recorder) take() []seenEvent {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := r.events
	r.events = nil

	return out
}

func TestObserverSeesEveryOperation(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c := cache.New(cache.NewMemory(0), "app:")
	rec := &recorder{}
	c.AddObserver(rec)

	check := func(name string, want ...seenEvent) {
		t.Helper()

		if diff := cmp.Diff(want, rec.take()); diff != "" {
			t.Errorf("%s events (-want +got):\n%s", name, diff)
		}
	}

	if _, _, err := cache.Get[int](ctx, c, "a"); err != nil {
		t.Fatal(err)
	}

	check("Get miss", seenEvent{Op: cache.OpGet, Key: "a"})

	if err := c.Put(ctx, "a", 1, 0); err != nil {
		t.Fatal(err)
	}

	check("Put", seenEvent{Op: cache.OpPut, Key: "a"})

	if _, _, err := cache.Get[int](ctx, c, "a"); err != nil {
		t.Fatal(err)
	}

	check("Get hit", seenEvent{Op: cache.OpGet, Key: "a", Hit: true})

	if _, err := cache.Add(ctx, c, "b", 1, 0); err != nil {
		t.Fatal(err)
	}

	check("Add", seenEvent{Op: cache.OpAdd, Key: "b"})

	if _, _, err := cache.Pull[int](ctx, c, "a"); err != nil {
		t.Fatal(err)
	}

	check("Pull", seenEvent{Op: cache.OpGet, Key: "a", Hit: true}, seenEvent{Op: cache.OpForget, Key: "a"})

	if _, err := cache.Remember(
		ctx, c, "r", time.Minute, func(context.Context) (int, error) { return 1, nil },
	); err != nil {
		t.Fatal(err)
	}

	check("Remember miss", seenEvent{Op: cache.OpGet, Key: "r"}, seenEvent{Op: cache.OpPut, Key: "r"})

	if _, err := c.Increment(ctx, "n", 1, 0); err != nil {
		t.Fatal(err)
	}

	check("Increment", seenEvent{Op: cache.OpIncrement, Key: "n"})

	if err := c.Forget(ctx, "a", "b"); err != nil {
		t.Fatal(err)
	}

	check("Forget of two keys", seenEvent{Op: cache.OpForget})

	if err := c.ForgetPrefix(ctx, "home:"); err != nil {
		t.Fatal(err)
	}

	check("ForgetPrefix", seenEvent{Op: cache.OpForgetPrefix, Key: "home:"})

	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	check("Flush", seenEvent{Op: cache.OpFlush})
}

func TestObserverSeesFlexible(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c := cache.New(cache.NewMemory(0), "")
	rec := &recorder{}
	c.AddObserver(rec)

	load := func(context.Context) (int, error) { return 1, nil }

	for range 2 {
		if _, err := cache.Flexible(ctx, c, "k", time.Hour, time.Hour, load); err != nil {
			t.Fatal(err)
		}
	}

	// The key is the caller's, not the one Flexible stores under.
	want := []seenEvent{
		{Op: cache.OpGet, Key: "k"},
		{Op: cache.OpPut, Key: "k"},
		{Op: cache.OpGet, Key: "k", Hit: true},
	}
	if diff := cmp.Diff(want, rec.take()); diff != "" {
		t.Errorf("Flexible events (-want +got):\n%s", diff)
	}
}

// failingStore fails every call.
type failingStore struct{ cache.Store }

func (failingStore) Get(context.Context, string) ([]byte, bool, error) {
	return nil, false, errors.New("down")
}

func (failingStore) Flush(context.Context) error { return errors.New("down") }

func TestObserverSeesFailures(t *testing.T) {
	t.Parallel()

	c := cache.New(failingStore{}, "")
	rec := &recorder{}
	c.AddObserver(rec)

	_, _, _ = cache.Get[int](t.Context(), c, "a")
	_ = c.Flush(t.Context())

	want := []seenEvent{{Op: cache.OpGet, Key: "a", Failed: true}, {Op: cache.OpFlush, Failed: true}}
	if diff := cmp.Diff(want, rec.take()); diff != "" {
		t.Errorf("events (-want +got):\n%s", diff)
	}
}

type panicking struct{}

func (*panicking) ObserveCache(context.Context, cache.Event) { panic("observer bug") }

func TestObserverPanicDoesNotBreakTheCache(t *testing.T) {
	t.Parallel()

	c := cache.New(cache.NewMemory(0), "")
	rec := &recorder{}

	var typedNil *panicking

	c.AddObserver(nil)
	c.AddObserver(typedNil)
	c.AddObserver(&panicking{})
	c.AddObserver(rec)

	if err := c.Put(t.Context(), "a", 1, 0); err != nil {
		t.Fatalf("Put() = %v", err)
	}

	if diff := cmp.Diff([]seenEvent{{Op: cache.OpPut, Key: "a"}}, rec.take()); diff != "" {
		t.Errorf("events (-want +got):\n%s", diff)
	}
}

func TestObserversAreSafeForConcurrentUse(t *testing.T) {
	t.Parallel()

	c := cache.New(cache.NewMemory(0), "")
	rec := &recorder{}
	c.AddObserver(rec)

	var wg sync.WaitGroup

	for range 16 {
		wg.Go(func() {
			for range 50 {
				_, _ = c.Increment(context.Background(), "n", 1, 0)
			}
		})
	}

	wg.Go(func() { c.AddObserver(&recorder{}) })
	wg.Wait()

	if got := len(rec.take()); got != 16*50 {
		t.Errorf("events = %d, want %d", got, 16*50)
	}
}

// idleStore allocates nothing, so what the tests measure is the Cache.
type idleStore struct{ cache.Store }

func (idleStore) Get(context.Context, string) ([]byte, bool, error) { return nil, false, nil }

func (idleStore) Increment(context.Context, string, int64, time.Duration) (int64, error) {
	return 1, nil
}

func (idleStore) Flush(context.Context) error { return nil }

func TestNoObserverNoAllocation(t *testing.T) {
	// Not parallel: AllocsPerRun counts the whole process.
	c := cache.New(idleStore{}, "")
	ctx := context.Background()

	got := testing.AllocsPerRun(100, func() {
		_, _, _ = cache.Get[int](ctx, c, "a")
		_, _ = c.Increment(ctx, "a", 1, 0)
		_ = c.Flush(ctx)
	})
	if got != 0 {
		t.Errorf("AllocsPerRun() = %v, want 0", got)
	}
}

func BenchmarkCacheWithoutObserver(b *testing.B) {
	c := cache.New(idleStore{}, "")
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		_, _, _ = cache.Get[int](ctx, c, "a")
		_, _ = c.Increment(ctx, "a", 1, 0)
	}
}
