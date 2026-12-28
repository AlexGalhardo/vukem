# 008: `task`: concurrent work with cancellation

- **Status:** done
- **Track:** Core
- **Effort:** S
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

Fan-out with a limit, cancellation on the first error and panic recovery is rewritten in every app.

## Today

The core uses `sync.WaitGroup` directly. `golang.org/x/sync` is not an allowed dependency.

## Design

```go
err := task.Run(ctx, loadUsers, loadOrders)
parts, err := task.Map(ctx, chunks, cpu.Count(), transcribe)
err = task.Each(ctx, files, 4, convert)
```

- Standard library only: `WaitGroup.Go` and `context.WithCancelCause`.
- The first error cancels the others, and the call returns only when all of them ended: no leaked goroutine.
- A panic becomes an error that carries the stack.
- `Map` keeps the order of the input. A limit below 1 is an error, not "no limit".
- Start with `Run`, `Map` and `Each`. Add `First` and `Both` only with a real use.

## Acceptance

- Tests for error, panic, parent cancellation, empty input and the concurrency limit.
- One loop of the framework or an example uses it, as a proof of the API.

## What was built

`task.Run`, `task.Map`, `task.Each` and `*task.PanicError`, as sketched. Decisions:

- `PanicError.Error()` includes the stack: a logged error is enough to find the panic. It unwraps to the panic value when that is an error.
- `runtime.Goexit` inside a function is an error, never success.
- Nothing starts after `ctx` is done. The error matches both `ctx.Err()` and `context.Cause(ctx)`; if every item had already succeeded, the call returns `nil`.
- `Map` returns `nil` results on error.
- Proof of the API: `vukem update:deps` uses `task.Map` instead of its own worker pool. It now stops at the first failed registry call instead of running all of them and reporting the last error.
