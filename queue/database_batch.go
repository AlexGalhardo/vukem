package queue

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/AlexGalhardo/vukem/database"
)

// DefaultBatchesTable is the batches table the database queue owns when
// DatabaseOptions.BatchesTable is empty.
const DefaultBatchesTable = "job_batches"

// BatchMigrationID is the id of the migration that creates the job batches
// table (see [Migrations]).
const BatchMigrationID = "20261228000001_vukem_create_job_batches"

// batchTableDDL returns the DDL statements for the job_batches table on dl.
func batchTableDDL(dl database.Dialect, batches string) []string {
	if database.MustCapabilities(dl).Family == "mysql" {
		return mysqlBatchTableDDL(dl, batches)
	}

	stmts := []string{
		`CREATE TABLE IF NOT EXISTS {b} (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL DEFAULT '',
			scope TEXT NOT NULL DEFAULT '',
			total INTEGER NOT NULL,
			pending INTEGER NOT NULL,
			failed INTEGER NOT NULL DEFAULT 0,
			allow_failures INTEGER NOT NULL DEFAULT 0,
			catch_dispatched INTEGER NOT NULL DEFAULT 0,
			settled TEXT NOT NULL DEFAULT '',
			then_job TEXT NOT NULL DEFAULT '',
			catch_job TEXT NOT NULL DEFAULT '',
			finally_job TEXT NOT NULL DEFAULT '',
			meta TEXT NOT NULL DEFAULT '',
			first_failure TEXT NOT NULL DEFAULT '',
			created_at BIGINT NOT NULL,
			cancelled_at BIGINT NOT NULL DEFAULT 0,
			finished_at BIGINT NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS ` + dl.Quote(batches+"_finished") + ` ON {b} (finished_at, cancelled_at)`,
	}

	for i, stmt := range stmts {
		stmts[i] = renderTables(dl, "", "", batches, stmt)
	}

	return stmts
}

func mysqlBatchTableDDL(dl database.Dialect, batches string) []string {
	stmt := `CREATE TABLE IF NOT EXISTS {b} (
		id VARBINARY(255) NOT NULL PRIMARY KEY,
		name VARCHAR(255) NOT NULL,
		scope VARCHAR(255) NOT NULL,
		total INT NOT NULL,
		pending INT NOT NULL,
		failed INT NOT NULL DEFAULT 0,
		allow_failures TINYINT(1) NOT NULL DEFAULT 0,
		catch_dispatched TINYINT(1) NOT NULL DEFAULT 0,
		settled LONGTEXT NOT NULL,
		then_job LONGTEXT NOT NULL,
		catch_job LONGTEXT NOT NULL,
		finally_job LONGTEXT NOT NULL,
		meta LONGTEXT NOT NULL,
		first_failure LONGTEXT NOT NULL,
		created_at BIGINT NOT NULL,
		cancelled_at BIGINT NOT NULL DEFAULT 0,
		finished_at BIGINT NOT NULL DEFAULT 0,
		INDEX ` + dl.Quote(batches+"_finished") + ` (finished_at, cancelled_at)
	)`

	return []string{renderTables(dl, "", "", batches, stmt)}
}

// unknownTable reports whether err is the dialect's "table does not exist"
// error: SQLSTATE 42P01 on PostgreSQL, error 1146 on MySQL/MariaDB, "no such
// table" on SQLite.
func unknownTable(err error) bool {
	if e, ok := errors.AsType[interface {
		error
		SQLState() string
	}](err); ok {
		return e.SQLState() == "42P01"
	}

	msg := err.Error()

	return strings.Contains(msg, "no such table") || strings.Contains(msg, "Error 1146")
}

func wrapBatchErr(err error) error {
	if err != nil && unknownTable(err) {
		return fmt.Errorf("%w: %w", ErrNoBatchTable, err)
	}

	return err
}

func encodeStoredMessage(m *Message) (string, error) {
	if m == nil {
		return "", nil
	}

	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("queue: encode batch callback: %w", err)
	}

	return string(b), nil
}

