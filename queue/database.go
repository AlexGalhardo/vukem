package queue

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AlexGalhardo/vukem/database"
)

// Database stores jobs in SQL tables (SQLite, Postgres or MySQL). Workers
// reserve jobs atomically (Postgres and MySQL use FOR UPDATE SKIP LOCKED),
// so any number of
// worker processes can share the tables. A job whose worker died is
// reserved again once its timeout plus a grace period has passed: delivery
// is at least once, so handlers should be idempotent.
type Database struct {
	db      *database.DB
	jobs    string
	failed  string
	batches string
	grace   time.Duration
	now     atomic.Pointer[func() time.Time]
	// reserved maps each *Message handed out by Pop to its reserved_at,
	// so a worker that ran past its timeout cannot settle the job after
	// another worker re-reserved it.
	reserved sync.Map
	// seq is the last value handed out by nextSeq.
	seq atomic.Int64
	// hasMeta remembers that the jobs table has the meta column.
	hasMeta atomic.Bool
}

// DefaultTable and DefaultFailedTable are the tables the queue owns when
// DatabaseOptions leaves them empty. They are listed with every other
// table vukem owns in docs/database.md#tables-the-framework-owns; set
// QUEUE_TABLE and QUEUE_FAILED_TABLE to move them out of the way of an
// app's own tables.
const (
	DefaultTable       = "jobs"
	DefaultFailedTable = "failed_jobs"
)

// DatabaseOptions name the tables.
type DatabaseOptions struct {
	// Table holds pending jobs (default "jobs").
	Table string
	// FailedTable holds failed jobs (default "failed_jobs").
	FailedTable string
	// BatchesTable holds job batches (default "job_batches").
	BatchesTable string
	// Grace is added to a job's timeout before an abandoned reservation is
	// taken over (default 1 minute).
	Grace time.Duration
	// Now is the clock that decides when delayed and abandoned jobs are
	// due (default time.Now); app.Queue passes the app clock.
	Now func() time.Time
}

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// tableNames returns o's table names with the defaults filled in.
func tableNames(o DatabaseOptions) (jobs, failed, batches string) {
	return cmp.Or(o.Table, DefaultTable),
		cmp.Or(o.FailedTable, DefaultFailedTable),
		cmp.Or(o.BatchesTable, DefaultBatchesTable)
}

// checkTables rejects names that are not plain identifiers: they are
// interpolated into SQL, values never are.
func checkTables(names ...string) error {
	for _, t := range names {
		if !identRe.MatchString(t) {
			return fmt.Errorf("queue: invalid table name %q", t)
		}
	}

	return nil
}

// NewDatabase returns a database driver; call CreateTables (or a
// migration with the same schema) before use.
func NewDatabase(db *database.DB, o DatabaseOptions) (*Database, error) {
	o.Table, o.FailedTable, o.BatchesTable = tableNames(o)

	if o.Grace <= 0 {
		o.Grace = time.Minute
	}

	if err := checkTables(o.Table, o.FailedTable, o.BatchesTable); err != nil {
		return nil, err
	}

	if o.Now == nil {
		o.Now = time.Now
	}

	d := &Database{db: db.Primary(), jobs: o.Table, failed: o.FailedTable, batches: o.BatchesTable, grace: o.Grace}
	d.now.Store(&o.Now)

	return d, nil
}

// SetClock replaces DatabaseOptions.Now; it implements Clock.
func (d *Database) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}

	d.now.Store(&now)
}

func (d *Database) clock() time.Time { return (*d.now.Load())() }

// q renders sqlText with table names ({j}, {f}, {b}) and dialect placeholders.
func (d *Database) q(dl database.Dialect, sqlText string) string {
	return renderTables(dl, d.jobs, d.failed, d.batches, sqlText)
}

// render substitutes the table names ({j}, {f}) and dialect placeholders.
func render(dl database.Dialect, jobs, failed, sqlText string) string {
	return renderTables(dl, jobs, failed, "", sqlText)
}

