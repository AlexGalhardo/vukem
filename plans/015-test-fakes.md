# 015: Test fakes for the remaining subsystems

- **Status:** done
- **Track:** Core
- **Effort:** M
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

Queue, events, mail and storage have a fake; notifications, broadcast, outbound HTTP and subprocesses do not.

## Today

`queue.NewFake`, `events.NewFake`, `mail.NewArray`, `storage.NewMemory`, `vukemtest.NewFakeClock`, `vukemtest.FakeSocial`.

## Design

- `httpclient`: a fake transport with routes, recorded requests and an error for any request that was not expected.
- `notify` and `broadcast`: recorders in the style of `queue.Dispatched[J]`.
- `contrib/engine`: a runner that records the command and returns prepared output.
- `vukemtest`: `Travel` helpers on the fake clock, only if they remove real repetition.

Same names and shape as the existing fakes. First list what the current tests already do by hand, and drop what nobody needs.

## Acceptance

- Each fake is safe for concurrent use.
- At least one existing test of the repository gets shorter with each fake.

## Result

Added concurrency-safe test fakes matching the style of `queue.NewFake` and `events.NewFake`:

- `httpclient.NewFake()` (`httpclient/fake.go`): `http.RoundTripper` with exact and `*`-wildcard route stubs (`On`, `OnOnce`, `JSON`, `Text`, `Error`), `FakeResponse`, `Client()`, body-preserving `Requests()`, `Reset()`, and `ErrUnexpectedRequest` for unmatched requests. Shortened `TestRetry` and `TestRetryStopsOnContextAndBlockedAddress` in `httpclient/resilience_test.go`.
- `notify.NewFake()` (`notify/fake.go`): attaches via `Notifier.RecordTo` (mirroring `events.Bus.RecordTo`) or `Fake.Channel()`, respects transaction commit/rollback in `SendTx`, and provides `notify.Sent[N]`, `notify.SentTo[N]`, `Records()` and `Reset()`. Shortened `TestSendValidates` in `notify/notify_test.go` (no SQLite/migrations needed).
- `broadcast.NewFake()` (`broadcast/fake.go`): attaches via `Server.RecordTo` or acts directly as `notify.Publisher`, validates channels/events like `Server`, and provides `broadcast.Dispatched[E]`, `Messages()`, `OnChannel(ch)` and `Reset()`. Shortened `TestSendTxRollback` in `notify/notify_test.go` (removed hand-written `publisher`) and `TestListener_BroadcastsFromEventsBus`/`TestQueued_BroadcastsFromQueueJob` in `broadcast/broadcast_test.go`.
- `contrib/engine.NewFake(name)` (`contrib/engine/fake.go`): implements the new `engine.Runner` interface (shared with `*engine.Tool`) and provides `Fake.Tool()` to bridge callers taking `*engine.Tool`, with `On`, `OnOnce`, `OnFunc`, `Calls()`, `Reset()`, `ErrUnexpectedCall`, stdin capture, and stdout/stderr streaming semantics. Existing `contrib/engine` tests intentionally run the real `testdata/faketool` binary to verify OS process/sandbox isolation, so those were kept intact while `fake_test.go` exercises `Fake` under `-short` with zero third-party deps.
- `vukemtest.FakeClock`: surveyed every `NewFakeClock` call site in the repo (`admin/hardening_test.go`, `vukemtest/*_test.go`); every test advances linearly with `Advance`/`Set` and none repeats save/restore travel blocks, so `Travel` helpers were dropped per the plan's rule.
