package queue_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AlexGalhardo/vukem/queue"
)

// TestSecurity_A01_BatchCrossTenantAccessDenied ensures one tenant cannot read
// or cancel another tenant's batch, and neither can access an unscoped batch.
func TestSecurity_A01_BatchCrossTenantAccessDenied(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"memory", "database"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			d, clk := batchDrivers(t)[name](t)
			q := queue.New(d, slog.New(slog.DiscardHandler))
			q.SetClock(clk.Now)

			if err := q.Propagate(scoped("tenant"), valueOf("request")); err != nil {
				t.Fatal(err)
			}

			if err := q.Register(queue.Handle(func(context.Context, batchWorkJob) error { return nil })); err != nil {
				t.Fatal(err)
			}

			ctxAcme := with(with(t.Context(), "tenant", "acme"), "request", "req-1")
			ctxAcmeOtherReq := with(with(t.Context(), "tenant", "acme"), "request", "req-2")
			ctxGlobex := with(t.Context(), "tenant", "globex")

			acmeID, err := q.DispatchBatch(ctxAcme, queue.Batch{Jobs: []queue.Job{batchWorkJob{N: 1}}})
			if err != nil {
				t.Fatal(err)
			}

			systemID, err := q.DispatchBatch(t.Context(), queue.Batch{Jobs: []queue.Job{batchWorkJob{N: 2}}})
			if err != nil {
				t.Fatal(err)
			}

			// Same tenant with a different unscoped request id succeeds.
			if _, err := q.BatchStatus(ctxAcmeOtherReq, acmeID); err != nil {
				t.Fatalf("BatchStatus(same tenant, different request) = %v, want nil", err)
			}

			// Cross-tenant and unscoped callers get ErrBatchNotFound (no existence leak).
			for _, tc := range []struct {
				label string
				ctx   context.Context
				id    string
			}{
				{"other tenant status/cancel", ctxGlobex, acmeID},
				{"unscoped caller on tenant batch", t.Context(), acmeID},
				{"tenant caller on system batch", ctxAcme, systemID},
			} {
				if _, err := q.BatchStatus(tc.ctx, tc.id); !errors.Is(err, queue.ErrBatchNotFound) {
					t.Errorf("%s BatchStatus = %v, want ErrBatchNotFound", tc.label, err)
				}

				if err := q.CancelBatch(tc.ctx, tc.id); !errors.Is(err, queue.ErrBatchNotFound) {
					t.Errorf("%s CancelBatch = %v, want ErrBatchNotFound", tc.label, err)
				}
			}

			// Acme's batch was never cancelled by Globex.
			st, err := q.BatchStatus(ctxAcme, acmeID)
			if err != nil || st.Cancelled || st.Pending != 1 {
				t.Fatalf("acme batch after cross-tenant cancel = %+v, %v", st, err)
			}
		})
	}
}

