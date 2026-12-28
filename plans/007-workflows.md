# 007: Durable workflows (`contrib/workflow`)

- **Status:** todo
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
