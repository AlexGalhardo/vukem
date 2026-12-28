# 002: Queue: job middleware

- **Status:** done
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

## Result

- A throttled or overlapping job does **not** consume an attempt, for up to `queue.MaxDeferral` (24 hours from the first hold); after that each hold consumes one. It is released with the `RetryAfter` delay, but without counting. The reason is in docs/brainstorming.md.
- `WithoutOverlapping[J](cache, func(J) string, wait)`: the key is read from the job, and the third argument is the wait before looking again (10s when 0). The lock TTL is the job deadline plus one minute, not an option.
- `queue` imports `ratelimit` and `cache` directly: neither imports `queue`.
- Added `queue.MessageFrom(ctx)`, which the lock needs to read the payload and custom middleware needs to log the job.
