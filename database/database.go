// Package database manages SQL connections for Vukem: dialects, SQLite
// defaults (WAL, busy timeout, foreign keys, a single-connection writer pool
// beside a reader pool), PostgreSQL and MySQL through driver modules, and
// transactions that roll back on error or panic.
//
// [Open] turns a DATABASE_URL into a [*DB]; [DB.Tx] and [RunInTx] run a
// function in a [*Tx]. Both satisfy [Executor], the interface that the orm
// and schema packages accept, so the same code runs inside or outside a
// transaction. A [Manager] holds named connections. Apps get the default
// connection, opened from configuration, with app.DB().
//
// See https://github.com/AlexGalhardo/vukem/blob/main/docs/database.md.
package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Dialect describes SQL differences between databases.
type Dialect interface {
	// Name is "sqlite", "postgres" or "mysql".
	Name() string
	// Placeholder returns the n-th (1-based) bind placeholder.
	Placeholder(n int) string
	// Quote quotes an identifier (already validated by callers).
	Quote(ident string) string
}

type sqliteDialect struct{}

func (sqliteDialect) Name() string              { return "sqlite" }
func (sqliteDialect) Placeholder(int) string    { return "?" }
func (sqliteDialect) Quote(ident string) string { return quoteIdent(ident) }

type postgresDialect struct{}

func (postgresDialect) Name() string              { return "postgres" }
func (postgresDialect) Placeholder(n int) string  { return fmt.Sprintf("$%d", n) }
func (postgresDialect) Quote(ident string) string { return quoteIdent(ident) }

// mysqlDialect covers MySQL 8 and MariaDB 11: ? placeholders and
// backtick-quoted identifiers.
type mysqlDialect struct{}

func (mysqlDialect) Name() string              { return "mysql" }
func (mysqlDialect) Placeholder(int) string    { return "?" }
func (mysqlDialect) Quote(ident string) string { return quoteWith(ident, "`") }

// SQLite, Postgres and MySQL are the built-in dialects; Postgres and MySQL
// connect through their driver modules.
var (
	SQLite   Dialect = sqliteDialect{}
	Postgres Dialect = postgresDialect{}
	MySQL    Dialect = mysqlDialect{}
)

func quoteIdent(ident string) string { return quoteWith(ident, `"`) }

// quoteWith quotes each dot-separated part, doubling embedded quote chars.
func quoteWith(ident, q string) string {
	parts := strings.Split(ident, ".")
	for i, p := range parts {
		parts[i] = q + strings.ReplaceAll(p, q, q+q) + q
	}

	return strings.Join(parts, ".")
}

// Executor runs SQL; *DB and *Tx implement it, so ORM and schema code works
// inside and outside transactions.
type Executor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	Dialect() Dialect
}

// Driver connects a dialect to a database/sql driver. PostgreSQL's comes
// from the drivers/postgres module: database.Open(ctx, url, postgres.Driver()).
type Driver struct {
	// SQLName is the database/sql driver name ("pgx").
	SQLName string
	// Dialect is the SQL dialect.
	Dialect Dialect
	// Schemes are the URL schemes the driver accepts ("postgres").
	Schemes []string
	// DSN, when set, turns the URL into the database/sql driver's data
	// source name (MySQL's driver does not take URLs). Its errors must not
	// echo the URL, which may hold a password. DSN is ignored when Open is
	// set: Open receives the raw URL.
	DSN func(rawURL string) (string, error)
	// IsUniqueViolation reports whether err is the driver's unique or
	// primary key violation. Optional: without it the error is matched by
	// its SQLSTATE method, then by the text the built-in drivers produce.
	IsUniqueViolation func(err error) bool
	// Open, when set, replaces sql.Open(SQLName, dsn): the driver returns a
	// ready *sql.DB and owns its pool settings (Config limits are not
	// applied). rawURL is the DATABASE_URL. Its errors must not echo it.
	Open func(ctx context.Context, rawURL string) (*sql.DB, error)
	// Close, when set, runs before the pool closes (a final sync, say). It
	// also runs when the connection check right after Open fails, so the
	// driver can release what Open created.
	Close func(ctx context.Context) error
}