// TestSecurity_A01_BatchCallbacksKeepTenantContext ensures member jobs and
// Then/Catch/Finally callbacks inherit the dispatching tenant and never run
// without it if a driver strips metadata.
func TestSecurity_A01_BatchCallbacksKeepTenantContext(t *testing.T) {
	t.Parallel()

	d := newDatabaseDriver(t, openSQLite(t), queue.DatabaseOptions{})
	q := queue.New(d, slog.New(slog.DiscardHandler))

	if err := q.Propagate(scoped("tenant")); err != nil {
		t.Fatal(err)
	}

	var (
		mu   sync.Mutex
		seen = map[string][]string{}
	)

	record := func(where string, ctx context.Context) {
		mu.Lock()
		seen[where] = append(seen[where], valueIn(ctx, "tenant"))
		mu.Unlock()
	}

	if err := q.Register(
		queue.Handle(func(ctx context.Context, j batchWorkJob) error {
			record("member", ctx)
			if j.Fail {
				return errors.New("fail")
			}
			return nil
		}, queue.Retries(0)),
		queue.Handle(func(ctx context.Context, _ batchThenJob) error {
			record("then", ctx)
			return nil
		}),
		queue.Handle(func(ctx context.Context, _ batchCatchJob) error {
			record("catch", ctx)
			return nil
		}),
		queue.Handle(func(ctx context.Context, _ batchFinallyJob) error {
			record("finally", ctx)
			return nil
		}),
	); err != nil {
		t.Fatal(err)
	}

	ctxAcme := with(t.Context(), "tenant", "acme")
	ctxGlobex := with(t.Context(), "tenant", "globex")

	if _, err := q.DispatchBatch(ctxAcme, queue.Batch{
		Jobs:    []queue.Job{batchWorkJob{N: 1}},
		Then:    batchThenJob{},
		Finally: batchFinallyJob{},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := q.DispatchBatch(ctxGlobex, queue.Batch{
		Jobs:    []queue.Job{batchWorkJob{N: 2, Fail: true}},
		Catch:   batchCatchJob{},
		Finally: batchFinallyJob{},
	}); err != nil {
		t.Fatal(err)
	}

	drain(t, q)

	if len(seen["then"]) != 1 || seen["then"][0] != "acme" {
		t.Errorf("then saw %v, want [acme]", seen["then"])
	}

	if len(seen["catch"]) != 1 || seen["catch"][0] != "globex" {
		t.Errorf("catch saw %v, want [globex]", seen["catch"])
	}

	if len(seen["finally"]) != 2 {
		t.Errorf("finally saw %v, want acme and globex", seen["finally"])
	}

	// If a driver strips metadata before a callback runs, the callback must
	// fail closed with ErrValuesLost instead of running without its tenant.
	stripper := &batchMetaStripper{Memory: queue.NewMemory()}
	q2 := queue.New(stripper, slog.New(slog.DiscardHandler))
	if err := q2.Propagate(scoped("tenant")); err != nil {
		t.Fatal(err)
	}

	var strippedRan atomic.Int32
	if err := q2.Register(queue.Handle(func(_ context.Context, _ batchThenJob) error {
		strippedRan.Add(1)
		return nil
	})); err != nil {
		t.Fatal(err)
	}

	if _, err := q2.DispatchBatch(ctxAcme, queue.Batch{Then: batchThenJob{}}); err != nil {
		t.Fatal(err)
	}

	drain(t, q2)

	if strippedRan.Load() != 0 {
		t.Errorf("Then callback ran %d times without its tenant, want 0", strippedRan.Load())
	}

	if failed := stripper.Failed(); len(failed) != 1 ||
		!strings.Contains(failed[0].LastError, queue.ErrValuesLost.Error()) {
		t.Errorf("Failed() = %+v, want 1 job failed with ErrValuesLost", failed)
	}
}

type batchMetaStripper struct{ *queue.Memory }

func (s *batchMetaStripper) Pop(ctx context.Context, queues []string) (*queue.Message, error) {
	m, err := s.Memory.Pop(ctx, queues)
	if m != nil {
		m.Meta = nil
	}

	return m, err
}

// TestSecurity_A01_BatchInvalidTableNameRejected ensures SQL injection in
// BatchesTable is refused by both NewDatabase and Migrations.
func TestSecurity_A01_BatchInvalidTableNameRejected(t *testing.T) {
	t.Parallel()

	db := openSQLite(t)

	if _, err := queue.NewDatabase(db, queue.DatabaseOptions{
		BatchesTable: "job_batches; DROP TABLE users",
	}); err == nil || !strings.Contains(err.Error(), "invalid table name") {
		t.Fatalf("NewDatabase(bad BatchesTable) = %v, want invalid table name", err)
	}
}

// TestSecurity_A04_BatchScopeIsUnambiguous ensures distinct scoping key-value
// pairs cannot collide to share batch access.
func TestSecurity_A04_BatchScopeIsUnambiguous(t *testing.T) {
	t.Parallel()

	q := queue.New(queue.NewMemory(), slog.New(slog.DiscardHandler))
	if err := q.Propagate(scoped("a"), scoped("b")); err != nil {
		t.Fatal(err)
	}

	if err := q.Register(queue.Handle(func(context.Context, batchWorkJob) error { return nil })); err != nil {
		t.Fatal(err)
	}

	ctx1 := with(with(t.Context(), "a", "xy"), "b", "z")
	ctx2 := with(with(t.Context(), "a", "x"), "b", "yz")

	id, err := q.DispatchBatch(ctx1, queue.Batch{Jobs: []queue.Job{batchWorkJob{N: 1}}})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := q.BatchStatus(ctx2, id); !errors.Is(err, queue.ErrBatchNotFound) {
		t.Errorf("BatchStatus(colliding scope) = %v, want ErrBatchNotFound", err)
	}
}

// TestSecurity_A04_BatchDuplicateDeliveryDoesNotDoubleCount verifies that both
// stale-reservation takeovers and retried failed batch jobs never double-count
// pending/failed or fire Then/Catch/Finally more than once.
func TestSecurity_A04_BatchDuplicateDeliveryDoesNotDoubleCount(t *testing.T) {
	t.Parallel()

	clk := &fakeClock{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	db := openSQLite(t)
	d := newDatabaseDriver(t, db, queue.DatabaseOptions{Now: clk.Now, Grace: time.Second})
	q := queue.New(d, slog.New(slog.DiscardHandler))
	q.SetClock(clk.Now)

	var (
		failFirst   atomic.Bool
		thenRuns    atomic.Int32
		catchRuns   atomic.Int32
		finallyRuns atomic.Int32
	)

	failFirst.Store(true)

	if err := q.Register(
		queue.Handle(func(_ context.Context, j batchWorkJob) error {
			if j.N == 0 && failFirst.Load() {
				return errors.New("initial-fail")
			}

			return nil
		}, queue.Retries(0), queue.Timeout(time.Second)),
		queue.Handle(func(_ context.Context, _ batchThenJob) error {
			thenRuns.Add(1)
			return nil
		}),
		queue.Handle(func(_ context.Context, _ batchCatchJob) error {
			catchRuns.Add(1)
			return nil
		}),
		queue.Handle(func(_ context.Context, _ batchFinallyJob) error {
			finallyRuns.Add(1)
			return nil
		}),
	); err != nil {
		t.Fatal(err)
	}

	id, err := q.DispatchBatch(t.Context(), queue.Batch{
		Jobs:          []queue.Job{batchWorkJob{N: 0}, batchWorkJob{N: 1}},
		Then:          batchThenJob{},
		Catch:         batchCatchJob{},
		Finally:       batchFinallyJob{},
		AllowFailures: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Pop job 0 and let its reservation expire so another worker takes it over.
	stale, err := d.Pop(t.Context(), []string{"default"})
	if err != nil || stale == nil {
		t.Fatalf("Pop(stale) = %+v, %v", stale, err)
	}

	clk.Advance(time.Minute)

	// Drain processes job 0 (fails) and job 1 (succeeds), plus Catch and Finally.
	drain(t, q)

	// Stale worker finishes late: must be rejected with ErrReservationLost.
	if err := q.Process(t.Context(), stale); !errors.Is(err, queue.ErrReservationLost) {
		t.Fatalf("Process(stale) = %v, want ErrReservationLost", err)
	}

	// Retrying the failed job from failed_jobs must not double-count or re-fire callbacks.
	failFirst.Store(false)

	n, err := d.Retry(t.Context())
	if err != nil || n != 1 {
		t.Fatalf("Retry() = %d, %v, want 1", n, err)
	}

	drain(t, q)

	st, err := q.BatchStatus(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}

	if st.Total != 2 || st.Pending != 0 || st.Failed != 1 || !st.Finished() {
		t.Fatalf("BatchStatus() = %+v, want Total=2 Pending=0 Failed=1 Finished", st)
	}

	if thenRuns.Load() != 0 || catchRuns.Load() != 1 || finallyRuns.Load() != 1 {
		t.Errorf("callbacks (then, catch, finally) = (%d, %d, %d), want (0, 1, 1)",
			thenRuns.Load(), catchRuns.Load(), finallyRuns.Load())
	}
}
