package queue_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/queue"
)

type batchWorkJob struct {
	N      int  `json:"n"`
	Fail   bool `json:"fail,omitempty"`
	Panic  bool `json:"panic,omitempty"`
	Flaky  bool `json:"flaky,omitempty"`
	WaitMS int  `json:"wait_ms,omitempty"`
}

func (batchWorkJob) Kind() string { return "batch_work" }

type batchThenJob struct {
	Label string `json:"label,omitempty"`
}

func (batchThenJob) Kind() string { return "batch_then" }

type batchCatchJob struct {
	Label string `json:"label,omitempty"`
}

func (batchCatchJob) Kind() string { return "batch_catch" }

type batchFinallyJob struct {
	Label string `json:"label,omitempty"`
}

func (batchFinallyJob) Kind() string { return "batch_finally" }

func batchDrivers(t *testing.T) map[string]func(t *testing.T) (queue.Driver, *fakeClock) {
	t.Helper()

	return map[string]func(t *testing.T) (queue.Driver, *fakeClock){
		"memory": func(*testing.T) (queue.Driver, *fakeClock) {
			clk := &fakeClock{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
			d := queue.NewMemory()
			d.SetClock(clk.Now)
			return d, clk
		},
		"database": func(t *testing.T) (queue.Driver, *fakeClock) {
			t.Helper()

			clk := &fakeClock{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
			d := newDatabaseDriver(t, openSQLite(t), queue.DatabaseOptions{Now: clk.Now})
			return d, clk
		},
		"fake": func(*testing.T) (queue.Driver, *fakeClock) {
			clk := &fakeClock{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
			d := queue.NewFake()
			d.SetClock(clk.Now)
			return d, clk
		},
	}
}

func TestBatchSuccessRunsThenAndFinallyOnce(t *testing.T) {
	t.Parallel()

	for name, makeDriver := range batchDrivers(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			d, clk := makeDriver(t)
			q := queue.New(d, slog.New(slog.DiscardHandler))
			q.SetClock(clk.Now)

			var (
				mu          sync.Mutex
				ran         []int
				memberIDs   []string
				thenRuns    atomic.Int32
				catchRuns   atomic.Int32
				finallyRuns atomic.Int32
				thenBatchID string
				finBatchID  string
			)

			if err := q.Register(
				queue.Handle(func(ctx context.Context, j batchWorkJob) error {
					bid, ok := queue.BatchIDFrom(ctx)
					if !ok {
						t.Errorf("BatchIDFrom() = false inside member job %d", j.N)
					}

					mu.Lock()
					ran = append(ran, j.N)
					memberIDs = append(memberIDs, bid)
					mu.Unlock()

					return nil
				}),
				queue.Handle(func(ctx context.Context, _ batchThenJob) error {
					thenRuns.Add(1)
					thenBatchID, _ = queue.BatchIDFrom(ctx)
					return nil
				}),
				queue.Handle(func(_ context.Context, _ batchCatchJob) error {
					catchRuns.Add(1)
					return nil
				}),
				queue.Handle(func(ctx context.Context, _ batchFinallyJob) error {
					finallyRuns.Add(1)
					finBatchID, _ = queue.BatchIDFrom(ctx)
					return nil
				}),
			); err != nil {
				t.Fatal(err)
			}

			jobs := []queue.Job{batchWorkJob{N: 1}, batchWorkJob{N: 2}, batchWorkJob{N: 3}}

			id, err := q.DispatchBatch(t.Context(), queue.Batch{
				Name:    "convert",
				Jobs:    jobs,
				Then:    batchThenJob{Label: "ok"},
				Catch:   batchCatchJob{Label: "err"},
				Finally: batchFinallyJob{Label: "end"},
			})
			if err != nil {
				t.Fatalf("DispatchBatch() = %v", err)
			}

			st, err := q.BatchStatus(t.Context(), id)
			if err != nil {
				t.Fatalf("BatchStatus(before) = %v", err)
			}

			if st.Name != "convert" || st.Total != 3 || st.Pending != 3 || st.Failed != 0 || st.Finished() {
				t.Fatalf("BatchStatus(before) = %+v", st)
			}

			drain(t, q)

			st, err = q.BatchStatus(t.Context(), id)
			if err != nil {
				t.Fatalf("BatchStatus(after) = %v", err)
			}

			if st.Total != 3 || st.Pending != 0 || st.Failed != 0 || st.Cancelled || !st.Finished() ||
				st.Processed() != 3 || st.Progress() != 1 {
				t.Fatalf("BatchStatus(after) = %+v", st)
			}

			if got := thenRuns.Load(); got != 1 {
				t.Errorf("Then ran %d times, want 1", got)
			}

			if got := catchRuns.Load(); got != 0 {
				t.Errorf("Catch ran %d times, want 0", got)
			}

			if got := finallyRuns.Load(); got != 1 {
				t.Errorf("Finally ran %d times, want 1", got)
			}

			if thenBatchID != id || finBatchID != id {
				t.Errorf("callback batch IDs = (%q, %q), want %q", thenBatchID, finBatchID, id)
			}

			if len(ran) != 3 {
				t.Errorf("member jobs ran = %v, want 3", ran)
			}

			for _, bid := range memberIDs {
				if bid != id {
					t.Errorf("member batch ID = %q, want %q", bid, id)
				}
			}

			if f, ok := d.(*queue.Fake); ok {
				if got := queue.Dispatched[batchWorkJob](f); len(got) != 3 {
					t.Errorf("Fake Dispatched[batchWorkJob] = %d, want 3", len(got))
				}

				if got := queue.Dispatched[batchThenJob](f); len(got) != 1 {
					t.Errorf("Fake Dispatched[batchThenJob] = %d, want 1", len(got))
				}

				if got := queue.Dispatched[batchFinallyJob](f); len(got) != 1 {
					t.Errorf("Fake Dispatched[batchFinallyJob] = %d, want 1", len(got))
				}
			}
		})
	}
}

func TestBatchEmptyRunsThenAndFinallyImmediately(t *testing.T) {
	t.Parallel()

	for name, makeDriver := range batchDrivers(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			d, clk := makeDriver(t)
			q := queue.New(d, slog.New(slog.DiscardHandler))
			q.SetClock(clk.Now)

			var thenRuns, catchRuns, finallyRuns atomic.Int32

			if err := q.Register(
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
				Name:    "empty",
				Then:    batchThenJob{},
				Catch:   batchCatchJob{},
				Finally: batchFinallyJob{},
			})
			if err != nil {
				t.Fatalf("DispatchBatch(empty) = %v", err)
			}

			st, err := q.BatchStatus(t.Context(), id)
			if err != nil {
				t.Fatalf("BatchStatus() = %v", err)
			}

			if st.Total != 0 || st.Pending != 0 || st.Failed != 0 || !st.Finished() || st.Progress() != 1 {
				t.Fatalf("BatchStatus(empty) = %+v", st)
			}

			drain(t, q)

			if thenRuns.Load() != 1 || catchRuns.Load() != 0 || finallyRuns.Load() != 1 {
				t.Errorf("callbacks (then, catch, finally) = (%d, %d, %d), want (1, 0, 1)",
					thenRuns.Load(), catchRuns.Load(), finallyRuns.Load())
			}

			// CancelBatch on an already-finished empty batch is a no-op.
			if err := q.CancelBatch(t.Context(), id); err != nil {
				t.Fatalf("CancelBatch(finished) = %v", err)
			}

			drain(t, q)

			if finallyRuns.Load() != 1 {
				t.Errorf("Finally ran %d times after CancelBatch on finished batch, want 1", finallyRuns.Load())
			}
		})
	}
}

