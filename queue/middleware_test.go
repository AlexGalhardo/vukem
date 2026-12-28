package queue_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/cache"
	"github.com/AlexGalhardo/vukem/queue"
	"github.com/AlexGalhardo/vukem/ratelimit"
)

// limiterFunc is a ratelimit.Limiter from a function.
type limiterFunc func(ctx context.Context, key string) (ratelimit.Result, error)

func (f limiterFunc) Allow(ctx context.Context, key string) (ratelimit.Result, error) {
	return f(ctx, key)
}

// drain works d until no job is available.
func drain(t *testing.T, q *queue.Queue) {
	t.Helper()

	if err := q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
		t.Fatal(err)
	}
}

func dispatch(t *testing.T, q *queue.Queue, j queue.Job, opts ...queue.Option) {
	t.Helper()

	if err := q.Dispatch(t.Context(), j, opts...); err != nil {
		t.Fatal(err)
	}
}

func TestMiddlewareRunsOutermostFirst(t *testing.T) {
	t.Parallel()

	var calls []string

	trace := func(name string) queue.Middleware {
		return func(ctx context.Context, next func(context.Context) error) error {
			calls = append(calls, name+" before")
			err := next(ctx)
			calls = append(calls, name+" after")

			return err
		}
	}

	q := newQueue(t, queue.NewMemory(), queue.Handle(func(ctx context.Context, _ sendInvoice) error {
		m, ok := queue.MessageFrom(ctx)
		calls = append(calls, fmt.Sprintf("handler %s %v %s", m.Kind, ok, m.Payload))

		return nil
	}, queue.Use(trace("outer")), queue.Use(trace("inner"))))

	// A function is not stored with the job: Use on Dispatch is ignored.
	dispatch(t, q, sendInvoice{OrderID: 7}, queue.Use(trace("dispatch")))
	drain(t, q)

	want := []string{
		"outer before", "inner before", `handler send_invoice true {"order_id":7}`, "inner after", "outer after",
	}
	if diff := cmp.Diff(want, calls); diff != "" {
		t.Errorf("calls (-want +got):\n%s", diff)
	}

	if _, ok := queue.MessageFrom(t.Context()); ok {
		t.Error("MessageFrom() outside a handler = true")
	}
}

func TestMiddlewareShortCircuitErrorAndPanic(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mw     queue.Middleware
		runs   int32
		failed string
	}{
		{
			name: "skipping the handler with nil removes the job",
			mw:   func(context.Context, func(context.Context) error) error { return nil },
		},
		{
			name:   "an error without next fails the attempt",
			mw:     func(context.Context, func(context.Context) error) error { return errors.New("no quota") },
			failed: "no quota",
		},
		{
			name: "a panic is recovered",
			mw:   func(context.Context, func(context.Context) error) error { panic("boom") },
			// The stack follows the value.
			failed: "panic: boom",
		},
		{
			name: "the handler error passes through",
			mw: func(ctx context.Context, next func(context.Context) error) error {
				return next(ctx)
			},
			runs:   1,
			failed: "handler failed",
		},
		{
			name: "the job timeout covers the middleware",
			mw: func(ctx context.Context, _ func(context.Context) error) error {
				if _, ok := ctx.Deadline(); !ok {
					return errors.New("no deadline")
				}

				<-ctx.Done()

				return ctx.Err()
			},
			failed: context.DeadlineExceeded.Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var runs atomic.Int32

			d := queue.NewMemory()
			q := newQueue(t, d, queue.Handle(func(context.Context, sendInvoice) error {
				runs.Add(1)

				return errors.New("handler failed")
			}, queue.Use(tt.mw), queue.Retries(0), queue.Timeout(10*time.Millisecond)))

			dispatch(t, q, sendInvoice{})
			drain(t, q)

			if runs.Load() != tt.runs {
				t.Errorf("handler ran %d times, want %d", runs.Load(), tt.runs)
			}

			failed := d.Failed()

			switch {
			case tt.failed == "" && len(failed) != 0:
				t.Errorf("failed = %v, want none", failed)
			case tt.failed != "" && (len(failed) != 1 || !strings.HasPrefix(failed[0].LastError, tt.failed)):
				t.Errorf("failed = %+v, want one starting with %q", failed, tt.failed)
			}

			if d.Pending() != 0 {
				t.Errorf("Pending() = %d, want 0", d.Pending())
			}
		})
	}
}

func TestRegisterRefusesNilMiddleware(t *testing.T) {
	t.Parallel()

	q := queue.New(queue.NewMemory(), slog.New(slog.DiscardHandler))

	err := q.Register(queue.Handle(func(context.Context, sendInvoice) error { return nil }, queue.Use(nil)))
	if err == nil {
		t.Error("Register(nil middleware) = nil, want an error")
	}
}

