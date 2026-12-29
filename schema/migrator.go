package schema

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"github.com/AlexGalhardo/vukem/database"
)

// Migration is one versioned schema change. IDs sort chronologically:
// "20261016120000_create_users_table".
type Migration struct {
	ID   string
	Up   func(s *Schema) error
	Down func(s *Schema) error
	// NoTransaction runs Up and Down outside a transaction, for statements
	// a transaction refuses (PostgreSQL CREATE INDEX CONCURRENTLY, SQLite
	// VACUUM). The migration is recorded after Up succeeds; a failure
	// half-way leaves the statements that ran, so keep such migrations to
	// one statement, written to be re-run (IF NOT EXISTS).
	NoTransaction bool
	// AnyOrder exempts the migration from the out-of-order check, both as a
	// pending migration and as the applied one others are compared to. It is
	// for a migration a module ships under a fixed ID (queue, session, cache,
	// webhook): an app can enable the module long after its own migrations
	// ran, and the migration depends on none of them.
	AnyOrder bool
	// Deferred keeps the migration pending until the app runs it with
	// [Migrator.RunDeferred]: Up, Fresh and the migrate command skip it, and
	// Status lists it as Deferred. It is for a data migration that needs
	// something the app only has later, such as a data key that exists
	// once a user has unlocked it: the app calls RunDeferred with a ctx
	// that carries it (Up reads it from [Schema.Context]). It is recorded,
	// rolled back and checksummed like any other migration, and, like
	// AnyOrder, exempt from the out-of-order check: the migrations after it
	// run without waiting for it, so it must not be one they depend on.
	Deferred bool
}

// Status describes a migration's state.
type Status struct {
	ID      string    `json:"id"`
	Ran     bool      `json:"ran"`
	Batch   int       `json:"batch,omitempty"`
	RanAt   time.Time `json:"ran_at,omitzero"`
	Changed bool      `json:"changed,omitempty"` // applied migration whose SQL changed since
	Missing bool      `json:"missing,omitempty"` // recorded in the database but not in code
	// OutOfOrder marks a pending migration whose ID sorts before one that
	// already ran: it came from another branch.
	OutOfOrder bool `json:"out_of_order,omitempty"`
	// Deferred marks a pending Migration.Deferred: it waits for
	// Migrator.RunDeferred, not for migrate.
	Deferred bool `json:"deferred,omitempty"`
}

// Migrator applies migrations to a database.
type Migrator struct {
	db              *database.DB
	migrations      []Migration
	table           string
	allowOutOfOrder bool
}

// ErrOutOfOrder is returned (wrapped) by Up when a pending migration has an
// ID that sorts before one already applied, which usually means it came from
// another branch and may assume a schema that is no longer the one it runs
// on, a table rebuild losing data for one. Review the migrations listed, then
// run them with [Migrator.AllowOutOfOrder].
var ErrOutOfOrder = errors.New("schema: out-of-order migrations")

// AllowOutOfOrder lets Up run a pending migration whose ID sorts before an
// applied one, instead of failing with [ErrOutOfOrder]. It returns m.
func (m *Migrator) AllowOutOfOrder() *Migrator {
	m.allowOutOfOrder = true
	return m
}

// outOfOrder lists the pending migrations (not in done) that sort before the
// latest applied migration, leaving out the AnyOrder ones on both sides.
func (m *Migrator) outOfOrder(pending []string, done map[string]applied) []string {
	anyOrder := map[string]bool{}

	for _, mig := range m.migrations {
		if mig.AnyOrder || mig.Deferred {
			anyOrder[mig.ID] = true
		}
	}

	last := ""

	for id := range done {
		if !anyOrder[id] {
			last = max(last, id)
		}
	}

	var out []string

	for _, id := range pending {
		if !anyOrder[id] && id < last {
			out = append(out, id)
		}
	}

	return out
}

// NewMigrator validates migrations (unique, non-empty IDs, Up present) and
// sorts them by ID.
func NewMigrator(db *database.DB, migrations []Migration) (*Migrator, error) {
	seen := map[string]bool{}

	for _, m := range migrations {
		if m.ID == "" || m.Up == nil {
			return nil, fmt.Errorf("schema: migration %q needs an ID and Up", m.ID)
		}

		if seen[m.ID] {
			return nil, fmt.Errorf("schema: duplicate migration %q", m.ID)
		}

		seen[m.ID] = true
	}

	sorted := slices.Clone(migrations)
	slices.SortFunc(sorted, func(a, b Migration) int { return cmp.Compare(a.ID, b.ID) })

	return &Migrator{db: db.Primary(), migrations: sorted, table: "migrations"}, nil
}