// Config tunes connection pools.
type Config struct {
	MaxOpen     int
	MaxIdle     int
	MaxLifetime time.Duration
	MaxIdleTime time.Duration
	Log         *slog.Logger
}

// DB is a connection with its dialect. For SQLite, writes and transactions
// go to a single-connection writer pool and reads to a reader pool, which
// avoids SQLITE_BUSY under concurrency.
type DB struct {
	dialect     Dialect
	family      string
	writer      *sql.DB
	reader      *sql.DB
	replicas    []*replica
	nextReplica atomic.Uint64
	log         *slog.Logger
	enc         Encrypter
	obs         QueryObserver
	uniq        func(error) bool
	// closeFn is Driver.Close, wrapped to run once.
	closeFn func() error
	// parent is set on Primary() views so they read observers from the
	// original DB, do not pin sticky contexts, and treat Close as a no-op.
	parent   *DB
	now      func() time.Time
	cooldown time.Duration
}

// Encrypter seals and opens column values for orm.Encrypted;
// *crypt.Encrypter implements it. ad (additional data) binds a value to
// its table and column.
type Encrypter interface {
	Seal(plaintext, ad []byte) string
	Open(token string, ad []byte) ([]byte, error)
}

// Open connects to url:
//   - SQLite: "file:storage/app.db", "sqlite:storage/app.db", ":memory:";
//   - other schemes need their Driver (e.g. postgres.Driver()).
func Open(ctx context.Context, rawURL string, opts ...Option) (*DB, error) {
	o := openOptions{cfg: Config{MaxOpen: 10, MaxIdle: 5, MaxLifetime: 30 * time.Minute, MaxIdleTime: 5 * time.Minute}}
	for _, opt := range opts {
		opt(&o)
	}

	if o.cfg.Log == nil {
		o.cfg.Log = slog.Default()
	}

	db, err := openURL(ctx, rawURL, o)
	if err != nil {
		return nil, err
	}

	replicas, err := openReplicas(ctx, rawURL, o)
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	db.family = familyOf(db.dialect)
	db.replicas = replicas
	db.enc = o.enc
	db.obs = o.obs

	return db, nil
}

func openURL(ctx context.Context, rawURL string, o openOptions) (*DB, error) {
	if isSQLite(rawURL) {
		return openSQLite(ctx, rawURL, o.cfg)
	}

	scheme, _, _ := strings.Cut(rawURL, "://")

	for _, d := range o.drivers {
		if slices.Contains(d.Schemes, scheme) {
			return openGeneric(ctx, d, rawURL, o.cfg)
		}
	}

	return nil, fmt.Errorf("database: no driver for %q URLs (import the driver module and pass its Driver)", scheme)
}

type openOptions struct {
	cfg      Config
	drivers  []Driver
	enc      Encrypter
	obs      QueryObserver
	replicas []string
}

// WithEncrypter makes orm.Encrypted columns readable and writable through
// this connection (apps pass app.Crypt). Without it, writing or reading an
// Encrypted column fails.
func WithEncrypter(e Encrypter) Option { return func(o *openOptions) { o.enc = e } }

// Option configures Open.
type Option func(*openOptions)

// WithDriver registers a non-SQLite driver for this Open call.
func WithDriver(d Driver) Option { return func(o *openOptions) { o.drivers = append(o.drivers, d) } }

// SQLiteDesktopConfig returns a connection pool configuration tuned for
// local-first desktop apps combining SQLite (WAL, busy_timeout=5000,
// synchronous=NORMAL, foreign_keys=ON) with concurrent background workers:
// Open always isolates writes onto a single writer connection and calibrates
// the read-only reader pool with these limits.
func SQLiteDesktopConfig() Config {
	return Config{
		MaxOpen:     4,
		MaxIdle:     2,
		MaxLifetime: 0,
		MaxIdleTime: 2 * time.Minute,
	}
}

// WithSQLiteDesktopDefaults configures Open with [SQLiteDesktopConfig],
// keeping SQLite's built-in WAL, 5s busy_timeout, synchronous=NORMAL,
// foreign_keys=ON, and single-writer / multi-reader pool layout calibrated for
// local-first desktop applications.
func WithSQLiteDesktopDefaults() Option {
	return WithConfig(SQLiteDesktopConfig())
}

