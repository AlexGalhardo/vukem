# 012: Schedule: intervals under one minute

- **Status:** todo
- **Track:** Core
- **Effort:** S-M
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

`Every` panics below one minute (`schedule/schedule.go`). Polling every ten seconds needs a goroutine of the app.

## Today

`Work` wakes at each full minute and calls `RunDue`.

## Design

`t.EverySeconds(n)` for a divisor of 60, with the existing `WithoutOverlapping` and `OnOneServer`.

- Occurrences are aligned to the clock, so several servers agree on them.
- The key of `OnOneServer` has minute resolution today: add the second only for these tasks, so the keys of the others do not change.
- `schedule:run`, meant for an external cron each minute, documents or refuses these tasks; it does not run them silently once.
- `schedule:list` shows the interval.

## Acceptance

- With a fake clock: no occurrence lost or doubled across a minute border or after a long run.
- Tasks of a minute or more behave exactly as before.