type applied struct {
	batch    int
	checksum string
	ranAt    time.Time
}

func (m *Migrator) ensureTable(ctx context.Context) error {
	_, err := m.db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+m.table+
		" (id VARCHAR(255) PRIMARY KEY, batch INTEGER NOT NULL, checksum VARCHAR(64) NOT NULL, ran_at TIMESTAMP NOT NULL)")
	if err != nil {
		return fmt.Errorf("schema: create migrations table: %w", err)
	}

	return nil
}

func (m *Migrator) applied(ctx context.Context) (map[string]applied, error) {
	if err := m.ensureTable(ctx); err != nil {
		return nil, err
	}

	rows, err := m.db.QueryContext(ctx, "SELECT id, batch, checksum, ran_at FROM "+m.table)
	if err != nil {
		return nil, fmt.Errorf("schema: read migrations: %w", err)
	}
	defer rows.Close()

	out := map[string]applied{}

	for rows.Next() {
		var (
			id string
			a  applied
		)

		if err := rows.Scan(&id, &a.batch, &a.checksum, &a.ranAt); err != nil {
			return nil, fmt.Errorf("schema: read migrations: %w", err)
		}

		out[id] = a
	}

	return out, rows.Err()
}

// Checksum returns the SHA-256 of the SQL a migration's Up generates for
// the database's dialect.
func (m *Migrator) Checksum(mig Migration) (string, error) {
	rec, stmts := recorder(m.db.Dialect())
	if err := mig.Up(rec); err != nil {
		return "", fmt.Errorf("schema: checksum %s: %w", mig.ID, err)
	}

	sum := sha256.Sum256([]byte(strings.Join(*stmts, ";\n")))

	return hex.EncodeToString(sum[:]), nil
}

func (m *Migrator) ph(n int) string { return m.db.Dialect().Placeholder(n) }

// Up runs every pending migration in one new batch, each in its own
// transaction (unless NoTransaction). It returns the IDs that ran.
//
// Up, Rollback, RollbackTo, Reset and Fresh hold a lock for the whole run, so
// two processes migrating at once (a rolling deploy) run one after the other
// and the second finds nothing pending: a PostgreSQL advisory lock or a
// MySQL GET_LOCK, keyed by the migrations table. They wait for it until
// ctx is done, and fail without migrating when it cannot be taken. SQLite
// takes no lock: run its migrations from one process.
func (m *Migrator) Up(ctx context.Context) ([]string, error) {
	var ran []string

	err := m.locked(ctx, func() (err error) {
		ran, err = m.up(ctx)
		return err
	})

	return ran, err
}

func (m *Migrator) up(ctx context.Context) ([]string, error) {
	done, err := m.applied(ctx)
	if err != nil {
		return nil, err
	}

	batch := 1
	for _, a := range done {
		batch = max(batch, a.batch+1)
	}

	if !m.allowOutOfOrder {
		var pending []string

		for _, mig := range m.migrations {
			if _, ok := done[mig.ID]; !ok && !mig.Deferred {
				pending = append(pending, mig.ID)
			}
		}

		if late := m.outOfOrder(pending, done); len(late) > 0 {
			return nil, fmt.Errorf(
				"%w: %s sort before an applied migration; nothing ran. Review them, then run with --allow-out-of-order (Migrator.AllowOutOfOrder)",
				ErrOutOfOrder,
				strings.Join(late, ", "),
			)
		}
	}

	var ran []string

	for _, mig := range m.migrations {
		if _, ok := done[mig.ID]; ok || mig.Deferred {
			continue
		}

		if err := m.run(ctx, mig, batch); err != nil {
			return ran, err
		}

		ran = append(ran, mig.ID)
	}

	return ran, nil
}

