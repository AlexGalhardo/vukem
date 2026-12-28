# 009: Ticks: repeated work inside the process

- **Status:** done
- **Track:** Core
- **Effort:** S
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

`cache.Buffer` and similar state need a flush on an interval and once more at shutdown; each app writes the loop.

## Today

`vukem.WithRunner` (`options.go`) and `App.OnShutdown` exist. The scheduler is for work of the whole app, not of each process.

## Design

```go
vukem.WithRunner("flush-views", vukem.Tick(10*time.Second, flushViews, vukem.TickOnStop()))
```

- `Tick` returns an ordinary `Runner`: no new subsystem.
- The interval counts from the end of the last run, so runs never overlap.
- An error or a panic is logged and the next tick still runs.
- `TickOnStop` runs once more with a context that is not cancelled and is bounded by the shutdown timeout. An option adds jitter.

## Acceptance

- Tested with a fake clock or `testing/synctest`, without real sleeps.
- The final run happens after the servers stop and before the database closes.

## What was built

`vukem.Tick(every, fn, opts...)` with `TickOnStop` and `TickJitter(max)`, plus the optional `vukem.AfterStopper` interface. Decisions:

- Runners are cancelled together, so the final run cannot live inside `Run`: it would race the HTTP drain. `App.Run` calls `AfterStop` on every runner that has it, after all runners returned and before `OnShutdown` hooks (the database closes there) and providers.
- The method is `AfterStop`, not `Stop`, so an existing runner with a `Stop` method is not called by surprise.
- `AfterStop` shares the `SHUTDOWN_TIMEOUT` context of the hooks; a call that ignores it is left behind and reported.
- A failed final run is part of `Run`'s error.
- Logs use the app logger with the runner name; a tick run directly, outside an app, logs to `slog.Default()`.
