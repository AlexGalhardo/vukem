package workflow_test

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/contrib/workflow"
	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/queue"
	"github.com/AlexGalhardo/vukem/schema"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type harness struct {
	db  *database.DB
	qd  *queue.Database
	q   *queue.Queue
	eng *workflow.Engine
	clk *fakeClock
}

func newHarness(t *testing.T, opts ...func(*workflow.Options)) *harness {
	t.Helper()

	ctx := t.Context()
	clk := newFakeClock()

	db, err := database.Open(ctx, "file:"+filepath.Join(t.TempDir(), "wf.db"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	qd, err := queue.NewDatabase(db, queue.DatabaseOptions{Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}

	if err := qd.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}

	q := queue.New(qd, slog.New(slog.DiscardHandler))
	q.SetClock(clk.Now)

	wo := workflow.Options{
		Now:          clk.Now,
		Logger:       slog.New(slog.DiscardHandler),
		RetryBackoff: queue.Constant(time.Second),
	}
	for _, fn := range opts {
		fn(&wo)
	}

	eng, err := workflow.New(db, q, wo)
	if err != nil {
		t.Fatal(err)
	}

	if err := eng.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}

	return &harness{db: db, qd: qd, q: q, eng: eng, clk: clk}
}

func (h *harness) drain(t *testing.T) {
	t.Helper()

	if err := h.q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
		t.Fatalf("Work() = %v", err)
	}
}

func TestWorkflowStepsSleepAndReplay(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	var (
		step1Runs, step2Runs, step3Runs atomic.Int32
		seenIDKey                       string
		finalReceipt                    string
	)

	type orderIn struct {
		OrderID int64 `json:"order_id"`
	}

	type chargeOut struct {
		Receipt string `json:"receipt"`
	}

	if err := h.eng.Register(workflow.Handle("order_flow", func(run *workflow.Run, in orderIn) error {
		if err := run.Do("send welcome", func(context.Context) error {
			step1Runs.Add(1)
			seenIDKey = run.IdempotencyKey("send welcome")
			return nil
		}); err != nil {
			return err
		}

		res, err := workflow.Step(run, "charge", func(context.Context) (chargeOut, error) {
			step2Runs.Add(1)
			return chargeOut{Receipt: "rcpt-42"}, nil
		})
		if err != nil {
			return err
		}

		if err := run.Sleep("wait 3 days", 72*time.Hour); err != nil {
			return err
		}

		return run.Do("send follow up", func(context.Context) error {
			step3Runs.Add(1)
			finalReceipt = res.Receipt
			return nil
		})
	})); err != nil {
		t.Fatal(err)
	}

	id, err := h.eng.StartNamed(t.Context(), "order_flow", orderIn{OrderID: 7})
	if err != nil {
		t.Fatalf("StartNamed() = %v", err)
	}

	h.drain(t)

	info, err := h.eng.Inspect(t.Context(), id)
	if err != nil {
		t.Fatalf("Inspect(sleeping) = %v", err)
	}

	if info.Status != workflow.StatusSleeping {
		t.Fatalf("Status = %q, want %q", info.Status, workflow.StatusSleeping)
	}

	if step1Runs.Load() != 1 || step2Runs.Load() != 1 || step3Runs.Load() != 0 {
		t.Fatalf("step counts = (%d, %d, %d), want (1, 1, 0)", step1Runs.Load(), step2Runs.Load(), step3Runs.Load())
	}

	if wantKey := "wf:" + id + ":send welcome"; seenIDKey != wantKey {
		t.Errorf("IdempotencyKey = %q, want %q", seenIDKey, wantKey)
	}

	// Advancing less than 72h must not wake the workflow.
	h.clk.Advance(48 * time.Hour)
	h.drain(t)

	if step3Runs.Load() != 0 {
		t.Fatalf("step3 ran early after 48h")
	}

	// Advancing past 72h completes the workflow without re-running steps 1 and 2.
	h.clk.Advance(24 * time.Hour)
	h.drain(t)

	info, err = h.eng.Inspect(t.Context(), id)
	if err != nil {
		t.Fatalf("Inspect(completed) = %v", err)
	}

	if info.Status != workflow.StatusCompleted || len(info.Steps) != 4 {
		t.Fatalf("Inspect(completed) = status=%q steps=%d", info.Status, len(info.Steps))
	}

	if step1Runs.Load() != 1 || step2Runs.Load() != 1 || step3Runs.Load() != 1 {
		t.Errorf("step counts after completion = (%d, %d, %d), want (1, 1, 1)",
			step1Runs.Load(), step2Runs.Load(), step3Runs.Load())
	}

	if finalReceipt != "rcpt-42" {
		t.Errorf("finalReceipt = %q, want %q", finalReceipt, "rcpt-42")
	}
}