// WithConfig sets pool limits and the logger.
func WithConfig(c Config) Option {
	return func(o *openOptions) {
		if c.MaxOpen > 0 {
			o.cfg.MaxOpen = c.MaxOpen
		}

		if c.MaxIdle > 0 {
			o.cfg.MaxIdle = c.MaxIdle
		}

		if c.MaxLifetime > 0 {
			o.cfg.MaxLifetime = c.MaxLifetime
		}

		if c.MaxIdleTime > 0 {
			o.cfg.MaxIdleTime = c.MaxIdleTime
		}

		if c.Log != nil {
			o.cfg.Log = c.Log
		}
	}
}

func isSQLite(u string) bool {
	return u == ":memory:" || strings.HasPrefix(u, "file:") || strings.HasPrefix(u, "sqlite:")
}

// sqlitePragmas are applied to every SQLite connection (docs/database.md).
var sqlitePragmas = []string{
	"journal_mode(WAL)",
	"busy_timeout(5000)",
	"foreign_keys(1)",
	"synchronous(NORMAL)",
	"temp_store(MEMORY)",
}

func sqliteDSN(rawURL string, write bool) (dsn string, memory bool) {
	path := strings.TrimPrefix(strings.TrimPrefix(rawURL, "sqlite:"), "file:")
	path, query, _ := strings.Cut(path, "?")

	memory = path == ":memory:" || strings.Contains(query, "mode=memory")

	vals, _ := url.ParseQuery(query)

	// A pragma the URL already sets wins: the driver runs them in order, so
	// adding ours after it would silently undo the caller (for example
	// _pragma=synchronous(FULL), or the synchronous=FULL form).
	set := make(map[string]bool)
	for _, p := range vals["_pragma"] {
		name := p
		if i := strings.IndexAny(p, "(="); i >= 0 {
			name = p[:i]
		}

		set[strings.ToLower(strings.TrimSpace(name))] = true
	}

	for _, p := range sqlitePragmas {
		name, _, _ := strings.Cut(p, "(")
		if set[name] {
			continue
		}

		if memory && name == "journal_mode" {
			continue // WAL does not apply to in-memory databases
		}

		vals.Add("_pragma", p)
	}

	if write {
		vals.Set("_txlock", "immediate")
	} else if !memory {
		vals.Set("mode", "ro")
	}

	return "file:" + path + "?" + vals.Encode(), memory
}

// sqliteMissingDir reports the directory of a file database that does not
// exist: SQLite only says "unable to open database file (14)" for it.
func sqliteMissingDir(rawURL string) (string, bool) {
	path := strings.TrimPrefix(strings.TrimPrefix(rawURL, "sqlite:"), "file:")
	path, _, _ = strings.Cut(path, "?")

	if path == "" || path == ":memory:" {
		return "", false
	}

	dir := filepath.Dir(path)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return dir, true
	}

	return "", false
}

func openSQLite(ctx context.Context, rawURL string, cfg Config) (*DB, error) {
	if !sqliteLinked {
		return nil, errors.New("database: SQLite is not linked into this binary (built with -tags vukem_nosqlite); " +
			"rebuild without the tag or set DATABASE_URL to another driver")
	}

	wdsn, memory := sqliteDSN(rawURL, true)

	writer, err := sql.Open("sqlite", wdsn)
	if err != nil {
		return nil, fmt.Errorf("database: open sqlite: %w", err)
	}

	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)
	writer.SetConnMaxLifetime(0)

	if err := writer.PingContext(ctx); err != nil {
		_ = writer.Close()

		if dir, missing := sqliteMissingDir(rawURL); missing {
			return nil, fmt.Errorf(
				"database: connect sqlite: directory %s does not exist (create it first): %w",
				dir,
				err,
			)
		}

		return nil, fmt.Errorf("database: connect sqlite: %w", err)
	}

	db := &DB{dialect: SQLite, writer: writer, reader: writer, log: cfg.Log}

	if memory {
		// An in-memory database lives in one connection; share it.
		return db, nil
	}

	rdsn, _ := sqliteDSN(rawURL, false)

	reader, err := sql.Open("sqlite", rdsn)
	if err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("database: open sqlite reader: %w", err)
	}

	reader.SetMaxOpenConns(max(cfg.MaxOpen, 1))
	reader.SetMaxIdleConns(max(cfg.MaxIdle, 1))
	reader.SetConnMaxIdleTime(cfg.MaxIdleTime)
	db.reader = reader

	return db, nil
}

