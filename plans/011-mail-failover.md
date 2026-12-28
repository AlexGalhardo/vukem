# 011: Mail: failover between transports

- **Status:** todo
- **Track:** Core
- **Effort:** S
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

When the mail provider is down, every message waits for the retries of the queue.

## Today

`mail.Transport` has one method, `Send(ctx, msg)`; the errors of Resend and Mailtrap are typed.

## Design

`mail.Failover(primary, backups...)` returns a `Transport`.

- It moves to the next transport only when the error proves that nothing was sent: refused connection, DNS failure, `5xx` or `429` before acceptance. A timeout after the body went out is ambiguous: it returns the error and does not send twice.
- A rejected message (`4xx`, invalid address) does not fail over.
- Each switch is logged without the content of the message.
- Configurable by code first; an environment form only if it stays simple.

## Acceptance

- A table of errors and decisions, tested for each built-in transport.
- The returned error joins the causes of all the attempts.
