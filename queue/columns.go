package queue

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/AlexGalhardo/vukem/database"
)

// metaColumn holds the propagated values of a job as JSON. It is nullable, so workers of an older release keep
// inserting into a table that has it.
const metaColumn = `meta TEXT`

// ErrNoMetaColumn is returned by the database driver for a job with propagated values when its table has no meta
// column: run the queue migrations ([Migrations]) or [Database.CreateTables].
var ErrNoMetaColumn = errors.New("queue: the jobs table has no meta column: run the queue migration")

// hasColumn probes for column in table ({j} or {f}).
func (d *Database) hasColumn(ctx context.Context, dl database.Dialect, table, column string) (bool, error) {
	var v sql.RawBytes

	rows, err := d.db.QueryContext(ctx, d.q(dl, `SELECT `+column+` FROM `+table+` WHERE 1 = 0`))
	if err != nil {
		if unknownColumn(err) {
			return false, nil
		}

		return false, err
	}

	defer rows.Close()

	for rows.Next() {
		if err := rows.Scan(&v); err != nil {
			return false, err
		}
	}

	if err := rows.Err(); err != nil {
		if unknownColumn(err) {
			return false, nil
		}

		return false, err
	}

	return true, nil
}

// hasColumnOn reports whether table ({j} or {f}) has column by inspecting the
// result metadata of an empty query on ex, so it never aborts a PostgreSQL
// transaction and never blocks on a single-connection SQLite pool.
func (d *Database) hasColumnOn(ctx context.Context, ex database.Executor, table, column string) (bool, error) {
	rows, err := ex.QueryContext(ctx, d.q(ex.Dialect(), `SELECT * FROM `+table+` WHERE 1 = 0`))
	if err != nil {
		return false, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return false, err
	}

	if err := rows.Err(); err != nil {
		return false, err
	}

	return slices.ContainsFunc(cols, func(name string) bool {
		return strings.EqualFold(name, column)
	}), nil
}

// addColumn adds definition to table when the column is missing. When two processes boot at once and the ALTER
// loses the race, the second probe sees the column and the error is dropped.
func (d *Database) addColumn(ctx context.Context, dl database.Dialect, table, column, definition string) error {
	exists, err := d.hasColumn(ctx, dl, table, column)
	if err != nil {
		return fmt.Errorf("queue: probe %s column: %w", column, err)
	}

	if exists {
		return nil
	}

	_, alterErr := d.db.ExecContext(ctx, d.q(dl, `ALTER TABLE `+table+` ADD COLUMN `+definition))
	if alterErr == nil {
		return nil
	}

	if exists, err := d.hasColumn(ctx, dl, table, column); err != nil || !exists {
		return fmt.Errorf("queue: add %s column: %w", column, errors.Join(alterErr, err))
	}

	return nil
}

// ensureOptional adds what only newer features need. A failure (a database user without ALTER rights whose tables
// come from migrations) must not stop an app that does not use them: it is logged, and the feature refuses to
// dispatch until the migration ran.
func (d *Database) ensureOptional(ctx context.Context, dl database.Dialect) {
	for _, table := range []string{"{j}", "{f}"} {
		if err := d.addColumn(ctx, dl, table, "meta", metaColumn); err != nil {
			slog.WarnContext(ctx, "queue: propagated context needs the meta column; run the queue migration",
				"err", err)
		}
	}

	for _, stmt := range batchTableDDL(dl, d.batches) {
		if _, err := d.db.ExecContext(ctx, stmt); err != nil {
			slog.WarnContext(ctx, "queue: job batches need the job_batches table; run the queue migration",
				"err", err)
			break
		}
	}
}

// scanRow reads the current row of rows by column name, so a table with more or fewer optional columns than this
// release knows still reads. failedAt receives failed_at when it is not nil.
func scanRow(rows *sql.Rows, failedAt *int64) (*Message, error) {
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	var (
		m                    Message
		payload              string
		timeout, avail, made int64
		meta                 sql.NullString
	)

	targets := map[string]any{
		"id": &m.ID, "queue": &m.Queue, "kind": &m.Kind, "payload": &payload, "attempts": &m.Attempts,
		"max_retries": &m.MaxRetries, "timeout_ms": &timeout, "available_at": &avail, "created_at": &made,
		"last_error": &m.LastError, "meta": &meta,
	}
	if failedAt != nil {
		targets["failed_at"] = failedAt
	}

	dest := make([]any, len(names))
	for i, name := range names {
		if t, ok := targets[strings.ToLower(name)]; ok {
			dest[i] = t
		} else {
			dest[i] = new(any)
		}
	}

	if err := rows.Scan(dest...); err != nil {
		return nil, err
	}

	m.Payload = []byte(payload)
	m.Timeout = time.Duration(timeout) * time.Millisecond
	m.AvailableAt, m.CreatedAt = fromMS(avail), fromMS(made)

	if meta.String != "" {
		if err := json.Unmarshal([]byte(meta.String), &m.Meta); err != nil {
			return nil, fmt.Errorf("queue: decode the meta of job %s: %w", m.ID, err)
		}
	}

	return &m, nil
}

// queryFunc is the QueryContext of a transaction, or the QueryWriteContext of a database, whose QueryContext goes
// to the reader pool.
type queryFunc func(ctx context.Context, query string, args ...any) (*sql.Rows, error)

// queryJob returns the first row of the query as a job, or sql.ErrNoRows.
func queryJob(ctx context.Context, run queryFunc, query string, args ...any) (m *Message, err error) {
	rows, err := run(ctx, query, args...)
	if err != nil {
		return nil, err
	}

	defer func() {
		if cerr := rows.Close(); err == nil && cerr != nil {
			m, err = nil, cerr
		}
	}()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}

		return nil, sql.ErrNoRows
	}

	return scanRow(rows, nil)
}

// encodeMeta returns the column value of meta.
func encodeMeta(meta map[string]string) (string, error) {
	b, err := json.Marshal(meta)
	if err != nil {
		return "", fmt.Errorf("queue: encode the job meta: %w", err)
	}

	return string(b), nil
}