// renderTables substitutes the table names ({j}, {f}, {b}) and dialect placeholders.
func renderTables(dl database.Dialect, jobs, failed, batches, sqlText string) string {
	if jobs != "" {
		sqlText = strings.ReplaceAll(sqlText, "{j}", dl.Quote(jobs))
	}

	if failed != "" {
		sqlText = strings.ReplaceAll(sqlText, "{f}", dl.Quote(failed))
	}

	if batches != "" {
		sqlText = strings.ReplaceAll(sqlText, "{b}", dl.Quote(batches))
	}

	var b strings.Builder

	n := 0

	for _, ch := range sqlText {
		if ch == '?' {
			n++
			b.WriteString(dl.Placeholder(n))

			continue
		}

		b.WriteRune(ch)
	}

	return b.String()
}

const jobColumns = `id, queue, kind, payload, attempts, max_retries, timeout_ms, available_at, created_at, last_error`

// popOrder is FIFO: seq breaks ties between jobs available and created in
// the same millisecond; id only matters for rows of the same seq (rows
// that predate the column, and a Retry batch, which shares one seq).
const popOrder = ` ORDER BY available_at, created_at, seq, id`

// seqColumn is the tiebreaker the jobs table gained in v0.26.0;
// CreateTables adds it to older tables.
const seqColumn = `seq BIGINT NOT NULL DEFAULT 0`

// nextSeq returns a value greater than any it returned before, seeded by
// the wall clock: jobs pushed by one process in the same millisecond pop
// in push order, and jobs from several processes interleave roughly by
// real time.
func (d *Database) nextSeq() int64 {
	for {
		last := d.seq.Load()

		next := max(last+1, time.Now().UnixNano())
		if d.seq.CompareAndSwap(last, next) {
			return next
		}
	}
}

// tableDDL returns the statements that create the jobs and failed jobs
// tables and their index on dl, rendered for jobs and failed. CreateTables
// runs them at boot and the migration from Migrations runs the same list,
// so the two paths cannot drift (TestMigrationMatchesCreateTablesDDL).
func tableDDL(dl database.Dialect, jobs, failed string) []string {
	if database.MustCapabilities(dl).Family == "mysql" {
		return mysqlTableDDL(dl, jobs, failed)
	}

	cols := `id TEXT PRIMARY KEY, queue TEXT NOT NULL, kind TEXT NOT NULL, payload TEXT NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0, max_retries INTEGER NOT NULL DEFAULT 0,
		timeout_ms BIGINT NOT NULL DEFAULT 0, available_at BIGINT NOT NULL, created_at BIGINT NOT NULL,
		last_error TEXT NOT NULL DEFAULT ''`

	stmts := []string{
		`CREATE TABLE IF NOT EXISTS {j} (` + cols + `, reserved_at BIGINT NOT NULL DEFAULT 0, ` + seqColumn + `)`,
		`CREATE INDEX IF NOT EXISTS ` + dl.Quote(jobs+"_queue_available") + ` ON {j} (queue, available_at)`,
		`CREATE TABLE IF NOT EXISTS {f} (` + cols + `, failed_at BIGINT NOT NULL)`,
	}
	for i, stmt := range stmts {
		stmts[i] = render(dl, jobs, failed, stmt)
	}

	return stmts
}

// CreateTables creates the jobs and failed jobs tables if missing. It is
// the fallback for apps that do not register Migrations: the statements
// are the same, so running it after the migration changes nothing.
func (d *Database) CreateTables(ctx context.Context) error {
	dl := d.db.Dialect()
	for _, stmt := range tableDDL(dl, d.jobs, d.failed) {
		if _, err := d.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("queue: create tables: %w", err)
		}
	}

	if err := d.ensureSeq(ctx, dl); err != nil {
		return err
	}

	d.ensureOptional(ctx, dl)

	return nil
}

