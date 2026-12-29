// Package ratelimit limits requests per key (token, user, IP). [Memory]
// uses GCRA, a smooth token bucket that needs one timestamp per key, and
// fits one process; [Window] counts fixed windows in a shared store (the
// database cache, so several servers on one SQL database share budgets);
// drivers/redis provides a shared GCRA limiter.
//
// [Middleware] applies a [Limiter] to a route, keyed by a [KeyFunc] such
// as [ByIP] or [ByToken]; it sets the RateLimit-* headers, answers 429
// with Retry-After and denies when the limiter fails. Apps build limiters
// with app.RateLimiters(), configured by RATE_LIMIT_STORE.
//
// See https://github.com/AlexGalhardo/vukem/blob/main/docs/subsystems.md.
package ratelimit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AlexGalhardo/vukem/errs"
	"github.com/AlexGalhardo/vukem/internal/gcra"
	"github.com/AlexGalhardo/vukem/internal/principal"
	"github.com/AlexGalhardo/vukem/web"
)

// Result is the outcome of one Allow call.
type Result struct {
	Allowed    bool
	Limit      int
	Remaining  int
	ResetAfter time.Duration // until the bucket is full again
	RetryAfter time.Duration // when denied: until the next request is allowed
}

// Limiter decides whether a request for key may proceed.
type Limiter interface {
	Allow(ctx context.Context, key string) (Result, error)
}

// Peeker is a [Limiter] that can answer without spending: Peek reports what
// Allow would say for key right now, and consumes nothing. [Memory] and
// [Window] implement it. Use it to refuse a client that is already out of
// credits before doing work for it (checking a credential), and spend with
// Allow only on the outcome you want to count (a failed login).
//
// Result.Allowed is whether the next Allow would pass, Remaining how many
// requests could still be admitted now, and RetryAfter, when not allowed,
// the wait until one would be. A Peek is not a reservation: another request
// may spend the credit before your Allow.
type Peeker interface {
	Limiter
	Peek(ctx context.Context, key string) (Result, error)
}

// Memory is an in-process GCRA limiter: a steady rate with bursts up to
// a ceiling ([NewMemory]: the whole window's limit; [NewMemoryBurst]: a
// separate burst).
type Memory struct {
	limit     int           // bucket capacity, reported as RateLimit-Limit
	interval  time.Duration // time per request at the steady rate
	tolerance time.Duration // how far ahead of the clock a key may run: limit * interval
	now       func() time.Time

	mu    sync.Mutex
	tat   map[string]time.Time // theoretical arrival time per key
	calls int
	// queue is the sweep cursor: every key of tat appears once in
	// queue[head:], so prune visits keys in a fixed order.
	queue []string
	head  int
}

const (
	pruneEvery = 64  // calls between sweeps
	pruneBatch = 256 // entries examined per sweep, held under the mutex
)

// NewMemory allows limit requests per window for each key. A window of
// zero or less is one second.
func NewMemory(limit int, window time.Duration) *Memory {
	limit = max(limit, 1)
	if window <= 0 {
		window = time.Second
	}

	return &Memory{
		limit:     limit,
		tolerance: window,
		interval:  max(window/time.Duration(limit), 1),
		now:       time.Now,
		tat:       map[string]time.Time{},
	}
}

// NewMemoryBurst allows rate requests per window at a steady pace and up
// to burst requests at once: NewMemoryBurst(1, time.Second, 5) lets a
// client send 5 requests back to back, then one per second. Values below
// 1 are raised to 1, and a window of zero or less is one second.
// RateLimit-Limit reports burst.
func NewMemoryBurst(rate int, window time.Duration, burst int) *Memory {
	rate, burst = max(rate, 1), max(burst, 1)

	m := NewMemory(rate, window)
	m.limit = burst
	m.tolerance = m.interval * time.Duration(burst)

	return m
}

// maxRawKey is the longest key [Memory] stores as is.
const maxRawKey = 128

// bucketKey returns the map key for key: one longer than maxRawKey is stored
// as its hash.
func bucketKey(key string) string {
	if len(key) <= maxRawKey {
		return key
	}

	// Keys come from requests: a long one is stored as its hash so a
	// client cannot make the map retain arbitrary bytes per bucket.
	sum := sha256.Sum256([]byte(key))
	// The NUL prefix keeps a raw key spelling "sha256:<hex>" out of
	// this bucket; request-derived keys cannot carry NUL.
	return "\x00sha256:" + hex.EncodeToString(sum[:])
}

// Peek implements [Peeker]: it reports what Allow would answer for key and
// stores nothing, so asking about a key never creates a bucket.
func (m *Memory) Peek(_ context.Context, key string) (Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	next, allowAt := gcra.Next(m.tat[bucketKey(key)], now, m.interval, m.tolerance)

	if now.Before(allowAt) {
		return Result{
			Limit:      m.limit,
			ResetAfter: next.Add(-m.interval).Sub(now),
			RetryAfter: allowAt.Sub(now),
		}, nil
	}

	return Result{
		Allowed:    true,
		Limit:      m.limit,
		Remaining:  min(int(now.Sub(allowAt)/m.interval)+1, m.limit),
		ResetAfter: next.Add(-m.interval).Sub(now),
	}, nil
}

