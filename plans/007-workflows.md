# 007: Durable workflows (`contrib/workflow`)

- **Status:** done
- **Track:** Queue
- **Effort:** L
- **Depends on:** 001, 004
- **Rules:** [README](README.md)

## Problem

A flow that lasts days (send, wait three days, check, send again) becomes status columns and sweep commands.

## Design

New module `contrib/workflow`, on `queue` and `database`. The core does not import it.

```go
func (o Onboard) Handle(run *workflow.Run) error {
	if err := run.Do("send welcome", o.sendWelcome); err != nil {
		return err
	}
	return run.Sleep("wait", 72*time.Hour)
}
```

- First version: `Step`, `Do`, `Sleep`, wait for and resume by a typed token, cancel, inspection of runs, recovery of stalled runs.
- Every completed step is stored and never runs again. A step runs at least once: the docs say so and show an idempotency key.
- The run fails with a named rule when a step name repeats or the order changes.
- Resume tokens are random, single use, stored as a hash and compared in constant time.
- Not in the first version: parallel steps and inboxes.

## Acceptance

- After a crash, a retry and a restart, completed steps do not run again.
- Two workers never advance one run at the same time.
- A code change with runs in flight fails clearly and does not corrupt the run.

## Risk

The largest item and the easiest to get wrong. It stays experimental in the docs until an app uses it.

## Result

- Added separate module `github.com/AlexGalhardo/vukem/contrib/workflow` (added to `go.work` and `Taskfile.yml`, zero new external dependencies, core does not import it).
- Implemented `Engine` (`New`, `CreateTables`, `Migrations`, `Register`, `SetClock`, `Start`, `StartTx`, `StartNamed`, `StartNamedTx`, `Cancel`, `Inspect`, `List`, `RecoverStalled`, `Prune`), `Define[W]` and `Handle[In]`, and execution primitives `Run.Do`, `Step[T]`, `Run.Sleep`, `Wait[T]`/`Resume[T]`, `Run.IdempotencyKey`.
- Three SQL tables (`workflow_runs`, `workflow_steps`, `workflow_waits`) across SQLite, PostgreSQL and MySQL; exclusive per-run leases (`lease_owner`, `lease_until`) prevent concurrent advancement and reject stale commits with `ErrLeaseLost`.
- Replay enforces non-empty unique step names (`ErrInvalidStepName`, `ErrDuplicateStepName`) and exact `(seq, name, kind)` / history length matching (`ErrStepMismatch`, wrapping `ErrNonDeterministic`) without corrupting history.
- Resume tokens use `<waitID>.<32-byte crypto/rand>` stored only as SHA-256 of the secret, compared with `crypto/subtle.ConstantTimeCompare`, consumed atomically (single-use), invalidated on cancel/timeout and scrubbed from errors/logs.
- Marked experimental in package godoc, `docs/subsystems.md` and `site/content/docs/digging-deeper/workflows.mdx`. Executed on SQLite; PostgreSQL and MySQL DDL verified via `schema.Record`.

## Security follow-up (2026-12-28)

A review found that a run did not keep the values of the queue's propagators: `Resume` ran the flow as whoever held the token, `RecoverStalled` ran it without a tenant, and `Inspect`, `List` and `Cancel` reached the runs of every tenant.

- A run now stores those values and their scope (`workflow_runs.carried`, `workflow_runs.scope`) and every advance job is dispatched with them, through the new `queue.Carry` and `queue.DispatchKindCarriedTx`.
- `Inspect`, `List` and `Cancel` are scoped; `InspectUnscoped`, `ListUnscoped`, `CancelUnscoped` and `PruneUnscoped` (was `Prune`) are for administration.
- `Resume` refuses a caller of another scope and accepts one without a scope. The reasons are in [docs/brainstorming.md](../docs/brainstorming.md).
- `contrib/workflow` now needs a core release with `queue.Carried`: until then it builds only in the workspace (`modcheck` fails).
