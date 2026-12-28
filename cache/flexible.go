package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"
)

// DefaultRefreshTimeout bounds a background refresh of [Flexible].
const DefaultRefreshTimeout = 30 * time.Second

// flexibleSuffix keeps the entries of Flexible, which carry their age,
// apart from those of Put and Remember. A suffix, so ForgetPrefix reaches
// them too.
const flexibleSuffix = ":~flexible"

// errRefreshSkipped ends a refresh that computed nothing: the readers
// waiting for it compute the value themselves.
var errRefreshSkipped = errors.New("cache: refresh skipped")

// FlexibleOption configures [Flexible].
type FlexibleOption func(*flexibleConfig)

type flexibleConfig struct{ refreshTimeout time.Duration }

// RefreshTimeout bounds the background refresh of one [Flexible] call
// instead of [DefaultRefreshTimeout]. d must be positive.
func RefreshTimeout(d time.Duration) FlexibleOption {
	return func(c *flexibleConfig) { c.refreshTimeout = d }
}

// aged is the stored form of a Flexible entry: the value and when it was
// computed, in Unix milliseconds.
type aged struct {
	At    int64           `json:"t"`
	Value json.RawMessage `json:"v"`
}

func (a aged) age() time.Duration { return time.Since(time.UnixMilli(a.At)) }

// flexible is one key of Flexible.
type flexible[T any] struct {
	c            *Cache
	name         string // the caller's key, for logs
	key          string // the store key
	flight       string
	fresh, stale time.Duration
	timeout      time.Duration
	fn           func(ctx context.Context) (T, error)
}

// Flexible is [Remember] with stale-while-revalidate. A value younger than
// fresh is returned as it is. An older one, up to stale, is returned at once
// and computed again in the background, by one caller. After stale, or the
// first time, the caller computes it and waits, sharing one computation per
// process as Remember does.
//
//	n, err := cache.Flexible(ctx, c, "posts:count", 5*time.Minute, 10*time.Minute, countPosts)
//
// The refresh gets the values of ctx without its cancellation, bounded by
// [RefreshTimeout], so fn must be safe to run after the request ended. A
// refresh that fails is logged and the old value stays until stale. Across
// servers a short lock in the store keeps it to one refresh.
//
// The entries have their own key space: [Get] does not read them.
// [Cache.Forget] and [Cache.ForgetPrefix] delete them, and [Cache.Shutdown]
// waits for the refreshes. stale must be positive and fresh between 0 and
// stale.
func Flexible[T any](ctx context.Context, c *Cache, key string, fresh, stale time.Duration,
	fn func(ctx context.Context) (T, error), opts ...FlexibleOption,
) (T, error) {
	var zero T

	cfg := flexibleConfig{refreshTimeout: DefaultRefreshTimeout}
	for _, opt := range opts {
		opt(&cfg)
	}

	if fresh < 0 || stale <= 0 || fresh > stale {
		return zero, fmt.Errorf("cache: Flexible(%q) needs 0 <= fresh <= stale and stale > 0, got %s and %s",
			key, fresh, stale)
	}

	if cfg.refreshTimeout <= 0 {
		return zero, fmt.Errorf("cache: Flexible(%q) needs a positive refresh timeout", key)
	}

	f := flexible[T]{
		c: c, name: key, key: c.key(key + flexibleSuffix), flight: "\x00flexible:" + key,
		fresh: fresh, stale: stale, timeout: cfg.refreshTimeout, fn: fn,
	}

	return f.get(ctx)
}

func (f flexible[T]) get(ctx context.Context) (T, error) {
	// A store that fails to answer is a miss, as in Remember.
	if e, ok, err := f.lookup(ctx); err == nil && ok {
		var v T

		if json.Unmarshal(e.Value, &v) == nil {
			if e.age() >= f.fresh {
				f.c.refresh(ctx, f.name, f.flight, f.timeout, f.refresh)
			}

			return v, nil
		}
	}

	return share(ctx, f.c, f.flight,
		func() (T, error) { return f.get(ctx) },
		func() (T, []byte, error) { return f.compute(ctx) })
}

// lookup is read for a caller, reported to the observers; the reads a refresh
// makes to coordinate are not, so they do not count as hits.
func (f flexible[T]) lookup(ctx context.Context) (aged, bool, error) {
	t := f.c.begin()
	e, ok, err := f.read(ctx)
	f.c.end(ctx, t, Event{Op: OpGet, Key: f.name, Hit: ok, Err: err})

	return e, ok, err
}

