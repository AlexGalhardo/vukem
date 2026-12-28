// Package cache stores values with a TTL behind a Store (memory, database;
// Redis in drivers/redis). Values are JSON-encoded, so typed reads use the
// generic functions:
//
//	user, err := cache.Remember(ctx, app.Cache, "user:42", time.Hour, func(ctx context.Context) (User, error) {
//		return orm.QueryOf[User](db).Find(ctx, 42)
//	})
//
// [Cache] wraps a [Store] with a key prefix and adds Put, Forget,
// Increment and distributed locks ([Cache.NewLock]); [Get], [Pull], [Add],
// [Remember] and [Flexible] (stale while revalidate) encode and decode typed
// values. Apps get one from app.Cache(),
// configured by CACHE_STORE. An [Observer] ([Cache.AddObserver]) is told of
// every operation, for tracing and metrics.
//
// See https://github.com/AlexGalhardo/vukem/blob/main/docs/subsystems.md#cache.
package cache

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// Store is a cache backend. Keys arrive already prefixed.
type Store interface {
	Get(ctx context.Context, key string) ([]byte, bool, error)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	// Add sets key only when it is absent (or expired) and reports whether
	// it did; locks rely on it being atomic.
	Add(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error)
	Delete(ctx context.Context, keys ...string) error
	// DeleteIf deletes key only when it holds value (lock release).
	DeleteIf(ctx context.Context, key string, value []byte) (bool, error)
	// Increment adds delta to an integer value (missing keys start at 0
	// with ttl) and returns the new value.
	Increment(ctx context.Context, key string, delta int64, ttl time.Duration) (int64, error)
	Flush(ctx context.Context) error
}

// PrefixDeleter is implemented by a Store that can delete every key
// starting with a prefix ([Memory], [Database] and the Redis store do).
// Keys arrive already prefixed, as for the other Store methods.
type PrefixDeleter interface {
	DeletePrefix(ctx context.Context, prefix string) error
}

// ErrPrefixUnsupported is returned by [Cache.ForgetPrefix] when the store
// cannot delete by prefix.
var ErrPrefixUnsupported = errors.New("cache: the store cannot delete by prefix")

// Cache is a Store with a key prefix, JSON encoding and stampede
// protection.
type Cache struct {
	store  Store
	prefix string

	mu     sync.Mutex
	flight map[string]*call
	// The background refreshes of Flexible, for Shutdown.
	cancels   map[*call]context.CancelFunc
	refreshes sync.WaitGroup
	closed    bool
	log       *slog.Logger

	obs atomic.Pointer[[]Observer]
}

// New returns a Cache; prefix namespaces keys ("app:").
func New(store Store, prefix string) *Cache {
	return &Cache{
		store: store, prefix: prefix,
		flight: map[string]*call{}, cancels: map[*call]context.CancelFunc{},
	}
}

// Store returns the backend. It is unprefixed and unencoded: keys must be
// passed already prefixed and values are raw bytes, not JSON.
func (c *Cache) Store() Store { return c.store }

func (c *Cache) key(k string) string { return c.prefix + k }

// Get reads key into T; ok is false when the key is missing or expired.
func Get[T any](ctx context.Context, c *Cache, key string) (v T, ok bool, err error) {
	b, ok, err := c.get(ctx, key, c.key(key))
	if err != nil || !ok {
		return v, false, err
	}

	// Decoded apart from v, whose address would otherwise escape and cost a
	// miss an allocation.
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		return out, false, fmt.Errorf("cache: decode %s: %w", key, err)
	}

	return out, true, nil
}

// Add stores v under key for ttl only when key is absent (or expired) and
// reports whether it did. It is an atomic claim: of many concurrent callers
// exactly one gets true, even across servers on a shared store. Use it for
// one-time codes and "first request wins" guards; use [Cache.NewLock] only
// when the holder must be identified and release the claim early.
func Add[T any](ctx context.Context, c *Cache, key string, v T, ttl time.Duration) (bool, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return false, fmt.Errorf("cache: encode %s: %w", key, err)
	}

	t := c.begin()
	added, err := c.store.Add(ctx, c.key(key), b, ttl)
	c.end(ctx, t, Event{Op: OpAdd, Key: key, Err: err})

	return added, err
}

// Pull reads key like [Get], then deletes it. It is not an atomic claim:
// two concurrent callers can both read the value before either deletes it.
// To make sure only one caller acts on a value, claim it with [Add].
func Pull[T any](ctx context.Context, c *Cache, key string) (v T, ok bool, err error) {
	v, ok, err = Get[T](ctx, c, key)
	if err != nil || !ok {
		return v, false, err
	}

	if err := c.Forget(ctx, key); err != nil {
		return v, false, err
	}

	return v, true, nil
}

// Put stores v under key for ttl (0 = no expiry).
func (c *Cache) Put(ctx context.Context, key string, v any, ttl time.Duration) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("cache: encode %s: %w", key, err)
	}

	return c.set(ctx, key, c.key(key), b, ttl)
}

// Forget deletes keys, with what [Flexible] stored under them.
func (c *Cache) Forget(ctx context.Context, keys ...string) error {
	full := make([]string, 0, 2*len(keys))
	for _, k := range keys {
		full = append(full, c.key(k), c.key(k+flexibleSuffix))
	}

	var only string
	if len(keys) == 1 {
		only = keys[0]
	}

	t := c.begin()
	err := c.store.Delete(ctx, full...)
	c.end(ctx, t, Event{Op: OpForget, Key: only, Err: err})

	return err
}