// RunDeferred runs the pending Migration.Deferred migrations, all of them
// or the ones named by ids, in ID order and in one new batch, under the
// same lock as Up. ctx reaches each Up through [Schema.Context], so it can
// carry what the migration was waiting for. It returns the IDs that ran;
// an ID that is not a deferred migration of m is an error, and one already
// applied is skipped.
func (m *Migrator) RunDeferred(ctx context.Context, ids ...string) ([]string, error) {
	want := map[string]bool{}

	for _, id := range ids {
		i := slices.IndexFunc(m.migrations, func(mig Migration) bool { return mig.ID == id })
		if i < 0 {
			return nil, fmt.Errorf("%w %q", ErrUnknownMigration, id)
		}

		if !m.migrations[i].Deferred {
			return nil, fmt.Errorf("schema: migration %q is not deferred; run it with Up", id)
		}

		want[id] = true
	}

	var ran []string

	err := m.locked(ctx, func() error {
		done, err := m.applied(ctx)
		if err != nil {
			return err
		}

		batch := 1
		for _, a := range done {
			batch = max(batch, a.batch+1)
		}

		for _, mig := range m.migrations {
			if _, ok := done[mig.ID]; ok || !mig.Deferred || len(want) > 0 && !want[mig.ID] {
				continue
			}

			if err := m.run(ctx, mig, batch); err != nil {
				return err
			}

			ran = append(ran, mig.ID)
		}

		return nil
	})

	return ran, err
}

// run applies one migration and records it in batch.
func (m *Migrator) run(ctx context.Context, mig Migration, batch int) error {
	sum, err := m.Checksum(mig)
	if err != nil {
		return err
	}

	err = m.inTx(ctx, mig, func(ex database.Executor) error {
		sch := New(ctx, ex)
		if err := mig.Up(sch); err != nil {
			return m.partialFailure(mig, sch.executed, err)
		}

		if mig.NoTransaction {
			if err := m.checkInvalidIndexes(ctx); err != nil {
				return err
			}
		}

		_, err := ex.ExecContext(ctx, "INSERT INTO "+m.table+" (id, batch, checksum, ran_at) VALUES ("+
			m.ph(1)+", "+m.ph(2)+", "+m.ph(3)+", "+m.ph(4)+")", mig.ID, batch, sum, time.Now().UTC())

		return err
	})
	if err == nil {
		return nil
	}

	if _, ok := errors.AsType[*partialError](err); ok {
		return err
	}

	return fmt.Errorf("schema: migrate %s: %w", mig.ID, err)
}

// checkInvalidIndexes fails when the current PostgreSQL schema holds an
// INVALID index that no backend is building. A failed CREATE INDEX
// CONCURRENTLY leaves one behind, and the retry's IF NOT EXISTS skips it:
// recording the migration then would leave an index that is never used.
func (m *Migrator) checkInvalidIndexes(ctx context.Context) error {
	if database.MustCapabilities(m.db.Dialect()).Family != "postgres" {
		return nil
	}

	rows, err := m.db.QueryContext(ctx, `SELECT c.relname FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE NOT i.indisvalid AND n.nspname = current_schema()
		AND i.indexrelid NOT IN (SELECT index_relid FROM pg_stat_progress_create_index)
		ORDER BY c.relname`)
	if err != nil {
		return fmt.Errorf("check invalid indexes: %w", err)
	}
	defer rows.Close()

	var names []string

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}

		names = append(names, name)
	}

	if err := rows.Err(); err != nil {
		return err
	}

	if len(names) > 0 {
		return fmt.Errorf("INVALID index %s left by a failed CREATE INDEX CONCURRENTLY: "+
			"run DROP INDEX CONCURRENTLY on it, fix the cause and migrate again", strings.Join(names, ", "))
	}

	return nil
}

// inTx runs fn in a transaction, or on the database itself for a
// NoTransaction migration.
// partialError is a migration that failed after some of its statements
// already took effect, because the database does not roll DDL back.
type partialError struct {
	id       string
	executed int
	err      error
}

func (e *partialError) Error() string {
	return fmt.Sprintf("schema: migration %s failed after %d statement(s); this database commits DDL as it runs, "+
		"so they were not rolled back: %v", e.id, e.executed, e.err)
}

func (e *partialError) Unwrap() error { return e.err }

// partialFailure wraps err when statements already ran on a database or in a
// migration that does not roll them back.
func (m *Migrator) partialFailure(mig Migration, executed int, err error) error {
	if executed == 0 || (!mig.NoTransaction && database.MustCapabilities(m.db.Dialect()).TransactionalDDL) {
		return err
	}

	return &partialError{id: mig.ID, executed: executed, err: err}
}