// Allow implements Limiter. Keys longer than 128 bytes are stored as
// their SHA-256 hash.
func (m *Memory) Allow(_ context.Context, key string) (Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	key = bucketKey(key)
	now := m.now()

	m.calls++
	if m.calls%pruneEvery == 0 {
		m.prune(now)
	}

	next, allowAt := gcra.Next(m.tat[key], now, m.interval, m.tolerance)

	if now.Before(allowAt) {
		return Result{
			Limit:      m.limit,
			ResetAfter: next.Add(-m.interval).Sub(now),
			RetryAfter: allowAt.Sub(now),
		}, nil
	}

	if _, ok := m.tat[key]; !ok {
		m.queue = append(m.queue, key)
	}

	m.tat[key] = next
	remaining := int(now.Sub(allowAt) / m.interval)

	return Result{
		Allowed:    true,
		Limit:      m.limit,
		Remaining:  min(remaining, m.limit-1),
		ResetAfter: next.Sub(now),
	}, nil
}

// prune examines at most pruneBatch keys from the cursor and drops those
// whose bucket is full again, so a sweep never holds the mutex for the
// whole map; every key is visited within len(queue)/pruneBatch sweeps.
func (m *Memory) prune(now time.Time) {
	for range min(pruneBatch, len(m.queue)-m.head) {
		k := m.queue[m.head]
		m.head++

		if t, ok := m.tat[k]; !ok || !t.After(now) {
			delete(m.tat, k)
			continue
		}

		m.queue = append(m.queue, k)
	}

	// shortcut: compacting copies the live tail, O(len) once per half-consumed queue; upgrade to a ring if that shows up.
	if m.head > len(m.queue)/2 {
		m.queue = append(m.queue[:0], m.queue[m.head:]...)
		m.head = 0
	}
}

// KeyFunc picks the bucket for a request; "" skips limiting.
type KeyFunc func(r *http.Request) string

// DefaultIPv6Prefix is the IPv6 prefix length [ByIP] groups clients by
// when web.Services.IPv6Prefix is 0.
const DefaultIPv6Prefix = 64

// ByIP keys requests by client IP (honouring trusted proxies). IPv4 keys
// are per address (IPv4-mapped IPv6 counts as IPv4); IPv6 keys are per
// web.Services.IPv6Prefix network (default /64, RATE_LIMIT_IPV6_PREFIX in
// apps), because a client owning a /64 can pick a new address per request.
func ByIP(r *http.Request) string {
	s := web.ServicesFrom(r.Context())
	return "ip:" + IPKey(web.NewCtx(nil, r, s).IP(), s.IPv6Prefix)
}

// IPKey returns the per-client part of an IP rate-limit key: an IPv4
// address as is (IPv4-mapped IPv6 unmapped), an IPv6 address as its
// network of prefix bits ("2001:db8:1:2::/64"); a prefix outside 1-128
// means [DefaultIPv6Prefix]. A value that is not an IP is returned as is:
// it is still one stable key per peer. Custom KeyFuncs that combine the
// client IP with other parts (email, user) use it, or [ByIP], so IPv6
// clients cannot rotate addresses inside their /64.
func IPKey(ip string, prefix int) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}

	// ParseAddr accepts only the canonical dotted form for IPv4, so ip
	// is already the key.
	if addr.Is4() {
		return ip
	}

	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}

	bits := prefix
	if bits < 1 || bits > 128 {
		bits = DefaultIPv6Prefix
	}

	p, err := addr.WithZone("").Prefix(bits)
	if err != nil {
		return addr.String()
	}

	return p.String()
}

// ByToken keys requests by bearer token (hashed, never stored in clear),
// falling back to the client IP. Use it after authentication
// (auth.Required), behind an IP limit: before the token is verified, a
// client rotating made-up tokens gets a fresh bucket on every request.
func ByToken(r *http.Request) string {
	// Same parsing as auth.BearerToken (case-insensitive scheme), so a
	// request the guard accepts is never counted by IP instead.
	scheme, tok, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if tok = strings.TrimSpace(tok); strings.EqualFold(scheme, "Bearer") && tok != "" {
		sum := sha256.Sum256([]byte(tok))
		return "token:" + hex.EncodeToString(sum[:16])
	}

	return ByIP(r)
}

// ByUser keys requests by the user guard authenticated, falling back to
// the client IP for an unauthenticated one. Use it after authentication
// (auth.Required) for a limit that must count per account rather than per
// address or per token: "10 new API keys an hour" has to survive an
// attacker rotating addresses, and a session request carries no bearer
// token, so [ByToken] would key every session by IP.
//
// An anonymous caller gets its IP key, not a shared one: a constant key
// would let any caller exhaust everybody's budget, and an empty key makes
// [Middleware] pass the request through with no limit at all. Put an IP
// limit in front anyway when the route is reachable unauthenticated, the
// way [ByToken] needs one.
func ByUser(guard string) KeyFunc {
	return func(r *http.Request) string {
		if g, id, ok := principal.From(r.Context()); ok && g == guard {
			return "user:" + guard + ":" + id
		}

		return ByIP(r)
	}
}

