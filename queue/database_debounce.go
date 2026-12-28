package queue

import (
	"context"
	"time"

	"github.com/AlexGalhardo/vukem/database"
)

// PushDebounced implements Debouncer. The primary key holds one job per slot, so two dispatches at once leave one
// job. A dispatch that races the end of a running job of the same key can leave two, which only runs the handler
// once more.
func (d *Database) PushDebounced(ctx context.Context, ex database.Executor, m *Message,
	maxWait time.Duration,
) error {
	if ex == nil {
		ex = d.db
	}

	stored, err := d.storable(ctx, ex, m)
	if err != nil {
		return err
	}

	// The copy that is stored takes the id of its slot, which the caller's message gets back.
	err = d.debounceInto(ctx, ex, stored, maxWait)
	m.ID = stored.ID

	return err
}

// debounceInto is PushDebounced on a message the tables can hold.
func (d *Database) debounceInto(ctx context.Context, ex database.Executor, m *Message,
	maxWait time.Duration,
) error {
	clearMeta := false
	if len(m.Meta) == 0 {
		var err error

		clearMeta, err = d.hasColumnOn(ctx, ex, "{j}", "meta")
		if err != nil {
			return err
		}
	}

	ids := slotIDs(m.ID)

	// The waiting job first, wherever it is.
	for _, id := range ids {
		found, err := d.replaceWaiting(ctx, ex, id, m, maxWait, clearMeta)
		if err != nil || found {
			return err
		}
	}

	for _, id := range ids {
		cp := *m
		cp.ID = id

		stored, err := d.insertIfAbsent(ctx, ex, &cp)
		if err != nil {
			return err
		}

		if stored {
			m.ID = id
			return nil
		}

		// Taken: another dispatch just stored it, or it is running.
		found, err := d.replaceWaiting(ctx, ex, id, m, maxWait, clearMeta)
		if err != nil || found {
			return err
		}
	}

	m.ID = newID()

	return d.PushTx(ctx, ex, m)
}

// replaceWaiting puts m in the place of the job id if no worker holds it, and sets m.ID.
func (d *Database) replaceWaiting(ctx context.Context, ex database.Executor, id string, m *Message,
	maxWait time.Duration, clearMeta bool,
) (bool, error) {
	set := `queue = ?, payload = ?, max_retries = ?, timeout_ms = ?, last_error = '', seq = ?`
	args := []any{m.Queue, string(m.Payload), m.MaxRetries, m.Timeout.Milliseconds(), d.nextSeq()}

	if len(m.Meta) > 0 {
		meta, err := encodeMeta(m.Meta)
		if err != nil {
			return false, err
		}

		set += `, meta = ?`

		args = append(args, meta)
	} else if clearMeta {
		// Clear propagated values left by the replaced dispatch so the newer
		// payload never runs with a stale identity or context.
		set += `, meta = NULL`
	}

	at, limit := ms(m.AvailableAt), maxWait.Milliseconds()

	// A job that has not started yet is pushed back, up to its maximum wait.
	found, err := d.update(ctx, ex, m, `UPDATE {j} SET `+set+`,
		available_at = CASE WHEN created_at + ? < ? THEN created_at + ? ELSE ? END
		WHERE id = ? AND reserved_at = 0 AND attempts = 0`,
		append(append([]any{}, args...), limit, at, limit, at, id))
	if err != nil || found {
		if found {
			m.ID = id
		}

		return found, err
	}

	// A job waiting for a retry is superseded: it starts over.
	found, err = d.update(ctx, ex, m, `UPDATE {j} SET `+set+`, attempts = 0, created_at = ?, available_at = ?
		WHERE id = ? AND reserved_at = 0 AND attempts > 0`,
		append(append([]any{}, args...), ms(m.CreatedAt), at, id))
	if found {
		m.ID = id
	}

	return found, err
}

// update runs stmt and reports whether it changed a row.
func (d *Database) update(ctx context.Context, ex database.Executor, m *Message, stmt string,
	args []any,
) (bool, error) {
	res, err := ex.ExecContext(ctx, d.q(ex.Dialect(), stmt), args...)
	if err != nil {
		if len(m.Meta) > 0 && unknownColumn(err) {
			return false, errNoMeta(err)
		}

		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// insertIfAbsent stores m unless its id is taken.
func (d *Database) insertIfAbsent(ctx context.Context, ex database.Executor, m *Message) (bool, error) {
	stmt, args, err := insertJob("{j}", m, "seq", d.nextSeq())
	if err != nil {
		return false, err
	}

	// MySQL/MariaDB with clientFoundRows=true reports 1 row affected even for a
	// no-op ON DUPLICATE KEY UPDATE, so detect primary-key clashes directly.
	mysql := database.MustCapabilities(ex.Dialect()).Family == "mysql"
	if !mysql {
		stmt += ` ON CONFLICT (id) DO NOTHING`
	}

	res, err := ex.ExecContext(ctx, d.q(ex.Dialect(), stmt), args...)
	if err != nil {
		if mysql && d.db.UniqueViolation(err) {
			return false, nil
		}

		if len(m.Meta) > 0 && unknownColumn(err) {
			return false, errNoMeta(err)
		}

		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}
