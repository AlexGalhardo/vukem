# 017: Inertia: live props, and a polling guide

- **Status:** todo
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