func openGeneric(ctx context.Context, d Driver, rawURL string, cfg Config) (*DB, error) {
	caps, ok := CapabilitiesOf(d.Dialect)
	if !ok {
		return nil, fmt.Errorf(
			"database: dialect %q does not describe its capabilities (implement database.Capable)", d.Dialect.Name())
	}

	if !slices.Contains([]string{"sqlite", "postgres", "mysql"}, caps.Family) {
		return nil, fmt.Errorf(
			"database: dialect %q reports Family %q; it must be sqlite, postgres or mysql",
			d.Dialect.Name(),
			caps.Family,
		)
	}

	dsn := rawURL

	if d.DSN != nil && d.Open == nil {
		var err error
		if dsn, err = d.DSN(rawURL); err != nil {
			return nil, fmt.Errorf("database: %s url: %w", d.Dialect.Name(), err)
		}
	}

	var (
		conn *sql.DB
		err  error
	)

	if d.Open != nil {
		conn, err = d.Open(ctx, rawURL)
	} else {
		conn, err = sql.Open(d.SQLName, dsn)
	}

	if err != nil {
		return nil, fmt.Errorf("database: open %s: %w", d.Dialect.Name(), err)
	}

	if d.Open == nil {
		conn.SetMaxOpenConns(cfg.MaxOpen)
		conn.SetMaxIdleConns(cfg.MaxIdle)
		conn.SetConnMaxLifetime(cfg.MaxLifetime)
		conn.SetConnMaxIdleTime(cfg.MaxIdleTime)
	}

	if err := conn.PingContext(ctx); err != nil {
		// A driver that opened its own pool may hold more than the pool
		// (a sync handle): let it release that too.
		if d.Close != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), driverCloseTimeout)
			_ = d.Close(closeCtx)

			cancel()
		}

		_ = conn.Close()

		return nil, fmt.Errorf("database: connect %s: %w", d.Dialect.Name(), err)
	}

	db := &DB{dialect: d.Dialect, writer: conn, reader: conn, log: cfg.Log, uniq: d.IsUniqueViolation}

	if d.Close != nil {
		db.closeFn = sync.OnceValue(func() error {
			ctx, cancel := context.WithTimeout(context.Background(), driverCloseTimeout)
			defer cancel()

			return d.Close(ctx)
		})
	}

	return db, nil
}

// driverCloseTimeout bounds Driver.Close, which may reach the network.
const driverCloseTimeout = 10 * time.Second

// FromSQL wraps an existing *sql.DB (tests, sqlc interop).
func FromSQL(conn *sql.DB, dialect Dialect) *DB {
	return &DB{
		dialect: dialect,
		family:  familyOf(dialect),
		writer:  conn,
		reader:  conn,
		log:     slog.Default(),
	}
}

func familyOf(d Dialect) string {
	if caps, ok := CapabilitiesOf(d); ok {
		return caps.Family
	}

	return ""
}

// Primary returns a view of db without read replicas: reads always go to the
// primary, and writes through the view do not pin sticky-read contexts. The
// view shares db's primary pools and query observers; closing it is a no-op
// (close the original DB).
func (db *DB) Primary() *DB {
	if db == nil {
		return nil
	}

	if db.parent != nil {
		return db
	}

	return &DB{
		dialect: db.dialect,
		family:  db.family,
		writer:  db.writer,
		reader:  db.reader,
		log:     db.log,
		enc:     db.enc,
		uniq:    db.uniq,
		parent:  db,
	}
}

// Dialect implements Executor.
func (db *DB) Dialect() Dialect { return db.dialect }

// UniqueViolation reports whether err is a unique or primary key violation
// on this connection's driver.
func (db *DB) UniqueViolation(err error) bool { return uniqueViolation(db.uniq, err) }

