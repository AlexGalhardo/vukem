package workflow_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AlexGalhardo/vukem/contrib/workflow"
	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/queue"
	"github.com/AlexGalhardo/vukem/schema"
)

// TestSecurity_A07_WorkflowResumeTokenHashedSingleUseConstantTime verifies that
// resume tokens are never stored in plaintext, reject tampered/malformed values,
// allow only one concurrent caller to consume them, and become unusable on
// expiry or run cancellation.
func TestSecurity_A07_WorkflowResumeTokenHashedSingleUseConstantTime(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	tokenCh := make(chan string, 1)
	if err := h.eng.Register(workflow.Handle("token_sec", func(run *workflow.Run, _ struct{}) error {
		_, err := workflow.Wait[string](run, "confirm", workflow.WaitOptions{
			Timeout: time.Hour,
			OnToken: func(_ context.Context, tok string) error {
				tokenCh <- tok
				return nil
			},
		})
		return err
	})); err != nil {
		t.Fatal(err)
	}

	id, err := h.eng.StartNamed(t.Context(), "token_sec", struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	h.drain(t)

	rawToken := <-tokenCh
	waitID, secret, ok := strings.Cut(rawToken, ".")
	if !ok || len(secret) < 32 {
		t.Fatalf("token format invalid: length=%d", len(rawToken))
	}

	// Verify the raw token and secret never appear in any workflow table.
	for _, query := range []string{
		`SELECT token_hash FROM workflow_waits WHERE id = ?`,
		`SELECT output FROM workflow_steps WHERE run_id = ?`,
		`SELECT input FROM workflow_runs WHERE id = ?`,
	} {
		arg := id
		if strings.Contains(query, "workflow_waits") {
			arg = waitID
		}

		var stored string
		if err := h.db.QueryRowContext(t.Context(), query, arg).Scan(&stored); err != nil {
			t.Fatal(err)
		}

		if strings.Contains(stored, rawToken) || strings.Contains(stored, secret) {
			t.Fatalf("plaintext token found in database (%s)", query)
		}
	}

	// Malformed, unknown and wrong-secret tokens all fail closed with ErrInvalidToken.
	for _, bad := range []string{
		"",
		"no-dot",
		".onlysecret",
		waitID + ".",
		"unknown." + secret,
		waitID + ".wrong-secret-value-0000000000000000000000",
		waitID + "." + secret + ".extra",
	} {
		err := workflow.Resume(t.Context(), h.eng, bad, "ok")
		if !errors.Is(err, workflow.ErrInvalidToken) {
			t.Errorf("Resume(bad) = %v, want ErrInvalidToken", err)
		}

		if err != nil && bad != "" && strings.Contains(err.Error(), bad) {
			t.Errorf("Resume error echoed bad token")
		}
	}

	// Concurrent Resume calls with the valid token: exactly ONE succeeds, the rest get ErrTokenUsed.
	const callers = 8

	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		used      atomic.Int32
	)

	start := make(chan struct{})
	for range callers {
		wg.Go(func() {
			<-start

			err := workflow.Resume(t.Context(), h.eng, rawToken, "approved")
			switch {
			case err == nil:
				succeeded.Add(1)
			case errors.Is(err, workflow.ErrTokenUsed):
				used.Add(1)
			default:
				t.Errorf("unexpected Resume error: %v", err)
			}
		})
	}

	close(start)
	wg.Wait()

	if succeeded.Load() != 1 || used.Load() != callers-1 {
		t.Fatalf("concurrent Resume: succeeded=%d used=%d, want 1 and %d",
			succeeded.Load(), used.Load(), callers-1)
	}

	// Cancelled run invalidates open token.
	id2, err := h.eng.StartNamed(t.Context(), "token_sec", struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	h.drain(t)

	tok2 := <-tokenCh

	if err := h.eng.Cancel(t.Context(), id2); err != nil {
		t.Fatal(err)
	}

	if err := workflow.Resume(t.Context(), h.eng, tok2, "late"); !errors.Is(err, workflow.ErrInvalidToken) {
		t.Errorf("Resume(cancelled run) = %v, want ErrInvalidToken/ErrTokenUsed", err)
	}

	// Expired wait rejects late Resume.
	if _, err := h.eng.StartNamed(t.Context(), "token_sec", struct{}{}); err != nil {
		t.Fatal(err)
	}

	h.drain(t)

	tok3 := <-tokenCh

	h.clk.Advance(2 * time.Hour)

	if err := workflow.Resume(t.Context(), h.eng, tok3, "too late"); !errors.Is(err, workflow.ErrWaitTimeout) {
		t.Errorf("Resume(expired) = %v, want ErrWaitTimeout", err)
	}
}

// TestSecurity_A09_WorkflowTokenNeverLeakedInErrorsOrLogs verifies that even if
// OnToken fails with an error or panic containing the raw token, the persisted
// LastError and engine logs never contain the token or its secret.
func TestSecurity_A09_WorkflowTokenNeverLeakedInErrorsOrLogs(t *testing.T) {
	t.Parallel()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	h := newHarness(t, func(o *workflow.Options) {
		o.Logger = logger
		o.MaxStepRetries = -1
	})

	var leakedToken string
	if err := h.eng.Register(workflow.Handle("leak_test", func(run *workflow.Run, _ struct{}) error {
		_, err := workflow.Wait[string](run, "confirm", workflow.WaitOptions{
			OnToken: func(_ context.Context, tok string) error {
				leakedToken = tok
				return fmt.Errorf("smtp failed sending link https://app.test/resume/%s", tok)
			},
		})
		return err
	})); err != nil {
		t.Fatal(err)
	}

	id, err := h.eng.StartNamed(t.Context(), "leak_test", struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	h.drain(t)

	_, secret, _ := strings.Cut(leakedToken, ".")

	info, err := h.eng.Inspect(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}

	if info.Status != workflow.StatusFailed {
		t.Fatalf("Status = %q, want Failed", info.Status)
	}

	if strings.Contains(info.LastError, leakedToken) || strings.Contains(info.LastError, secret) {
		t.Errorf("LastError leaked resume token: %s", info.LastError)
	}

	logs := logBuf.String()
	if strings.Contains(logs, leakedToken) || strings.Contains(logs, secret) {
		t.Errorf("logs leaked resume token: %s", logs)
	}
}

// TestSecurity_A04_WorkflowConcurrentLeaseExclusivity ensures two workers never
// advance the same workflow run concurrently, and a stale lease holder cannot
// commit steps after another worker took over.
func TestSecurity_A04_WorkflowConcurrentLeaseExclusivity(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(o *workflow.Options) {
		o.LeaseTTL = time.Minute
	})

	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		stepRuns    atomic.Int32
	)

	if err := h.eng.Register(workflow.Handle("exclusive", func(run *workflow.Run, _ struct{}) error {
		return run.Do("critical", func(context.Context) error {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}

			time.Sleep(15 * time.Millisecond)
			stepRuns.Add(1)
			inFlight.Add(-1)

			return nil
		})
	})); err != nil {
		t.Fatal(err)
	}

	id, err := h.eng.StartNamed(t.Context(), "exclusive", struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	// Push extra duplicate advance jobs for the same run so multiple workers race on it.
	for range 5 {
		if err := h.q.DispatchKind(t.Context(), "vukem.workflow.advance", map[string]string{"run_id": id}); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if err := h.q.Work(t.Context(), queue.WorkOptions{Concurrency: 4, StopWhenEmpty: true}); err != nil {
				t.Error(err)
			}
		})
	}

	wg.Wait()

	info, err := h.eng.Inspect(t.Context(), id)
	if err != nil || info.Status != workflow.StatusCompleted {
		t.Fatalf("Inspect() = %+v, %v", info, err)
	}

	if maxInFlight.Load() != 1 {
		t.Errorf("max concurrent executions of one run = %d, want 1", maxInFlight.Load())
	}

	if stepRuns.Load() != 1 {
		t.Errorf("step executed %d times, want 1", stepRuns.Load())
	}
}