func TestBatchFailureBehavior(t *testing.T) {
	t.Parallel()

	for name, makeDriver := range batchDrivers(t) {
		t.Run(name+"/DisallowFailuresCancelsWaiting", func(t *testing.T) {
			t.Parallel()

			d, clk := makeDriver(t)
			q := queue.New(d, slog.New(slog.DiscardHandler))
			q.SetClock(clk.Now)

			var (
				ran         []int
				thenRuns    atomic.Int32
				catchRuns   atomic.Int32
				finallyRuns atomic.Int32
				caught      queue.Failure
				caughtOK    bool
			)

			if err := q.Register(
				queue.Handle(func(_ context.Context, j batchWorkJob) error {
					ran = append(ran, j.N)
					if j.Fail {
						return errors.New("boom")
					}

					return nil
				}, queue.Retries(0)),
				queue.Handle(func(_ context.Context, _ batchThenJob) error {
					thenRuns.Add(1)
					return nil
				}),
				queue.Handle(func(ctx context.Context, _ batchCatchJob) error {
					catchRuns.Add(1)
					caught, caughtOK = queue.FailureFrom(ctx)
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
				Jobs: []queue.Job{
					batchWorkJob{N: 1, Fail: true},
					batchWorkJob{N: 2},
					batchWorkJob{N: 3},
				},
				Then:          batchThenJob{},
				Catch:         batchCatchJob{},
				Finally:       batchFinallyJob{},
				AllowFailures: false,
			})
			if err != nil {
				t.Fatal(err)
			}

			// Single worker: job 1 fails first and cancels waiting jobs 2 and 3.
			drain(t, q)

			st, err := q.BatchStatus(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}

			if st.Total != 3 || st.Pending != 0 || st.Failed != 1 || !st.Cancelled || !st.Finished() {
				t.Fatalf("BatchStatus() = %+v, want Total=3 Pending=0 Failed=1 Cancelled Finished", st)
			}

			if diff := cmp.Diff([]int{1}, ran); diff != "" {
				t.Errorf("jobs run (-want +got):\n%s", diff)
			}

			if thenRuns.Load() != 0 || catchRuns.Load() != 1 || finallyRuns.Load() != 1 {
				t.Errorf("callbacks (then, catch, finally) = (%d, %d, %d), want (0, 1, 1)",
					thenRuns.Load(), catchRuns.Load(), finallyRuns.Load())
			}

			if !caughtOK || caught.Kind != "batch_work" || caught.Error != "boom" {
				t.Errorf("FailureFrom() = %+v, %v, want batch_work/boom", caught, caughtOK)
			}
		})

		t.Run(name+"/AllowFailuresAllFailed", func(t *testing.T) {
			t.Parallel()

			d, clk := makeDriver(t)
			q := queue.New(d, slog.New(slog.DiscardHandler))
			q.SetClock(clk.Now)

			var (
				ran         atomic.Int32
				thenRuns    atomic.Int32
				catchRuns   atomic.Int32
				finallyRuns atomic.Int32
			)

			if err := q.Register(
				queue.Handle(func(_ context.Context, j batchWorkJob) error {
					ran.Add(1)
					if j.Panic {
						panic("kaboom")
					}

					return errors.New("fail")
				}, queue.Retries(0)),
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
				Jobs: []queue.Job{
					batchWorkJob{N: 1, Fail: true},
					batchWorkJob{N: 2, Panic: true},
					batchWorkJob{N: 3, Fail: true},
				},
				Then:          batchThenJob{},
				Catch:         batchCatchJob{},
				Finally:       batchFinallyJob{},
				AllowFailures: true,
			})
			if err != nil {
				t.Fatal(err)
			}

			drain(t, q)

			st, err := q.BatchStatus(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}

			if st.Total != 3 || st.Pending != 0 || st.Failed != 3 || st.Cancelled || !st.Finished() {
				t.Fatalf("BatchStatus() = %+v, want Total=3 Pending=0 Failed=3 !Cancelled Finished", st)
			}

			if ran.Load() != 3 {
				t.Errorf("ran = %d, want 3", ran.Load())
			}

			if thenRuns.Load() != 0 || catchRuns.Load() != 1 || finallyRuns.Load() != 1 {
				t.Errorf("callbacks (then, catch, finally) = (%d, %d, %d), want (0, 1, 1)",
					thenRuns.Load(), catchRuns.Load(), finallyRuns.Load())
			}
		})
	}
}