// uniqueViolation decides by the driver's own hook, then by the SQLSTATE of
// the error (PostgreSQL: 23505), then by the extended result code of the
// built-in SQLite driver, then by the leading "Error 1062 (" that
// go-sql-driver/mysql gives ER_DUP_ENTRY. Text inside a message (a column
// value that happens to say "duplicate key") never counts.
func uniqueViolation(hook func(error) bool, err error) bool {
	if err == nil {
		return false
	}

	if hook != nil {
		return hook(err)
	}

	if s, ok := errors.AsType[interface {
		error
		SQLState() string
	}](err); ok {
		return s.SQLState() == "23505"
	}

	if c, ok := errors.AsType[interface {
		error
		Code() int
	}](err); ok {
		// SQLITE_CONSTRAINT_UNIQUE and SQLITE_CONSTRAINT_PRIMARYKEY.
		return c.Code() == 2067 || c.Code() == 1555
	}

	return textUnique(err)
}

// textUnique looks for the leading text of a unique violation at every level
// of the wrap chain: go-sql-driver/mysql's "Error 1062 (" and the SQLite
// wording that drivers without an error code (turso) keep. Only a prefix
// counts, so a column value that says "duplicate key" never matches.
func textUnique(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		msg := err.Error()
		if strings.HasPrefix(msg, "Error 1062 (") ||
			strings.HasPrefix(msg, "UNIQUE constraint failed") ||
			strings.HasPrefix(msg, "PRIMARY KEY constraint failed") {
			return true
		}
	}

	return false
}

// IsUnique reports whether err is a unique or primary key violation from any
// supported driver, without an executor: an app that wraps the Executor keeps
// the check. It recognises PostgreSQL (SQLSTATE 23505), the built-in SQLite
// driver (extended codes), MySQL and MariaDB (error 1062) and Turso (the
// SQLite wording). Prefer DB.UniqueViolation when the *DB is at hand: it asks
// the driver's own hook first.
func IsUnique(err error) bool { return uniqueViolation(nil, err) }

// Encrypter returns the encrypter set with WithEncrypter, or nil.
func (db *DB) Encrypter() Encrypter { return db.enc }

// SQL returns the writer *sql.DB for libraries such as sqlc.
func (db *DB) SQL() *sql.DB { return db.writer }

// ExecContext runs a statement on the writer pool.
func (db *DB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	db.markSticky(ctx)

	obs := db.observer()
	if obs == nil {
		return db.writer.ExecContext(ctx, query, args...)
	}

	start := time.Now()
	res, err := db.writer.ExecContext(ctx, query, args...)
	notify(ctx, db.log, obs, Query{SQL: query, Args: args, Duration: time.Since(start), Err: err})

	return res, err
}

// QueryContext runs a query on a read replica when configured and safe, else
// on the primary reader pool.
func (db *DB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if len(db.replicas) > 0 && !usePrimary(ctx) && isReplicaSafe(query, db.family) {
		return db.queryReplica(ctx, query, args)
	}

	return observeRows(ctx, db.log, db.observer(), db.reader.QueryContext, query, args)
}

// QueryRowContext runs a single-row query on a read replica when configured
// and safe, else on the primary reader pool; statements with RETURNING go to
// the writer pool.
func (db *DB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if len(db.replicas) > 0 {
		if !usePrimary(ctx) && isReplicaSafe(query, db.family) {
			return db.queryRowReplica(ctx, query, args)
		}

		if !isReplicaSafe(query, db.family) && !startsWithSelect(query, db.family) {
			db.markSticky(ctx)
		}
	}

	pool := db.reader
	if containsFold(query, "RETURNING") {
		pool = db.writer
	}

	return observeRow(ctx, db.log, db.observer(), pool.QueryRowContext, query, args)
}

// QueryWriteContext runs a multi-row statement that writes
// (INSERT ... RETURNING) or must read from the primary on the writer pool.
func (db *DB) QueryWriteContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if db.parent == nil && len(db.replicas) > 0 && !isReplicaSafe(query, db.family) {
		db.markSticky(ctx)
	}

	return observeRows(ctx, db.log, db.observer(), db.writer.QueryContext, query, args)
}

