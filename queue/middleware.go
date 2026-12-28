package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/AlexGalhardo/vukem/cache"
	"github.com/AlexGalhardo/vukem/ratelimit"
)

// Middleware wraps one attempt of a job. It calls next to run the rest of the job and returns its error; a
// middleware that returns without calling next skips the handler, and a nil error then removes the job as done.
type Middleware func(ctx context.Context, next func(context.Context) error) error

// Use adds middleware to a handler, the first one outermost. It is a handler option (pass it to [Handle] or
// [HandleKind]): a function is not stored with the job, so on Dispatch it is ignored. The job timeout covers the
// middleware, and a panic in it is recovered like a panic in the handler.
//
//	queue.Handle(h.Transcribe, queue.Use(
//		queue.WithoutOverlapping(app.Cache, func(_ context.Context, j Transcribe) string { return j.FileID }, 0),
//		queue.Throttle(limiter, "openai"),
//	))
func Use(mw ...Middleware) Option {
	return func(o *options) { o.middleware = append(o.middleware[:len(o.middleware):len(o.middleware)], mw...) }
}

// MaxDeferral is how long [Throttle] and [WithoutOverlapping] can hold a job back without using its attempts,
// counted from the first time they did. After it each new hold uses an attempt, so a limiter that never admits, or
// a lock that is never released, cannot keep a job forever.
const MaxDeferral = 24 * time.Hour

// ErrThrottled is part of the error of an attempt that [Throttle] held back.
var ErrThrottled = errors.New("queue: job throttled")

// ErrOverlapping is part of the error of an attempt that [WithoutOverlapping] held back.
var ErrOverlapping = errors.New("queue: another job holds the lock")

// minDeferral keeps a limiter that reports no wait from turning a held job into a busy loop.
const minDeferral = time.Second

// defaultOverlapWait is how long a job waits for the lock of another one before it looks again.
const defaultOverlapWait = 10 * time.Second

// attemptState is what the middleware of one attempt report back to the worker.
type attemptState struct {
	// message is the job as the handler sees it.
	message Message
	// refused is set by a built-in middleware that held the job back.
	refused bool
	// ran is set when the handler is called.
	ran bool
	// failure is the step a Catch job answers for.
	failure *Failure
	// batchID is the id of the batch a member or callback job belongs to.
	batchID string
	log     *slog.Logger
}

// held reports whether the job was held back without its handler running.
func (s *attemptState) held() bool { return s.refused && !s.ran }

type stateKey struct{}

func stateFrom(ctx context.Context) (*attemptState, bool) {
	s, ok := ctx.Value(stateKey{}).(*attemptState)
	return s, ok
}

// MessageFrom returns the job of the running attempt, for a [Middleware] or a handler that needs its id, kind, queue
// or payload. It returns a copy, and false outside a queue handler.
func MessageFrom(ctx context.Context) (Message, bool) {
	s, ok := stateFrom(ctx)
	if !ok {
		return Message{}, false
	}

	m := s.message
	m.Payload = append(json.RawMessage(nil), m.Payload...)

	return m, true
}

// hold is the error of a built-in middleware that puts the job back without running it.
func hold(ctx context.Context, wait time.Duration, cause error) error {
	if s, ok := stateFrom(ctx); ok {
		s.refused = true
	}

	return RetryAfter(max(wait, minDeferral), cause)
}

// Throttle runs the job only when l admits key, so every worker sharing the limiter stays under one rate (a
// provider's limit). A job over the limit goes back to the queue until the limiter says it may pass, with
// [ErrThrottled]; because its handler did not run, it uses no attempt for up to [MaxDeferral]. A limiter that fails
// is an error of the attempt, which is retried: the job never runs unchecked. With an Inline driver (Sync) the
// error reaches the Dispatch caller. The key is one budget for every tenant, as a provider's limit is.
func Throttle(l ratelimit.Limiter, key string) Middleware {
	return func(ctx context.Context, next func(context.Context) error) error {
		res, err := l.Allow(ctx, key)
		if err != nil {
			return fmt.Errorf("queue: throttle %q: %w", key, err)
		}

		if !res.Allowed {
			return hold(ctx, res.RetryAfter, fmt.Errorf("%w: %s", ErrThrottled, key))
		}

		return next(ctx)
	}
}

// WithoutOverlapping runs one job at a time for each value key returns, across every worker that shares c. A job
// that finds the lock taken goes back to the queue for wait (10s when 0) with [ErrOverlapping]; like [Throttle] it
// uses no attempt for up to [MaxDeferral].
//
// The lock is released when the job returns or panics. It expires one minute after the job's timeout, so a worker
// that dies does not keep it; a handler that ignores ctx and runs past that loses the exclusion. The lock is as
// strong as the store of c: with the memory store it covers one process, so workers in several processes need the
// database or Redis store.
//
// The key is used as it is, for every handler and every tenant using c, because what it protects is often shared
// (one external account). To lock per tenant, put the tenant in the key: ctx carries the propagated values.
func WithoutOverlapping[J any](c *cache.Cache, key func(ctx context.Context, j J) string,
	wait time.Duration,
) Middleware {
	if wait <= 0 {
		wait = defaultOverlapWait
	}

	return func(ctx context.Context, next func(context.Context) error) error {
		s, ok := stateFrom(ctx)
		if !ok {
			return errors.New("queue: WithoutOverlapping runs only inside a queue handler")
		}

		var j J
		if err := json.Unmarshal(s.message.Payload, &j); err != nil {
			return fmt.Errorf("decode %s payload: %w", s.message.Kind, err)
		}

		name := key(ctx, j)

		ttl := time.Hour
		if deadline, ok := ctx.Deadline(); ok {
			ttl = time.Until(deadline) + time.Minute
		}

		lock := c.NewLock("queue:overlap:"+name, ttl)

		got, err := lock.TryAcquire(ctx)
		if err != nil {
			return fmt.Errorf("queue: lock %q: %w", name, err)
		}

		if !got {
			return hold(ctx, wait, fmt.Errorf("%w: %s", ErrOverlapping, name))
		}

		defer func() {
			// The job's context may be cancelled by now.
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
			defer cancel()

			if err := lock.Release(rctx); err != nil {
				s.log.WarnContext(ctx, "queue: release the overlap lock; it expires on its own",
					"job", s.message.Kind, "id", s.message.ID, "err", err)
			}
		}()

		return next(ctx)
	}
}

// deferredPrefix marks LastError of a held job; the time of the first hold lives there, so every driver keeps it
// without a schema change.
const deferredPrefix = "queue: held since "

// heldSince returns when the job was first held back, from lastError, or fallback.
func heldSince(lastError string, fallback time.Time) time.Time {
	rest, ok := strings.CutPrefix(lastError, deferredPrefix)
	if !ok {
		return fallback
	}

	stamp, _, _ := strings.Cut(rest, ": ")

	t, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return fallback
	}

	return t
}