func TestBatchConcurrentWorkersCountersAndSingleCallbacks(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"memory", "database"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			d, clk := batchDrivers(t)[name](t)
			q := queue.New(d, slog.New(slog.DiscardHandler))
			q.SetClock(clk.Now)

			var completed, thenRuns, finallyRuns atomic.Int32

			if err := q.Register(
				queue.Handle(func(_ context.Context, _ batchWorkJob) error {
					completed.Add(1)
					return nil
				}),
				queue.Handle(func(_ context.Context, _ batchThenJob) error {
					thenRuns.Add(1)
					return nil
				}),
				queue.Handle(func(_ context.Context, _ batchFinallyJob) error {
					finallyRuns.Add(1)
					return nil
				}),
			); err != nil {
				t.Fatal(err)
			}

			const total = 50

			jobs := make([]queue.Job, total)
			for i := range jobs {
				jobs[i] = batchWorkJob{N: i}
			}

			id, err := q.DispatchBatch(t.Context(), queue.Batch{
				Name:    "parallel",
				Jobs:    jobs,
				Then:    batchThenJob{},
				Finally: batchFinallyJob{},
			})
			if err != nil {
				t.Fatal(err)
			}

			var wg sync.WaitGroup
			for range 2 {
				wg.Go(func() {
					if err := q.Work(t.Context(), queue.WorkOptions{Concurrency: 4, StopWhenEmpty: true}); err != nil {
						t.Error(err)
					}
				})
			}

			wg.Wait()
			// Drain any callback queued right as a worker exited on empty.
			drain(t, q)

			st, err := q.BatchStatus(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}

			if st.Total != total || st.Pending != 0 || st.Failed != 0 || !st.Finished() {
				t.Fatalf("BatchStatus() = %+v, want Total=%d Pending=0 Failed=0 Finished", st, total)
			}

			if completed.Load() != total {
				t.Errorf("completed = %d, want %d", completed.Load(), total)
			}

			if thenRuns.Load() != 1 || finallyRuns.Load() != 1 {
				t.Errorf("callbacks (then, finally) = (%d, %d), want (1, 1)", thenRuns.Load(), finallyRuns.Load())
			}
		})
	}
}

