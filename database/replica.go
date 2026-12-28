package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

const (
	replicaCooldown    = 10 * time.Second
	replicaPingTimeout = 2 * time.Second
)

type replica struct {
	pool           *sql.DB
	unhealthyUntil atomic.Int64 // UnixNano; 0 means healthy
}

func (r *replica) healthy(now time.Time) bool {
	until := r.unhealthyUntil.Load()
	return until == 0 || now.UnixNano() >= until
}

type (
	primaryCtxKey struct{}
	stickyCtxKey  struct{}
)

// WithReadReplicas configures one or more read replica URLs of the same
// dialect as the primary. Plain SELECT statements outside a transaction route
// to healthy replicas round-robin; writes, transactions, locking queries and
// statements with side effects stay on the primary. Drivers with custom Open
// or Close hooks are refused.
func WithReadReplicas(urls ...string) Option {
	return func(o *openOptions) { o.replicas = append(o.replicas, urls...) }
}

// WithPrimary returns a context that routes every read to the primary instead
// of a read replica.
func WithPrimary(ctx context.Context) context.Context {
	return context.WithValue(ctx, primaryCtxKey{}, true)
}

// WithStickyReads returns a context that starts reading from replicas and
// switches to the primary for the rest of the context's lifetime as soon as a
// write or non-read-only transaction runs on a DB with replicas. Each call
// creates a fresh sticky scope (one per HTTP request or queue job).
func WithStickyReads(ctx context.Context) context.Context {
	return context.WithValue(ctx, stickyCtxKey{}, new(atomic.Bool))
}

func usePrimary(ctx context.Context) bool {
	if ctx == nil {
		return false
	}

	if forced, ok := ctx.Value(primaryCtxKey{}).(bool); ok && forced {
		return true
	}

	if sticky, ok := ctx.Value(stickyCtxKey{}).(*atomic.Bool); ok && sticky.Load() {
		return true
	}

	return false
}

func (db *DB) markSticky(ctx context.Context) {
	if db.parent != nil || len(db.replicas) == 0 || ctx == nil {
		return
	}

	if sticky, ok := ctx.Value(stickyCtxKey{}).(*atomic.Bool); ok {
		sticky.Store(true)
	}
}

func (db *DB) clock() time.Time {
	if db.now != nil {
		return db.now()
	}

	return time.Now()
}

func (db *DB) replicaCooldownDuration() time.Duration {
	if db.cooldown > 0 {
		return db.cooldown
	}

	return replicaCooldown
}

func openReplicas(ctx context.Context, primaryURL string, o openOptions) ([]*replica, error) {
	if len(o.replicas) == 0 {
		return nil, nil
	}

	if isSQLite(primaryURL) {
		return openSQLiteReplicas(ctx, o.replicas, o.cfg)
	}

	scheme, _, _ := strings.Cut(primaryURL, "://")

	var drv *Driver

	for i := range o.drivers {
		if slices.Contains(o.drivers[i].Schemes, scheme) {
			drv = &o.drivers[i]
			break
		}
	}

	if drv == nil {
		return nil, fmt.Errorf("database: no driver for %q URLs", scheme)
	}

	if drv.Open != nil || drv.Close != nil {
		return nil, fmt.Errorf(
			"database: driver %q uses custom Open/Close hooks and does not support read replicas",
			drv.Dialect.Name(),
		)
	}

	return openGenericReplicas(ctx, *drv, o.replicas, o.cfg)
}

func openSQLiteReplicas(ctx context.Context, urls []string, cfg Config) ([]*replica, error) {
	if !sqliteLinked {
		return nil, errors.New("database: SQLite is not linked into this binary (built with -tags vukem_nosqlite)")
	}

	return openEachReplica(urls, func(i int, raw string) (*replica, error) {
		return openSQLiteReplica(ctx, i, raw, cfg)
	})
}

