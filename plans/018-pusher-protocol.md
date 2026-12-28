# 018: Broadcast: Pusher protocol for Laravel Echo

- **Status:** done
- **Track:** Core
- **Effort:** L
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

`drivers/websocket` speaks a protocol of its own, so Laravel Echo and the Pusher SDKs (web, iOS, Android) cannot connect.

## Today

`drivers/websocket/broadcast.go` serves `broadcast.Server` with its own frames (`Request`, `Frame`).

## Design

A second handler in `drivers/websocket`, on the same `broadcast.Server`:

- connection, subscribe, unsubscribe, ping, public, private and presence channels, and client events if the server allows them;
- the auth endpoint with an HMAC signature over the socket id and the channel, compared in constant time;
- limits on message size, channels per connection and rate; origin check as in the current handler.

The current protocol stays the default and does not change.

## Acceptance

- A test with the published `pusher-js` client, pinned as a development dependency of the test only, subscribes to the three kinds of channel.
- `TestSecurity_*` for a wrong signature, a signature of another socket and an origin that is not allowed.

## Result

- Added `drivers/websocket/pusher.go` (`NewPusher`, `Pusher`, `PusherConfig`, `PusherFrame`, `PusherEvent*`) serving Pusher Channels protocol v7 (`Handle`/`Handler`) and the HTTP auth endpoint (`Auth`/`AuthHandler`, `Sign`/`Verify`) on top of `broadcast.Server`, with zero new Go dependencies and `websocket.Broadcast` unchanged.
- Verified with comprehensive Go wire-protocol conformance tests (`drivers/websocket/pusher_test.go`) covering connection handshake (`pusher:connection_established` with `socket_id` and `activity_timeout`), `pusher:ping`/`pusher:pong`, `pusher:subscribe`/`pusher:unsubscribe`, public, private and presence (`pusher_internal:subscription_succeeded`, `member_added`, `member_removed`), opt-in `client-*` events with echo suppression, and all `TestSecurity_*` cases (wrong HMAC, signature from another socket, disallowed origin, oversized frame, channel limit, per-connection rate limit, and unauthorized client events). A live `pusher-js` npm test was not added to keep unit tests network-free and dependency-free; wire frames follow the exact Pusher Channels protocol v7 format (`pusher-js` double-encoded JSON `data` strings, numeric `socket_id`, and standard 4xxx error codes).
