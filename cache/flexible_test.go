package cache_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AlexGalhardo/vukem/cache"
)

const (
	fresh = 5 * time.Minute
	stale = 10 * time.Minute
)

// counter returns 1, 2, 3, ... and counts its calls.
type counter struct{ calls atomic.Int64 }

func (c *counter) next(context.Context) (int64, error) { return c.calls.Add(1), nil }

func flexible(t *testing.T, c *cache.Cache, fn func(context.Context) (int64, error)) int64 {
	t.Helper()

	v, err := cache.Flexible(t.Context(), c, "posts:count", fresh, stale, fn)
	if err != nil {
		t.Errorf("Flexible() = %v", err)
	}

	return v
}

func TestFlexibleFreshStaleAndAbsent(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := cache.New(cache.NewMemory(100), "app:")

		var n counter

		if got := flexible(t, c, n.next); got != 1 {
			t.Errorf("absent: got %d, want 1", got)
		}

		time.Sleep(fresh - time.Second)

		if got := flexible(t, c, n.next); got != 1 || n.calls.Load() != 1 {
			t.Errorf("fresh: got %d after %d calls, want 1 after 1", got, n.calls.Load())
		}

		time.Sleep(2 * time.Second)

		if got := flexible(t, c, n.next); got != 1 {
			t.Errorf("stale: got %d, want the old value 1 at once", got)
		}

		synctest.Wait()

		if got := flexible(t, c, n.next); got != 2 || n.calls.Load() != 2 {
			t.Errorf("after the refresh: got %d after %d calls, want 2 after 2", got, n.calls.Load())
		}

		time.Sleep(stale)

		if got := flexible(t, c, n.next); got != 3 {
			t.Errorf("expired: got %d, want 3, computed by the caller", got)
		}
	})
}

func TestFlexibleRefreshesOnceForManyReaders(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		store := cache.NewMemory(100)
		// Two caches on one store stand for two processes.
		caches := []*cache.Cache{cache.New(store, "app:"), cache.New(store, "app:")}

		var n counter

		release := make(chan struct{})
		slow := func(ctx context.Context) (int64, error) {
			v, err := n.next(ctx)
			if v > 1 {
				<-release
			}

			return v, err
		}

		flexible(t, caches[0], slow)
		time.Sleep(fresh)

		var wg sync.WaitGroup

		for i := range 200 {
			wg.Go(func() {
				if got := flexible(t, caches[i%2], slow); got != 1 {
					t.Errorf("stale reader got %d, want 1", got)
				}
			})
		}

		wg.Wait() // no reader waits for the refresh
		synctest.Wait()

		if got := n.calls.Load(); got != 2 {
			t.Errorf("fn ran %d times, want 2: the first value and one refresh", got)
		}

		close(release)
		synctest.Wait()

		if got := flexible(t, caches[1], slow); got != 2 {
			t.Errorf("after the refresh: got %d, want 2", got)
		}
	})
}

func TestFlexibleComputesOnceForManyAbsentReaders(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := cache.New(cache.NewMemory(100), "")

		var n counter

		release := make(chan struct{})
		slow := func(ctx context.Context) (int64, error) {
			<-release
			return n.next(ctx)
		}

		var wg sync.WaitGroup

		for range 100 {
			wg.Go(func() {
				if got := flexible(t, c, slow); got != 1 {
					t.Errorf("got %d, want 1", got)
				}
			})
		}

		synctest.Wait()
		close(release)
		wg.Wait()

		if got := n.calls.Load(); got != 1 {
			t.Errorf("fn ran %d times, want 1", got)
		}
	})
}

func TestFlexibleReaderOfAnExpiredValueJoinsTheRefresh(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := cache.New(cache.NewMemory(100), "")

		var n counter

		release := make(chan struct{})
		slow := func(ctx context.Context) (int64, error) {
			v, err := n.next(ctx)
			if v > 1 {
				<-release
			}

			return v, err
		}

		flexible(t, c, slow)
		time.Sleep(fresh)
		flexible(t, c, slow) // starts the refresh
		time.Sleep(stale - fresh)

		got := make(chan int64)
		go func() { got <- flexible(t, c, slow) }()

		synctest.Wait()
		close(release)

		if v := <-got; v != 2 || n.calls.Load() != 2 {
			t.Errorf("got %d after %d calls, want the refreshed 2 after 2", v, n.calls.Load())
		}

		synctest.Wait()

		// The entry expired while it was computed, so it is still stored.
		if v := flexible(t, c, slow); v != 2 {
			t.Errorf("got %d, want 2 from the cache", v)
		}
	})
}

