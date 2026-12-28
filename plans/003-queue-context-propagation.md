# 003: Queue: values that travel from the dispatcher to the job

- **Status:** todo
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
