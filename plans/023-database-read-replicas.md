# 023: Database: read replicas

- **Status:** todo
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
