package queuetest

import (
	"errors"
	"testing"
	"time"

	"github.com/AlexGalhardo/vukem/queue"
)

// testBatcher checks that a Batcher tracks counters atomically, rejects
// cross-scope access, ignores duplicate settlements and prunes old batches.
func testBatcher(t *testing.T, d queue.Driver, o Options) {
	t.Helper()

	b, ok := d.(queue.Batcher)
	if !ok {
		t.Skip("driver does not support batches")
	}

	ctx := t.Context()
	now := time.Now().UTC().Add(-time.Hour)

	before, err := o.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}

	makeMsg := func(id string) *queue.Message {
		return &queue.Message{
			ID: id, Kind: "queuetest_batch", Queue: "batch", Payload: []byte(`{}`),
			Timeout: time.Second, AvailableAt: now, CreatedAt: now,
		}
	}

	thenMsg := makeMsg("bt:qt-batch-1")
	finMsg := makeMsg("bf:qt-batch-1")
	rec := &queue.BatchRecord{
		ID:        "qt-batch-1",
		Name:      "conformance",
		Scope:     "scope-a",
		Total:     2,
		Then:      thenMsg,
		Finally:   finMsg,
		CreatedAt: now,
	}

	jobs := []*queue.Message{
		makeMsg("b:qt-batch-1:0"),
		makeMsg("b:qt-batch-1:1"),
	}

	if err := b.CreateBatch(ctx, nil, rec, jobs); err != nil {
		t.Fatalf("CreateBatch() = %v", err)
	}

	// Wrong scope must fail closed with ErrBatchNotFound.
	if _, err := b.BatchStatus(ctx, "qt-batch-1", "scope-b"); !errors.Is(err, queue.ErrBatchNotFound) {
		t.Fatalf("BatchStatus(wrong scope) = %v, want ErrBatchNotFound", err)
	}

	st, err := b.BatchStatus(ctx, "qt-batch-1", "scope-a")
	if err != nil {
		t.Fatalf("BatchStatus() = %v", err)
	}

	if st.Total != 2 || st.Pending != 2 || st.Failed != 0 || st.Cancelled || st.Finished() {
		t.Fatalf("BatchStatus() = %+v, want Total=2 Pending=2", st)
	}

	m0, err := d.Pop(ctx, []string{"batch"})
	if err != nil || m0 == nil {
		t.Fatalf("Pop(0) = %+v, %v", m0, err)
	}

	cbs, err := b.SettleBatchJob(ctx, m0, "qt-batch-1", 0, queue.BatchSucceeded, nil)
	if err != nil || len(cbs) != 0 {
		t.Fatalf("SettleBatchJob(0) = %v, %v, want no callbacks", cbs, err)
	}

	m1, err := d.Pop(ctx, []string{"batch"})
	if err != nil || m1 == nil {
		t.Fatalf("Pop(1) = %+v, %v", m1, err)
	}

	if o.Advance != nil {
		// Stale worker after takeover must not settle or change counters.
		o.Advance(time.Hour)

		taken, err := d.Pop(ctx, []string{"batch"})
		if err != nil || taken == nil {
			t.Fatalf("Pop(takeover) = %+v, %v", taken, err)
		}

		if _, err := b.SettleBatchJob(ctx, m1, "qt-batch-1", 1, queue.BatchSucceeded, nil); !errors.Is(
			err, queue.ErrReservationLost,
		) {
			t.Fatalf("stale SettleBatchJob = %v, want ErrReservationLost", err)
		}

		m1 = taken
	}

	cbs, err = b.SettleBatchJob(ctx, m1, "qt-batch-1", 1, queue.BatchSucceeded, nil)
	if err != nil || len(cbs) != 2 {
		t.Fatalf("SettleBatchJob(1) = %d callbacks, %v, want 2 (Then + Finally)", len(cbs), err)
	}

	// Ack the two queued callbacks.
	for range 2 {
		cb, err := d.Pop(ctx, []string{"batch"})
		if err != nil || cb == nil {
			t.Fatalf("Pop(callback) = %+v, %v", cb, err)
		}

		if err := d.Ack(ctx, cb); err != nil {
			t.Fatal(err)
		}
	}

	st, err = b.BatchStatus(ctx, "qt-batch-1", "scope-a")
	if err != nil {
		t.Fatalf("BatchStatus(done) = %v", err)
	}

	if st.Pending != 0 || st.Failed != 0 || !st.Finished() {
		t.Fatalf("BatchStatus(done) = %+v, want Pending=0 Finished", st)
	}

	// Prune the finished batch with a future cutoff.
	pruned, err := b.PruneBatches(ctx, st.FinishedAt.Add(time.Minute))
	if err != nil || pruned != 1 {
		t.Fatalf("PruneBatches() = %d, %v, want 1", pruned, err)
	}

	if _, err := b.BatchStatus(ctx, "qt-batch-1", "scope-a"); !errors.Is(err, queue.ErrBatchNotFound) {
		t.Fatalf("BatchStatus(pruned) = %v, want ErrBatchNotFound", err)
	}

	if n, err := o.Pending(ctx); err != nil || n != before {
		t.Fatalf("pending = %d, %v, want %d", n, err, before)
	}
}