func TestWorkflowWaitResumeAndTimeout(t *testing.T) {
	t.Parallel()

	type approval struct {
		Approved bool   `json:"approved"`
		By       string `json:"by"`
	}

	t.Run("ResumeDeliversTypedPayload", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)

		var (
			tokenCh      = make(chan string, 1)
			onTokenCalls atomic.Int32
			gotApproval  approval
		)

		if err := h.eng.Register(workflow.Handle("approve", func(run *workflow.Run, _ struct{}) error {
			res, err := workflow.Wait[approval](run, "manager approval", workflow.WaitOptions{
				Timeout: 24 * time.Hour,
				OnToken: func(_ context.Context, token string) error {
					onTokenCalls.Add(1)
					tokenCh <- token
					return nil
				},
			})
			if err != nil {
				return err
			}

			return run.Do("record", func(context.Context) error {
				gotApproval = res
				return nil
			})
		})); err != nil {
			t.Fatal(err)
		}

		id, err := h.eng.StartNamed(t.Context(), "approve", struct{}{})
		if err != nil {
			t.Fatal(err)
		}

		h.drain(t)

		info, err := h.eng.Inspect(t.Context(), id)
		if err != nil || info.Status != workflow.StatusWaiting {
			t.Fatalf("Inspect(waiting) = %+v, %v", info, err)
		}

		tok := <-tokenCh

		if err := workflow.Resume(t.Context(), h.eng, tok, approval{Approved: true, By: "alice"}); err != nil {
			t.Fatalf("Resume() = %v", err)
		}

		h.drain(t)

		info, err = h.eng.Inspect(t.Context(), id)
		if err != nil || info.Status != workflow.StatusCompleted {
			t.Fatalf("Inspect(completed) = %+v, %v", info, err)
		}

		if onTokenCalls.Load() != 1 {
			t.Errorf("OnToken called %d times, want 1", onTokenCalls.Load())
		}

		if diff := cmp.Diff(approval{Approved: true, By: "alice"}, gotApproval); diff != "" {
			t.Errorf("approval (-want +got):\n%s", diff)
		}
	})

	t.Run("WaitTimeoutCanBeHandledOrFail", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)

		var escalated atomic.Bool

		if err := h.eng.Register(workflow.Handle("escalate", func(run *workflow.Run, _ struct{}) error {
			_, err := workflow.Wait[approval](run, "approval", workflow.WaitOptions{
				Timeout: time.Hour,
				OnToken: func(context.Context, string) error { return nil },
			})
			if errors.Is(err, workflow.ErrWaitTimeout) {
				return run.Do("escalate_step", func(context.Context) error {
					escalated.Store(true)
					return nil
				})
			}

			return err
		})); err != nil {
			t.Fatal(err)
		}

		id, err := h.eng.StartNamed(t.Context(), "escalate", struct{}{})
		if err != nil {
			t.Fatal(err)
		}

		h.drain(t)

		h.clk.Advance(time.Hour)
		h.drain(t)

		info, err := h.eng.Inspect(t.Context(), id)
		if err != nil || info.Status != workflow.StatusCompleted || !escalated.Load() {
			t.Fatalf("after timeout: status=%q escalated=%v err=%v", info.Status, escalated.Load(), err)
		}
	})
}