func (m *Migrator) inTx(ctx context.Context, mig Migration, fn func(ex database.Executor) error) error {
	if mig.NoTransaction {
		return fn(m.db)
	}

	return m.db.Tx(ctx, func(tx *database.Tx) error { return fn(tx) })
}

// Rollback reverts the last batch, or the last steps migrations when
// steps > 0. It returns the IDs that were reverted, newest first.
func (m *Migrator) Rollback(ctx context.Context, steps int) ([]string, error) {
	var out []string

	err := m.locked(ctx, func() (err error) {
		out, err = m.rollback(ctx, steps)
		return err
	})

	return out, err
}

func (m *Migrator) rollback(ctx context.Context, steps int) ([]string, error) {
	done, err := m.applied(ctx)
	if err != nil {
		return nil, err
	}

	ids := rollbackOrder(done)
	if len(ids) == 0 {
		return nil, nil
	}

	var targets []string

	if steps > 0 {
		targets = ids[:min(steps, len(ids))]
	} else {
		last := done[ids[0]].batch
		for _, id := range ids {
			if done[id].batch == last {
				targets = append(targets, id)
			}
		}
	}

	return m.revert(ctx, targets)
}

// RollbackTo reverts applied migrations in reverse order until name has been
// reverted, stopping right after name. It returns the IDs that were reverted,
// newest first. If name is not currently applied, nothing is reverted and an
// error is returned (wrapping [ErrUnknownMigration] when name is not in the
// migrator).
func (m *Migrator) RollbackTo(ctx context.Context, name string) ([]string, error) {
	var out []string

	err := m.locked(ctx, func() (err error) {
		out, err = m.rollbackTo(ctx, name)
		return err
	})

	return out, err
}

func (m *Migrator) rollbackTo(ctx context.Context, name string) ([]string, error) {
	done, err := m.applied(ctx)
	if err != nil {
		return nil, err
	}

	if _, ok := done[name]; !ok {
		if !slices.ContainsFunc(m.migrations, func(mig Migration) bool { return mig.ID == name }) {
			return nil, fmt.Errorf("%w %q", ErrUnknownMigration, name)
		}

		return nil, fmt.Errorf("schema: migration %q is not applied", name)
	}

	ids := rollbackOrder(done)
	idx := slices.Index(ids, name)

	return m.revert(ctx, ids[:idx+1])
}

// Reset reverts every applied migration.
func (m *Migrator) Reset(ctx context.Context) ([]string, error) {
	var out []string

	err := m.locked(ctx, func() (err error) {
		out, err = m.reset(ctx)
		return err
	})

	return out, err
}

func (m *Migrator) reset(ctx context.Context) ([]string, error) {
	done, err := m.applied(ctx)
	if err != nil {
		return nil, err
	}

	return m.revert(ctx, rollbackOrder(done))
}

func rollbackOrder(done map[string]applied) []string {
	ids := make([]string, 0, len(done))
	for id := range done {
		ids = append(ids, id)
	}

	slices.SortFunc(ids, func(a, b string) int {
		if c := cmp.Compare(done[b].batch, done[a].batch); c != 0 {
			return c
		}

		return cmp.Compare(b, a)
	})

	return ids
}

func (m *Migrator) revert(ctx context.Context, ids []string) ([]string, error) {
	byID := map[string]Migration{}
	for _, mig := range m.migrations {
		byID[mig.ID] = mig
	}

	var reverted []string

	for _, id := range ids {
		mig, ok := byID[id]
		if !ok {
			return reverted, fmt.Errorf("schema: migration %s is recorded but missing from code", id)
		}

		if mig.Down == nil {
			return reverted, fmt.Errorf("schema: migration %s has no Down", id)
		}

		err := m.inTx(ctx, mig, func(ex database.Executor) error {
			if err := mig.Down(New(ctx, ex)); err != nil {
				return err
			}

			_, err := ex.ExecContext(ctx, "DELETE FROM "+m.table+" WHERE id = "+m.ph(1), id)

			return err
		})
		if err != nil {
			return reverted, fmt.Errorf("schema: rollback %s: %w", id, err)
		}

		reverted = append(reverted, id)
	}

	return reverted, nil
}