// openEachReplica opens every URL in order. When one fails, the pools already
// open are closed.
func openEachReplica(urls []string, open func(i int, raw string) (*replica, error)) ([]*replica, error) {
	replicas := make([]*replica, 0, len(urls))

	for i, raw := range urls {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return nil, errors.Join(
				fmt.Errorf("database: read replica %d url must not be empty", i+1),
				closeReplicas(replicas),
			)
		}

		r, err := open(i, raw)
		if err != nil {
			return nil, errors.Join(err, closeReplicas(replicas))
		}

		replicas = append(replicas, r)
	}

	return replicas, nil
}

func openSQLiteReplica(ctx context.Context, i int, raw string, cfg Config) (*replica, error) {
	if !isSQLite(raw) {
		return nil, fmt.Errorf("database: read replica %d must use the sqlite dialect like the primary", i+1)
	}

	rdsn, _ := sqliteDSN(raw, false)

	pool, err := sql.Open("sqlite", rdsn)
	if err != nil {
		return nil, fmt.Errorf("database: open sqlite read replica %d: %w", i+1, err)
	}

	pool.SetMaxOpenConns(max(cfg.MaxOpen, 1))
	pool.SetMaxIdleConns(max(cfg.MaxIdle, 1))
	pool.SetConnMaxLifetime(cfg.MaxLifetime)
	pool.SetConnMaxIdleTime(cfg.MaxIdleTime)

	if err := pool.PingContext(ctx); err != nil {
		_ = pool.Close()

		if dir, missing := sqliteMissingDir(raw); missing {
			return nil, fmt.Errorf(
				"database: connect sqlite read replica %d: directory %s does not exist (create it first): %w",
				i+1,
				dir,
				err,
			)
		}

		return nil, fmt.Errorf("database: connect sqlite read replica %d: %w", i+1, err)
	}

	return &replica{pool: pool}, nil
}

func openGenericReplicas(ctx context.Context, d Driver, urls []string, cfg Config) ([]*replica, error) {
	return openEachReplica(urls, func(i int, raw string) (*replica, error) {
		return openGenericReplica(ctx, d, i, raw, cfg)
	})
}

func openGenericReplica(ctx context.Context, d Driver, i int, raw string, cfg Config) (*replica, error) {
	scheme, _, _ := strings.Cut(raw, "://")
	if !slices.Contains(d.Schemes, scheme) {
		return nil, fmt.Errorf(
			"database: read replica %d scheme %q does not match primary dialect %q",
			i+1,
			scheme,
			d.Dialect.Name(),
		)
	}

	dsn := raw

	if d.DSN != nil {
		var err error
		if dsn, err = d.DSN(raw); err != nil {
			return nil, fmt.Errorf("database: %s read replica %d url: %w", d.Dialect.Name(), i+1, err)
		}
	}

	pool, err := sql.Open(d.SQLName, dsn)
	if err != nil {
		return nil, fmt.Errorf("database: open %s read replica %d: %w", d.Dialect.Name(), i+1, err)
	}

	pool.SetMaxOpenConns(cfg.MaxOpen)
	pool.SetMaxIdleConns(cfg.MaxIdle)
	pool.SetConnMaxLifetime(cfg.MaxLifetime)
	pool.SetConnMaxIdleTime(cfg.MaxIdleTime)

	if err := pool.PingContext(ctx); err != nil {
		_ = pool.Close()

		return nil, fmt.Errorf("database: connect %s read replica %d: %w", d.Dialect.Name(), i+1, err)
	}

	return &replica{pool: pool}, nil
}

func closeReplicas(replicas []*replica) error {
	var errs []error
	for _, r := range replicas {
		errs = append(errs, r.pool.Close())
	}

	return errors.Join(errs...)
}

func (db *DB) pingReplica(ctx context.Context, r *replica) error {
	pingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), replicaPingTimeout)
	defer cancel()

	return r.pool.PingContext(pingCtx)
}

func (db *DB) markReplicaUnhealthy(ctx context.Context, idx int, r *replica) {
	cd := db.replicaCooldownDuration()
	r.unhealthyUntil.Store(db.clock().Add(cd).UnixNano())
	db.log.WarnContext(ctx, "database: read replica unhealthy, taking out of rotation",
		"replica", idx, "cooldown", cd)
}

