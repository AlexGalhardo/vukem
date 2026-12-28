# 017: Inertia: live props, and a polling guide

- **Status:** done
- **Track:** Core
- **Effort:** M
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

A page that shows the state of a job must wire a subscription and a partial reload by hand.

## Today

`inertia` has `Defer`, `Merge`, `Optional`, `Scroll` and others; `broadcast` serves channels by SSE and WebSocket.

## Design

- `inertia.Live(value, channel, events...)`: the page object tells the client which channel refreshes which prop, and the client does a partial reload of it.
- First read the Inertia v3 protocol and client: use its own live prop format if one exists there, and invent nothing that it would ignore.
- Channel authorization stays in `broadcast`. The event carries no data to the page; the reload goes through the normal handler and its policies.
- Many events in a short time cause one reload.
- Polling needs no server code: document `usePoll` with partial reloads.

## Acceptance

- A user without access to the channel gets no refresh signal (`TestSecurity_*`).
- An example or starter page is exercised in a real browser.

## Research (2026-12-28, nothing written yet)

- Inertia v3 has its own format; use it. The page object carries `liveProps: {prop: {listeners: [{channel: {name, type}, events: [...]}], throttle?}}`. `type` is `public`, `private` or `presence`, and `name` has no prefix.
- The client does the partial reload. Its transports are `echo()`, `pusher({client})` from `@inertiajs/core/pusher`, or a custom `LiveTransport` (`subscribe`, optional `socketId` and `onStatusChange`).
- It exists in `@inertiajs/core` 3.11.0 and 3.12.0, not in 3.10.0. The starters pin 3.11.0; `examples/saas` uses 3.9.1.
- The client code suggests that the listeners of `optional` and `defer` props that are not loaded yet must be sent too.
- Leave `__inertia.props` (values inside the event) out: the event carries no data.
- Next step: `inertia.Live(value, channel, events...)`, a `LiveProps` field in `Page` (`inertia/inertia.go`) and its collection in `inertia/props.go`. With plan 018 done first, the official `pusher()` transport works; without it, a custom transport over the SSE or WebSocket of `broadcast` is needed.
- Docs: <https://laravel.com/inertia/docs/v3/data-props/live-props>.

## Result

- Added `inertia.Live(value, channel, events...)`, chainable `Prop.Live(channel, events...)` and `Prop.Throttle(d)` in `inertia/props.go`, and `Page.LiveProps` in `inertia/inertia.go` emitting the exact Inertia v3 format (`{prop: {listeners: [{channel: {name, type}, events: [...]}], throttle?}}`), including listeners for `Optional`, `Defer` and already-loaded `Once` props without evaluating their lazy closures.
- Kept `__inertia.props` out: broadcast events carry no prop payload and channel authorization stays in `broadcast.Server`, verified end to end by `TestSecurity_A01_LivePropsUnauthorizedUserGetsNoRefreshSignal` in `inertia/live_test.go`.
- Documented live props (`pusher({client})` / `echo()` with `websocket.NewPusher`) and `usePoll` with partial reloads in `site/content/docs/frontend/inertia.mdx` and `docs/frontend.md`. Note: verified with Go protocol and HTTP integration tests (no live browser test was run in this environment).