// Fresh drops every table and runs all migrations. It is destructive: the
// CLI requires --force in production.
func (m *Migrator) Fresh(ctx context.Context) ([]string, error) {
	var ran []string

	err := m.locked(ctx, func() (err error) {
		if err := dropAll(ctx, m.db); err != nil {
			return err
		}

		ran, err = m.up(ctx)

		return err
	})

	return ran, err
}

// locked runs fn while holding the migration lock (see Up).
func (m *Migrator) locked(ctx context.Context, fn func() error) error {
	var lock, unlock string

	var key any

	switch database.MustCapabilities(m.db.Dialect()).AdvisoryLock {
	case "postgres":
		// try-lock polled below, never the blocking pg_advisory_lock: a
		// statement waiting for the lock holds a snapshot, and the holder's
		// own CREATE INDEX CONCURRENTLY waits for that snapshot, a stall
		// PostgreSQL does not report as a deadlock.
		lock, unlock = "SELECT pg_try_advisory_lock($1)", "SELECT pg_advisory_unlock($1)"
		h := fnv.New64a()
		_, _ = h.Write([]byte("vukem:" + m.table))
		key = int64(h.Sum64()) //nolint:gosec // G115: any 64-bit value is a valid key
	case "mysql":
		// A year: in effect no timeout (MariaDB has no "wait forever"); ctx
		// still cancels the wait.
		lock, unlock = "SELECT GET_LOCK(?, 31536000)", "SELECT RELEASE_LOCK(?)"
		key = "vukem:" + m.table
	default:
		return fn()
	}

	// The lock connection is held while the migrations run on the pool: with
	// a single connection they would wait for it forever.
	if m.db.SQL().Stats().MaxOpenConnections == 1 {
		return errors.New("schema: migrations need at least 2 connections to hold the lock; raise DB_MAX_OPEN")
	}

	// Session locks belong to one connection: take and release it on a
	// pinned one while the migrations use the pool.
	conn, err := m.db.SQL().Conn(ctx)
	if err != nil {
		return fmt.Errorf("schema: lock migrations: %w", err)
	}
	defer conn.Close()

	// Release before anything can return, a failed Scan included: the lock
	// may be held already, and the connection goes back to the pool.
	// Releasing a lock this session does not hold is harmless.
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), unlock, key)
	}()

	if database.MustCapabilities(m.db.Dialect()).AdvisoryLock == "postgres" {
		if err := pollLock(ctx, conn, lock, key); err != nil {
			return fmt.Errorf("schema: lock migrations: %w", err)
		}

		return fn()
	}

	// GET_LOCK answers 1 when it holds the lock.
	var got sql.NullString
	if err := conn.QueryRowContext(ctx, lock, key).Scan(&got); err != nil {
		return fmt.Errorf("schema: lock migrations: %w", err)
	}

	if got.String != "1" {
		return errors.New("schema: lock migrations: GET_LOCK refused")
	}

	return fn()
}

// pollLock retries a PostgreSQL try-lock with a growing pause (50 ms up to
// 1 s) until it holds the lock or ctx ends. Each attempt is its own short
// statement, so nothing is held open while waiting.
func pollLock(ctx context.Context, conn *sql.Conn, query string, key any) error {
	const maxPause = time.Second

	pause := 50 * time.Millisecond

	for {
		var held bool
		if err := conn.QueryRowContext(ctx, query, key).Scan(&held); err != nil {
			return err
		}

		if held {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}

		pause = min(pause*2, maxPause)
	}
}

// DropAll drops every table of the database (db:wipe, migrate:fresh).
func DropAll(ctx context.Context, db *database.DB) error { return dropAll(ctx, db.Primary()) }

func dropAll(ctx context.Context, db *database.DB) error {
	family := database.MustCapabilities(db.Dialect()).Family
	if family == "mysql" {
		return dropAllMySQL(ctx, db)
	}

	var (
		q       string
		cascade string
	)

	if family == "postgres" {
		q = "SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'"
		cascade = " CASCADE"
	} else {
		q = "SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'"

		if _, err := db.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
			return err
		}

		defer func() { _, _ = db.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys = ON") }()
	}

	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return fmt.Errorf("schema: list tables: %w", err)
	}
	// Closed explicitly below before the drops reuse the connection; the
	// defer only covers the early returns (Close is idempotent).
	defer rows.Close()

	var tables []string

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}

		tables = append(tables, name)
	}

	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	for _, t := range tables {
		if _, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS "+db.Dialect().Quote(t)+cascade); err != nil {
			return fmt.Errorf("schema: drop %s: %w", t, err)
		}
	}

	return nil
}