func TestBatchCancelStopsPendingAndNotifiesRunning(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"memory", "database"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			d, clk := batchDrivers(t)[name](t)
			q := queue.New(d, slog.New(slog.DiscardHandler))
			q.SetClock(clk.Now)

			started := make(chan struct{})
			var (
				ran         atomic.Int32
				sawCancel   atomic.Bool
				thenRuns    atomic.Int32
				catchRuns   atomic.Int32
				finallyRuns atomic.Int32
			)

			if err := q.Register(
				queue.Handle(func(ctx context.Context, j batchWorkJob) error {
					ran.Add(1)
					if j.N == 0 {
						close(started)
						<-ctx.Done()
						if errors.Is(context.Cause(ctx), queue.ErrCancelled) {
							sawCancel.Store(true)
						}
						return ctx.Err()
					}
					return nil
				}, queue.Retries(2)),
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
				Jobs:    []queue.Job{batchWorkJob{N: 0}, batchWorkJob{N: 1}, batchWorkJob{N: 2}},
				Then:    batchThenJob{},
				Catch:   batchCatchJob{},
				Finally: batchFinallyJob{},
			})
			if err != nil {
				t.Fatal(err)
			}

			done := make(chan error, 1)
			go func() {
				done <- q.Work(t.Context(), queue.WorkOptions{Concurrency: 1, StopWhenEmpty: true})
			}()

			<-started

			if err := q.CancelBatch(t.Context(), id); err != nil {
				t.Fatalf("CancelBatch() = %v", err)
			}

			// Second CancelBatch is idempotent.
			if err := q.CancelBatch(t.Context(), id); err != nil {
				t.Fatalf("second CancelBatch() = %v", err)
			}

			if err := <-done; err != nil {
				t.Fatalf("Work() = %v", err)
			}

			drain(t, q)

			st, err := q.BatchStatus(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}

			if !st.Cancelled || !st.Finished() || st.Pending != 0 || st.Failed != 0 {
				t.Fatalf("BatchStatus() = %+v, want Cancelled Finished Pending=0 Failed=0", st)
			}

			if !sawCancel.Load() {
				t.Error("running job did not see ErrCancelled on CancelBatch")
			}

			if ran.Load() != 1 {
				t.Errorf("ran = %d jobs, want only job 0", ran.Load())
			}

			if thenRuns.Load() != 0 || catchRuns.Load() != 0 || finallyRuns.Load() != 1 {
				t.Errorf("callbacks (then, catch, finally) = (%d, %d, %d), want (0, 0, 1)",
					thenRuns.Load(), catchRuns.Load(), finallyRuns.Load())
			}
		})
	}
}