func parseAged(b []byte) (aged, bool) {
	var e aged
	if json.Unmarshal(b, &e) != nil || e.Value == nil {
		return aged{}, false
	}

	return e, true
}

// read returns the stored entry; a value that is not one is a miss.
func (f flexible[T]) read(ctx context.Context) (aged, bool, error) {
	b, ok, err := f.c.store.Get(ctx, f.key)
	if err != nil || !ok {
		return aged{}, false, err
	}

	e, valid := parseAged(b)

	return e, valid, nil
}

func (f flexible[T]) write(ctx context.Context, value []byte) error {
	b, err := json.Marshal(aged{At: time.Now().UnixMilli(), Value: value})
	if err != nil {
		return err
	}

	return f.c.set(ctx, f.name, f.key, b, f.stale)
}

// compute is the work of a caller that has no value to return: it returns
// the value, its encoding for the callers waiting on it and the error.
func (f flexible[T]) compute(ctx context.Context) (T, []byte, error) {
	v, err := f.fn(ctx)
	if err != nil {
		return v, nil, err
	}

	b, err := json.Marshal(v)
	if err != nil {
		return v, nil, err
	}

	return v, b, f.write(ctx, b) // the value is still good if the store fails
}

// refresh is the work of the background: under the lock that keeps other
// servers out, it returns the encoding of the newest value.
func (f flexible[T]) refresh(ctx context.Context) ([]byte, error) {
	lock := f.c.NewLock("flexible:"+f.name, f.timeout)

	ok, err := lock.TryAcquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("lock: %w", err)
	}

	if !ok {
		return nil, errRefreshSkipped
	}

	defer func() { _ = lock.Release(context.WithoutCancel(ctx)) }()

	// Read again: another server may have refreshed it before the lock was
	// free.
	old, found, err := f.read(ctx)

	switch {
	case err != nil:
		return nil, err
	case !found:
		return nil, errRefreshSkipped
	case old.age() < f.fresh:
		return old.Value, nil
	}

	v, err := f.fn(ctx)
	if err != nil {
		return nil, err
	}

	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}

	// An entry that disappeared before it could expire was forgotten, and
	// one that changed was rewritten: writing would bring old data back.
	cur, found, err := f.read(ctx)
	if err != nil {
		return b, err
	}

	if (found && cur.At != old.At) || (!found && old.age() < f.stale) {
		return b, nil
	}

	return b, f.write(ctx, b)
}

// refresh runs work in the background unless a computation for flight is
// already running in this process or the cache is shutting down.
func (c *Cache) refresh(ctx context.Context, name, flight string, timeout time.Duration,
	work func(ctx context.Context) ([]byte, error),
) {
	c.mu.Lock()

	if _, running := c.flight[flight]; running || c.closed {
		c.mu.Unlock()
		return
	}

	cl := &call{done: make(chan struct{})}
	c.flight[flight] = cl

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	c.cancels[cl] = cancel
	// Added under the lock Shutdown takes to set closed.
	c.refreshes.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.refreshes.Done()
		defer cancel()

		defer func() {
			if r := recover(); r != nil {
				cl.val, cl.err = nil, errRememberPanicked
				c.logger().ErrorContext(ctx, "cache: refresh panicked",
					"key", name, "panic", r, "stack", string(debug.Stack()))
			}

			c.mu.Lock()
			delete(c.flight, flight)
			delete(c.cancels, cl)
			c.mu.Unlock()
			close(cl.done)
		}()

		cl.val, cl.err = work(ctx)
		if cl.err != nil && !errors.Is(cl.err, errRefreshSkipped) {
			c.logger().ErrorContext(ctx, "cache: refresh failed, keeping the stale value", "key", name, "err", cl.err)
		}
	}()
}

// SetLogger sets where background failures are logged (default
// [slog.Default]; app.Cache sets the app logger). Call it before the cache
// is used.
func (c *Cache) SetLogger(l *slog.Logger) { c.log = l }

func (c *Cache) logger() *slog.Logger {
	if c.log != nil {
		return c.log
	}

	return slog.Default()
}

// Shutdown waits for the background refreshes of [Flexible] and starts no
// new one; stale values are still served. When ctx ends first, it cancels
// their contexts and returns an error without waiting further. app.Shutdown
// calls it for app.Cache.
func (c *Cache) Shutdown(ctx context.Context) error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()

	done := make(chan struct{})

	go func() {
		c.refreshes.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
	}

	c.mu.Lock()
	for _, cancel := range c.cancels {
		cancel()
	}
	c.mu.Unlock()

	return fmt.Errorf("cache: background refreshes still running: %w", ctx.Err())
}
