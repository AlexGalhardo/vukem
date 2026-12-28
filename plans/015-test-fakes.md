# 015: Test fakes for the remaining subsystems

- **Status:** todo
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
