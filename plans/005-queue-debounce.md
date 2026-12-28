# 005: Queue: debounced jobs

- **Status:** todo
- **Track:** Queue
- **Effort:** S-M
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

A burst of saves dispatches the same reindex or thumbnail job many times.

## Design

`queue.Debounce(key, 30*time.Second)`, with a maximum wait so that a constant stream of events still runs the job.

- Each dispatch with the same key pushes the pending job back and keeps the newest payload.
- A job that is already running is not touched; the next dispatch creates a new one.
- Optional driver interface; `ErrDebounceUnsupported` when it is missing.

## Acceptance

- Two concurrent dispatches with one key leave one pending job.
- The maximum wait is respected with a fake clock.
- It is defined and tested together with `Unique` and `DispatchTx`.
