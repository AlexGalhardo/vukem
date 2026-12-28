# 013: Background work after the response

- **Status:** done
- **Track:** Core
- **Effort:** S-M
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

Small work after a response (count a view, warm a cache) needs an event with an async listener, or a goroutine that a shutdown kills.

## Today

`events.OnAsync` runs listeners in a worker pool. A request context is cancelled when the response ends.

## Design

`app.Background(ctx, name, fn)`:

- keeps the values of the context (request id, logger) and drops its cancellation; a timeout applies;
- bounded concurrency; when it is full, the caller gets an error instead of an endless queue;
- drained at shutdown within `SHUTDOWN_TIMEOUT`, refused after it starts;
- recovers panics and logs them with the name.

The docs say when to use a queue instead: this work is lost in a crash.

## Acceptance

- Tests for drain, timeout, full pool, panic and a call during shutdown.
- Called inside a transaction, it states and tests whether it waits for the commit (`Tx.AfterCommit` exists).

## What was built

`app.Background(ctx, name, fn) error`, `app.WaitBackground(ctx)`, `ErrBackgroundFull`, `ErrBackgroundClosed` and `BACKGROUND_CONCURRENCY` (64) / `BACKGROUND_TIMEOUT` (30s). Decisions:

- Full means an error, never a queue: the caller decides whether to drop the work or do it inline.
- "Shutdown starts" is the moment the app waits for the tasks, after every runner stopped. Refusing at the signal would drop the work of requests the HTTP server is still answering.
- In `Run` the order is: runners, background tasks, `AfterStop` (the last tick, which may itself start a task), then the hooks. At the deadline the tasks are cancelled and `Shutdown` returns the error.
- Transactions: the call does not wait for the commit, because the context carries no transaction. `tx.AfterCommit` is the documented form, tested for commit and rollback.
- `WaitBackground` exists for tests: `Shutdown` also waits, but closes the database right after.