// ensureSeq adds the seq column to a jobs table created before it existed.
// MySQL and SQLite have no ADD COLUMN IF NOT EXISTS, so it probes first
// and alters only on an unknown-column error; any other probe error
// (permissions, connection) is returned. When two processes boot at once
// and the ALTER loses the race, the second probe sees the column and the
// ALTER error is dropped.
func (d *Database) ensureSeq(ctx context.Context, dl database.Dialect) error {
	stmt := d.q(dl, `SELECT seq FROM {j} WHERE 1 = 0`)

	probe := func() (bool, error) {
		var v int64

		switch err := d.db.QueryRowContext(ctx, stmt).Scan(&v); {
		case err == nil, errors.Is(err, sql.ErrNoRows):
			return true, nil
		case unknownColumn(err):
			return false, nil
		default:
			return false, err
		}
	}

	exists, err := probe()
	if err != nil {
		return fmt.Errorf("queue: probe seq column: %w", err)
	}

	if exists {
		return nil
	}

	if _, alterErr := d.db.ExecContext(ctx, d.q(dl, `ALTER TABLE {j} ADD COLUMN `+seqColumn)); alterErr != nil {
		if exists, err := probe(); err != nil || !exists {
			return fmt.Errorf("queue: add seq column: %w", errors.Join(alterErr, err))
		}
	}

	return nil
}

// unknownColumn reports whether err is the dialect's "column does not
// exist" error: SQLSTATE 42703 on PostgreSQL (pgx errors expose
// SQLState), error 1054 on MySQL and MariaDB, "no such column" on SQLite.
// Core imports no driver, so MySQL and SQLite are matched on the message.
func unknownColumn(err error) bool {
	if e, ok := errors.AsType[interface {
		error
		SQLState() string
	}](err); ok {
		return e.SQLState() == "42703"
	}

	msg := err.Error()

	// SQLite words an unknown column of an INSERT differently.
	return strings.Contains(msg, "no such column") || strings.Contains(msg, "has no column named") ||
		strings.Contains(msg, "Error 1054")
}

// mysqlTableDDL uses binary keys (exact, case-sensitive ids), keeps the
// index inline (MySQL has no CREATE INDEX IF NOT EXISTS) and drops the
// TEXT default MySQL 8 refuses; inserts always set last_error.
func mysqlTableDDL(dl database.Dialect, jobs, failed string) []string {
	cols := `id VARBINARY(255) NOT NULL PRIMARY KEY, queue VARBINARY(255) NOT NULL, kind VARCHAR(255) NOT NULL,
		payload LONGTEXT NOT NULL, attempts INT NOT NULL DEFAULT 0, max_retries INT NOT NULL DEFAULT 0,
		timeout_ms BIGINT NOT NULL DEFAULT 0, available_at BIGINT NOT NULL, created_at BIGINT NOT NULL,
		last_error LONGTEXT NOT NULL`

	stmts := []string{
		`CREATE TABLE IF NOT EXISTS {j} (` + cols + `, reserved_at BIGINT NOT NULL DEFAULT 0, ` + seqColumn + `, INDEX ` +
			dl.Quote(
				jobs+"_queue_available",
			) + ` (queue, available_at))`,
		`CREATE TABLE IF NOT EXISTS {f} (` + cols + `, failed_at BIGINT NOT NULL)`,
	}
	for i, stmt := range stmts {
		stmts[i] = render(dl, jobs, failed, stmt)
	}

	return stmts
}

func ms(t time.Time) int64 { return t.UnixMilli() }

func fromMS(v int64) time.Time { return time.UnixMilli(v).UTC() }

// SupportsUnique implements Uniquer.
func (*Database) SupportsUnique() bool { return true }

// Push implements Driver.
func (d *Database) Push(ctx context.Context, m *Message) error { return d.PushTx(ctx, d.db, m) }