// QueryRowWriteContext runs a single-row statement that writes
// (INSERT ... RETURNING) or must read from the primary on the writer pool,
// whatever its text.
func (db *DB) QueryRowWriteContext(ctx context.Context, query string, args ...any) *sql.Row {
	if db.parent == nil && len(db.replicas) > 0 && !isReplicaSafe(query, db.family) {
		db.markSticky(ctx)
	}

	return observeRow(ctx, db.log, db.observer(), db.writer.QueryRowContext, query, args)
}

// containsFold reports whether s contains word, ignoring ASCII case, without
// copying s.
func containsFold(s, word string) bool {
	for i := 0; i+len(word) <= len(s); i++ {
		if strings.EqualFold(s[i:i+len(word)], word) {
			return true
		}
	}

	return false
}

// Ping checks connectivity (used by health checks).
func (db *DB) Ping(ctx context.Context) error {
	if err := db.writer.PingContext(ctx); err != nil {
		return err
	}

	return db.reader.PingContext(ctx)
}

// Close closes the pools. Always close databases before deleting their
// files (required on Windows).
func (db *DB) Close() error {
	if db.parent != nil {
		return nil
	}

	var errs []error

	if db.closeFn != nil {
		errs = append(errs, db.closeFn())
	}

	if len(db.replicas) > 0 {
		errs = append(errs, closeReplicas(db.replicas))
	}

	if db.reader != db.writer {
		errs = append(errs, db.reader.Close())
	}

	errs = append(errs, db.writer.Close())

	return errors.Join(errs...)
}

// Tx is a transaction; it implements Executor.
type Tx struct {
	tx      *sql.Tx
	dialect Dialect
	enc     Encrypter
	obs     QueryObserver

	// A pointer keeps Tx comparable, as it was before AfterCommit.
	hooks *txHooks
	log   *slog.Logger
	uniq  func(error) bool
}

type txHooks struct {
	mu  sync.Mutex
	fns []func(ctx context.Context)
	sp  int // savepoints opened so far, for their names
}

// UniqueViolation reports whether err is a unique or primary key violation
// on this transaction's driver.
func (tx *Tx) UniqueViolation(err error) bool { return uniqueViolation(tx.uniq, err) }

// AfterCommit runs fn once the transaction commits, after DB.Tx's fn
// returned (hooks run in registration order, with DB.Tx's context). A
// rollback or panic discards the hooks; a hook registered after DB.Tx's fn
// returned never runs. A panicking hook is logged and the remaining hooks
// still run (the commit already happened, so DB.Tx returns nil). It panics
// on a Tx not started by DB.Tx (a programmer error). Queues use it to enqueue jobs that
// must not exist for rolled-back work (queue.DispatchTx on drivers without
// transactional storage).
func (tx *Tx) AfterCommit(fn func(ctx context.Context)) {
	if tx.hooks == nil {
		panic("database: AfterCommit on a Tx not started by DB.Tx")
	}

	tx.hooks.mu.Lock()
	defer tx.hooks.mu.Unlock()

	tx.hooks.fns = append(tx.hooks.fns, fn)
}

// Encrypter returns the encrypter of the DB that started the transaction.
func (tx *Tx) Encrypter() Encrypter { return tx.enc }

// Dialect implements Executor.
func (tx *Tx) Dialect() Dialect { return tx.dialect }

// ExecContext implements Executor.
func (tx *Tx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if tx.obs == nil {
		return tx.tx.ExecContext(ctx, query, args...)
	}

	start := time.Now()
	res, err := tx.tx.ExecContext(ctx, query, args...)
	notify(ctx, tx.log, tx.obs, Query{SQL: query, Args: args, Duration: time.Since(start), Err: err})

	return res, err
}

// QueryContext implements Executor.
func (tx *Tx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return observeRows(ctx, tx.log, tx.obs, tx.tx.QueryContext, query, args)
}

// QueryRowContext implements Executor.
func (tx *Tx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return observeRow(ctx, tx.log, tx.obs, tx.tx.QueryRowContext, query, args)
}

// SQL returns the underlying *sql.Tx.
func (tx *Tx) SQL() *sql.Tx { return tx.tx }

