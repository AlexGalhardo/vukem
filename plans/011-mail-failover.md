# 011: Mail: failover between transports

- **Status:** done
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

## Result

Added `mail.Failover(primary, backups...)` returning `*mail.FailoverTransport` (implementing `mail.Transport`) with `SetLogger(*slog.Logger)`.

- `mail/smtp.go` tags SMTP errors with an unexported protocol stage (`connect`, `envelope`, `duringData`, `afterAccept`) while keeping identical error strings and full `Unwrap` support for `*textproto.Error` and `*net.OpError`.
- Failover occurs only when the caller context is still live and the error proves nothing was accepted: dial/DNS errors, Resend/Mailtrap `429`/`5xx`, SMTP connect/pre-DATA failures, and explicit SMTP `4xx` replies. Rejected messages (`4xx`, SMTP `5xx`), `QUIT` errors after `250 OK`, unknown errors and ambiguous timeouts/drops after sending the body return immediately without switching.
- Nested `FailoverTransport` fails over only when every joined attempt error proves nothing was sent.
- Switch logs record transport names, attempt index, `message_id` and a redacted reason (never subject, body, headers, tags, addresses or upstream text).
- Code-first via `vukem.WithMailTransport`; no multi-driver `MAIL_MAILER` env syntax was added so boot validation stays explicit.
