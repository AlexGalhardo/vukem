package queue

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/AlexGalhardo/vukem/database"
)

type memoryBatch struct {
	id              string
	name            string
	scope           string
	total           int
	pending         int
	failed          int
	allowFailures   bool
	catchDispatched bool
	settled         []byte
	thenJob         *Message
	catchJob        *Message
	finallyJob      *Message
	firstFailure    *Failure
	createdAt       time.Time
	cancelledAt     time.Time
	finishedAt      time.Time
}

func (b *memoryBatch) status() BatchStatus {
	return BatchStatus{
		ID:            b.id,
		Name:          b.name,
		Total:         b.total,
		Pending:       b.pending,
		Failed:        b.failed,
		Cancelled:     !b.cancelledAt.IsZero(),
		AllowFailures: b.allowFailures,
		CreatedAt:     b.createdAt,
		CancelledAt:   b.cancelledAt,
		FinishedAt:    b.finishedAt,
	}
}

// CreateBatch implements Batcher; ex is ignored.
func (d *Memory) CreateBatch(_ context.Context, _ database.Executor, rec *BatchRecord, jobs []*Message) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.batches == nil {
		d.batches = map[string]*memoryBatch{}
	}

	pending := rec.Total
	if !rec.FinishedAt.IsZero() {
		pending = 0
	}

	d.batches[rec.ID] = &memoryBatch{
		id:            rec.ID,
		name:          rec.Name,
		scope:         rec.Scope,
		total:         rec.Total,
		pending:       pending,
		allowFailures: rec.AllowFailures,
		settled:       newSettledBits(rec.Total),
		thenJob:       rec.Then,
		catchJob:      rec.Catch,
		finallyJob:    rec.Finally,
		createdAt:     rec.CreatedAt,
		finishedAt:    rec.FinishedAt,
	}

	d.add(jobs)

	return nil
}

// BatchStatus implements Batcher.
func (d *Memory) BatchStatus(_ context.Context, id, scope string) (BatchStatus, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	b, ok := d.batches[id]
	if !ok || b.scope != scope {
		return BatchStatus{}, ErrBatchNotFound
	}

	return b.status(), nil
}

// BatchCancelled implements Batcher.
func (d *Memory) BatchCancelled(_ context.Context, id string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	b, ok := d.batches[id]
	if !ok {
		return false, nil
	}

	return !b.cancelledAt.IsZero(), nil
}

// dropWaitingLocked removes waiting member jobs of batchID from d.ready; d.mu is held.
func (d *Memory) dropWaitingLocked(batchID string, b *memoryBatch) {
	prefix := "b:" + batchID + ":"

	d.ready = slices.DeleteFunc(d.ready, func(m *Message) bool {
		if !strings.HasPrefix(m.ID, prefix) {
			return false
		}

		if idx, ok := parseBatchJobIndex(batchID, m.ID); ok && markSettled(b.settled, idx) {
			b.pending = max(b.pending-1, 0)
		}

		return true
	})
}

// CancelBatch implements Batcher.
func (d *Memory) CancelBatch(_ context.Context, id, scope string) ([]*Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	b, ok := d.batches[id]
	if !ok || b.scope != scope {
		return nil, ErrBatchNotFound
	}

	if !b.finishedAt.IsZero() {
		return nil, nil
	}

	now := d.now().UTC()
	if b.cancelledAt.IsZero() {
		b.cancelledAt = now
	}

	d.dropWaitingLocked(id, b)

	var callbacks []*Message

	if b.pending == 0 && b.finishedAt.IsZero() {
		b.finishedAt = now
		if b.finallyJob != nil {
			cb, err := WithBatchFailure(cloneCallback(b.finallyJob, now), b.firstFailure)
			if err != nil {
				return nil, err
			}

			callbacks = append(callbacks, cb)
		}
	}

	d.add(callbacks)

	return callbacks, nil
}

// SettleBatchJob implements Batcher.
func (d *Memory) SettleBatchJob(_ context.Context, m *Message, batchID string, index int,
	outcome BatchOutcome, failure *Failure,
) ([]*Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	delete(d.reserved, m.ID)

	if outcome == BatchFailed {
		d.failed = append(d.failed, *m)
	}

	b, ok := d.batches[batchID]
	if !ok {
		return nil, nil
	}

	if !markSettled(b.settled, index) {
		return nil, nil
	}

	now := d.now().UTC()
	b.pending = max(b.pending-1, 0)

	var callbacks []*Message

	if outcome == BatchFailed {
		b.failed++

		if b.firstFailure == nil && failure != nil {
			cp := *failure
			b.firstFailure = &cp
		}

		if !b.catchDispatched && b.cancelledAt.IsZero() && b.catchJob != nil {
			b.catchDispatched = true

			cb, err := WithBatchFailure(cloneCallback(b.catchJob, now), failure)
			if err != nil {
				return nil, err
			}

			callbacks = append(callbacks, cb)
		}

		if !b.allowFailures && b.cancelledAt.IsZero() {
			b.cancelledAt = now
			d.dropWaitingLocked(batchID, b)
		}
	}

	if b.pending == 0 && b.finishedAt.IsZero() {
		b.finishedAt = now

		if b.failed == 0 && b.cancelledAt.IsZero() && b.thenJob != nil {
			callbacks = append(callbacks, cloneCallback(b.thenJob, now))
		}

		if b.finallyJob != nil {
			cb, err := WithBatchFailure(cloneCallback(b.finallyJob, now), b.firstFailure)
			if err != nil {
				return nil, err
			}

			callbacks = append(callbacks, cb)
		}
	}

	d.add(callbacks)

	return callbacks, nil
}

// PruneBatches implements Batcher.
func (d *Memory) PruneBatches(_ context.Context, cutoff time.Time) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	var n int64

	for id, b := range d.batches {
		var terminal time.Time

		switch {
		case !b.finishedAt.IsZero():
			terminal = b.finishedAt
		case !b.cancelledAt.IsZero():
			terminal = b.cancelledAt
		default:
			continue
		}

		if terminal.Before(cutoff) {
			delete(d.batches, id)
			n++
		}
	}

	return n, nil
}