func TestFlexibleReaderComputesWhenAnotherProcessHoldsTheRefresh(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		store := cache.NewMemory(100)
		a, b := cache.New(store, ""), cache.New(store, "")

		var n counter

		release := make(chan struct{})
		slow := func(ctx context.Context) (int64, error) {
			v, err := n.next(ctx)
			if v == 2 {
				<-release
			}

			return v, err
		}

		flexible(t, a, slow)
		time.Sleep(fresh)
		flexible(t, a, slow) // a refreshes and keeps the lock
		synctest.Wait()

		if got := flexible(t, b, slow); got != 1 {
			t.Errorf("got %d, want the stale 1", got)
		}

		synctest.Wait()

		if got := n.calls.Load(); got != 2 {
			t.Errorf("fn ran %d times, want 2", got)
		}

		close(release)
		synctest.Wait()
	})
}

type ctxKey struct{}

func TestFlexibleRefreshContext(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := cache.New(cache.NewMemory(100), "")

		var first atomic.Bool

		first.Store(true)

		fn := func(ctx context.Context) (string, error) {
			if first.Swap(false) {
				return "v", nil
			}

			if got := ctx.Value(ctxKey{}); got != "req-1" {
				t.Errorf("Value = %v, want req-1: the refresh keeps the values", got)
			}

			time.Sleep(time.Second)

			if err := ctx.Err(); err != nil {
				t.Errorf("Err() = %v: the refresh must not follow the request", err)
			}

			if d, ok := ctx.Deadline(); !ok || time.Until(d) > time.Minute {
				t.Errorf("Deadline() = %v, %v, want within RefreshTimeout", d, ok)
			}

			return "v2", nil
		}

		ctx, cancel := context.WithCancel(context.WithValue(t.Context(), ctxKey{}, "req-1"))

		for range 2 {
			if _, err := cache.Flexible(ctx, c, "k", 0, stale, fn, cache.RefreshTimeout(time.Minute)); err != nil {
				t.Fatal(err)
			}
		}

		cancel() // the response was sent
		time.Sleep(2 * time.Second)
		synctest.Wait()
	})
}

func TestFlexibleKeepsTheStaleValueWhenTheRefreshFails(t *testing.T) {
	t.Parallel()

	for name, fail := range map[string]func() (int64, error){
		"error":   func() (int64, error) { return 0, errors.New("database is down") },
		"panic":   func() (int64, error) { panic("database is down") },
		"timeout": nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				c := cache.New(cache.NewMemory(100), "")

				var logs bytes.Buffer

				c.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))

				var calls atomic.Int64

				fn := func(ctx context.Context) (int64, error) {
					switch n := calls.Add(1); {
					case n == 1:
						return 1, nil
					case fail == nil:
						<-ctx.Done()
						return 0, ctx.Err()
					default:
						return fail()
					}
				}

				flexible(t, c, fn)
				time.Sleep(fresh)

				for i := range 2 {
					if got := flexible(t, c, fn); got != 1 {
						t.Errorf("read %d: got %d, want the stale 1", i, got)
					}

					time.Sleep(cache.DefaultRefreshTimeout)
					synctest.Wait()
				}

				if got := calls.Load(); got != 3 {
					t.Errorf("fn ran %d times, want 3: every stale read retries", got)
				}

				if !strings.Contains(logs.String(), "posts:count") || !strings.Contains(logs.String(), "level=ERROR") {
					t.Errorf("the failure was not logged with the key:\n%s", logs.String())
				}
			})
		})
	}
}

func TestFlexibleForgetIsNotUndoneByARefresh(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := cache.New(cache.NewMemory(100), "")

		var calls atomic.Int64

		release := make(chan struct{})
		fn := func(context.Context) (int64, error) {
			n := calls.Add(1)
			if n == 2 {
				<-release
			}

			return n, nil
		}

		flexible(t, c, fn)
		time.Sleep(fresh)
		flexible(t, c, fn) // refresh reads the old data
		synctest.Wait()

		if err := c.Forget(t.Context(), "posts:count"); err != nil {
			t.Fatal(err)
		}

		close(release)
		synctest.Wait()

		if got := flexible(t, c, fn); got != 3 {
			t.Errorf("got %d, want 3: the value computed before Forget must not come back", got)
		}
	})
}

func TestFlexibleKeySpaceAndInvalidation(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c := cache.New(cache.NewMemory(100), "app:")

	var n counter

	if _, err := cache.Remember(ctx, c, "posts:count", time.Hour, func(context.Context) (string, error) {
		return "remembered", nil
	}); err != nil {
		t.Fatal(err)
	}

	if got := flexible(t, c, n.next); got != 1 {
		t.Errorf("got %d, want 1: what Remember wrote is another entry", got)
	}

	if got, _, err := cache.Get[string](ctx, c, "posts:count"); err != nil || got != "remembered" {
		t.Errorf("Get() = %q, %v, want what Remember wrote", got, err)
	}

	if err := c.Forget(ctx, "posts:count"); err != nil {
		t.Fatal(err)
	}

	if got := flexible(t, c, n.next); got != 2 {
		t.Errorf("after Forget: got %d, want 2", got)
	}

	if err := c.ForgetPrefix(ctx, "posts:"); err != nil {
		t.Fatal(err)
	}

	if got := flexible(t, c, n.next); got != 3 {
		t.Errorf("after ForgetPrefix: got %d, want 3", got)
	}
}