func decodeStoredMessage(raw string) (*Message, error) {
	if raw == "" {
		return nil, nil
	}

	var m Message
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("queue: decode batch callback: %w", err)
	}

	return &m, nil
}

func encodeFailure(f *Failure) (string, error) {
	if f == nil {
		return "", nil
	}

	b, err := json.Marshal(f)
	if err != nil {
		return "", fmt.Errorf("queue: encode batch failure: %w", err)
	}

	return string(b), nil
}

func decodeFailure(raw string) (*Failure, error) {
	if raw == "" {
		return nil, nil
	}

	var f Failure
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		return nil, fmt.Errorf("queue: decode batch failure: %w", err)
	}

	return &f, nil
}

func boolInt(v bool) int {
	if v {
		return 1
	}

	return 0
}

// CreateBatch implements Batcher.
func (d *Database) CreateBatch(ctx context.Context, ex database.Executor, rec *BatchRecord, jobs []*Message) error {
	thenJSON, err := encodeStoredMessage(rec.Then)
	if err != nil {
		return err
	}

	catchJSON, err := encodeStoredMessage(rec.Catch)
	if err != nil {
		return err
	}

	finallyJSON, err := encodeStoredMessage(rec.Finally)
	if err != nil {
		return err
	}

	metaJSON := ""
	if len(rec.Meta) > 0 {
		metaJSON, err = encodeMeta(rec.Meta)
		if err != nil {
			return err
		}
	}

	settledHex := hex.EncodeToString(newSettledBits(rec.Total))

	pending := rec.Total
	finishedAt := int64(0)

	if !rec.FinishedAt.IsZero() {
		finishedAt = ms(rec.FinishedAt)
		pending = 0
	}

	insert := func(run database.Executor) error {
		stmt := `INSERT INTO {b} (
			id, name, scope, total, pending, failed, allow_failures, catch_dispatched,
			settled, then_job, catch_job, finally_job, meta, first_failure,
			created_at, cancelled_at, finished_at
		) VALUES (?, ?, ?, ?, ?, 0, ?, 0, ?, ?, ?, ?, ?, '', ?, 0, ?)`

		if _, err := run.ExecContext(ctx, d.q(run.Dialect(), stmt),
			rec.ID, rec.Name, rec.Scope, rec.Total, pending, boolInt(rec.AllowFailures),
			settledHex, thenJSON, catchJSON, finallyJSON, metaJSON,
			ms(rec.CreatedAt), finishedAt,
		); err != nil {
			return wrapBatchErr(err)
		}

		return d.pushAll(ctx, run, jobs)
	}

	if _, isTx := ex.(*database.Tx); isTx {
		return insert(ex)
	}

	return d.db.Tx(ctx, func(tx *database.Tx) error { return insert(tx) })
}

// BatchStatus implements Batcher.
func (d *Database) BatchStatus(ctx context.Context, id, scope string) (BatchStatus, error) {
	var (
		st                                 BatchStatus
		allow                              int
		createdMS, cancelledMS, finishedMS int64
	)

	err := d.db.QueryRowContext(ctx, d.q(d.db.Dialect(),
		`SELECT id, name, total, pending, failed, allow_failures, created_at, cancelled_at, finished_at
		FROM {b} WHERE id = ? AND scope = ?`), id, scope).Scan(
		&st.ID, &st.Name, &st.Total, &st.Pending, &st.Failed, &allow,
		&createdMS, &cancelledMS, &finishedMS,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return BatchStatus{}, ErrBatchNotFound
	}

	if err != nil {
		return BatchStatus{}, wrapBatchErr(err)
	}

	st.AllowFailures = allow != 0
	st.CreatedAt = fromMS(createdMS)

	if cancelledMS > 0 {
		st.Cancelled = true
		st.CancelledAt = fromMS(cancelledMS)
	}

	if finishedMS > 0 {
		st.FinishedAt = fromMS(finishedMS)
	}

	return st, nil
}

// BatchCancelled implements Batcher.
func (d *Database) BatchCancelled(ctx context.Context, id string) (bool, error) {
	var cancelledMS int64

	err := d.db.QueryRowContext(ctx, d.q(d.db.Dialect(),
		`SELECT cancelled_at FROM {b} WHERE id = ?`), id).Scan(&cancelledMS)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, wrapBatchErr(err)
	}

	return cancelledMS > 0, nil
}

