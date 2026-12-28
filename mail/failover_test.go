package mail

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AlexGalhardo/vukem/config"
)

type stubTransport struct {
	err   error
	calls atomic.Int32
	fn    func(ctx context.Context, msg *Message) error
}

func (s *stubTransport) Send(ctx context.Context, msg *Message) error {
	s.calls.Add(1)
	if s.fn != nil {
		return s.fn(ctx, msg)
	}

	return s.err
}

func failoverMsg() *Message {
	return &Message{
		ID:      "msg-failover-1",
		From:    `"Shop" <orders@example.com>`,
		To:      []string{`"Ada" <ada@example.com>`},
		Cc:      []string{`<cc@example.com>`},
		Bcc:     []string{`<secret-bcc@example.com>`},
		Subject: "Secret Reset Token 991234",
		HTML:    "<p>Click https://example.com/reset?token=topsecret</p>",
		Text:    "Reset code topsecret-text",
		Headers: map[string]string{"X-Custom-Header": "header-secret-val"},
		Tags:    map[string]string{"kind": "reset-tag-secret"},
	}
}

// scriptSMTP is a controllable SMTP server for testing failover decisions
// at each protocol stage.
type scriptSMTP struct {
	ln net.Listener

	banner    string
	starttls  bool
	authReply string
	mailReply string
	rcptReply string
	dataReply string
	endReply  string
	quitReply string
	// dropAt closes the connection abruptly at the named stage without
	// replying: "banner", "mail", "rcpt", "data", "end", "quit".
	dropAt string
	// hangAt stalls reading/replying at the named stage until the client
	// deadline fires: "end".
	hangAt string
}

func startScriptSMTP(t *testing.T, s scriptSMTP) int {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	s.ln = ln
	if s.banner == "" {
		s.banner = "220 localhost ESMTP"
	}

	if s.authReply == "" {
		s.authReply = "235 ok"
	}

	if s.mailReply == "" {
		s.mailReply = "250 ok"
	}

	if s.rcptReply == "" {
		s.rcptReply = "250 ok"
	}

	if s.dataReply == "" {
		s.dataReply = "354 send"
	}

	if s.endReply == "" {
		s.endReply = "250 queued"
	}

	if s.quitReply == "" {
		s.quitReply = "221 bye"
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			go s.handle(conn)
		}
	}()

	t.Cleanup(func() { _ = ln.Close() })

	return ln.Addr().(*net.TCPAddr).Port
}

func (s scriptSMTP) handle(conn net.Conn) {
	defer conn.Close()

	if s.dropAt == "banner" {
		return
	}

	r, w := bufio.NewReader(conn), bufio.NewWriter(conn)
	reply := func(line string) { _, _ = w.WriteString(line + "\r\n"); _ = w.Flush() }

	reply(s.banner)
	if !strings.HasPrefix(s.banner, "2") {
		return
	}

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}

		up := strings.ToUpper(strings.TrimSpace(line))

		switch {
		case strings.HasPrefix(up, "EHLO"):
			if s.starttls {
				reply("250-localhost\r\n250-STARTTLS\r\n250 AUTH PLAIN")
			} else {
				reply("250-localhost\r\n250 AUTH PLAIN")
			}
		case strings.HasPrefix(up, "AUTH"):
			reply(s.authReply)
		case strings.HasPrefix(up, "MAIL FROM:"):
			if s.dropAt == "mail" {
				return
			}

			reply(s.mailReply)
		case strings.HasPrefix(up, "RCPT TO:"):
			if s.dropAt == "rcpt" {
				return
			}

			reply(s.rcptReply)
		case up == "DATA":
			if s.dropAt == "data" {
				return
			}

			reply(s.dataReply)
			if !strings.HasPrefix(s.dataReply, "354") {
				continue
			}

			for {
				l, err := r.ReadString('\n')
				if err != nil || l == ".\r\n" {
					break
				}
			}

			if s.dropAt == "end" {
				return
			}

			if s.hangAt == "end" {
				time.Sleep(500 * time.Millisecond)
				return
			}

			reply(s.endReply)
		case up == "QUIT":
			if s.dropAt == "quit" {
				return
			}

			reply(s.quitReply)
			return
		default:
			reply("250 ok")
		}
	}
}