// A job held by the limiter did not run, so it keeps its attempts: with Retries(0) it still runs later.
func TestThrottleHoldsWithoutUsingAnAttempt(t *testing.T) {
	t.Parallel()

	clock := &fakeClock{now: retryStart}
	admit := false
	limiter := limiterFunc(func(_ context.Context, key string) (ratelimit.Result, error) {
		if key != "openai" {
			return ratelimit.Result{}, fmt.Errorf("key = %q", key)
		}

		return ratelimit.Result{Allowed: admit, RetryAfter: 30 * time.Second}, nil
	})

	var events []queue.JobEvent

	runs := 0
	d := &releaseSpy{Memory: queue.NewMemory()}
	d.SetClock(clock.Now)

	q := newQueue(t, d, queue.Handle(func(ctx context.Context, _ sendInvoice) error {
		runs++

		if a, _ := queue.AttemptFrom(ctx); a.Number != 1 {
			return fmt.Errorf("attempt = %d, want 1", a.Number)
		}

		return nil
	}, queue.Retries(0), queue.Use(queue.Throttle(limiter, "openai"))))
	q.SetClock(clock.Now)
	q.SetObserver(observerFunc(func(_ context.Context, e queue.JobEvent) { events = append(events, e) }))

	dispatch(t, q, sendInvoice{})

	for range 5 {
		drain(t, q)

		if got := d.released.AvailableAt.Sub(clock.Now()); got != 30*time.Second {
			t.Fatalf("held for %v, want 30s", got)
		}

		clock.Advance(30 * time.Second)
	}

	admit = true

	drain(t, q)

	if runs != 1 || d.Pending() != 0 || len(d.Failed()) != 0 {
		t.Errorf("runs %d pending %d failed %d, want 1, 0 and 0", runs, d.Pending(), len(d.Failed()))
	}

	held := events[1]
	if !errors.Is(held.Err, queue.ErrThrottled) || held.Final {
		t.Errorf("event = %+v, want a non final ErrThrottled", held)
	}
}

type observerFunc func(ctx context.Context, e queue.JobEvent)

func (f observerFunc) ObserveJob(ctx context.Context, e queue.JobEvent) { f(ctx, e) }

// A limiter that never admits cannot keep a job forever.
func TestThrottleStopsHoldingAfterMaxDeferral(t *testing.T) {
	t.Parallel()

	clock := &fakeClock{now: retryStart}
	never := limiterFunc(func(context.Context, string) (ratelimit.Result, error) {
		return ratelimit.Result{}, nil // no wait reported either
	})

	d := &releaseSpy{Memory: queue.NewMemory()}
	d.SetClock(clock.Now)

	q := newQueue(t, d, queue.Handle(func(context.Context, sendInvoice) error { return nil },
		queue.Retries(1), queue.Use(queue.Throttle(never, "k"))))
	q.SetClock(clock.Now)

	dispatch(t, q, sendInvoice{})
	drain(t, q)

	if got := d.released.AvailableAt.Sub(clock.Now()); got != time.Second {
		t.Errorf("held for %v with no RetryAfter, want the 1s floor", got)
	}

	clock.Advance(queue.MaxDeferral)
	drain(t, q) // past the window: uses attempt 1 of 2

	if d.released.Attempts != 1 {
		t.Fatalf("Attempts = %d, want 1", d.released.Attempts)
	}

	clock.Advance(time.Minute)
	drain(t, q)

	if failed := d.Failed(); len(failed) != 1 || !strings.Contains(failed[0].LastError, "job throttled") {
		t.Errorf("failed = %+v, want the throttled job", failed)
	}
}

// A limiter that cannot answer must not let the job through.
func TestThrottleFailsClosed(t *testing.T) {
	t.Parallel()

	broken := limiterFunc(func(context.Context, string) (ratelimit.Result, error) {
		return ratelimit.Result{Allowed: true}, errors.New("redis down")
	})

	d := queue.NewMemory()
	q := newQueue(t, d, queue.Handle(func(context.Context, sendInvoice) error {
		t.Error("handler ran without a limiter answer")

		return nil
	}, queue.Retries(0), queue.Use(queue.Throttle(broken, "k"))))

	dispatch(t, q, sendInvoice{})
	drain(t, q)

	if failed := d.Failed(); len(failed) != 1 || !strings.Contains(failed[0].LastError, "redis down") {
		t.Errorf("failed = %+v, want the limiter error", failed)
	}
}

func TestThrottleOnSyncReturnsTheError(t *testing.T) {
	t.Parallel()

	limiter := ratelimit.NewMemory(1, time.Hour)
	q := newQueue(t, queue.Sync{}, queue.Handle(func(context.Context, sendInvoice) error { return nil },
		queue.Use(queue.Throttle(limiter, "k"))))

	dispatch(t, q, sendInvoice{})

	if err := q.Dispatch(t.Context(), sendInvoice{}); !errors.Is(err, queue.ErrThrottled) {
		t.Errorf("Dispatch() = %v, want ErrThrottled", err)
	}
}

