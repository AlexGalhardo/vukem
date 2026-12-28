# 003: Queue: values that travel from the dispatcher to the job

- **Status:** done
- **Track:** Queue
- **Effort:** M
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

A job loses the request id, the user and the tenant of the code that dispatched it. Logs cannot be joined and `tenancy.With` is repeated by hand.

## Today

`queue.Message` has no metadata, and neither has the `jobs` table.

## Design

```go
vukem.WithQueuePropagator(queue.Propagator{Key: "tenant", Extract: tenantFrom, Inject: withTenant})
```

- Explicit allowlist registered by the app. Nothing travels by default.
- One optional metadata column, bounded in size, created by `CreateTables` and by `queue.Migrations`.
- A table without the column keeps working: with a propagator registered, dispatch fails with a clear error or drops the values. Choose fail closed for tenancy, and write the decision down.
- The Redis and memory drivers carry the same field.

## Acceptance

- Old and new workers share one table during a rolling deploy.
- A `TestSecurity_*` test proves that nothing outside the allowlist is stored, and the docs warn against secrets.
- Chains (004), batches (006), failed jobs and `queue:retry` keep the values.

## Result

- `vukem.WithQueuePropagator(queue.Propagator{Key, Extract, Inject})`, over `Queue.Propagate`. `Extract` returns a string.
- A table without the `meta` column: fail closed (`queue.ErrNoMetaColumn`) only for a job that has a value; other jobs are unaffected.
- A second migration (`queue.MetaMigrationID`) adds the column; `queue.Migrations` now returns two, so `schema/stores` lists one more migration.
- The database driver now reads rows by column name (`RETURNING *`), so later optional columns need no probing.
- Old workers in a rolling deploy run these jobs without the values, and a failure in an old worker copies the job to the failed table without them. The Redis driver loses them when an old worker releases the job.
- Follow-up from the security review: the id of a job dispatched with values ends in `+v`; without them it fails with `queue.ErrValuesLost` and `Retry` refuses it. `Propagator.Scope` makes `Unique` per tenant. Batch ids and debounce keys follow the same rule (plans 005, 006).
