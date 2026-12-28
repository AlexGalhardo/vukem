package queue

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/AlexGalhardo/vukem/database"
)

// Fake records dispatched jobs for tests; it stores them like Memory, so
// a test can also run them with Queue.Work.
//
//	fake := queue.NewFake()
//	app := vukemtest.New(t, bootstrap.New, vukemtest.Options{AppOptions: []vukem.Option{vukem.WithQueueDriver(fake)}})
//	... exercise the app ...
//	invoices := queue.Dispatched[jobs.SendInvoice](fake)
type Fake struct {
	*Memory

	mu   sync.Mutex
	sent []Message
}

// NewFake returns an empty fake driver.
func NewFake() *Fake { return &Fake{Memory: NewMemory()} }

// Push implements Driver and records m unless the memory driver refuses it.
func (f *Fake) Push(ctx context.Context, m *Message) error {
	// A refused duplicate (Unique) was never dispatched, so it is not recorded.
	if err := f.Memory.Push(ctx, m); err != nil {
		return err
	}

	f.mu.Lock()
	f.sent = append(f.sent, *m)
	f.mu.Unlock()

	return nil
}

// PushDebounced implements Debouncer and records every dispatch, including
// those that replaced a waiting job.
func (f *Fake) PushDebounced(ctx context.Context, ex database.Executor, m *Message, maxWait time.Duration) error {
	err := f.Memory.PushDebounced(ctx, ex, m, maxWait)
	f.record([]*Message{m}, err)

	return err
}

// AckAndPush implements Chainer and records the jobs that follow.
func (f *Fake) AckAndPush(ctx context.Context, m *Message, next []*Message) error {
	err := f.Memory.AckAndPush(ctx, m, next)
	f.record(next, err)

	return err
}

// FailAndPush implements Chainer and records the jobs that follow.
func (f *Fake) FailAndPush(ctx context.Context, m *Message, next []*Message) error {
	err := f.Memory.FailAndPush(ctx, m, next)
	f.record(next, err)

	return err
}

// CreateBatch implements Batcher and records the batch's initial jobs.
func (f *Fake) CreateBatch(ctx context.Context, ex database.Executor, rec *BatchRecord, jobs []*Message) error {
	err := f.Memory.CreateBatch(ctx, ex, rec, jobs)
	f.record(jobs, err)

	return err
}

// CancelBatch implements Batcher and records any Finally job queued.
func (f *Fake) CancelBatch(ctx context.Context, id, scope string) ([]*Message, error) {
	callbacks, err := f.Memory.CancelBatch(ctx, id, scope)
	f.record(callbacks, err)

	return callbacks, err
}

// SettleBatchJob implements Batcher and records any callbacks queued.
func (f *Fake) SettleBatchJob(ctx context.Context, m *Message, batchID string, index int,
	outcome BatchOutcome, failure *Failure,
) ([]*Message, error) {
	callbacks, err := f.Memory.SettleBatchJob(ctx, m, batchID, index, outcome, failure)
	f.record(callbacks, err)

	return callbacks, err
}

func (f *Fake) record(ms []*Message, err error) {
	if err != nil {
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	for _, m := range ms {
		f.sent = append(f.sent, *m)
	}
}

// Messages returns every dispatched message in order. A step of a chain
// shows its own kind and payload; the steps after it appear once a worker
// queues them.
func (f *Fake) Messages() []Message {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]Message, len(f.sent))
	copy(out, f.sent)

	for i := range out {
		if kind, payload, err := unwrapDisplay(&out[i]); err == nil {
			out[i].Kind, out[i].Payload = kind, payload
		}
	}

	return out
}

// Dispatched returns the dispatched jobs of type J, decoded, in order.
func Dispatched[J Job](f *Fake) []J {
	var (
		zero J
		out  []J
	)

	msgs := f.Messages()
	for i := range msgs {
		m := &msgs[i]
		if m.Kind != zero.Kind() {
			continue
		}

		var j J
		if json.Unmarshal(m.Payload, &j) == nil {
			out = append(out, j)
		}
	}

	return out
}