// Status lists every migration with its state, including applied
// migrations whose generated SQL changed (edited after running) and
// recorded migrations missing from code.
func (m *Migrator) Status(ctx context.Context) ([]Status, error) {
	done, err := m.applied(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]Status, 0, len(m.migrations))
	known := map[string]bool{}

	for _, mig := range m.migrations {
		known[mig.ID] = true
		st := Status{ID: mig.ID}

		if a, ok := done[mig.ID]; ok {
			st.Ran, st.Batch, st.RanAt = true, a.batch, a.ranAt

			sum, err := m.Checksum(mig)
			if err != nil {
				return nil, err
			}

			st.Changed = sum != a.checksum
		} else {
			st.Deferred = mig.Deferred
		}

		out = append(out, st)
	}

	for id, a := range done {
		if !known[id] {
			out = append(out, Status{ID: id, Ran: true, Batch: a.batch, RanAt: a.ranAt, Missing: true})
		}
	}

	slices.SortFunc(out, func(a, b Status) int { return cmp.Compare(a.ID, b.ID) })

	var pending []string

	for _, s := range out {
		if !s.Ran && !s.Deferred {
			pending = append(pending, s.ID)
		}
	}

	late := m.outOfOrder(pending, done)

	for i := range out {
		out[i].OutOfOrder = slices.Contains(late, out[i].ID)
	}

	return out, nil
}

// ErrUnknownMigration is returned by MarkApplied for an ID the migrator was
// not given.
var ErrUnknownMigration = errors.New("schema: unknown migration")

// MarkApplied records the migration id as applied without running it, for a
// database whose tables already match it (db:pull -mark-applied). It does
// nothing when the migration is already recorded.
func (m *Migrator) MarkApplied(ctx context.Context, id string) error {
	i := slices.IndexFunc(m.migrations, func(mig Migration) bool { return mig.ID == id })
	if i < 0 {
		return fmt.Errorf("%w %q", ErrUnknownMigration, id)
	}

	done, err := m.applied(ctx)
	if err != nil {
		return err
	}

	if _, ok := done[id]; ok {
		return nil
	}

	sum, err := m.Checksum(m.migrations[i])
	if err != nil {
		return err
	}

	batch := 1
	for _, a := range done {
		batch = max(batch, a.batch+1)
	}

	_, err = m.db.ExecContext(ctx, "INSERT INTO "+m.table+" (id, batch, checksum, ran_at) VALUES ("+
		m.ph(1)+", "+m.ph(2)+", "+m.ph(3)+", "+m.ph(4)+")", id, batch, sum, time.Now().UTC())

	return err
}

// Pending returns the migrations that have not run, in order.
func (m *Migrator) Pending(ctx context.Context) ([]Migration, error) {
	done, err := m.applied(ctx)
	if err != nil {
		return nil, err
	}

	var out []Migration

	for _, mig := range m.migrations {
		if _, ok := done[mig.ID]; !ok {
			out = append(out, mig)
		}
	}

	return out, nil
}

// dropAllMySQL disables foreign key checks, which is a session setting,
// so every statement runs on one pinned connection.
func dropAllMySQL(ctx context.Context, db *database.DB) error {
	conn, err := db.SQL().Conn(ctx)
	if err != nil {
		return fmt.Errorf("schema: connect: %w", err)
	}
	defer conn.Close()

	rows, err := conn.QueryContext(
		ctx,
		"SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE() AND table_type = 'BASE TABLE'",
	)
	if err != nil {
		return fmt.Errorf("schema: list tables: %w", err)
	}
	// Closed explicitly below before the drops reuse the connection; the
	// defer only covers the early returns (Close is idempotent).
	defer rows.Close()

	var tables []string

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}

		tables = append(tables, name)
	}

	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 0"); err != nil {
		return fmt.Errorf("schema: disable foreign keys: %w", err)
	}

	// The connection returns to the pool, so restore the check first.
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), "SET FOREIGN_KEY_CHECKS = 1") }()

	for _, t := range tables {
		if _, err := conn.ExecContext(ctx, "DROP TABLE IF EXISTS "+db.Dialect().Quote(t)); err != nil {
			return fmt.Errorf("schema: drop %s: %w", t, err)
		}
	}

	return nil
}