// PushTx inserts m with ex, so it is enqueued only if ex's transaction
// commits (Queue.DispatchTx).
func (d *Database) PushTx(ctx context.Context, ex database.Executor, m *Message) error {
	m, err := d.storable(ctx, ex, m)
	if err != nil {
		return err
	}

	unique := strings.HasPrefix(m.ID, "u:")

	stmt, args, err := insertJob("{j}", m, "seq", d.nextSeq())
	if err != nil {
		return err
	}

	// A unique job has a stable id: the primary key refuses a second copy and the clash is not an error to the
	// caller. Only the id clash is ignored: MySQL's INSERT IGNORE would also turn a truncated queue name or a NOT NULL
	// violation into a warning and lose the job, so it uses a no-op ON DUPLICATE KEY UPDATE (0 rows affected).
	if unique {
		stmt = ignoreIDClash(ex.Dialect(), stmt)
	}

	res, err := ex.ExecContext(ctx, d.q(ex.Dialect(), stmt), args...)
	if err != nil && len(m.Meta) > 0 && unknownColumn(err) {
		return errNoMeta(err)
	}

	if err != nil || !unique {
		return err
	}

	if n, rerr := res.RowsAffected(); rerr == nil && n == 0 {
		return ErrDuplicate
	}

	return nil
}

// ignoreIDClash makes an INSERT do nothing, with 0 rows affected, when the
// id is taken. Only that clash is ignored: MySQL's INSERT IGNORE would also
// turn a truncated queue name or a NOT NULL violation into a warning.
func ignoreIDClash(dl database.Dialect, stmt string) string {
	if database.MustCapabilities(dl).Family == "mysql" {
		return stmt + ` ON DUPLICATE KEY UPDATE id = id`
	}

	return stmt + ` ON CONFLICT (id) DO NOTHING`
}

// storable is m, without its values when they are all Optional and the jobs table has no meta column. It asks
// before the INSERT because a failed statement would end a PostgreSQL transaction.
func (d *Database) storable(ctx context.Context, ex database.Executor, m *Message) (*Message, error) {
	if len(m.Meta) == 0 || required(m.Meta) || d.hasMeta.Load() {
		return m, nil
	}

	found, err := d.hasColumnOn(ctx, ex, "{j}", "meta")
	if err != nil {
		return nil, fmt.Errorf("queue: probe meta column: %w", err)
	}

	if found {
		d.hasMeta.Store(true) // a column is added, never removed
		return m, nil
	}

	bare := *m
	bare.Meta = nil

	return &bare, nil
}

func errNoMeta(err error) error { return fmt.Errorf("%w: %w", ErrNoMetaColumn, err) }

// Pop implements Driver.
func (d *Database) Pop(ctx context.Context, queues []string) (*Message, error) {
	dl := d.db.Dialect()
	if database.MustCapabilities(dl).Family == "mysql" {
		return d.popMySQL(ctx, dl, queues)
	}

	lock := ""

	if database.MustCapabilities(dl).Family == "postgres" {
		lock = " FOR UPDATE SKIP LOCKED"
	}

	stmt := d.q(dl, `UPDATE {j} SET reserved_at = ? WHERE id = (
		SELECT id FROM {j} WHERE queue = ? AND available_at <= ?
			AND (reserved_at = 0 OR reserved_at + timeout_ms + ? <= ?)
		`+popOrder+` LIMIT 1`+lock+`)
		RETURNING *`)

	now := ms(d.clock())

	for _, name := range queues {
		m, err := queryJob(ctx, d.db.QueryWriteContext, stmt, now, name, now, d.grace.Milliseconds(), now)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("queue: reserve: %w", err)
		}

		d.reserved.Store(m, now)

		return m, nil
	}

	return nil, nil
}

