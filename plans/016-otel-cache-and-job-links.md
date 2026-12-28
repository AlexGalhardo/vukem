# 016: OpenTelemetry: cache spans and jobs linked to their request

- **Status:** done
- **Track:** Core
- **Effort:** M
- **Depends on:** 003
- **Rules:** [README](README.md)

## Problem

A trace stops at the dispatch: "jobs run by a worker start a new trace" (package doc of `drivers/otel`). Cache operations are invisible.

## Today

`drivers/otel` already covers HTTP, database, jobs, mail and outbound HTTP through observers. The cache has no observer.

## Design

- A `cache.Observer`, following `queue.Observer`: operation, hit or miss, duration, error. No cost without an observer.
- Spans and a hit ratio metric in `drivers/otel`. The key is not recorded by default, because it may hold personal data.
- The trace context travels through the propagator of plan 003; the job span links to, or continues, the trace of the dispatch.

## Acceptance

- A benchmark shows no allocation in the cache when no observer is set.
- The dispatch and the job share a trace on the database and Redis drivers.

## What changed

- Done in the commit `feat(otel): trace the cache and link jobs to their request`.
- `queue.Propagator.Optional` was needed: the values of plan 003 are mandatory, and a trace context must not be.
- The job continues the trace of its dispatch instead of holding a span link.
- The Redis driver stores the whole message, so it carries the trace context; it was checked by reading the code, not against a server.
