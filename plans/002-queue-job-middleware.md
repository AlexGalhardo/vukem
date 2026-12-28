# 002: Queue: job middleware

- **Status:** todo
- **Track:** Queue
- **Effort:** S
- **Depends on:** 001
- **Rules:** [README](README.md)

## Problem

Rate limits, overlap locks and similar rules are written by hand around each handler.

## Today

`queue.Handle` takes options (`Retries`, `Backoff`, `Timeout`, `WithProgress`); wrapping the function by hand is the only seam.

## Design

```go
queue.Handle(h.Transcribe, queue.Use(
	queue.Throttle(limiter, "openai"),
	queue.WithoutOverlapping(locks, key),
))
```

- `type Middleware func(ctx context.Context, next func(context.Context) error) error`, a handler option, never a dispatch option.
- The first in the list is the outermost. The timeout covers the middleware; panics stay recovered.
- A throttled or overlapping job is released through `RetryAfter`. Decide, and document, whether that consumes an attempt: a job that only waited must not end in the failed jobs.
- `queue` must not import a package that imports it: check `ratelimit` and `cache` first, and take a small interface if needed.

## Acceptance

- Order, short-circuit, error and panic are tested.
- An overlap lock is released after a panic and expires after a crash.