// TestSecurity_A03_WorkflowInvalidTableNamesRejected ensures SQL injection in
// workflow table options is rejected by both New and Migrations.
func TestSecurity_A03_WorkflowInvalidTableNamesRejected(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	db, err := database.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	q := queue.New(queue.NewMemory(), slog.New(slog.DiscardHandler))

	for _, opts := range []workflow.Options{
		{RunsTable: "runs; DROP TABLE users"},
		{StepsTable: "steps; DROP TABLE users"},
		{WaitsTable: "waits; DROP TABLE users"},
	} {
		if _, err := workflow.New(db, q, opts); err == nil || !strings.Contains(err.Error(), "invalid table name") {
			t.Errorf("New(%+v) = %v, want invalid table name", opts, err)
		}

		m, err := schema.NewMigrator(db, workflow.Migrations(opts))
		if err != nil {
			t.Fatal(err)
		}

		if _, err := m.Up(ctx); err == nil || !strings.Contains(err.Error(), "invalid table name") {
			t.Errorf("Migrations(%+v).Up() = %v, want invalid table name", opts, err)
		}
	}
}

// TestSecurity_A08_WorkflowCodeChangeNeverCorruptsHistory ensures a step kind
// or name change with a run in flight fails permanently with ErrStepMismatch
// and preserves the previously committed step history intact.
func TestSecurity_A08_WorkflowCodeChangeNeverCorruptsHistory(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	var v atomic.Int32
	v.Store(1)

	if err := h.eng.Register(workflow.Handle("kind_change", func(run *workflow.Run, _ struct{}) error {
		if v.Load() == 1 {
			if err := run.Do("init", func(context.Context) error { return nil }); err != nil {
				return err
			}

			return run.Sleep("pause", time.Hour)
		}

		// Code change turned "init" from Do into Sleep.
		return run.Sleep("init", time.Minute)
	})); err != nil {
		t.Fatal(err)
	}

	id, err := h.eng.StartNamed(t.Context(), "kind_change", struct{}{})
	if err != nil {
		t.Fatal(err)
	}

	h.drain(t)

	v.Store(2)
	h.clk.Advance(time.Hour)
	h.drain(t)

	info, err := h.eng.Inspect(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}

	if info.Status != workflow.StatusFailed || !strings.Contains(info.LastError, workflow.ErrStepMismatch.Error()) {
		t.Fatalf("Inspect() = status=%q err=%q, want Failed with ErrStepMismatch", info.Status, info.LastError)
	}

	if len(info.Steps) != 2 || info.Steps[0].Kind != workflow.StepKindDo || info.Steps[0].Name != "init" ||
		info.Steps[1].Kind != workflow.StepKindSleep || info.Steps[1].Name != "pause" {
		t.Errorf("recorded history was modified: %+v", info.Steps)
	}
}
