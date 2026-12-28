# 001: Queue: `RetryAfter`, a delay chosen by the handler

- **Status:** done
- **Track:** Queue
- **Effort:** S
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

The backoff depends only on the attempt number. A handler that receives `429` with `Retry-After` cannot pass that delay on (feedback `TL-1`).

## Today

`queue/queue.go`, `process`: a failed attempt is released after `Backoff(attempt)`; `ErrPermanent` is the only verdict a handler can give.

## Design

```go
return queue.RetryAfter(wait, fmt.Errorf("transcribe chunk %d: %w", n, err))
```

- An error type found with `errors.AsType`, so it survives wrapping by the handler. It unwraps to the cause.
- It replaces the backoff of this attempt only. The attempt still counts.
- `ErrPermanent` wins when both are present.
- A negative delay is zero; a documented maximum stops a hostile `Retry-After` from parking a job for years.

## Acceptance

- The delay reaches `Release` on the memory, database and Redis drivers; the sync driver's behaviour is defined and tested.
- The last attempt goes to the failed jobs, whatever the delay.
- `errors.Is` and `errors.As` find the cause.

## Result

As designed. The error type is exported (`*queue.RetryAfterError`) and the maximum is `queue.MaxRetryAfter`, 24 hours. The Redis driver needed no change: it stores `AvailableAt` on `Release` already. Its integration suite, which runs the new conformance case, was not executed here (no server).
