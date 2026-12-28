package mail

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/textproto"
	"sync/atomic"
)

// FailoverTransport tries a primary [Transport] and moves to each backup in
// order only when an error proves nothing was sent (refused connection, DNS
// failure, 429 or 5xx before acceptance, or an SMTP 4xx negative reply).
// Rejected messages (4xx, SMTP 5xx) and ambiguous network failures after the
// body was transmitted are returned without trying another transport, so a
// message is never sent twice on a slow or dropped connection.
type FailoverTransport struct {
	transports []Transport
	log        atomic.Pointer[slog.Logger]
}

// Failover returns a [Transport] that tries primary and falls back to backups
// in order when an attempt fails before the message could be accepted.
// It panics if primary or any backup is nil.
func Failover(primary Transport, backups ...Transport) *FailoverTransport {
	if primary == nil {
		panic("mail: Failover primary transport is nil")
	}

	transports := make([]Transport, 0, 1+len(backups))
	transports = append(transports, primary)

	for i, b := range backups {
		if b == nil {
			panic(fmt.Sprintf("mail: Failover backup transport %d is nil", i))
		}

		transports = append(transports, b)
	}

	return &FailoverTransport{transports: transports}
}

// SetLogger sets the logger used when FailoverTransport switches transports.
// Each switch logs only transport names, attempt number, message ID and a
// redacted error reason — never the subject, body, headers or addresses.
// Passing nil restores [slog.Default]. It is safe for concurrent use.
func (f *FailoverTransport) SetLogger(l *slog.Logger) {
	f.log.Store(l)
}

func (f *FailoverTransport) logger() *slog.Logger {
	if l := f.log.Load(); l != nil {
		return l
	}

	return slog.Default()
}

// Send implements [Transport]. When all attempted transports fail, the
// returned error joins every attempt's cause via [errors.Join].
func (f *FailoverTransport) Send(ctx context.Context, msg *Message) error {
	var errs []error

	for i, tr := range f.transports {
		err := tr.Send(ctx, msg)
		if err == nil {
			return nil
		}

		errs = append(errs, err)

		if i == len(f.transports)-1 || !canFailover(ctx, err) {
			if len(errs) == 1 {
				return errs[0]
			}

			return errors.Join(errs...)
		}

		f.logger().WarnContext(ctx, "mail: transport failed, failing over",
			"from", transportName(tr),
			"to", transportName(f.transports[i+1]),
			"attempt", i+1,
			"message_id", msg.ID,
			"reason", failoverLogReason(err),
		)
	}

	return errors.Join(errs...)
}

// canFailover reports whether err proves nothing was accepted or sent on the
// wire, making it safe to try the next transport. Any unknown or ambiguous
// error returns false (fail closed).
func canFailover(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}

	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		list := multi.Unwrap()
		if len(list) == 0 {
			return false
		}

		for _, sub := range list {
			if !canFailover(ctx, sub) {
				return false
			}
		}

		return true
	}

	if se, ok := errors.AsType[*smtpError](err); ok {
		return smtpCanFailover(se)
	}

	if re, ok := errors.AsType[*ResendError](err); ok {
		return re.Retryable()
	}

	if me, ok := errors.AsType[*MailtrapError](err); ok {
		return me.Retryable()
	}

	return isNotSentNetError(err)
}

func smtpCanFailover(se *smtpError) bool {
	switch se.phase {
	case smtpConnect:
		return true
	case smtpEnvelope:
		if te, ok := errors.AsType[*textproto.Error](se.err); ok {
			return te.Code >= 400 && te.Code < 500
		}

		// Connection dropped before DATA body started.
		return true
	case smtpDuringData:
		if te, ok := errors.AsType[*textproto.Error](se.err); ok {
			// RFC 5321: an explicit 4xx reply to end-of-DATA means the
			// server did not accept the message.
			return te.Code >= 400 && te.Code < 500
		}

		// Timeout, reset or EOF after body bytes went on the wire is ambiguous.
		return false
	case smtpAfterAccept:
		return false
	default:
		return false
	}
}

// isNotSentNetError reports whether err is a connection or name-resolution
// error that happened before any request bytes were sent.
func isNotSentNetError(err error) bool {
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return true
	}

	if op, ok := errors.AsType[*net.OpError](err); ok {
		return op.Op == "dial"
	}

	return false
}

func transportName(t Transport) string {
	switch t.(type) {
	case *SMTP:
		return "smtp"
	case *Resend:
		return "resend"
	case *Mailtrap:
		return "mailtrap"
	case *Array:
		return "array"
	case Log, *Log:
		return "log"
	case *FailoverTransport:
		return "failover"
	default:
		return fmt.Sprintf("%T", t)
	}
}

// failoverLogReason returns a short, non-sensitive summary of err for switch
// logs so upstream error messages that quote recipient addresses or message
// details are never logged.
func failoverLogReason(err error) string {
	if re, ok := errors.AsType[*ResendError](err); ok {
		if re.Name != "" {
			return fmt.Sprintf("resend %d %s", re.Status, re.Name)
		}

		return fmt.Sprintf("resend %d", re.Status)
	}

	if me, ok := errors.AsType[*MailtrapError](err); ok {
		return fmt.Sprintf("mailtrap %d", me.Status)
	}

	if se, ok := errors.AsType[*smtpError](err); ok {
		if te, ok := errors.AsType[*textproto.Error](se.err); ok {
			return fmt.Sprintf("%s: smtp %d", se.msg, te.Code)
		}

		return se.msg
	}

	if dns, ok := errors.AsType[*net.DNSError](err); ok {
		return fmt.Sprintf("dns lookup %s", dns.Name)
	}

	if op, ok := errors.AsType[*net.OpError](err); ok {
		return fmt.Sprintf("net %s %s", op.Op, op.Net)
	}

	return "transport unavailable"
}
