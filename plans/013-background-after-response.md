# 013: Background work after the response

- **Status:** todo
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