func TestWorkflowCrashAndRestartDoesNotRerunCompletedSteps(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	clk := newFakeClock()
	dbPath := filepath.Join(t.TempDir(), "restart.db")

	var step1Runs, step2Runs atomic.Int32

	reg := func() workflow.Registration {
		return workflow.Handle("crash_test", func(run *workflow.Run, _ struct{}) error {
			if err := run.Do("first", func(context.Context) error {
				step1Runs.Add(1)
				return nil
			}); err != nil {
				return err
			}

			return run.Do("second", func(context.Context) error {
				step2Runs.Add(1)
				return nil
			})
		})
	}

	// Process 1: commits step 1, then "crashes" mid-step 2 (leaving an active lease).
	db1, err := database.Open(ctx, "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}

	qd1, err := queue.NewDatabase(db1, queue.DatabaseOptions{Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}

	_ = qd1.CreateTables(ctx)
	q1 := queue.New(qd1, slog.New(slog.DiscardHandler))
	q1.SetClock(clk.Now)

	eng1, err := workflow.New(db1, q1, workflow.Options{
		Now:      clk.Now,
		LeaseTTL: time.Minute,
		Logger:   slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}

	_ = eng1.CreateTables(ctx)

	if err := eng1.Register(workflow.Handle("crash_test", func(run *workflow.Run, _ struct{}) error {
		if err := run.Do("first", func(context.Context) error {
			step1Runs.Add(1)
			return nil
		}); err != nil {
			return err
		}

		// Simulate process death after step 1 committed by cancelling worker context.
		return errors.New("transient crash")
	})); err != nil {
		t.Fatal(err)
	}

	id, err := eng1.StartNamed(ctx, "crash_test", struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	_ = q1.Work(ctx, queue.WorkOptions{StopWhenEmpty: true})

	// Simulate an abandoned running lease as well.
	if _, err := db1.ExecContext(ctx,
		`UPDATE workflow_runs SET status = 'running', lease_owner = 'dead-worker', lease_until = ? WHERE id = ?`,
		clk.Now().Add(time.Minute).UnixMilli(), id); err != nil {
		t.Fatal(err)
	}

	_ = db1.Close()

	// Process 2: fresh DB connection, fresh Queue, fresh Engine, after lease expires.
	clk.Advance(2 * time.Minute)

	db2, err := database.Open(ctx, "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()

	qd2, err := queue.NewDatabase(db2, queue.DatabaseOptions{Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}

	q2 := queue.New(qd2, slog.New(slog.DiscardHandler))
	q2.SetClock(clk.Now)

	eng2, err := workflow.New(db2, q2, workflow.Options{
		Now:      clk.Now,
		LeaseTTL: time.Minute,
		Logger:   slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := eng2.Register(reg()); err != nil {
		t.Fatal(err)
	}

	recovered, err := eng2.RecoverStalled(ctx)
	if err != nil || recovered != 1 {
		t.Fatalf("RecoverStalled() = %d, %v, want 1", recovered, err)
	}

	if err := q2.Work(ctx, queue.WorkOptions{StopWhenEmpty: true}); err != nil {
		t.Fatal(err)
	}

	info, err := eng2.Inspect(ctx, id)
	if err != nil || info.Status != workflow.StatusCompleted {
		t.Fatalf("Inspect(after restart) = %+v, %v", info, err)
	}

	if step1Runs.Load() != 1 || step2Runs.Load() != 1 {
		t.Errorf("step counts across crash/restart = (%d, %d), want (1, 1)", step1Runs.Load(), step2Runs.Load())
	}
}

func TestWorkflowDeterminismRules(t *testing.T) {
	t.Parallel()

	t.Run("DuplicateStepNameFailsClearly", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		if err := h.eng.Register(workflow.Handle("dup_name", func(run *workflow.Run, _ struct{}) error {
			if err := run.Do("same", func(context.Context) error { return nil }); err != nil {
				return err
			}

			return run.Do("same", func(context.Context) error { return nil })
		})); err != nil {
			t.Fatal(err)
		}

		id, err := h.eng.StartNamed(t.Context(), "dup_name", struct{}{})
		if err != nil {
			t.Fatal(err)
		}

		h.drain(t)

		info, err := h.eng.Inspect(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}

		if info.Status != workflow.StatusFailed || !strings.Contains(info.LastError, workflow.ErrDuplicateStepName.Error()) {
			t.Fatalf("Inspect() = status=%q err=%q, want Failed with ErrDuplicateStepName", info.Status, info.LastError)
		}

		if len(info.Steps) != 1 || info.Steps[0].Name != "same" {
			t.Errorf("history corrupted: %+v", info.Steps)
		}
	})

	t.Run("EmptyStepNameFails", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		if err := h.eng.Register(workflow.Handle("empty_name", func(run *workflow.Run, _ struct{}) error {
			return run.Do("", func(context.Context) error { return nil })
		})); err != nil {
			t.Fatal(err)
		}

		id, err := h.eng.StartNamed(t.Context(), "empty_name", struct{}{})
		if err != nil {
			t.Fatal(err)
		}

		h.drain(t)

		info, err := h.eng.Inspect(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}

		if info.Status != workflow.StatusFailed || !strings.Contains(info.LastError, workflow.ErrInvalidStepName.Error()) {
			t.Fatalf("Inspect() = status=%q err=%q, want Failed with ErrInvalidStepName", info.Status, info.LastError)
		}
	})

	t.Run("CodeChangeOrderMismatchFailsWithoutCorruptingHistory", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)

		var version atomic.Int32
		version.Store(1)

		if err := h.eng.Register(workflow.Handle("evolving", func(run *workflow.Run, _ struct{}) error {
			if version.Load() == 1 {
				if err := run.Do("step_a", func(context.Context) error { return nil }); err != nil {
					return err
				}

				return run.Sleep("nap", time.Hour)
			}

			// v2 reordered/renamed step_a -> step_b while a run was sleeping.
			return run.Do("step_b", func(context.Context) error { return nil })
		})); err != nil {
			t.Fatal(err)
		}

		id, err := h.eng.StartNamed(t.Context(), "evolving", struct{}{})
		if err != nil {
			t.Fatal(err)
		}

		h.drain(t)

		version.Store(2)
		h.clk.Advance(time.Hour)
		h.drain(t)

		info, err := h.eng.Inspect(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}

		if info.Status != workflow.StatusFailed || !strings.Contains(info.LastError, workflow.ErrStepMismatch.Error()) {
			t.Fatalf("Inspect() = status=%q err=%q, want Failed with ErrStepMismatch", info.Status, info.LastError)
		}

		// Recorded steps from v1 must remain intact.
		if len(info.Steps) != 2 || info.Steps[0].Name != "step_a" || info.Steps[1].Name != "nap" {
			t.Errorf("history was corrupted: %+v", info.Steps)
		}
	})

	t.Run("RemovedTrailingStepsFailsWithMismatch", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)

		var version atomic.Int32
		version.Store(1)

		if err := h.eng.Register(workflow.Handle("shorter", func(run *workflow.Run, _ struct{}) error {
			if err := run.Do("step_a", func(context.Context) error { return nil }); err != nil {
				return err
			}

			if version.Load() == 1 {
				return run.Sleep("nap", time.Hour)
			}

			return nil
		})); err != nil {
			t.Fatal(err)
		}

		id, err := h.eng.StartNamed(t.Context(), "shorter", struct{}{})
		if err != nil {
			t.Fatal(err)
		}

		h.drain(t)

		version.Store(2)
		h.clk.Advance(time.Hour)
		h.drain(t)

		info, err := h.eng.Inspect(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}

		if info.Status != workflow.StatusFailed || !strings.Contains(info.LastError, workflow.ErrStepMismatch.Error()) {
			t.Fatalf("Inspect() = status=%q err=%q, want Failed with ErrStepMismatch", info.Status, info.LastError)
		}
	})
}

func TestWorkflowRetriesPanicsAndPermanentFailure(t *testing.T) {
	t.Parallel()

	t.Run("TransientRetriesThenSucceeds", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t, func(o *workflow.Options) {
			o.MaxStepRetries = 2
			o.RetryBackoff = queue.Constant(time.Minute)
		})

		var attempts atomic.Int32
		if err := h.eng.Register(workflow.Handle("flaky", func(run *workflow.Run, _ struct{}) error {
			return run.Do("work", func(context.Context) error {
				if attempts.Add(1) < 3 {
					return errors.New("temporary")
				}
				return nil
			})
		})); err != nil {
			t.Fatal(err)
		}

		id, err := h.eng.StartNamed(t.Context(), "flaky", struct{}{})
		if err != nil {
			t.Fatal(err)
		}

		h.drain(t)
		h.clk.Advance(time.Minute)
		h.drain(t)
		h.clk.Advance(time.Minute)
		h.drain(t)

		info, err := h.eng.Inspect(t.Context(), id)
		if err != nil || info.Status != workflow.StatusCompleted || attempts.Load() != 3 {
			t.Fatalf("info=%+v attempts=%d err=%v", info, attempts.Load(), err)
		}
	})

	t.Run("PanicRecoveredAndExhausted", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t, func(o *workflow.Options) {
			o.MaxStepRetries = -1 // no retries
		})

		if err := h.eng.Register(workflow.Handle("panics", func(run *workflow.Run, _ struct{}) error {
			return run.Do("boom", func(context.Context) error {
				panic("unexpected nil")
			})
		})); err != nil {
			t.Fatal(err)
		}

		id, err := h.eng.StartNamed(t.Context(), "panics", struct{}{})
		if err != nil {
			t.Fatal(err)
		}

		h.drain(t)

		info, err := h.eng.Inspect(t.Context(), id)
		if err != nil || info.Status != workflow.StatusFailed || !strings.Contains(info.LastError, "unexpected nil") {
			t.Fatalf("Inspect(panic) = status=%q err=%q, %v", info.Status, info.LastError, err)
		}
	})

	t.Run("PermanentErrorSkipsRetries", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t, func(o *workflow.Options) {
			o.MaxStepRetries = 5
		})

		var attempts atomic.Int32
		if err := h.eng.Register(workflow.Handle("perm", func(run *workflow.Run, _ struct{}) error {
			return run.Do("fail", func(context.Context) error {
				attempts.Add(1)
				return queue.ErrPermanent
			})
		})); err != nil {
			t.Fatal(err)
		}

		id, err := h.eng.StartNamed(t.Context(), "perm", struct{}{})
		if err != nil {
			t.Fatal(err)
		}

		h.drain(t)

		info, err := h.eng.Inspect(t.Context(), id)
		if err != nil || info.Status != workflow.StatusFailed || attempts.Load() != 1 {
			t.Fatalf("info=%+v attempts=%d err=%v", info, attempts.Load(), err)
		}
	})
}

