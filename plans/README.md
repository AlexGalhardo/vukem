# Feature plans

One plan for each new feature of Vukem, so that an agent can take a single plan, finish it and hand it over. Decisions stay in [docs/brainstorming.md](../docs/brainstorming.md) and the roadmap in [docs/PLAN.md](../docs/PLAN.md).

These 23 plans bring to Vukem what Laravel Go v0.7.0 does better, from a comparison made on 2026-12-28. The code in them is a sketch: keep what survives contact with the real code, and record what changed.

## Plans

| Plan | Feature | Track | Effort | Depends on | Status |
| --- | --- | --- | --- | --- | --- |
| [001](001-queue-retry-after.md) | Queue: `RetryAfter`, a delay chosen by the handler | Queue | S | none | in progress |
| [002](002-queue-job-middleware.md) | Queue: job middleware | Queue | S | 001 | todo |
| [003](003-queue-context-propagation.md) | Queue: values that travel from the dispatcher to the job | Queue | M | none | todo |
| [004](004-queue-chains.md) | Queue: job chains | Queue | M | 001 | todo |
| [005](005-queue-debounce.md) | Queue: debounced jobs | Queue | S-M | none | todo |
| [006](006-queue-batches.md) | Queue: job batches | Queue | M-L | 004 | todo |
| [007](007-workflows.md) | Durable workflows (`contrib/workflow`) | Queue | L | 001, 004 | todo |
| [008](008-task-package.md) | `task`: concurrent work with cancellation | Core | S | none | todo |
| [009](009-ticks.md) | Ticks: repeated work inside the process | Core | S | none | todo |
| [010](010-cache-flexible.md) | Cache: `Flexible`, stale while revalidate | Core | S | none | todo |
| [011](011-mail-failover.md) | Mail: failover between transports | Core | S | none | todo |
| [012](012-schedule-sub-minute.md) | Schedule: intervals under one minute | Core | S-M | none | todo |
| [013](013-background-after-response.md) | Background work after the response | Core | S-M | none | todo |
| [014](014-route-model-binding.md) | Route model binding | Core | S-M | none | todo |
| [015](015-test-fakes.md) | Test fakes for the remaining subsystems | Core | M | none | todo |
| [016](016-otel-cache-and-job-links.md) | OpenTelemetry: cache spans and jobs linked to their request | Core | M | 003 | todo |
| [017](017-inertia-live-props.md) | Inertia: live props, and a polling guide | Core | M | none | todo |
| [018](018-pusher-protocol.md) | Broadcast: Pusher protocol for Laravel Echo | Core | L | none | todo |
| [019](019-orm-json-predicates.md) | ORM: JSON predicates | Data | M | none | todo |
| [020](020-orm-has-many-through.md) | ORM: has-many-through relations | Data | M | none | todo |
| [021](021-orm-limit-per-parent.md) | ORM: a limit per parent in eager loading | Data | M | none | todo |
| [022](022-orm-polymorphic.md) | ORM: polymorphic relations | Data | L | 020 | todo |
| [023](023-database-read-replicas.md) | Database: read replicas | Data | L | none | todo |

Effort: S is up to two days of a person's work, M up to a week, L several weeks.

Status is `todo`, `in progress`, `review`, `done` (with the commit) or `dropped` (with the reason). Change it in the plan and in this table, in the commit of the feature.

## Tracks

Each track has one owner at a time, because agents share the working tree.

| Track | Folders |
| --- | --- |
| Queue | `queue/`, the queue part of `drivers/redis`, `contrib/workflow`, `background.go` for its options |
| Data | `orm/`, `database/`, `schema/`, `database.go` |
| Core | `task/`, `cache/`, `mail/`, `schedule/`, `inertia/`, `broadcast/`, `web/`, `vukemtest/`, `drivers/otel`, `drivers/websocket`, `boot.go`, `options.go` |

A change needed in the folder of another track goes in the report, not in the commit.

## Rules for every plan

- Read [AGENTS.md](../AGENTS.md), [docs/architecture.md](../docs/architecture.md) and [docs/stability.md](../docs/stability.md) first. Check that the gap still exists in the current code.
- Additive only. Never add a method to an exported interface that an app or a driver may implement: use an optional interface, and fail closed when it is missing.
- A stored format changes only through an optional column, created by `CreateTables` and by the migrations of the package. An app that has not migrated keeps working.
- No globals, no `init()` registration, no reflection DI, no new dependency. The core never imports `drivers/*` or `contrib/*`.
- Test first, including failure, cancellation, panic, concurrency and shutdown. Never skip or loosen a test or a gate.
- If the plan turns out to be wrong or needs a breaking change, stop and report. Do not force it.

## Done means

- Code, tests and godoc, with an `Example` where it helps.
- The design doc in `docs/`, a page or section in `site/content/docs/`, a row in `docs/api/review.md`, the decision in `docs/brainstorming.md`, and a row in `docs/security.md` for a new default.
- `go build ./...`, `go vet ./...`, `gofmt -l`, `go test -count=1` for the packages touched and `go test -short -count=1 ./...`; modcheck and snippetcheck; `npm run check:mdx` in `site/`. The report shows the output and says what did not run.
- One Conventional Commit for each plan, on the branch of the open release pull request. The maintainer reviews, pushes and merges.

## Out of scope

Decided in the same comparison: an AI SDK in the core, Meilisearch, Typesense and Turbopuffer drivers, SQS and managed queues, SMS and interactive Slack in the core, cache failover, functions that read the application from the context, one module with every driver, and a default of one attempt for each job.