func TestBatchTransientRetryDoesNotTriggerCatch(t *testing.T) {
	t.Parallel()

	d := newDatabaseDriver(t, openSQLite(t), queue.DatabaseOptions{})
	q := queue.New(d, slog.New(slog.DiscardHandler))

	var attempts, thenRuns, catchRuns atomic.Int32

	if err := q.Register(
		queue.Handle(func(_ context.Context, _ batchWorkJob) error {
			if attempts.Add(1) == 1 {
				return errors.New("temporary")
			}

			return nil
		}, queue.Retries(2), queue.Backoff(queue.Constant(0))),
		queue.Handle(func(_ context.Context, _ batchThenJob) error {
			thenRuns.Add(1)
			return nil
		}),
		queue.Handle(func(_ context.Context, _ batchCatchJob) error {
			catchRuns.Add(1)
			return nil
		}),
	); err != nil {
		t.Fatal(err)
	}

	id, err := q.DispatchBatch(t.Context(), queue.Batch{
		Jobs:  []queue.Job{batchWorkJob{N: 1}},
		Then:  batchThenJob{},
		Catch: batchCatchJob{},
	})
	if err != nil {
		t.Fatal(err)
	}

	drain(t, q)

	st, err := q.BatchStatus(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}

	if st.Failed != 0 || st.Pending != 0 || !st.Finished() || thenRuns.Load() != 1 || catchRuns.Load() != 0 {
		t.Fatalf("status=%+v then=%d catch=%d", st, thenRuns.Load(), catchRuns.Load())
	}
}

func TestBatchPruneKeepsActiveAndRecent(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"memory", "database"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			d, clk := batchDrivers(t)[name](t)
			q := queue.New(d, slog.New(slog.DiscardHandler))
			q.SetClock(clk.Now)

			if err := q.Register(
				queue.Handle(func(_ context.Context, _ batchWorkJob) error { return nil }),
			); err != nil {
				t.Fatal(err)
			}

			// Batch 1: finished at T=0.
			oldDone, err := q.DispatchBatch(t.Context(), queue.Batch{})
			if err != nil {
				t.Fatal(err)
			}

			// Batch 2: active (never drained), created at T=0.
			active, err := q.DispatchBatch(t.Context(), queue.Batch{Jobs: []queue.Job{batchWorkJob{N: 1}}})
			if err != nil {
				t.Fatal(err)
			}

			clk.Advance(2 * time.Hour)

			// Batch 3: finished at T+2h.
			recentDone, err := q.DispatchBatch(t.Context(), queue.Batch{})
			if err != nil {
				t.Fatal(err)
			}

			// Zero cutoff prunes nothing.
			if n, err := q.PruneBatches(t.Context(), time.Time{}); err != nil || n != 0 {
				t.Fatalf("PruneBatches(zero) = %d, %v, want 0", n, err)
			}

			// Cutoff at T+1h removes oldDone only.
			cutoff := clk.Now().Add(-time.Hour)
			if n, err := q.PruneBatches(t.Context(), cutoff); err != nil || n != 1 {
				t.Fatalf("PruneBatches() = %d, %v, want 1", n, err)
			}

			if _, err := q.BatchStatus(t.Context(), oldDone); !errors.Is(err, queue.ErrBatchNotFound) {
				t.Errorf("oldDone still present: %v", err)
			}

			if _, err := q.BatchStatus(t.Context(), active); err != nil {
				t.Errorf("active batch was pruned: %v", err)
			}

			if _, err := q.BatchStatus(t.Context(), recentDone); err != nil {
				t.Errorf("recentDone batch was pruned: %v", err)
			}
		})
	}
}