func TestWorkflowCancelListPruneAndStartTx(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if err := h.eng.Register(workflow.Handle("sleepy", func(run *workflow.Run, _ struct{}) error {
		return run.Sleep("nap", time.Hour)
	})); err != nil {
		t.Fatal(err)
	}

	// StartTx rollback leaves nothing.
	var rolledID string

	_ = h.db.Tx(t.Context(), func(tx *database.Tx) error {
		var err error

		rolledID, err = h.eng.StartNamedTx(t.Context(), tx, "sleepy", struct{}{})
		if err != nil {
			return err
		}

		return errors.New("rollback")
	})

	if _, err := h.eng.Inspect(t.Context(), rolledID); !errors.Is(err, workflow.ErrRunNotFound) {
		t.Fatalf("Inspect(rolled back) = %v, want ErrRunNotFound", err)
	}

	id1, err := h.eng.StartNamed(t.Context(), "sleepy", struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	id2, err := h.eng.StartNamed(t.Context(), "sleepy", struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	h.drain(t)

	// Cancel id1 while sleeping; id2 stays sleeping.
	if err := h.eng.Cancel(t.Context(), id1); err != nil {
		t.Fatalf("Cancel() = %v", err)
	}

	// Second cancel is idempotent.
	if err := h.eng.Cancel(t.Context(), id1); err != nil {
		t.Fatalf("Cancel(again) = %v", err)
	}

	if err := h.eng.Cancel(t.Context(), "missing"); !errors.Is(err, workflow.ErrRunNotFound) {
		t.Fatalf("Cancel(missing) = %v, want ErrRunNotFound", err)
	}

	list, err := h.eng.List(t.Context(), workflow.ListFilter{Name: "sleepy", Status: workflow.StatusCancelled})
	if err != nil || len(list) != 1 || list[0].ID != id1 {
		t.Fatalf("List(cancelled) = %+v, %v, want [%s]", list, err, id1)
	}

	// Prune removes old cancelled run id1, keeps active sleeping run id2.
	h.clk.Advance(2 * time.Hour)

	pruned, err := h.eng.PruneUnscoped(t.Context(), h.clk.Now().Add(-time.Hour))
	if err != nil || pruned != 1 {
		t.Fatalf("Prune() = %d, %v, want 1", pruned, err)
	}

	if _, err := h.eng.Inspect(t.Context(), id1); !errors.Is(err, workflow.ErrRunNotFound) {
		t.Errorf("pruned run still present: %v", err)
	}

	if _, err := h.eng.Inspect(t.Context(), id2); err != nil {
		t.Errorf("active run was pruned: %v", err)
	}
}

func TestWorkflowMigrations(t *testing.T) {
	t.Parallel()

	t.Run("MatchesCreateTablesAndRoundTrips", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()

		db, err := database.Open(ctx, "file:"+filepath.Join(t.TempDir(), "mig.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		m, err := schema.NewMigrator(db, workflow.Migrations(workflow.Options{}))
		if err != nil {
			t.Fatal(err)
		}

		if _, err := m.Up(ctx); err != nil {
			t.Fatalf("Up() = %v", err)
		}

		if _, err := m.Rollback(ctx, 0); err != nil {
			t.Fatalf("Rollback() = %v", err)
		}

		for _, tbl := range []string{workflow.DefaultRunsTable, workflow.DefaultStepsTable, workflow.DefaultWaitsTable} {
			var n int
			if err := db.QueryRowContext(ctx,
				`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, tbl).Scan(&n); err != nil {
				t.Fatal(err)
			}

			if n != 0 {
				t.Errorf("table %s still exists after Rollback", tbl)
			}
		}
	})

	t.Run("RecordsDDLForAllDialects", func(t *testing.T) {
		t.Parallel()

		migs := workflow.Migrations(workflow.Options{})
		if len(migs) != 1 || migs[0].ID != workflow.MigrationID {
			t.Fatalf("Migrations() = %+v", migs)
		}

		for _, dl := range []database.Dialect{database.SQLite, database.Postgres, database.MySQL} {
			stmts, err := schema.Record(dl, migs[0].Up)
			if err != nil || len(stmts) == 0 {
				t.Errorf("Record(%s) = %d stmts, %v", dl.Name(), len(stmts), err)
			}
		}
	})
}

func TestWorkflowCancelInFlightAndStaleLeaseTakeover(t *testing.T) {
	t.Parallel()

	t.Run("CancelStopsInFlightStep", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)

		started := make(chan struct{})
		var sawCancel atomic.Bool

		if err := h.eng.Register(workflow.Handle("cancel_running", func(run *workflow.Run, _ struct{}) error {
			return run.Do("slow", func(ctx context.Context) error {
				close(started)
				<-ctx.Done()
				if errors.Is(context.Cause(ctx), workflow.ErrRunCancelled) {
					sawCancel.Store(true)
				}
				return ctx.Err()
			})
		})); err != nil {
			t.Fatal(err)
		}

		id, err := h.eng.StartNamed(t.Context(), "cancel_running", struct{}{})
		if err != nil {
			t.Fatal(err)
		}

		done := make(chan error, 1)
		go func() {
			done <- h.q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true})
		}()

		<-started

		if err := h.eng.Cancel(t.Context(), id); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}

		if err := <-done; err != nil {
			t.Fatalf("Work() = %v", err)
		}

		info, err := h.eng.Inspect(t.Context(), id)
		if err != nil || info.Status != workflow.StatusCancelled {
			t.Fatalf("Inspect() = %+v, %v, want Cancelled", info, err)
		}

		if !sawCancel.Load() {
			t.Error("in-flight step did not observe ErrRunCancelled")
		}
	})

	t.Run("StaleWorkerCannotCommitAfterTakeover", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t, func(o *workflow.Options) {
			o.LeaseTTL = time.Minute
		})

		firstStarted := make(chan struct{})
		releaseFirst := make(chan struct{})
		var attemptNum atomic.Int32

		if err := h.eng.Register(workflow.Handle("stale_lease", func(run *workflow.Run, _ struct{}) error {
			res, err := workflow.Step(run, "compute", func(context.Context) (string, error) {
				if attemptNum.Add(1) == 1 {
					close(firstStarted)
					<-releaseFirst
					return "stale-value", nil
				}
				return "fresh-value", nil
			})
			if err != nil {
				return err
			}

			return run.Do("finish", func(context.Context) error {
				if res != "fresh-value" {
					t.Errorf("finish saw %q, want fresh-value", res)
				}
				return nil
			})
		})); err != nil {
			t.Fatal(err)
		}

		id, err := h.eng.StartNamed(t.Context(), "stale_lease", struct{}{})
		if err != nil {
			t.Fatal(err)
		}

		w1Done := make(chan error, 1)
		go func() {
			w1Done <- h.q.Work(t.Context(), queue.WorkOptions{MaxJobs: 1, StopWhenEmpty: true})
		}()

		<-firstStarted

		// Lease expires while worker 1 is stalled; recover and let worker 2 complete.
		h.clk.Advance(2 * time.Minute)

		if n, err := h.eng.RecoverStalled(t.Context()); err != nil || n != 1 {
			t.Fatalf("RecoverStalled() = %d, %v, want 1", n, err)
		}

		if err := h.q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
			t.Fatalf("worker 2 Work() = %v", err)
		}

		// Now unblock stalled worker 1: its workflow commit fails with ErrLeaseLost
		// (and if its queue reservation also expired, Work returns ErrReservationLost).
		close(releaseFirst)

		if err := <-w1Done; err != nil && !errors.Is(err, queue.ErrReservationLost) {
			t.Fatalf("worker 1 Work() = %v", err)
		}

		info, err := h.eng.Inspect(t.Context(), id)
		if err != nil || info.Status != workflow.StatusCompleted || len(info.Steps) != 2 {
			t.Fatalf("Inspect() = %+v, %v, want Completed with 2 steps", info, err)
		}

		if string(info.Steps[0].Output) != `"fresh-value"` {
			t.Errorf("step 0 output = %s, want %q", info.Steps[0].Output, `"fresh-value"`)
		}
	})

	t.Run("WaitOnTokenPanicRollsBackAndRetries", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t, func(o *workflow.Options) {
			o.RetryBackoff = queue.Constant(time.Second)
		})

		var (
			calls   atomic.Int32
			tokenCh = make(chan string, 1)
		)

		if err := h.eng.Register(workflow.Handle("panic_token", func(run *workflow.Run, _ struct{}) error {
			val, err := workflow.Wait[string](run, "approve", workflow.WaitOptions{
				OnToken: func(_ context.Context, tok string) error {
					if calls.Add(1) == 1 {
						panic("mail panic with " + tok)
					}
					tokenCh <- tok
					return nil
				},
			})
			if err != nil {
				return err
			}

			return run.Do("done", func(context.Context) error {
				if val != "yes" {
					t.Errorf("val = %q, want yes", val)
				}
				return nil
			})
		})); err != nil {
			t.Fatal(err)
		}

		id, err := h.eng.StartNamed(t.Context(), "panic_token", struct{}{})
		if err != nil {
			t.Fatal(err)
		}

		h.drain(t)
		h.clk.Advance(2 * time.Second)
		h.drain(t)

		tok := <-tokenCh
		if err := workflow.Resume(t.Context(), h.eng, tok, "yes"); err != nil {
			t.Fatalf("Resume() = %v", err)
		}

		h.drain(t)

		info, err := h.eng.Inspect(t.Context(), id)
		if err != nil || info.Status != workflow.StatusCompleted {
			t.Fatalf("Inspect() = %+v, %v, want Completed", info, err)
		}
	})
}