func TestFlexibleRejectsBadDurations(t *testing.T) {
	t.Parallel()

	c := cache.New(cache.NewMemory(10), "")
	fn := func(context.Context) (int, error) {
		t.Error("fn was called")
		return 0, nil
	}

	for name, d := range map[string]struct{ fresh, stale time.Duration }{
		"fresh after stale": {time.Hour, time.Minute},
		"negative fresh":    {-1, time.Minute},
		"no expiry":         {0, 0},
		"negative stale":    {0, -time.Second},
	} {
		if _, err := cache.Flexible(t.Context(), c, "k", d.fresh, d.stale, fn); err == nil {
			t.Errorf("%s: Flexible(%v, %v) = nil error, want one", name, d.fresh, d.stale)
		}
	}

	if _, err := cache.Flexible(t.Context(), c, "k", 0, time.Minute, fn, cache.RefreshTimeout(0)); err == nil {
		t.Error("RefreshTimeout(0): want an error")
	}
}

type brokenStore struct{ cache.Store }

func (brokenStore) Get(context.Context, string) ([]byte, bool, error) {
	return nil, false, errors.New("connection refused")
}

func TestFlexibleComputesWhenTheStoreOrTheEntryIsBroken(t *testing.T) {
	t.Parallel()

	var n counter

	if got := flexible(t, cache.New(brokenStore{cache.NewMemory(10)}, ""), n.next); got != 1 {
		t.Errorf("broken store: got %d, want 1", got)
	}

	store := cache.NewMemory(10)
	c := cache.New(store, "")
	flexible(t, c, n.next)

	// Another type under the same key, as after a deploy that changed it.
	got, err := cache.Flexible(t.Context(), c, "posts:count", fresh, stale, func(context.Context) (string, error) {
		return "new shape", nil
	})
	if err != nil || got != "new shape" {
		t.Errorf("Flexible() = %q, %v, want a recomputed value", got, err)
	}
}

func TestFlexibleErrorIsNotCached(t *testing.T) {
	t.Parallel()

	c := cache.New(cache.NewMemory(10), "")
	boom := errors.New("boom")

	_, err := cache.Flexible(t.Context(), c, "k", fresh, stale, func(context.Context) (int, error) { return 0, boom })
	if !errors.Is(err, boom) {
		t.Errorf("Flexible() = %v, want %v", err, boom)
	}

	got, err := cache.Flexible(t.Context(), c, "k", fresh, stale, func(context.Context) (int, error) { return 7, nil })
	if err != nil || got != 7 {
		t.Errorf("Flexible() = %d, %v, want 7", got, err)
	}
}

func TestShutdownWaitsForTheRefresh(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := cache.New(cache.NewMemory(10), "")

		var n counter

		slow := func(ctx context.Context) (int64, error) {
			time.Sleep(3 * time.Second)
			return n.next(ctx)
		}

		flexible(t, c, slow)
		time.Sleep(fresh)
		flexible(t, c, slow)

		start := time.Now()

		if err := c.Shutdown(t.Context()); err != nil {
			t.Errorf("Shutdown() = %v", err)
		}

		if waited := time.Since(start); waited != 3*time.Second || n.calls.Load() != 2 {
			t.Errorf("Shutdown returned after %v with %d calls, want after the refresh", waited, n.calls.Load())
		}

		// Afterwards the stale value is served and nothing new starts.
		time.Sleep(fresh)

		if got := flexible(t, c, slow); got != 2 {
			t.Errorf("got %d, want the stale 2", got)
		}

		synctest.Wait()

		if got := n.calls.Load(); got != 2 {
			t.Errorf("fn ran %d times after Shutdown, want 2", got)
		}
	})
}

func TestShutdownCancelsARefreshThatOutlivesTheLimit(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := cache.New(cache.NewMemory(10), "")
		c.SetLogger(slog.New(slog.DiscardHandler))

		var (
			calls     atomic.Int64
			cancelled atomic.Bool
		)

		fn := func(ctx context.Context) (int64, error) {
			if calls.Add(1) == 1 {
				return 1, nil
			}

			<-ctx.Done()
			cancelled.Store(errors.Is(ctx.Err(), context.Canceled))

			return 0, ctx.Err()
		}

		flexible(t, c, fn)
		time.Sleep(fresh)
		flexible(t, c, fn)

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		if err := c.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Shutdown() = %v, want context.DeadlineExceeded", err)
		}

		synctest.Wait()

		if !cancelled.Load() {
			t.Error("the refresh was not cancelled")
		}
	})
}
