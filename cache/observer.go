package cache

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"time"
)

// Operation is the kind of store call an [Event] reports.
type Operation string

// Operations reported to an [Observer].
const (
	OpGet          Operation = "get"
	OpPut          Operation = "put"
	OpAdd          Operation = "add"
	OpForget       Operation = "forget"
	OpForgetPrefix Operation = "forget_prefix"
	OpFlush        Operation = "flush"
	OpIncrement    Operation = "increment"
)

// Event describes one call to the store for an [Observer]. It carries no
// value.
type Event struct {
	Op Operation
	// Key is the key given to the Cache, without the prefix; the prefix
	// itself for OpForgetPrefix, and "" for OpFlush and for a Forget of
	// several keys. Keys often hold personal data ("user:42", an e-mail
	// address): do not record them by default.
	Key string
	// Hit reports, on OpGet, that the store had a usable entry.
	Hit      bool
	Duration time.Duration
	Err      error
}

// Observer is notified of what a [Cache] asks its store: the typed functions
// and the methods of Cache, not the calls made on [Cache.Store] nor those of
// a [Lock]. It gets the context of the call and runs on its goroutine, so it
// must be fast and safe for concurrent use.
type Observer interface {
	ObserveCache(ctx context.Context, e Event)
}

// SetObserver replaces the cache's observers with obs (nil, or a typed nil
// pointer, removes them).
func (c *Cache) SetObserver(obs Observer) {
	if isNil(obs) {
		c.obs.Store(nil)
		return
	}

	c.obs.Store(&[]Observer{obs})
}

// AddObserver adds obs after the cache's current observers. A nil obs is
// ignored.
func (c *Cache) AddObserver(obs Observer) {
	if isNil(obs) {
		return
	}

	for {
		cur := c.obs.Load()

		var next []Observer
		if cur != nil {
			next = slices.Clone(*cur)
		}

		next = append(next, obs)
		if c.obs.CompareAndSwap(cur, &next) {
			return
		}
	}
}

func isNil(obs Observer) bool {
	if obs == nil {
		return true
	}

	v := reflect.ValueOf(obs)
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.Interface:
		return v.IsNil()
	default:
		return false
	}
}

// timing is what one observed call needs; its zero value, without observers,
// costs neither a clock read nor an allocation.
type timing struct {
	observers []Observer
	start     time.Time
}

func (c *Cache) begin() timing {
	p := c.obs.Load()
	if p == nil {
		return timing{}
	}

	return timing{observers: *p, start: time.Now()}
}

func (c *Cache) end(ctx context.Context, t timing, e Event) {
	if t.observers == nil {
		return
	}

	e.Duration = time.Since(t.start)
	for _, o := range t.observers {
		c.notify(ctx, o, e)
	}
}

// notify reports e to obs. A panicking observer is logged and skipped: it
// must not fail the call, and the observers after it still run.
func (c *Cache) notify(ctx context.Context, obs Observer, e Event) {
	defer func() {
		if p := recover(); p != nil {
			// The key may hold personal data, so it is left out.
			c.logger().ErrorContext(ctx, "cache: observer panicked",
				"observer", fmt.Sprintf("%T", obs), "operation", string(e.Op), "panic", fmt.Sprint(p))
		}
	}()

	obs.ObserveCache(ctx, e)
}

// get, set, add, remove and increment are the store calls of the Cache,
// reported to its observers; key is the caller's, full the stored one.
func (c *Cache) get(ctx context.Context, key, full string) ([]byte, bool, error) {
	t := c.begin()
	b, ok, err := c.store.Get(ctx, full)
	c.end(ctx, t, Event{Op: OpGet, Key: key, Hit: ok && err == nil, Err: err})

	return b, ok, err
}

func (c *Cache) set(ctx context.Context, key, full string, value []byte, ttl time.Duration) error {
	t := c.begin()
	err := c.store.Set(ctx, full, value, ttl)
	c.end(ctx, t, Event{Op: OpPut, Key: key, Err: err})

	return err
}
