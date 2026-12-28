# 023: Database: read replicas

- **Status:** done
- **Track:** Data
- **Effort:** L
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

An app cannot send its reads to a replica; `database.Manager` is only a registry of connections.

## Today

`database.DB` already separates a writer and a reader pool for SQLite, and has `QueryWriteContext` for reads that must see the writer.

## Design

- `DB_READ_URLS`, or an option of `database.Open`, with one or more replicas of the same dialect.
- Reads outside a transaction go to a replica. Transactions, locks and `QueryWriteContext` go to the primary.
- Read after write: once a request or a job writes, its next reads use the primary. The mark lives in the context, explicit, and is set by middleware and by the worker. Without it the docs state the risk.
- A replica that fails leaves the rotation for a while; if all of them fail, the reads go to the primary and that is logged.
- Migrations, the queue, sessions, the cache and locks of the framework always use the primary. List every such caller before starting.

## Acceptance

- Without the setting, behaviour and benchmarks do not change.
- Tests with two SQLite files that hold different rows prove where each call goes.
- PostgreSQL and MySQL replicas run in the integration suite, or the report says that they did not.

## Detailed design (2026-12-28, nothing written yet)

1. `database.WithReadReplicas(urls...)`, same dialect; refuse a driver with `Open`/`Close`. In `DatabaseConfig`, `DB_READ_URLS` is a comma-separated string: a slice makes the struct not comparable and breaks apidiff.
2. Only a statement that starts with `SELECT` goes to a replica, and never one with a lock, `RETURNING`, `nextval`, `_LOCK(`, `INTO` or a `;` in the middle. A failed query plus a failed ping takes the replica out for about 10 seconds; with none left, the primary serves and that is logged.
3. `WithPrimary(ctx)` and `WithStickyReads(ctx)`. The mark is set by `Exec`, by `QueryRowWrite`/`QueryWrite` that are not a `SELECT`, and by a transaction that is not read-only.
4. `(*DB).Primary()`, a view without replicas, applied in the constructors of cache, session, queue, flags, notify, webhook, the migrator, `schema.New`/`Inspect*`, the auth stores and oauth. A write of the framework then does not pin the request to the primary. The observers must still come from the original DB.
5. `contrib/workflow` and `drivers/*`: use `QueryRowWriteContext`/`QueryWriteContext`, which exist in the core they require.
6. ORM: `WithPrimary` in `pivotIDs` (`pivot.go`), the existence check of `write.go`, `reseal.go` and the Unique and Exists rules of `rules.go`.
7. Middleware in `App.Handler()` only with `DB_READ_URLS`; `db:seed` uses `WithPrimary`. Do not mark the context of the commands, or `queue:work` stays on the primary.
8. Worker: `database.WithStickyReads(ctx)` in `queue.attempt`, one mark for each job.
9. Tests: two SQLite files with different rows; close the pool of the replica to simulate a failure.

## Result

Implemented read replicas in `database/` (`WithReadReplicas`, `WithPrimary`, `WithStickyReads`, `(*DB).Primary`, fail-closed SQL routing, 10s unhealthy cooldown + primary fallback logging), `vukem` (`DatabaseConfig.ReadURLs` / `DB_READ_URLS`, sticky-reads middleware in `App.Handler()` only when `DB_READ_URLS` is set, `WithPrimary` in `db:seed`), `queue.attempt` (per-job `WithStickyReads`), `orm` (`WithPrimary` in `pivotIDs`, `staleOrMissing`, `Reseal`, `Unique`, `Exists`), `contrib/workflow` (`QueryRowWriteContext`/`QueryWriteContext`), and `(*DB).Primary()` across cache, queue, flags, notify, webhook, schema/migrator, auth stores, and oauth. Verified with two-file SQLite unit/integration tests and `TestSecurity_ReplicaNeverRoutesUnsafeStatements`. PostgreSQL and MySQL replica integration tests were not run locally (no live replica containers in this environment).
