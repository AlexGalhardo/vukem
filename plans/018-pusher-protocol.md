# 018: Broadcast: Pusher protocol for Laravel Echo

- **Status:** todo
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