// popMySQL reserves a job in a transaction: MySQL has no RETURNING and
// cannot UPDATE a table it selects from in a subquery, so the row is
// locked with SKIP LOCKED (MySQL 8, MariaDB 10.6+) and then updated.
func (d *Database) popMySQL(ctx context.Context, dl database.Dialect, queues []string) (*Message, error) {
	sel := d.q(dl, `SELECT * FROM {j} WHERE queue = ? AND available_at <= ?
			AND (reserved_at = 0 OR reserved_at + timeout_ms + ? <= ?)
		`+popOrder+` LIMIT 1 FOR UPDATE SKIP LOCKED`)
	upd := d.q(dl, `UPDATE {j} SET reserved_at = ? WHERE id = ?`)

	now := ms(d.clock())

	for _, name := range queues {
		var m *Message

		err := d.db.Tx(ctx, func(tx *database.Tx) error {
			var err error

			m, err = queryJob(ctx, tx.QueryContext, sel, name, now, d.grace.Milliseconds(), now)
			if err != nil {
				return err
			}

			_, err = tx.ExecContext(ctx, upd, now, m.ID)

			return err
		})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("queue: reserve: %w", err)
		}

		d.reserved.Store(m, now)

		return m, nil
	}

	return nil, nil
}

// insertJob returns the INSERT of m into table, plus one more column. The meta column is named only when the job
// has values to keep, so a table without it takes every other job.
func insertJob(table string, m *Message, extra string, value any) (string, []any, error) {
	columns := jobColumns + ", " + extra
	args := []any{
		m.ID, m.Queue, m.Kind, string(m.Payload), m.Attempts, m.MaxRetries, m.Timeout.Milliseconds(),
		ms(m.AvailableAt), ms(m.CreatedAt), m.LastError, value,
	}

	if len(m.Meta) > 0 {
		meta, err := encodeMeta(m.Meta)
		if err != nil {
			return "", nil, err
		}

		columns += ", meta"

		args = append(args, meta)
	}

	marks := strings.TrimSuffix(strings.Repeat("?, ", len(args)), ", ")

	return "INSERT INTO " + table + " (" + columns + ") VALUES (" + marks + ")", args, nil
}

// carry is how Retry moves failed jobs back with their values.
type carry struct {
	// columns are the optional columns both tables have.
	columns string
	// keep is the condition of the rows that stay, and why they do.
	keep string
	why  error
}

// lostRows matches a job dispatched with values ([valuesSuffix]).
const lostRows = `id LIKE '%` + valuesSuffix + `'`

// carried looks at which of the two tables can hold the values.
func (d *Database) carried(ctx context.Context) (carry, error) {
	dl := d.db.Dialect()

	inFailed, err := d.hasColumn(ctx, dl, "{f}", "meta")
	if err != nil {
		return carry{}, err
	}

	if !inFailed {
		return carry{keep: "(" + lostRows + ")", why: ErrValuesLost}, nil
	}

	inJobs, err := d.hasColumn(ctx, dl, "{j}", "meta")
	if err != nil {
		return carry{}, err
	}

	if !inJobs {
		// COALESCE keeps the condition true or false, never NULL.
		return carry{
			keep: "(COALESCE(meta, '') <> '' OR " + lostRows + ")",
			why:  ErrNoMetaColumn,
		}, nil
	}

	return carry{
		columns: ", meta",
		keep:    "(COALESCE(meta, '') = '' AND " + lostRows + ")",
		why:     ErrValuesLost,
	}, nil
}

// ErrReservationLost is returned by Ack, Release and Fail when the job's
// reservation expired and another worker reserved it again: the job
// belongs to that worker now, so the stale result is dropped.
var ErrReservationLost = errors.New("queue: job reservation lost to another worker")

// owns returns the WHERE clause and arguments matching m only while it
// still holds the reservation Pop gave it. Messages that did not come
// from this driver's Pop match by id.
func (d *Database) owns(m *Message) (string, []any) {
	if at, ok := d.reserved.LoadAndDelete(m); ok {
		return ` WHERE id = ? AND reserved_at = ?`, []any{m.ID, at}
	}

	return ` WHERE id = ?`, []any{m.ID}
}

func settled(res sql.Result, err error) error {
	if err != nil {
		return err
	}

	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrReservationLost
	}

	return nil
}