// ForgetPrefix deletes every key that starts with prefix, such as
// "home:highlights:" for one entry per locale and variant, so a new variant
// never stays stale. An empty prefix is an error (use Flush to clear the
// store). It returns [ErrPrefixUnsupported] when the store has no prefix
// delete. The prefix is literal text: no wildcards.
func (c *Cache) ForgetPrefix(ctx context.Context, prefix string) error {
	if prefix == "" {
		return errors.New("cache: ForgetPrefix needs a non-empty prefix; use Flush to clear everything")
	}

	pd, ok := c.store.(PrefixDeleter)
	if !ok {
		return ErrPrefixUnsupported
	}

	t := c.begin()
	err := pd.DeletePrefix(ctx, c.key(prefix))
	c.end(ctx, t, Event{Op: OpForgetPrefix, Key: prefix, Err: err})

	return err
}

// Flush deletes everything in the store.
func (c *Cache) Flush(ctx context.Context) error {
	t := c.begin()
	err := c.store.Flush(ctx)
	c.end(ctx, t, Event{Op: OpFlush, Err: err})

	return err
}

// Increment adds delta to the integer at key (counters, rate limits).
func (c *Cache) Increment(ctx context.Context, key string, delta int64, ttl time.Duration) (int64, error) {
	t := c.begin()
	n, err := c.store.Increment(ctx, c.key(key), delta, ttl)
	c.end(ctx, t, Event{Op: OpIncrement, Key: key, Err: err})

	return n, err
}

var errRememberPanicked = errors.New("cache: Remember callback panicked")

type call struct {
	done chan struct{}
	val  []byte
	err  error
}

// Remember returns the cached value or computes it with fn and stores it
// for ttl. Concurrent misses for the same key in this process run fn once
// (singleflight), so an expired hot key does not stampede the database.
func Remember[T any](ctx context.Context, c *Cache, key string, ttl time.Duration,
	fn func(ctx context.Context) (T, error),
) (T, error) {
	if v, ok, err := Get[T](ctx, c, key); err == nil && ok {
		return v, nil
	}

	return share(ctx, c, key,
		func() (T, error) { return Remember(ctx, c, key, ttl, fn) },
		func() (T, []byte, error) {
			v, err := fn(ctx)
			if err != nil {
				return v, nil, err
			}

			b, err := json.Marshal(v)
			if err != nil {
				return v, nil, err
			}

			// The value is still good: the cache failure is only the leader's.
			return v, b, c.set(ctx, key, c.key(key), b, ttl)
		})
}

// share runs lead once for the concurrent callers of flight in this process.
// lead returns the value, its encoding for the callers that wait and the
// error; they get the error only when there is no encoding. again starts a
// waiter over when what it waited for computed nothing it can use.
func share[T any](ctx context.Context, c *Cache, flight string,
	again func() (T, error), lead func() (T, []byte, error),
) (T, error) {
	c.mu.Lock()

	if cl, ok := c.flight[flight]; ok {
		c.mu.Unlock()

		var zero T

		select {
		case <-cl.done:
		case <-ctx.Done():
			return zero, ctx.Err()
		}

		if cl.val == nil {
			// The leader's context ended, not ours, or a refresh was left
			// to another server: compute it ourselves.
			if ctx.Err() == nil && (errors.Is(cl.err, context.Canceled) ||
				errors.Is(cl.err, context.DeadlineExceeded) || errors.Is(cl.err, errRefreshSkipped)) {
				return again()
			}

			return zero, cl.err
		}

		var v T

		err := json.Unmarshal(cl.val, &v)

		return v, err
	}

	cl := &call{done: make(chan struct{})}
	c.flight[flight] = cl
	c.mu.Unlock()

	defer func() {
		r := recover()
		if r != nil {
			cl.err = errRememberPanicked
		}

		c.mu.Lock()
		delete(c.flight, flight)
		c.mu.Unlock()
		close(cl.done)

		if r != nil {
			panic(r)
		}
	}()

	v, val, err := lead()
	cl.val, cl.err = val, err

	return v, err
}

// ErrNotAcquired is returned by Lock.Block when the wait expired.
var ErrNotAcquired = errors.New("cache: lock not acquired")

// Lock is a distributed (store-wide) mutual exclusion lock.
type Lock struct {
	c     *Cache
	key   string
	owner []byte
	ttl   time.Duration
}

// NewLock prepares a lock on name that expires after ttl if never released.
// The lock is only as strong as the store: a [Memory] store keeps a held
// lock out of its LRU eviction and, once held locks fill half of its
// entries, refuses new locks (TryAcquire reports false) rather than evict
// one; it is per process, so servers that must exclude each other need a
// shared store (Database, Redis). Do not derive lock names from untrusted
// input: on Memory, a flood of names fills the lock budget and new locks
// fail until held ones expire, so give every lock a TTL. A
// wrapper around Memory hides it from the lock, which then uses Add and
// can be evicted like any entry.
func (c *Cache) NewLock(name string, ttl time.Duration) *Lock {
	return &Lock{c: c, key: c.key("lock:" + name), owner: []byte(rand.Text()), ttl: ttl}
}

// TryAcquire takes the lock if it is free.
func (l *Lock) TryAcquire(ctx context.Context) (bool, error) {
	if m, ok := l.c.store.(*Memory); ok {
		return m.addLock(l.key, l.owner, l.ttl), nil
	}

	return l.c.store.Add(ctx, l.key, l.owner, l.ttl)
}

// Block waits up to wait for the lock, polling every interval.
func (l *Lock) Block(ctx context.Context, wait, interval time.Duration) error {
	deadline := time.Now().Add(wait)

	for {
		ok, err := l.TryAcquire(ctx)
		if err != nil || ok {
			return err
		}

		if time.Now().After(deadline) {
			return ErrNotAcquired
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// Release frees the lock if this Lock still owns it.
func (l *Lock) Release(ctx context.Context) error {
	_, err := l.c.store.DeleteIf(ctx, l.key, l.owner)
	return err
}