type batchRow struct {
	total           int
	pending         int
	failed          int
	allowFailures   bool
	catchDispatched bool
	settled         []byte
	thenRaw         string
	catchRaw        string
	finallyRaw      string
	firstFailureRaw string
	cancelledAt     int64
	finishedAt      int64
}

func (d *Database) lockBatchRow(ctx context.Context, tx *database.Tx, id string, scope *string) (*batchRow, error) {
	dl := tx.Dialect()
	lock := ""

	if fam := database.MustCapabilities(dl).Family; fam == "postgres" || fam == "mysql" {
		lock = " FOR UPDATE"
	}

	where := "WHERE id = ?"
	args := []any{id}

	if scope != nil {
		where = "WHERE id = ? AND scope = ?"
		args = append(args, *scope)
	}

	var (
		row                    batchRow
		allow, catchDispatched int
		settledHex             string
	)

	err := tx.QueryRowContext(ctx, d.q(dl,
		`SELECT total, pending, failed, allow_failures, catch_dispatched, settled,
			then_job, catch_job, finally_job, first_failure, cancelled_at, finished_at
		FROM {b} `+where+lock), args...).Scan(
		&row.total, &row.pending, &row.failed, &allow, &catchDispatched, &settledHex,
		&row.thenRaw, &row.catchRaw, &row.finallyRaw, &row.firstFailureRaw,
		&row.cancelledAt, &row.finishedAt,
	)
	if err != nil {
		return nil, wrapBatchErr(err)
	}

	row.allowFailures = allow != 0
	row.catchDispatched = catchDispatched != 0

	if settledHex != "" {
		row.settled, err = hex.DecodeString(settledHex)
		if err != nil {
			return nil, fmt.Errorf("queue: decode batch settled bits: %w", err)
		}
	}

	if len(row.settled) < (row.total+7)/8 {
		padded := newSettledBits(row.total)
		copy(padded, row.settled)
		row.settled = padded
	}

	return &row, nil
}

func (d *Database) waitingBatchJobIDs(ctx context.Context, tx *database.Tx, lo, hi string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, d.q(tx.Dialect(),
		`SELECT id FROM {j} WHERE id >= ? AND id < ? AND reserved_at = 0`), lo, hi)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []string

	for rows.Next() {
		var jid string
		if err := rows.Scan(&jid); err != nil {
			return nil, err
		}

		ids = append(ids, jid)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return ids, nil
}

// dropWaitingBatchJobs deletes unreserved member jobs of batchID inside tx and
// marks their bits in row.settled, decrementing row.pending for each newly
// accounted job.
func (d *Database) dropWaitingBatchJobs(ctx context.Context, tx *database.Tx, batchID string, row *batchRow) error {
	lo, hi := "b:"+batchID+":", "b:"+batchID+";"

	ids, err := d.waitingBatchJobIDs(ctx, tx, lo, hi)
	if err != nil {
		return err
	}

	if len(ids) == 0 {
		return nil
	}

	if _, err := tx.ExecContext(ctx, d.q(tx.Dialect(),
		`DELETE FROM {j} WHERE id >= ? AND id < ? AND reserved_at = 0`), lo, hi); err != nil {
		return err
	}

	for _, jid := range ids {
		if idx, ok := parseBatchJobIndex(batchID, jid); ok && markSettled(row.settled, idx) {
			row.pending = max(row.pending-1, 0)
		}
	}

	return nil
}

func buildFinallyCallback(row *batchRow, now time.Time) (*Message, error) {
	fin, err := decodeStoredMessage(row.finallyRaw)
	if err != nil {
		return nil, err
	}

	firstFailure, err := decodeFailure(row.firstFailureRaw)
	if err != nil {
		return nil, err
	}

	return WithBatchFailure(cloneCallback(fin, now), firstFailure)
}