func (db *DB) queryReplica(ctx context.Context, query string, args []any) (*sql.Rows, error) {
	obs := db.observer()
	n := len(db.replicas)
	start := int((db.nextReplica.Add(1) - 1) % uint64(n)) //nolint:gosec // n > 0
	now := db.clock()

	for i := range n {
		idx := (start + i) % n
		r := db.replicas[idx]

		if !r.healthy(now) {
			continue
		}

		rows, err := observeRows(ctx, db.log, obs, r.pool.QueryContext, query, args)
		if err == nil || ctx.Err() != nil {
			return rows, err
		}

		if db.pingReplica(ctx, r) == nil {
			return rows, err
		}

		db.markReplicaUnhealthy(ctx, idx, r)
	}

	db.log.WarnContext(ctx, "database: no healthy read replicas, falling back to primary")

	return observeRows(ctx, db.log, obs, db.reader.QueryContext, query, args)
}

func (db *DB) queryRowReplica(ctx context.Context, query string, args []any) *sql.Row {
	obs := db.observer()
	n := len(db.replicas)
	start := int((db.nextReplica.Add(1) - 1) % uint64(n)) //nolint:gosec // n > 0
	now := db.clock()

	for i := range n {
		idx := (start + i) % n
		r := db.replicas[idx]

		if !r.healthy(now) {
			continue
		}

		row := observeRow(ctx, db.log, obs, r.pool.QueryRowContext, query, args)
		if err := row.Err(); err == nil || ctx.Err() != nil {
			return row
		}

		if db.pingReplica(ctx, r) == nil {
			return row
		}

		db.markReplicaUnhealthy(ctx, idx, r)
	}

	db.log.WarnContext(ctx, "database: no healthy read replicas, falling back to primary")

	return observeRow(ctx, db.log, obs, db.reader.QueryRowContext, query, args)
}

// isReplicaSafe reports whether query is a single plain SELECT statement
// without row locks, RETURNING, INTO, sequence/locking calls, or a semicolon
// separating another statement. Unrecognised syntax (unterminated quotes or
// comments, MySQL executable comments) fails closed to false (primary).
func isReplicaSafe(query, family string) bool {
	var (
		first    string
		prevWord string
		safe     = true
	)

	ok := lexReplicaSQL(query, family == "mysql", func(w string, call, quoted, punct bool) bool {
		if punct {
			if first == "" {
				// Leading punctuation such as "(" does not start with SELECT.
				safe = false
				return false
			}

			prevWord = ""

			return true
		}

		if first == "" {
			if quoted || w != "select" {
				safe = false
				return false
			}

			first = w
			prevWord = w

			return true
		}

		if unsafeReplicaToken(w, prevWord, call, quoted) {
			safe = false
			return false
		}

		if quoted {
			prevWord = ""
		} else {
			prevWord = w
		}

		return true
	})

	return ok && safe && first == "select"
}

// startsWithSelect reports whether query begins with SELECT (ignoring leading
// whitespace and comments).
func startsWithSelect(query, family string) bool {
	isSelect := false

	lexReplicaSQL(query, family == "mysql", func(w string, _, quoted, punct bool) bool {
		isSelect = !punct && !quoted && w == "select"
		return false
	})

	return isSelect
}

func unsafeReplicaToken(w, prevWord string, call, quoted bool) bool {
	if call && (w == "nextval" || w == "setval" || w == "pg_notify" || strings.Contains(w, "_lock")) {
		return true
	}

	if quoted {
		return false
	}

	switch w {
	case "returning", "into", "nextval", "setval":
		return true
	case "update", "share", "no", "key":
		return prevWord == "for"
	case "in":
		return prevWord == "lock"
	default:
		return false
	}
}

const (
	sqlNotComment = -1
	sqlRefuse     = -2
)