func TestBatchDispatchTxCommitAndRollback(t *testing.T) {
	t.Parallel()

	db := openSQLite(t)
	d := newDatabaseDriver(t, db, queue.DatabaseOptions{})
	q := queue.New(d, slog.New(slog.DiscardHandler))

	var ran atomic.Int32
	if err := q.Register(queue.Handle(func(_ context.Context, _ batchWorkJob) error {
		ran.Add(1)
		return nil
	})); err != nil {
		t.Fatal(err)
	}

	var rolledBackID string

	err := db.Tx(t.Context(), func(tx *database.Tx) error {
		var err error

		rolledBackID, err = q.DispatchBatchTx(t.Context(), tx, queue.Batch{
			Jobs: []queue.Job{batchWorkJob{N: 1}},
		})
		if err != nil {
			return err
		}

		return errors.New("abort")
	})
	if err == nil {
		t.Fatal("Tx() = nil, want abort error")
	}

	if _, err := q.BatchStatus(t.Context(), rolledBackID); !errors.Is(err, queue.ErrBatchNotFound) {
		t.Fatalf("BatchStatus(rolled back) = %v, want ErrBatchNotFound", err)
	}

	var committedID string
	if err := db.Tx(t.Context(), func(tx *database.Tx) error {
		var err error

		committedID, err = q.DispatchBatchTx(t.Context(), tx, queue.Batch{
			Jobs: []queue.Job{batchWorkJob{N: 1}, batchWorkJob{N: 2}},
		})

		return err
	}); err != nil {
		t.Fatal(err)
	}

	drain(t, q)

	st, err := q.BatchStatus(t.Context(), committedID)
	if err != nil || st.Total != 2 || st.Pending != 0 || !st.Finished() || ran.Load() != 2 {
		t.Fatalf("committed batch = %+v, %v, ran=%d", st, err, ran.Load())
	}
}

func TestBatchSyncInlineAndUnsupported(t *testing.T) {
	t.Parallel()

	q := queue.New(queue.Sync{}, slog.New(slog.DiscardHandler))

	var order []string
	if err := q.Register(
		queue.Handle(func(ctx context.Context, j batchWorkJob) error {
			if _, ok := queue.BatchIDFrom(ctx); !ok {
				t.Error("BatchIDFrom() = false on Sync")
			}

			order = append(order, "job")
			if j.Fail {
				return errors.New("sync-fail")
			}

			return nil
		}),
		queue.Handle(func(_ context.Context, _ batchThenJob) error {
			order = append(order, "then")
			return nil
		}),
		queue.Handle(func(ctx context.Context, _ batchCatchJob) error {
			if f, ok := queue.FailureFrom(ctx); !ok || f.Error != "sync-fail" {
				t.Errorf("FailureFrom() = %+v, %v", f, ok)
			}

			order = append(order, "catch")
			return nil
		}),
		queue.Handle(func(_ context.Context, _ batchFinallyJob) error {
			order = append(order, "finally")
			return nil
		}),
	); err != nil {
		t.Fatal(err)
	}

	id, err := q.DispatchBatch(t.Context(), queue.Batch{
		Jobs:    []queue.Job{batchWorkJob{N: 1}, batchWorkJob{N: 2}},
		Then:    batchThenJob{},
		Finally: batchFinallyJob{},
	})
	if err != nil || id == "" {
		t.Fatalf("DispatchBatch(Sync) = %q, %v", id, err)
	}

	if diff := cmp.Diff([]string{"job", "job", "then", "finally"}, order); diff != "" {
		t.Errorf("Sync order (-want +got):\n%s", diff)
	}

	order = nil
	_, err = q.DispatchBatch(t.Context(), queue.Batch{
		Jobs:    []queue.Job{batchWorkJob{N: 1, Fail: true}, batchWorkJob{N: 2}},
		Then:    batchThenJob{},
		Catch:   batchCatchJob{},
		Finally: batchFinallyJob{},
	})
	if err == nil {
		t.Fatal("DispatchBatch(Sync, fail) = nil, want error")
	}

	if diff := cmp.Diff([]string{"job", "catch", "finally"}, order); diff != "" {
		t.Errorf("Sync failure order (-want +got):\n%s", diff)
	}

	if _, err := q.DispatchBatch(
		t.Context(),
		queue.Batch{Jobs: []queue.Job{batchWorkJob{}}},
		queue.Delay(time.Second),
	); !errors.Is(err, queue.ErrInlineDelay) {
		t.Errorf("DispatchBatch(Sync, Delay) = %v, want ErrInlineDelay", err)
	}

	if _, err := q.BatchStatus(t.Context(), id); !errors.Is(err, queue.ErrBatchUnsupported) {
		t.Errorf("BatchStatus(Sync) = %v, want ErrBatchUnsupported", err)
	}

	if err := q.CancelBatch(t.Context(), id); !errors.Is(err, queue.ErrBatchUnsupported) {
		t.Errorf("CancelBatch(Sync) = %v, want ErrBatchUnsupported", err)
	}

	if _, err := q.PruneBatches(t.Context(), time.Now()); !errors.Is(err, queue.ErrBatchUnsupported) {
		t.Errorf("PruneBatches(Sync) = %v, want ErrBatchUnsupported", err)
	}
}

