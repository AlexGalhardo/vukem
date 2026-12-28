# 004: Queue: job chains

- **Status:** done
- **Track:** Queue
- **Effort:** M
- **Depends on:** 001
- **Rules:** [README](README.md)

## Problem

"Extract the audio, then transcribe, then summarise" needs each handler to know and dispatch the next one.

## Design

```go
err := q.DispatchChain(ctx, queue.Chain(Extract{ID: id}, Transcribe{ID: id}, Summarize{ID: id}), queue.OnQueue("media"))
```

- The remaining steps travel with the message in an optional column.
- With the database driver, `Ack` of a step and push of the next share one transaction.
- A driver opts in through an optional interface, like `Uniquer`; without it, dispatch fails closed.
- A permanent failure or a cancellation stops the chain. An optional `Catch` job receives the failure.
- Every kind of the chain is checked at dispatch, so a typo does not fail in the middle.

## Acceptance

- A crash between two steps neither loses nor duplicates a step (database driver).
- A retried step does not start the next one twice.
- `queue:retry` of a failed step resumes the chain from that step.

## Result

- `queue.Chain(a, b, c)` returns a `JobChain`, with `.Catch(job)`. The optional driver interface is `queue.Chainer`.
- The remaining steps travel in the payload under the kind `vukem.chain:<kind>`, not in a column: an old worker fails such a job and keeps everything, where with a column it would drop the rest. No migration.
- Memory, database, sync (inline) and `queue.Fake` support chains; Redis refuses them.
- `Unique` is refused. The database behaviour was executed on SQLite only.