// Tx runs fn in a transaction on the writer pool: it commits when fn
// returns nil and rolls back on error or panic (the panic is re-raised).
// SQLite write transactions use BEGIN IMMEDIATE.
func (db *DB) Tx(ctx context.Context, fn func(tx *Tx) error) error {
	return db.TxWith(ctx, TxOptions{}, fn)
}

// TxOptions tunes DB.TxWith. The zero value is DB.Tx's behaviour.
type TxOptions struct {
	// Isolation is the isolation level; sql.LevelDefault keeps the
	// database's default. A level the driver does not support is an error.
	Isolation sql.IsolationLevel
	// ReadOnly asks for a read-only transaction. On SQLite it runs on the
	// reader pool, so it never waits for the single writer; a write inside
	// it fails in the database.
	ReadOnly bool
}

// TxWith is Tx with options.
func (db *DB) TxWith(ctx context.Context, opts TxOptions, fn func(tx *Tx) error) (err error) {
	if !opts.ReadOnly {
		db.markSticky(ctx)
	}

	pool := db.writer
	if opts.ReadOnly && MustCapabilities(db.dialect).Family == "sqlite" {
		pool = db.reader
	}

	sqlTx, err := pool.BeginTx(ctx, &sql.TxOptions{Isolation: opts.Isolation, ReadOnly: opts.ReadOnly})
	if err != nil {
		return fmt.Errorf("database: begin: %w", err)
	}

	// An in-memory SQLite database has one connection for reading and
	// writing, so read-only is enforced with query_only for the transaction.
	if opts.ReadOnly && pool == db.writer && db.reader == db.writer &&
		MustCapabilities(db.dialect).Family == "sqlite" {
		if _, err := sqlTx.ExecContext(ctx, "PRAGMA query_only = 1"); err != nil {
			_ = sqlTx.Rollback()
			return fmt.Errorf("database: begin: %w", err)
		}

		defer func() { _, _ = db.writer.ExecContext(context.WithoutCancel(ctx), "PRAGMA query_only = 0") }()
	}

	tx := &Tx{
		tx:      sqlTx,
		dialect: db.dialect,
		enc:     db.enc,
		obs:     db.observer(),
		hooks:   &txHooks{},
		log:     db.log,
		uniq:    db.uniq,
	}

	defer func() {
		if p := recover(); p != nil {
			_ = sqlTx.Rollback()
			panic(p)
		}
	}()

	if err := fn(tx); err != nil {
		if rbErr := sqlTx.Rollback(); rbErr != nil {
			return errors.Join(err, fmt.Errorf("database: rollback: %w", rbErr))
		}

		return err
	}

	if err := sqlTx.Commit(); err != nil {
		return fmt.Errorf("database: commit: %w", err)
	}

	tx.hooks.mu.Lock()
	hooks := tx.hooks.fns
	tx.hooks.fns = nil
	tx.hooks.mu.Unlock()

	for _, fn := range hooks {
		tx.runHook(ctx, fn)
	}

	return nil
}

// ErrLockKeyUnsupported is returned by [Tx.LockKey] on MySQL.
var ErrLockKeyUnsupported = errors.New(
	"database: LockKey is not available on MySQL; lock a row with SELECT ... FOR UPDATE",
)

// LockKey serializes transactions that use the same key until this one
// ends, so a count-then-insert (a rolling per-user quota) cannot be passed
// by two requests at once. Call it first, before the count:
//
//	err := db.Tx(ctx, func(tx *database.Tx) error {
//		if err := tx.LockKey(ctx, "quota:user:42"); err != nil {
//			return err
//		}
//		// count, check the limit, insert
//	})
//
// PostgreSQL takes a transaction-level advisory lock (released at commit or
// rollback). SQLite does nothing: its write transactions are already
// exclusive (BEGIN IMMEDIATE). MySQL returns [ErrLockKeyUnsupported]: its
// advisory locks belong to the connection, not the transaction, so lock a
// row with SELECT ... FOR UPDATE instead. The key is hashed, so any text of
// up to 255 bytes works; unrelated keys may rarely share a lock, which only
// makes them wait for each other.
func (tx *Tx) LockKey(ctx context.Context, key string) error {
	if key == "" || len(key) > 255 {
		return errors.New("database: LockKey needs a key of 1 to 255 bytes")
	}

	switch MustCapabilities(tx.dialect).AdvisoryLock {
	case "postgres":
		_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key)
		return err
	case "mysql":
		return ErrLockKeyUnsupported
	default:
		return nil
	}
}