type noBatchDriver struct{ queue.Driver }

func TestBatchValidationAndFailClosed(t *testing.T) {
	t.Parallel()

	t.Run("UnsupportedDriver", func(t *testing.T) {
		t.Parallel()

		q := queue.New(noBatchDriver{queue.NewMemory()}, slog.New(slog.DiscardHandler))
		_ = q.Register(queue.Handle(func(context.Context, batchWorkJob) error { return nil }))

		if _, err := q.DispatchBatch(t.Context(), queue.Batch{Jobs: []queue.Job{batchWorkJob{}}}); !errors.Is(
			err, queue.ErrBatchUnsupported,
		) {
			t.Errorf("DispatchBatch = %v, want ErrBatchUnsupported", err)
		}

		if _, err := q.BatchStatus(t.Context(), "id"); !errors.Is(err, queue.ErrBatchUnsupported) {
			t.Errorf("BatchStatus = %v, want ErrBatchUnsupported", err)
		}

		if err := q.CancelBatch(t.Context(), "id"); !errors.Is(err, queue.ErrBatchUnsupported) {
			t.Errorf("CancelBatch = %v, want ErrBatchUnsupported", err)
		}

		if _, err := q.PruneBatches(t.Context(), time.Now()); !errors.Is(err, queue.ErrBatchUnsupported) {
			t.Errorf("PruneBatches = %v, want ErrBatchUnsupported", err)
		}
	})

	t.Run("UnmigratedDatabaseKeepsRegularJobsWorking", func(t *testing.T) {
		t.Parallel()

		db := openSQLite(t)
		d := newDatabaseDriver(t, db, queue.DatabaseOptions{})
		exec(t, db, `DROP TABLE job_batches`)

		q := queue.New(d, slog.New(slog.DiscardHandler))
		var ran atomic.Int32
		_ = q.Register(queue.Handle(func(context.Context, batchWorkJob) error {
			ran.Add(1)
			return nil
		}))

		// Regular job keeps working without the job_batches table.
		if err := q.Dispatch(t.Context(), batchWorkJob{N: 1}); err != nil {
			t.Fatalf("regular Dispatch() = %v", err)
		}

		drain(t, q)

		if ran.Load() != 1 {
			t.Fatalf("regular job ran %d times, want 1", ran.Load())
		}

		// Batch operations fail closed with ErrNoBatchTable.
		if _, err := q.DispatchBatch(t.Context(), queue.Batch{Jobs: []queue.Job{batchWorkJob{}}}); !errors.Is(
			err, queue.ErrNoBatchTable,
		) {
			t.Errorf("DispatchBatch = %v, want ErrNoBatchTable", err)
		}

		if _, err := q.BatchStatus(t.Context(), "id"); !errors.Is(err, queue.ErrNoBatchTable) {
			t.Errorf("BatchStatus = %v, want ErrNoBatchTable", err)
		}

		if err := q.CancelBatch(t.Context(), "id"); !errors.Is(err, queue.ErrNoBatchTable) {
			t.Errorf("CancelBatch = %v, want ErrNoBatchTable", err)
		}

		if _, err := q.PruneBatches(t.Context(), time.Now()); !errors.Is(err, queue.ErrNoBatchTable) {
			t.Errorf("PruneBatches = %v, want ErrNoBatchTable", err)
		}
	})

	t.Run("OptionsAndKinds", func(t *testing.T) {
		t.Parallel()

		q := queue.New(queue.NewMemory(), slog.New(slog.DiscardHandler))
		if err := q.Register(queue.HandleKind("vukem.batch:custom", func(context.Context, struct{}) error {
			return nil
		})); err == nil {
			t.Error("Register(vukem.batch:*) = nil, want reserved kind error")
		}

		_ = q.Register(queue.Handle(func(context.Context, batchWorkJob) error { return nil }))

		if _, err := q.DispatchBatch(t.Context(), queue.Batch{Jobs: []queue.Job{nil}}); !errors.Is(
			err, queue.ErrBatchOption,
		) {
			t.Errorf("nil job = %v, want ErrBatchOption", err)
		}

		if _, err := q.DispatchBatch(t.Context(), queue.Batch{Jobs: []queue.Job{batchWorkJob{}}},
			queue.Unique("k")); !errors.Is(err, queue.ErrBatchOption) {
			t.Errorf("Unique = %v, want ErrBatchOption", err)
		}

		if _, err := q.DispatchBatch(t.Context(), queue.Batch{Jobs: []queue.Job{batchWorkJob{}}},
			queue.Debounce("k", time.Second, time.Minute)); !errors.Is(err, queue.ErrBatchOption) {
			t.Errorf("Debounce = %v, want ErrBatchOption", err)
		}

		if _, err := q.DispatchBatch(t.Context(), queue.Batch{
			Jobs: []queue.Job{batchWorkJob{}},
			Then: batchThenJob{},
		}); !errors.Is(err, queue.ErrUnknownKind) {
			t.Errorf("unregistered Then = %v, want ErrUnknownKind", err)
		}
	})
}

