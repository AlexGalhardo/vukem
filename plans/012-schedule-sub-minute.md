# 012: Schedule: intervals under one minute

- **Status:** done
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

## Result

Added `Task.EverySeconds(n)`, `Task.Interval()` and `schedule.ErrSubMinuteNeedsWork`.

- `EverySeconds(n)` validates `n` as a positive divisor of 60 under 60 (`1, 2, 3, 4, 5, 6, 10, 12, 15, 20, 30`) and panics at boot otherwise (`Every` stays unchanged). `Weekdays()` preserves the sub-minute interval; `Cron(...)` resets it.
- `Work` computes the tick step as the GCD of 60 and all sub-minute task intervals, tracks the last fired tick so early timer wakeups never double an occurrence, and runs minute-level tasks only when `second == 0`.
- `OnOneServer` keeps the exact `2006-01-02T15:04` key (1h TTL) for minute-level tasks and uses `2006-01-02T15:04:05` (5m TTL) for sub-minute tasks.
- `schedule:run` fails closed with `schedule.ErrSubMinuteNeedsWork` when any sub-minute task is registered. `schedule:list` displays `every Ns` (via `Task.Expression()`) and the next clock-aligned run (via `Schedule.Next`).
