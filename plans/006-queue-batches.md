# 006: Queue: job batches

- **Status:** todo
- **Track:** Queue
- **Effort:** M-L
- **Depends on:** 004
- **Rules:** [README](README.md)

## Problem

"Convert 200 files, then notify" needs an app table, counters and care with races.

## Design

```go
id, err := q.DispatchBatch(ctx, queue.Batch{Jobs: jobs, Then: Notify{}, AllowFailures: true})
status, err := q.BatchStatus(ctx, id) // Total, Pending, Failed, Cancelled
```

- New table through `queue.Migrations`. `Then`, `Catch` and `Finally` are jobs, not functions, so they survive a restart.
- `CancelBatch(ctx, id)` stops the pending jobs; running ones finish or see the cancellation.
- Old batches are pruned.

## Acceptance

- Counters stay right when many workers finish at once, and with a job delivered twice.
- The final job runs exactly once per batch.
- An empty batch and a batch of failures have a defined result.
