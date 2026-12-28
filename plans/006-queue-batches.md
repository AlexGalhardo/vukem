# 006: Queue: job batches

- **Status:** done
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

## Result

- `queue.Batch` (`Name`, `Jobs`, `Then`, `Catch`, `Finally`, `AllowFailures`), `queue.BatchStatus` (`Finished`, `Processed`, `Progress`), `Queue.DispatchBatch`, `Queue.DispatchBatchTx`, `Queue.BatchStatus`, `Queue.CancelBatch`, `Queue.PruneBatches` and `queue.BatchIDFrom`.
- Optional driver interface `queue.Batcher` (`Memory`, `Database` and `queue.Fake` implement it; `Sync` runs batches inline and returns `ErrBatchUnsupported` for status/cancel/prune; Redis refuses with `ErrBatchUnsupported`).
- New `job_batches` table via `queue.BatchMigrationID` in `queue.Migrations` and best-effort creation in `Database.CreateTables`; an unmigrated database keeps regular jobs working and fails closed with `ErrNoBatchTable` on batch calls.
- Member jobs and callbacks use the reserved kind `vukem.batch:<kind>` and per-batch settled bitset so concurrent workers, stale-reservation takeovers and retried failed jobs never double-count or fire `Then`/`Catch`/`Finally` more than once.
- Empty batches finish immediately and queue `Then` and `Finally`.
- Scoping propagators isolate `BatchStatus` and `CancelBatch` per tenant (`ErrBatchNotFound` across scopes), and callbacks inherit propagated metadata and fail closed with `ErrValuesLost` if stripped.
- Executed on SQLite, memory, fake and sync; PostgreSQL and MySQL statements were verified by DDL tests (`TestMigrationMatchesCreateTablesDDL`) and not against live servers.