func (tx *Tx) runHook(ctx context.Context, fn func(context.Context)) {
	defer func() {
		if p := recover(); p != nil {
			log := tx.log
			if log == nil {
				log = slog.Default()
			}

			log.ErrorContext(ctx, "database: AfterCommit hook panicked", "panic", fmt.Sprint(p))
		}
	}()

	fn(ctx)
}

// Savepoint runs fn inside a savepoint of tx: an error or panic from fn
// rolls back only what fn did and tx stays usable; a nil return releases the
// savepoint, and the work commits or rolls back with tx. sp is tx itself (the
// same connection), passed so the code reads as a transaction. The savepoint
// name is generated, never taken from the caller. AfterCommit hooks
// registered inside fn are dropped when fn's work is rolled back. A panic
// is re-raised after the rollback. A Tx is not safe for concurrent use, and
// neither is Savepoint: do not call it from several goroutines. On MySQL, DDL commits implicitly and
// ends the transaction, so run schema changes as migrations, not inside a
// savepoint.
func (tx *Tx) Savepoint(ctx context.Context, fn func(sp *Tx) error) (err error) {
	if tx.hooks == nil {
		panic("database: Savepoint on a Tx not started by DB.Tx")
	}

	tx.hooks.mu.Lock()
	tx.hooks.sp++
	name := "vk_sp_" + strconv.Itoa(tx.hooks.sp)
	kept := len(tx.hooks.fns)
	tx.hooks.mu.Unlock()

	if _, err := tx.ExecContext(ctx, "SAVEPOINT "+name); err != nil {
		return fmt.Errorf("database: savepoint: %w", err)
	}

	rollback := func() error {
		// The caller's context may be what failed: undo regardless.
		undo := context.WithoutCancel(ctx)

		_, rbErr := tx.ExecContext(undo, "ROLLBACK TO SAVEPOINT "+name)
		_, _ = tx.ExecContext(undo, "RELEASE SAVEPOINT "+name)

		tx.hooks.mu.Lock()
		tx.hooks.fns = tx.hooks.fns[:min(kept, len(tx.hooks.fns))]
		tx.hooks.mu.Unlock()

		if rbErr != nil {
			return fmt.Errorf("database: rollback to savepoint: %w", rbErr)
		}

		return nil
	}

	defer func() {
		if p := recover(); p != nil {
			_ = rollback()
			panic(p)
		}
	}()

	if err := fn(tx); err != nil {
		if rbErr := rollback(); rbErr != nil {
			return errors.Join(err, rbErr)
		}

		return err
	}

	if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT "+name); err != nil {
		// Not released: undo what fn did and drop its hooks, so the outer
		// transaction does not carry half a savepoint.
		err = fmt.Errorf("database: release savepoint: %w", err)
		if rbErr := rollback(); rbErr != nil {
			return errors.Join(err, rbErr)
		}

		return err
	}

	return nil
}

// Nested runs fn in a new transaction when ex is a *DB and in a savepoint
// when ex is already a *Tx, so an error from fn undoes only fn's work. Use
// RunInTx to join the outer transaction without a savepoint (all or
// nothing).
func Nested(ctx context.Context, ex Executor, fn func(tx *Tx) error) error {
	switch e := ex.(type) {
	case *Tx:
		return e.Savepoint(ctx, fn)
	case *DB:
		return e.Tx(ctx, fn)
	default:
		return fmt.Errorf("database: cannot start a transaction on %T", ex)
	}
}

// RunInTx runs fn inside ex's transaction when ex is already a *Tx, or in
// a new transaction when ex is a *DB.
func RunInTx(ctx context.Context, ex Executor, fn func(tx *Tx) error) error {
	switch e := ex.(type) {
	case *Tx:
		return fn(e)
	case *DB:
		return e.Tx(ctx, fn)
	default:
		return fmt.Errorf("database: cannot start a transaction on %T", ex)
	}
}