// defaultJSONPeek is the maximum number of JSON body bytes [ByJSONField]
// reads when maxPeek <= 0.
const defaultJSONPeek int64 = 16 << 10

// peekedBody replays bytes already read from a request body while
// forwarding further reads and Close to the original body.
type peekedBody struct {
	io.Reader
	io.Closer
}

// ByJSONField keys requests by a top-level string field of a JSON object
// body (such as "email" on a JSON login or token route), falling back to
// [ByIP] when the request is not JSON, the body cannot be decoded within
// maxPeek bytes, or the field is missing, not a string, or empty.
//
// It peeks at most maxPeek bytes from r.Body (16 KiB when maxPeek <= 0)
// and restores the full body (including unread bytes past maxPeek and the
// original Close) so downstream handlers and body-size guards see the
// unmodified stream. When normalize is non-nil it transforms the extracted
// value before keying (for example strings.ToLower and strings.TrimSpace);
// an empty result falls back to [ByIP].
func ByJSONField(field string, maxPeek int64, normalize func(string) string) KeyFunc {
	if field == "" {
		return ByIP
	}

	if maxPeek <= 0 {
		maxPeek = defaultJSONPeek
	}

	return func(r *http.Request) string {
		if r.Body == nil || r.Body == http.NoBody || !web.IsJSONMediaType(r.Header.Get("Content-Type")) {
			return ByIP(r)
		}

		orig := r.Body
		buf, err := io.ReadAll(io.LimitReader(orig, maxPeek))
		r.Body = &peekedBody{Reader: io.MultiReader(bytes.NewReader(buf), orig), Closer: orig}

		if err != nil || len(buf) == 0 {
			return ByIP(r)
		}

		val, ok := extractJSONStringField(buf, field)
		if !ok {
			return ByIP(r)
		}

		if normalize != nil {
			val = normalize(val)
		}

		if val == "" {
			return ByIP(r)
		}

		return "json:" + field + ":" + val
	}
}

func extractJSONStringField(buf []byte, field string) (string, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(buf, &obj); err != nil {
		return "", false
	}

	raw, ok := obj[field]
	if !ok {
		return "", false
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", false
	}

	var val string
	if err := json.Unmarshal(trimmed, &val); err != nil || val == "" {
		return "", false
	}

	return val, true
}

// Middleware limits requests with l, keyed by key (ByIP when nil). It
// sets RateLimit-Limit/Remaining/Reset on every response and answers 429
// with Retry-After when the bucket is empty. A failing limiter denies the
// request (fail closed).
func Middleware(l Limiter, key KeyFunc) func(http.Handler) http.Handler {
	return MiddlewareWith(l, key, Options{})
}

// Options tunes MiddlewareWith.
type Options struct {
	// OnLimit writes the response for a denied request, for an app whose
	// errors share one envelope. It runs after the RateLimit-* headers and
	// Retry-After are set, so it may keep or overwrite them, and it must
	// write a response. The security event is recorded either way. A
	// failing limiter still answers 503 itself (fail closed). Nil writes
	// the default problem+json 429.
	OnLimit func(w http.ResponseWriter, r *http.Request, res Result)
}

// MiddlewareWith is Middleware with Options.
func MiddlewareWith(l Limiter, key KeyFunc, opts Options) func(http.Handler) http.Handler {
	if key == nil {
		key = ByIP
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// A key function may parse a multipart form (auth.ThrottleKeys);
			// net/http only cleans the connection's own request, and a 429
			// never reaches web.Ctx.Serve.
			defer func() {
				if f := r.MultipartForm; f != nil {
					_ = f.RemoveAll()
				}
			}()

			k := key(r)
			if k == "" {
				next.ServeHTTP(w, r)
				return
			}

			res, err := l.Allow(r.Context(), k)
			if err != nil {
				web.Fail(w, r, errs.Wrap(http.StatusServiceUnavailable, err))
				return
			}

			h := w.Header()
			h.Set("RateLimit-Limit", strconv.Itoa(res.Limit))
			h.Set("RateLimit-Remaining", strconv.Itoa(res.Remaining))
			h.Set("RateLimit-Reset", seconds(res.ResetAfter))

			if !res.Allowed {
				web.SecurityEvent(r, "ratelimit.exceeded", "key_kind", strings.SplitN(k, ":", 2)[0])

				if opts.OnLimit != nil {
					h.Set("Retry-After", seconds(res.RetryAfter))
					opts.OnLimit(w, r, res)

					return
				}

				web.Fail(w, r, errs.New(http.StatusTooManyRequests, "Too many requests.").
					WithHeader("Retry-After", seconds(res.RetryAfter)))

				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// seconds rounds up so clients never retry too early.
func seconds(d time.Duration) string {
	return strconv.Itoa(int(math.Ceil(d.Seconds())))
}