// CancelBatch implements Batcher.
func (d *Database) CancelBatch(ctx context.Context, id, scope string) ([]*Message, error) {
	var callbacks []*Message

	err := d.db.Tx(ctx, func(tx *database.Tx) error {
		var txErr error

		callbacks, txErr = d.cancelBatchInTx(ctx, tx, id, scope)

		return txErr
	})
	if err != nil {
		return nil, err
	}

	return callbacks, nil
}

func (d *Database) cancelBatchInTx(ctx context.Context, tx *database.Tx, id, scope string) ([]*Message, error) {
	row, err := d.lockBatchRow(ctx, tx, id, &scope)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrBatchNotFound
	}

	if err != nil {
		return nil, err
	}

	if row.finishedAt > 0 {
		return nil, nil
	}

	now := d.clock().UTC()
	nowMS := ms(now)

	if row.cancelledAt == 0 {
		row.cancelledAt = nowMS
	}

	if err := d.dropWaitingBatchJobs(ctx, tx, id, row); err != nil {
		return nil, err
	}

	var callbacks []*Message

	if row.pending == 0 && row.finishedAt == 0 {
		row.finishedAt = nowMS

		if row.finallyRaw != "" {
			cb, err := buildFinallyCallback(row, now)
			if err != nil {
				return nil, err
			}

			callbacks = append(callbacks, cb)
		}
	}

	if _, err := tx.ExecContext(ctx, d.q(tx.Dialect(),
		`UPDATE {b} SET pending = ?, settled = ?, cancelled_at = ?, finished_at = ? WHERE id = ?`),
		row.pending, hex.EncodeToString(row.settled), row.cancelledAt, row.finishedAt, id,
	); err != nil {
		return nil, err
	}

	if err := d.pushAll(ctx, tx, callbacks); err != nil {
		return nil, err
	}

	return callbacks, nil
}

// SettleBatchJob implements Batcher.
func (d *Database) SettleBatchJob(ctx context.Context, m *Message, batchID string, index int,
	outcome BatchOutcome, failure *Failure,
) ([]*Message, error) {
	where, args := d.owns(m)

	callbacks, err := d.settleBatchTx(ctx, m, where, args, batchID, index, outcome, failure)
	if err != nil && outcome == BatchFailed && len(m.Meta) > 0 && unknownColumn(err) {
		slog.WarnContext(ctx, "queue: the failed jobs table has no meta column; run the queue migration",
			"job", m.Kind, "id", m.ID)

		bare := *m
		bare.Meta = nil
		if required(m.Meta) {
			bare.ID = markValues(m.ID)
		}

		return d.settleBatchTx(ctx, &bare, where, args, batchID, index, outcome, failure)
	}

	return callbacks, err
}

func (d *Database) settleBatchTx(ctx context.Context, m *Message, where string, args []any,
	batchID string, index int, outcome BatchOutcome, failure *Failure,
) ([]*Message, error) {
	var callbacks []*Message

	err := d.db.Tx(ctx, func(tx *database.Tx) error {
		var txErr error

		callbacks, txErr = d.settleBatchInTx(ctx, tx, m, where, args, batchID, index, outcome, failure)

		return txErr
	})
	if err != nil {
		return nil, err
	}

	return callbacks, nil
}