func httpStatusClient(status int, body string) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Body != nil {
				_, _ = io.Copy(io.Discard, r.Body)
				_ = r.Body.Close()
			}

			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    r,
			}, nil
		}),
	}
}

func httpErrClient(err error) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Body != nil {
				_, _ = io.Copy(io.Discard, r.Body)
				_ = r.Body.Close()
			}

			return nil, err
		}),
	}
}

func TestFailoverDecisionsByTransport(t *testing.T) {
	t.Parallel()

	dnsErr := &net.DNSError{Err: "no such host", Name: "smtp.down.test"}
	dialErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	readTimeout := &net.OpError{Op: "read", Net: "tcp", Err: context.DeadlineExceeded}
	writeReset := &net.OpError{Op: "write", Net: "tcp", Err: errors.New("connection reset by peer")}

	// Closed local port for real refused SMTP dial.
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	closedPort := closedLn.Addr().(*net.TCPAddr).Port
	_ = closedLn.Close()

	tests := []struct {
		name         string
		primary      func(t *testing.T) Transport
		msg          func() *Message
		wantFailover bool
	}{
		// --- Resend ---
		{
			name: "resend/500 fails over",
			primary: func(*testing.T) Transport {
				return NewResend(ResendConfig{
					APIKey: config.NewSecret("k"), BaseURL: "http://resend.test",
					HTTP:       httpStatusClient(500, `{"name":"internal_server_error","message":"boom"}`),
					MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: true,
		},
		{
			name: "resend/503 fails over",
			primary: func(*testing.T) Transport {
				return NewResend(ResendConfig{
					APIKey: config.NewSecret("k"), BaseURL: "http://resend.test",
					HTTP:       httpStatusClient(503, `{"name":"unavailable","message":"down"}`),
					MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: true,
		},
		{
			name: "resend/429 fails over",
			primary: func(*testing.T) Transport {
				return NewResend(ResendConfig{
					APIKey: config.NewSecret("k"), BaseURL: "http://resend.test",
					HTTP:       httpStatusClient(429, `{"name":"rate_limit_exceeded","message":"slow down"}`),
					MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: true,
		},
		{
			name: "resend/dial refused fails over",
			primary: func(*testing.T) Transport {
				return NewResend(ResendConfig{
					APIKey: config.NewSecret("k"), BaseURL: "http://resend.test",
					HTTP: httpErrClient(dialErr), MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: true,
		},
		{
			name: "resend/dns error fails over",
			primary: func(*testing.T) Transport {
				return NewResend(ResendConfig{
					APIKey: config.NewSecret("k"), BaseURL: "http://resend.test",
					HTTP: httpErrClient(dnsErr), MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: true,
		},
		{
			name: "resend/422 rejected does not fail over",
			primary: func(*testing.T) Transport {
				return NewResend(ResendConfig{
					APIKey: config.NewSecret("k"), BaseURL: "http://resend.test",
					HTTP:       httpStatusClient(422, `{"name":"validation_error","message":"invalid to"}`),
					MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: false,
		},
		{
			name: "resend/401 auth error does not fail over",
			primary: func(*testing.T) Transport {
				return NewResend(ResendConfig{
					APIKey: config.NewSecret("k"), BaseURL: "http://resend.test",
					HTTP:       httpStatusClient(401, `{"name":"unauthorized","message":"bad key"}`),
					MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: false,
		},
		{
			name: "resend/read timeout after body sent does not fail over",
			primary: func(*testing.T) Transport {
				return NewResend(ResendConfig{
					APIKey: config.NewSecret("k"), BaseURL: "http://resend.test",
					HTTP: httpErrClient(readTimeout), MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: false,
		},
		{
			name: "resend/client timeout after body sent does not fail over",
			primary: func(t *testing.T) Transport {
				t.Helper()

				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					time.Sleep(150 * time.Millisecond)
					w.WriteHeader(http.StatusOK)
				}))
				t.Cleanup(srv.Close)

				return NewResend(ResendConfig{
					APIKey: config.NewSecret("k"), BaseURL: srv.URL,
					HTTP: &http.Client{Timeout: 25 * time.Millisecond}, MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: false,
		},
		{
			name: "resend/invalid tag does not fail over",
			primary: func(*testing.T) Transport {
				return NewResend(ResendConfig{APIKey: config.NewSecret("k"), BaseURL: "http://resend.test"})
			},
			msg: func() *Message {
				m := failoverMsg()
				m.Tags = map[string]string{"kind": "bad tag with spaces"}
				return m
			},
			wantFailover: false,
		},

		// --- Mailtrap ---
		{
			name: "mailtrap/500 fails over",
			primary: func(*testing.T) Transport {
				return NewMailtrap(MailtrapConfig{
					APIToken: config.NewSecret("k"), BaseURL: "http://mailtrap.test",
					HTTP:       httpStatusClient(500, `{"errors":["server error"]}`),
					MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: true,
		},
		{
			name: "mailtrap/429 fails over",
			primary: func(*testing.T) Transport {
				return NewMailtrap(MailtrapConfig{
					APIToken: config.NewSecret("k"), BaseURL: "http://mailtrap.test",
					HTTP:       httpStatusClient(429, `{"errors":["too many requests"]}`),
					MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: true,
		},
		{
			name: "mailtrap/dial refused fails over",
			primary: func(*testing.T) Transport {
				return NewMailtrap(MailtrapConfig{
					APIToken: config.NewSecret("k"), BaseURL: "http://mailtrap.test",
					HTTP: httpErrClient(dialErr), MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: true,
		},
		{
			name: "mailtrap/dns error fails over",
			primary: func(*testing.T) Transport {
				return NewMailtrap(MailtrapConfig{
					APIToken: config.NewSecret("k"), BaseURL: "http://mailtrap.test",
					HTTP: httpErrClient(dnsErr), MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: true,
		},
		{
			name: "mailtrap/400 rejected does not fail over",
			primary: func(*testing.T) Transport {
				return NewMailtrap(MailtrapConfig{
					APIToken: config.NewSecret("k"), BaseURL: "http://mailtrap.test",
					HTTP:       httpStatusClient(400, `{"errors":["invalid address"]}`),
					MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: false,
		},
		{
			name: "mailtrap/200 success=false does not fail over",
			primary: func(*testing.T) Transport {
				return NewMailtrap(MailtrapConfig{
					APIToken: config.NewSecret("k"), BaseURL: "http://mailtrap.test",
					HTTP:       httpStatusClient(200, `{"success":false,"errors":["rejected"]}`),
					MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: false,
		},
		{
			name: "mailtrap/write reset after body sent does not fail over",
			primary: func(*testing.T) Transport {
				return NewMailtrap(MailtrapConfig{
					APIToken: config.NewSecret("k"), BaseURL: "http://mailtrap.test",
					HTTP: httpErrClient(writeReset), MaxRetries: 1, MaxBackoff: time.Millisecond,
				})
			},
			wantFailover: false,
		},
		{
			name: "mailtrap/missing token does not fail over",
			primary: func(*testing.T) Transport {
				return NewMailtrap(MailtrapConfig{BaseURL: "http://mailtrap.test"})
			},
			wantFailover: false,
		},

		// --- SMTP ---
		{
			name: "smtp/connection refused fails over",
			primary: func(*testing.T) Transport {
				return NewSMTP(SMTPConfig{Host: "127.0.0.1", Port: closedPort, Timeout: time.Second})
			},
			wantFailover: true,
		},
		{
			name: "smtp/banner 421 fails over",
			primary: func(t *testing.T) Transport {
				t.Helper()

				port := startScriptSMTP(t, scriptSMTP{banner: "421 4.3.2 service temporarily unavailable"})
				return NewSMTP(SMTPConfig{Host: "127.0.0.1", Port: port, InsecureSkipTLS: true})
			},
			wantFailover: true,
		},
		{
			name: "smtp/banner drop fails over",
			primary: func(t *testing.T) Transport {
				t.Helper()

				port := startScriptSMTP(t, scriptSMTP{dropAt: "banner"})
				return NewSMTP(SMTPConfig{Host: "127.0.0.1", Port: port, InsecureSkipTLS: true})
			},
			wantFailover: true,
		},
		{
			name: "smtp/missing starttls fails over",
			primary: func(t *testing.T) Transport {
				t.Helper()

				port := startScriptSMTP(t, scriptSMTP{starttls: false})
				return NewSMTP(SMTPConfig{Host: "127.0.0.1", Port: port})
			},
			wantFailover: true,
		},
		{
			name: "smtp/auth 535 does not fail over",
			primary: func(t *testing.T) Transport {
				t.Helper()

				port := startScriptSMTP(t, scriptSMTP{authReply: "535 5.7.8 authentication failed"})
				return NewSMTP(SMTPConfig{
					Host: "127.0.0.1", Port: port, Username: "u", Password: config.NewSecret("p"),
					InsecureSkipTLS: true,
				})
			},
			wantFailover: false,
		},
		{
			name: "smtp/rcpt 451 temporary failure fails over",
			primary: func(t *testing.T) Transport {
				t.Helper()

				port := startScriptSMTP(t, scriptSMTP{rcptReply: "451 4.7.1 try again later"})
				return NewSMTP(SMTPConfig{Host: "127.0.0.1", Port: port, InsecureSkipTLS: true})
			},
			wantFailover: true,
		},
		{
			name: "smtp/rcpt 550 user unknown does not fail over",
			primary: func(t *testing.T) Transport {
				t.Helper()

				port := startScriptSMTP(t, scriptSMTP{rcptReply: "550 5.1.1 user unknown"})
				return NewSMTP(SMTPConfig{Host: "127.0.0.1", Port: port, InsecureSkipTLS: true})
			},
			wantFailover: false,
		},
		{
			name: "smtp/data cmd 421 fails over",
			primary: func(t *testing.T) Transport {
				t.Helper()

				port := startScriptSMTP(t, scriptSMTP{dataReply: "421 shutting down"})
				return NewSMTP(SMTPConfig{Host: "127.0.0.1", Port: port, InsecureSkipTLS: true})
			},
			wantFailover: true,
		},
		{
			name: "smtp/data end 451 explicit rejection fails over",
			primary: func(t *testing.T) Transport {
				t.Helper()

				port := startScriptSMTP(t, scriptSMTP{endReply: "451 temporary local problem"})
				return NewSMTP(SMTPConfig{Host: "127.0.0.1", Port: port, InsecureSkipTLS: true})
			},
			wantFailover: true,
		},
		{
			name: "smtp/data end 554 spam rejected does not fail over",
			primary: func(t *testing.T) Transport {
				t.Helper()

				port := startScriptSMTP(t, scriptSMTP{endReply: "554 5.7.1 rejected as spam"})
				return NewSMTP(SMTPConfig{Host: "127.0.0.1", Port: port, InsecureSkipTLS: true})
			},
			wantFailover: false,
		},
		{
			name: "smtp/data end connection drop is ambiguous and does not fail over",
			primary: func(t *testing.T) Transport {
				t.Helper()

				port := startScriptSMTP(t, scriptSMTP{dropAt: "end"})
				return NewSMTP(SMTPConfig{Host: "127.0.0.1", Port: port, InsecureSkipTLS: true})
			},
			wantFailover: false,
		},
		{
			name: "smtp/data end timeout is ambiguous and does not fail over",
			primary: func(t *testing.T) Transport {
				t.Helper()

				port := startScriptSMTP(t, scriptSMTP{hangAt: "end"})
				return NewSMTP(SMTPConfig{
					Host: "127.0.0.1", Port: port, InsecureSkipTLS: true, Timeout: 60 * time.Millisecond,
				})
			},
			wantFailover: false,
		},
		{
			name: "smtp/quit error after 250 accept does not fail over",
			primary: func(t *testing.T) Transport {
				t.Helper()

				port := startScriptSMTP(t, scriptSMTP{dropAt: "quit"})
				return NewSMTP(SMTPConfig{Host: "127.0.0.1", Port: port, InsecureSkipTLS: true})
			},
			wantFailover: false,
		},
		{
			name: "smtp/invalid sender address does not fail over",
			primary: func(*testing.T) Transport {
				return NewSMTP(SMTPConfig{Host: "127.0.0.1", Port: closedPort, InsecureSkipTLS: true})
			},
			msg: func() *Message {
				m := failoverMsg()
				m.From = "not an address"
				return m
			},
			wantFailover: false,
		},

		// --- Custom / generic errors ---
		{
			name: "custom/unknown error does not fail over",
			primary: func(*testing.T) Transport {
				return &stubTransport{err: errors.New("something failed")}
			},
			wantFailover: false,
		},
		{
			name: "custom/dial error fails over",
			primary: func(*testing.T) Transport {
				return &stubTransport{err: dialErr}
			},
			wantFailover: true,
		},
		{
			name: "custom/dns error fails over",
			primary: func(*testing.T) Transport {
				return &stubTransport{err: dnsErr}
			},
			wantFailover: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			backup := NewArray()
			ft := Failover(tt.primary(t), backup)
			ft.SetLogger(slog.New(slog.DiscardHandler))

			msg := failoverMsg()
			if tt.msg != nil {
				msg = tt.msg()
			}

			err := ft.Send(t.Context(), msg)
			gotFailover := len(backup.Sent()) == 1

			if gotFailover != tt.wantFailover {
				t.Errorf("failover = %v (err=%v), want %v", gotFailover, err, tt.wantFailover)
			}

			if tt.wantFailover && err != nil {
				t.Errorf("Send() = %v after successful backup, want nil", err)
			}

			if !tt.wantFailover && err == nil {
				t.Errorf("Send() = nil when primary failed without failover, want error")
			}
		})
	}
}

func TestFailoverJoinsAllAttemptErrors(t *testing.T) {
	t.Parallel()

	err1 := &ResendError{Status: 503, Name: "unavailable", Message: "primary down"}
	err2 := &MailtrapError{Status: 429, Errors: []string{"rate limited"}}
	err3 := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}

	t1 := &stubTransport{err: err1}
	t2 := &stubTransport{err: err2}
	t3 := &stubTransport{err: err3}

	ft := Failover(t1, t2, t3)
	ft.SetLogger(slog.New(slog.DiscardHandler))

	err := ft.Send(t.Context(), failoverMsg())
	if err == nil {
		t.Fatal("Send() = nil, want joined error")
	}

	if !errors.Is(err, err1) || !errors.Is(err, err2) || !errors.Is(err, err3) {
		t.Errorf("Send() = %v, want all three attempt causes joined", err)
	}

	if t1.calls.Load() != 1 || t2.calls.Load() != 1 || t3.calls.Load() != 1 {
		t.Errorf("calls = [%d %d %d], want [1 1 1]", t1.calls.Load(), t2.calls.Load(), t3.calls.Load())
	}
}

func TestFailoverStopsOnNonFailoverBackupError(t *testing.T) {
	t.Parallel()

	err1 := &ResendError{Status: 503, Name: "unavailable", Message: "down"}
	err2 := &MailtrapError{Status: 422, Errors: []string{"bad recipient"}}
	t3 := NewArray()

	ft := Failover(&stubTransport{err: err1}, &stubTransport{err: err2}, t3)
	ft.SetLogger(slog.New(slog.DiscardHandler))

	err := ft.Send(t.Context(), failoverMsg())
	if !errors.Is(err, err1) || !errors.Is(err, err2) {
		t.Fatalf("Send() = %v, want both err1 and err2", err)
	}

	if len(t3.Sent()) != 0 {
		t.Errorf("third transport sent %d messages, want 0", len(t3.Sent()))
	}
}

func TestFailoverDoesNotSwitchWhenContextCanceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	backup := NewArray()

	primary := &stubTransport{fn: func(context.Context, *Message) error {
		cancel()
		return &ResendError{Status: 503, Name: "unavailable", Message: "down"}
	}}

	ft := Failover(primary, backup)
	ft.SetLogger(slog.New(slog.DiscardHandler))

	if err := ft.Send(ctx, failoverMsg()); err == nil {
		t.Fatal("Send() = nil, want error")
	}

	if len(backup.Sent()) != 0 {
		t.Errorf("backup received %d messages after ctx cancel, want 0", len(backup.Sent()))
	}
}

func TestSecurity_A09_FailoverLogRedactsMessageContent(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// Include a recipient address in upstream provider error text as well,
	// to verify even quoted upstream addresses are omitted from switch logs.
	primary := &stubTransport{err: &MailtrapError{
		Status: 503,
		Errors: []string{"upstream down for ada@example.com"},
	}}
	backup := NewArray()

	ft := Failover(primary, backup)
	ft.SetLogger(logger)

	msg := failoverMsg()
	if err := ft.Send(t.Context(), msg); err != nil {
		t.Fatalf("Send() = %v, want nil", err)
	}

	out := logs.String()
	if !strings.Contains(out, "failing over") || !strings.Contains(out, msg.ID) {
		t.Fatalf("log = %q, want failover switch record with message_id", out)
	}

	for _, secret := range []string{
		"Secret Reset Token",
		"topsecret",
		"ada@example.com",
		"orders@example.com",
		"cc@example.com",
		"secret-bcc@example.com",
		"header-secret-val",
		"reset-tag-secret",
	} {
		if strings.Contains(out, secret) {
			t.Errorf("failover log leaked %q: %s", secret, out)
		}
	}
}

func TestFailoverPanicsOnNilTransport(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"nil primary", func() { Failover(nil, NewArray()) }},
		{"nil backup", func() { Failover(NewArray(), nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			defer func() {
				if recover() == nil {
					t.Errorf("%s: did not panic", tc.name)
				}
			}()

			tc.fn()
		})
	}
}

func TestFailoverConcurrentAndNested(t *testing.T) {
	t.Parallel()

	inner := Failover(
		&stubTransport{err: &ResendError{Status: 503}},
		&stubTransport{err: &MailtrapError{Status: 429}},
	)
	inner.SetLogger(slog.New(slog.DiscardHandler))

	backup := NewArray()
	outer := Failover(inner, backup)
	outer.SetLogger(slog.New(slog.DiscardHandler))

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if err := outer.Send(t.Context(), failoverMsg()); err != nil {
				t.Errorf("Send() = %v", err)
			}
		})
	}

	wg.Wait()

	if got := len(backup.Sent()); got != 16 {
		t.Errorf("backup.Sent() = %d, want 16", got)
	}

	// Verify nested failover does NOT fail over if one branch had an ambiguous error.
	ambig := Failover(
		&stubTransport{err: &ResendError{Status: 503}},
		&stubTransport{err: &smtpError{phase: smtpDuringData, msg: "mail: smtp DATA end", err: io.EOF}},
	)
	ambig.SetLogger(slog.New(slog.DiscardHandler))

	b2 := NewArray()
	outerAmbig := Failover(ambig, b2)
	outerAmbig.SetLogger(slog.New(slog.DiscardHandler))

	if err := outerAmbig.Send(t.Context(), failoverMsg()); err == nil {
		t.Fatal("Send(nested ambiguous) = nil, want error")
	}

	if got := len(b2.Sent()); got != 0 {
		t.Errorf("b2.Sent() = %d, want 0 after ambiguous inner failure", got)
	}

	// Verify SMTP textproto error unwrapping still works.
	smtpErr := &smtpError{
		phase: smtpEnvelope,
		msg:   "mail: smtp RCPT TO",
		err:   &textproto.Error{Code: 550, Msg: "no such user"},
	}

	var te *textproto.Error
	if !errors.As(smtpErr, &te) || te.Code != 550 {
		t.Errorf("errors.As(smtpErr, *textproto.Error) = %v, want 550", te)
	}
}