// lexReplicaSQL walks SQL tokens and returns false if the input holds multiple
// statements or syntax it cannot follow (unterminated quotes/comments, MySQL
// executable comments). fn returns false to stop early.
func lexReplicaSQL(
	text string,
	backslash bool,
	fn func(word string, call, quoted, punct bool) bool,
) bool {
	ended := false

	for i := 0; i < len(text); {
		if end := sqlCommentEnd(text, i, backslash); end != sqlNotComment {
			if end == sqlRefuse {
				return false
			}

			i = end

			continue
		}

		switch c := text[i]; {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
			continue
		case c == ';':
			ended = true
			i++

			continue
		case ended:
			return false
		}

		tok, next := readSQLToken(text, i, backslash)
		if next == sqlRefuse {
			return false
		}

		if !fn(tok.word, tok.call, tok.quoted, tok.punct) {
			return true
		}

		i = next
	}

	return true
}

// sqlToken is a word, a quoted identifier or, with punct set, anything else
// (a string literal, a number, an operator).
type sqlToken struct {
	word                string
	call, quoted, punct bool
}

// readSQLToken reads the token at i and returns the index after it, or
// sqlRefuse when the token has no end.
func readSQLToken(text string, i int, backslash bool) (tok sqlToken, next int) {
	switch c := text[i]; {
	case c == '\'' || c == '"' || c == '`':
		j := sqlClosingQuote(text, i, backslash)
		if j < 0 {
			return sqlToken{}, sqlRefuse
		}

		if c == '\'' {
			return sqlToken{punct: true}, j + 1
		}

		return sqlToken{word: strings.ToLower(text[i+1 : j]), call: sqlCallFollows(text, j+1), quoted: true}, j + 1
	case c == '$':
		j := sqlDollarEnd(text, i)
		if j == sqlRefuse {
			return sqlToken{}, sqlRefuse
		}

		return sqlToken{punct: true}, max(j, i+1)
	case isSQLWordStart(c):
		j := sqlWordEnd(text, i)
		return sqlToken{word: strings.ToLower(text[i:j]), call: sqlCallFollows(text, j)}, j
	default:
		return sqlToken{punct: true}, i + 1
	}
}

func sqlCommentEnd(text string, i int, backslash bool) int {
	switch {
	case strings.HasPrefix(text[i:], "--") && (!backslash || sqlEndsOrSpaced(text, i+2)):
		if j := strings.IndexByte(text[i:], '\n'); j >= 0 {
			return i + j + 1
		}

		return len(text)
	case strings.HasPrefix(text[i:], "/*"):
		j := strings.Index(text[i+2:], "*/")
		if j < 0 || strings.HasPrefix(text[i:], "/*!") {
			return sqlRefuse
		}

		return i + 2 + j + 2
	default:
		return sqlNotComment
	}
}

func sqlCallFollows(text string, i int) bool {
	for i < len(text) {
		if text[i] <= ' ' {
			i++
			continue
		}

		if end := sqlCommentEnd(text, i, false); end >= 0 {
			i = end
			continue
		}

		return text[i] == '('
	}

	return false
}

func sqlWordEnd(text string, i int) int {
	j := i + 1
	for j < len(text) && (isSQLWordStart(text[j]) || text[j] >= '0' && text[j] <= '9' || text[j] == '$') {
		j++
	}

	return j
}

func isSQLWordStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func sqlEndsOrSpaced(text string, i int) bool { return i >= len(text) || text[i] <= ' ' }

func sqlClosingQuote(text string, i int, backslash bool) int {
	q := text[i]

	for j := i + 1; j < len(text); j++ {
		switch text[j] {
		case '\\':
			if backslash {
				j++
			}
		case q:
			return j
		}
	}

	return -1
}

func sqlDollarEnd(text string, i int) int {
	j := i + 1
	for j < len(text) && (isSQLWordStart(text[j]) || text[j] >= '0' && text[j] <= '9') {
		j++
	}

	if j >= len(text) || text[j] != '$' {
		return -1
	}

	tag := text[i : j+1]

	k := strings.Index(text[j+1:], tag)
	if k < 0 {
		return sqlRefuse
	}

	return j + 1 + k + len(tag)
}