// Ack implements Driver.
func (d *Database) Ack(ctx context.Context, m *Message) error {
	where, args := d.owns(m)
	return settled(d.db.ExecContext(ctx, d.q(d.db.Dialect(), `DELETE FROM {j}`+where), args...))
}

// Release implements Driver.
func (d *Database) Release(ctx context.Context, m *Message) error {
	where, args := d.owns(m)

	return settled(d.db.ExecContext(ctx, d.q(d.db.Dialect(),
		`UPDATE {j} SET reserved_at = 0, attempts = ?, available_at = ?, last_error = ?`+where),
		append([]any{m.Attempts, ms(m.AvailableAt), m.LastError}, args...)...))
}

// Fail implements Driver: the job moves to the failed table.
func (d *Database) Fail(ctx context.Context, m *Message) error { return d.FailAndPush(ctx, m, nil) }

// AckAndPush implements Chainer in one transaction.
func (d *Database) AckAndPush(ctx context.Context, m *Message, next []*Message) error {
	where, args := d.owns(m)

	return d.db.Tx(ctx, func(tx *database.Tx) error {
		// Delete first: if the reservation was lost, nothing is stored.
		if err := settled(tx.ExecContext(ctx, d.q(tx.Dialect(), `DELETE FROM {j}`+where), args...)); err != nil {
			return err
		}

		return d.pushAll(ctx, tx, next)
	})
}

func (d *Database) pushAll(ctx context.Context, ex database.Executor, ms []*Message) error {
	for _, m := range ms {
		if err := d.PushTx(ctx, ex, m); err != nil {
			return err
		}
	}

	return nil
}

// FailAndPush implements Chainer in one transaction.
func (d *Database) FailAndPush(ctx context.Context, m *Message, next []*Message) error {
	where, args := d.owns(m)

	err := d.fail(ctx, m, where, args, next)
	if err != nil && len(m.Meta) > 0 && unknownColumn(err) {
		// Only the failed table misses the column: keeping the job matters more than its values.
		slog.WarnContext(ctx, "queue: the failed jobs table has no meta column; run the queue migration",
			"job", m.Kind, "id", m.ID)

		// The marked id records that the values are gone: the job stays in
		// the failed jobs and Retry refuses it.
		bare := *m
		bare.Meta = nil
		if required(m.Meta) {
			bare.ID = markValues(m.ID)
		}

		err = d.fail(ctx, &bare, where, args, next)
	}

	return err
}

func (d *Database) fail(ctx context.Context, m *Message, where string, args []any, next []*Message) error {
	return d.db.Tx(ctx, func(tx *database.Tx) error {
		// Delete first: if the reservation was lost, nothing is copied.
		if err := settled(tx.ExecContext(ctx, d.q(tx.Dialect(), `DELETE FROM {j}`+where), args...)); err != nil {
			return err
		}

		// A unique job keeps its id across dispatches, so an older failed copy of it may exist: the newest failure
		// replaces it instead of clashing on the primary key.
		if _, err := tx.ExecContext(ctx, d.q(tx.Dialect(), `DELETE FROM {f} WHERE id = ?`), m.ID); err != nil {
			return err
		}

		stmt, args, err := insertJob("{f}", m, "failed_at", ms(d.clock()))
		if err != nil {
			return err
		}

		if _, err = tx.ExecContext(ctx, d.q(tx.Dialect(), stmt), args...); err != nil {
			return err
		}

		return d.pushAll(ctx, tx, next)
	})
}

// Failed implements FailedStore, newest first.
func (d *Database) Failed(ctx context.Context) ([]FailedJob, error) {
	return d.FailedPage(ctx, 0)
}