func TestBatchShutdownInterruptionDoesNotFailBatch(t *testing.T) {
	t.Parallel()

	d := newDatabaseDriver(t, openSQLite(t), queue.DatabaseOptions{})
	q := queue.New(d, slog.New(slog.DiscardHandler))

	started := make(chan struct{})
	var runs, thenRuns atomic.Int32

	if err := q.Register(
		queue.Handle(func(ctx context.Context, _ batchWorkJob) error {
			if runs.Add(1) == 1 {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}, queue.Retries(0)),
		queue.Handle(func(_ context.Context, _ batchThenJob) error {
			thenRuns.Add(1)
			return nil
		}),
	); err != nil {
		t.Fatal(err)
	}

	id, err := q.DispatchBatch(t.Context(), queue.Batch{
		Jobs: []queue.Job{batchWorkJob{N: 1}},
		Then: batchThenJob{},
	})
	if err != nil {
		t.Fatal(err)
	}

	wctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- q.Work(wctx, queue.WorkOptions{StopTimeout: 20 * time.Millisecond})
	}()

	<-started
	cancel()
	<-done

	// Batch must still be pending and not failed after shutdown interruption.
	st, err := q.BatchStatus(t.Context(), id)
	if err != nil || st.Pending != 1 || st.Failed != 0 || st.Finished() {
		t.Fatalf("BatchStatus(after shutdown) = %+v, %v, want Pending=1 Failed=0", st, err)
	}

	// Next worker runs the released job and completes the batch.
	drain(t, q)

	st, err = q.BatchStatus(t.Context(), id)
	if err != nil || st.Pending != 0 || st.Failed != 0 || !st.Finished() || thenRuns.Load() != 1 {
		t.Fatalf("BatchStatus(after restart) = %+v, %v, then=%d", st, err, thenRuns.Load())
	}
}