type accountJob struct {
	Account string `json:"account"`
}

func (accountJob) Kind() string { return "account_job" }

func byAccount(_ context.Context, j accountJob) string { return j.Account }

// Many workers, one account: the handler never runs twice at once, and every job ends up running.
func TestWithoutOverlappingExcludesConcurrentWorkers(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var (
			running, overlaps, runs atomic.Int32
			locks                   = cache.New(cache.NewMemory(100), "")
		)

		d := queue.NewMemory()
		q := newQueue(t, d, queue.Handle(func(context.Context, accountJob) error {
			if running.Add(1) > 1 {
				overlaps.Add(1)
			}

			time.Sleep(3 * time.Second)
			running.Add(-1)
			runs.Add(1)

			return nil
		}, queue.Retries(0), queue.Use(queue.WithoutOverlapping(locks, byAccount, time.Second))))

		const jobs = 6

		for range jobs {
			dispatch(t, q, accountJob{Account: "a"})
		}

		ctx, stop := context.WithCancel(t.Context())

		var wg sync.WaitGroup

		wg.Go(func() {
			if err := q.Work(ctx, queue.WorkOptions{Concurrency: 4, Sleep: time.Second}); err != nil {
				t.Error(err)
			}
		})

		time.Sleep(time.Minute)
		stop()
		wg.Wait()

		if runs.Load() != jobs || overlaps.Load() != 0 || len(d.Failed()) != 0 {
			t.Errorf("runs %d overlaps %d failed %d, want %d, 0 and 0",
				runs.Load(), overlaps.Load(), len(d.Failed()), jobs)
		}
	})
}

// The lock is released when the handler panics, and a lock left by a dead worker expires.
func TestWithoutOverlappingReleasesAndExpires(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		locks := cache.New(cache.NewMemory(100), "")
		runs := 0

		d := queue.NewMemory()
		q := newQueue(t, d, queue.Handle(func(context.Context, accountJob) error {
			runs++
			if runs == 1 {
				panic("boom")
			}

			return nil
		}, queue.Retries(0), queue.Use(queue.WithoutOverlapping(locks, byAccount, 0))))

		dispatch(t, q, accountJob{Account: "a"})
		drain(t, q)
		dispatch(t, q, accountJob{Account: "a"})
		drain(t, q)

		if runs != 2 {
			t.Fatalf("runs = %d after a panic, want 2: the lock was not released", runs)
		}

		// A worker that died holds the lock until it expires.
		dead := locks.NewLock("queue:overlap:a", 2*time.Minute)
		if ok, err := dead.TryAcquire(t.Context()); !ok || err != nil {
			t.Fatalf("TryAcquire() = %v, %v", ok, err)
		}

		dispatch(t, q, accountJob{Account: "a"})
		drain(t, q)

		if runs != 2 || d.Pending() != 1 {
			t.Fatalf("runs %d pending %d while the lock is held, want 2 and 1", runs, d.Pending())
		}

		time.Sleep(3 * time.Minute)
		drain(t, q)

		if runs != 3 || d.Pending() != 0 {
			t.Errorf("runs %d pending %d after the lock expired, want 3 and 0", runs, d.Pending())
		}
	})
}

// ttlStore records the TTL of the locks and can refuse them.
type ttlStore struct {
	*cache.Memory

	ttl  time.Duration
	down bool
}

func (s *ttlStore) Add(ctx context.Context, key string, v []byte, ttl time.Duration) (bool, error) {
	if s.down {
		return false, errors.New("store down")
	}

	s.ttl = ttl

	return s.Memory.Add(ctx, key, v, ttl)
}

func TestWithoutOverlappingLockOutlivesTheJobAndFailsClosed(t *testing.T) {
	t.Parallel()

	store := &ttlStore{Memory: cache.NewMemory(10)}
	runs := 0

	d := queue.NewMemory()
	q := newQueue(t, d, queue.Handle(func(context.Context, accountJob) error {
		runs++

		return nil
	}, queue.Retries(0), queue.Timeout(10*time.Minute),
		queue.Use(queue.WithoutOverlapping(cache.New(store, ""), byAccount, 0))))

	dispatch(t, q, accountJob{Account: "a"})
	drain(t, q)

	if store.ttl <= 10*time.Minute || store.ttl > 11*time.Minute {
		t.Errorf("lock ttl = %v, want the job timeout plus a minute", store.ttl)
	}

	store.down = true

	dispatch(t, q, accountJob{Account: "a"})
	drain(t, q)

	if failed := d.Failed(); runs != 1 || len(failed) != 1 || !strings.Contains(failed[0].LastError, "store down") {
		t.Errorf("runs %d failed %+v, want the job refused", runs, failed)
	}
}