// FailedPage implements FailedPager: at most limit failed jobs, newest
// first; limit < 1 lists all of them.
func (d *Database) FailedPage(ctx context.Context, limit int) ([]FailedJob, error) {
	sqlText := `SELECT * FROM {f} ORDER BY failed_at DESC, id`

	var args []any

	if limit >= 1 {
		sqlText += ` LIMIT ?`

		args = append(args, limit)
	}

	rows, err := d.db.QueryContext(ctx, d.q(d.db.Dialect(), sqlText), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []FailedJob

	for rows.Next() {
		var at int64

		m, err := scanRow(rows, &at)
		if err != nil {
			return nil, err
		}

		out = append(out, FailedJob{Message: *m, FailedAt: fromMS(at)})
	}

	return out, rows.Err()
}

// Retry implements FailedStore: the jobs (all when ids is empty) go back
// to the queue with their attempts reset. The batch shares one seq, so
// retried jobs of the same millisecond pop in id order.
//
// A job that would come back without its propagated values stays in the
// failed jobs: the others are re-queued and counted, and the error says why,
// with [ErrValuesLost] (they are gone) or [ErrNoMetaColumn] (the jobs table
// cannot hold them: run the migration and retry).
func (d *Database) Retry(ctx context.Context, ids ...string) (int, error) {
	carry, err := d.carried(ctx)
	if err != nil {
		return 0, err
	}

	var (
		n       int
		refused error
	)

	err = d.db.Tx(ctx, func(tx *database.Tx) error {
		where, args := idFilter(ids)
		now := ms(d.clock())

		cond := " WHERE"
		if where != "" {
			cond = where + " AND"
		}

		// keep matches the rows that may not be re-queued.
		var held int
		if err := tx.QueryRowContext(ctx, d.q(tx.Dialect(), `SELECT COUNT(*) FROM {f}`+cond+` `+carry.keep),
			args...).Scan(&held); err != nil {
			return err
		}

		if held > 0 {
			refused = fmt.Errorf("queue: %d job(s) left in the failed jobs: %w", held, carry.why)
		}

		// A failed unique job whose key was dispatched again already has a live copy: that copy replaces the failed
		// one (it is dropped below, not counted), so the batch never fails on the primary key. Any other id clash
		// is still an error that rolls the batch back.
		// shortcut: a Dispatch(Unique) committing between this check and the insert (READ COMMITTED) still clashes
		// and rolls the batch back; the operator reruns Retry. Upgrade if that shows up in practice.
		res, err := tx.ExecContext(ctx, d.q(tx.Dialect(), `INSERT INTO {j} (`+jobColumns+carry.columns+`, seq)
			SELECT id, queue, kind, payload, 0, max_retries, timeout_ms, ?, created_at, last_error`+carry.columns+
			`, ? FROM {f}`+cond+` NOT `+carry.keep+` AND id NOT IN (SELECT id FROM {j} WHERE id LIKE 'u:%' OR id LIKE 'd:%')`),
			append([]any{now, d.nextSeq()}, args...)...)
		if err != nil {
			return err
		}

		affected, err := res.RowsAffected()
		n = int(affected)

		if err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx, d.q(tx.Dialect(), `DELETE FROM {f}`+cond+` NOT `+carry.keep), args...)

		return err
	})
	if err != nil {
		return 0, err
	}

	return n, refused
}

// Forget implements FailedStore: it deletes failed jobs (all when ids is
// empty).
func (d *Database) Forget(ctx context.Context, ids ...string) (int, error) {
	where, args := idFilter(ids)

	res, err := d.db.ExecContext(ctx, d.q(d.db.Dialect(), `DELETE FROM {f}`+where), args...)
	if err != nil {
		return 0, err
	}

	n, err := res.RowsAffected()

	return int(n), err
}

func idFilter(ids []string) (string, []any) {
	if len(ids) == 0 {
		return "", nil
	}

	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}

	return " WHERE id IN (" + strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ") + ")", args
}

// Pending returns the number of jobs waiting or running.
func (d *Database) Pending(ctx context.Context) (int, error) {
	var n int

	err := d.db.QueryRowContext(ctx, d.q(d.db.Dialect(), `SELECT COUNT(*) FROM {j}`)).Scan(&n)

	return n, err
}