func (d *Database) settleBatchInTx(ctx context.Context, tx *database.Tx, m *Message, where string, args []any,
	batchID string, index int, outcome BatchOutcome, failure *Failure,
) ([]*Message, error) {
	// Delete first: if the reservation was lost, touch nothing.
	if err := settled(tx.ExecContext(ctx, d.q(tx.Dialect(), `DELETE FROM {j}`+where), args...)); err != nil {
		return nil, err
	}

	now := d.clock().UTC()
	nowMS := ms(now)

	if outcome == BatchFailed {
		if err := d.recordFailedBatchJob(ctx, tx, m, nowMS); err != nil {
			return nil, err
		}
	}

	row, err := d.lockBatchRow(ctx, tx, batchID, nil)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	// Duplicate settlement (e.g. retried failed job or unfenced delivery):
	// job is acked/failed above, counters and callbacks stay untouched.
	if !markSettled(row.settled, index) {
		return nil, nil
	}

	row.pending = max(row.pending-1, 0)

	var callbacks []*Message

	if outcome == BatchFailed {
		cb, err := d.applyBatchFailure(ctx, tx, batchID, row, failure, now, nowMS)
		if err != nil {
			return nil, err
		}

		if cb != nil {
			callbacks = append(callbacks, cb)
		}
	}

	doneCBs, err := finishBatchCallbacks(row, now, nowMS)
	if err != nil {
		return nil, err
	}

	callbacks = append(callbacks, doneCBs...)

	if _, err := tx.ExecContext(ctx, d.q(tx.Dialect(),
		`UPDATE {b} SET pending = ?, failed = ?, catch_dispatched = ?, settled = ?,
			first_failure = ?, cancelled_at = ?, finished_at = ? WHERE id = ?`),
		row.pending, row.failed, boolInt(row.catchDispatched), hex.EncodeToString(row.settled),
		row.firstFailureRaw, row.cancelledAt, row.finishedAt, batchID,
	); err != nil {
		return nil, err
	}

	if err := d.pushAll(ctx, tx, callbacks); err != nil {
		return nil, err
	}

	return callbacks, nil
}

func (d *Database) recordFailedBatchJob(ctx context.Context, tx *database.Tx, m *Message, nowMS int64) error {
	if _, err := tx.ExecContext(ctx, d.q(tx.Dialect(), `DELETE FROM {f} WHERE id = ?`), m.ID); err != nil {
		return err
	}

	stmt, insArgs, err := insertJob("{f}", m, "failed_at", nowMS)
	if err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx, d.q(tx.Dialect(), stmt), insArgs...)

	return err
}

func (d *Database) applyBatchFailure(
	ctx context.Context, tx *database.Tx, batchID string, row *batchRow, failure *Failure, now time.Time, nowMS int64,
) (*Message, error) {
	row.failed++

	if row.firstFailureRaw == "" && failure != nil {
		raw, err := encodeFailure(failure)
		if err != nil {
			return nil, err
		}

		row.firstFailureRaw = raw
	}

	var catchCB *Message

	// Catch fires at most once, on the first failure of a non-cancelled batch.
	if !row.catchDispatched && row.cancelledAt == 0 && row.catchRaw != "" {
		row.catchDispatched = true

		catchMsg, err := decodeStoredMessage(row.catchRaw)
		if err != nil {
			return nil, err
		}

		catchCB, err = WithBatchFailure(cloneCallback(catchMsg, now), failure)
		if err != nil {
			return nil, err
		}
	}

	if !row.allowFailures && row.cancelledAt == 0 {
		row.cancelledAt = nowMS
		if err := d.dropWaitingBatchJobs(ctx, tx, batchID, row); err != nil {
			return nil, err
		}
	}

	return catchCB, nil
}

func finishBatchCallbacks(row *batchRow, now time.Time, nowMS int64) ([]*Message, error) {
	if row.pending != 0 || row.finishedAt != 0 {
		return nil, nil
	}

	row.finishedAt = nowMS

	var callbacks []*Message

	if row.failed == 0 && row.cancelledAt == 0 && row.thenRaw != "" {
		thenMsg, err := decodeStoredMessage(row.thenRaw)
		if err != nil {
			return nil, err
		}

		callbacks = append(callbacks, cloneCallback(thenMsg, now))
	}

	if row.finallyRaw != "" {
		cb, err := buildFinallyCallback(row, now)
		if err != nil {
			return nil, err
		}

		callbacks = append(callbacks, cb)
	}

	return callbacks, nil
}

// PruneBatches implements Batcher.
func (d *Database) PruneBatches(ctx context.Context, cutoff time.Time) (int64, error) {
	cut := ms(cutoff)

	res, err := d.db.ExecContext(ctx, d.q(d.db.Dialect(),
		`DELETE FROM {b} WHERE (finished_at > 0 AND finished_at < ?)
			OR (finished_at = 0 AND cancelled_at > 0 AND cancelled_at < ?)`), cut, cut)
	if err != nil {
		return 0, wrapBatchErr(err)
	}

	return res.RowsAffected()
}
