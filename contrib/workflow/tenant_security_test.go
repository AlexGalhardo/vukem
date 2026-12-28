package workflow_test

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/contrib/workflow"
	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/queue"
)

type (
	tenantKey struct{}
	userKey   struct{}
)

func asTenant(ctx context.Context, tenant string) context.Context {
	return context.WithValue(ctx, tenantKey{}, tenant)
}

func asUser(ctx context.Context, user string) context.Context {
	return context.WithValue(ctx, userKey{}, user)
}

// identity is what a step sees of the two propagated values.
func identity(ctx context.Context) string {
	tenant, _ := ctx.Value(tenantKey{}).(string)
	user, _ := ctx.Value(userKey{}).(string)

	return tenant + "/" + user
}

func propagator(key string, ctxKey any, scope bool) queue.Propagator {
	return queue.Propagator{
		Key:   key,
		Scope: scope,
		Extract: func(ctx context.Context) (string, bool) {
			v, ok := ctx.Value(ctxKey).(string)
			return v, ok
		},
		Inject: func(ctx context.Context, v string) context.Context {
			return context.WithValue(ctx, ctxKey, v)
		},
	}
}

// seen records the identity each step ran with.
type seen struct {
	mu    sync.Mutex
	steps []string
}

func (s *seen) step(name string) func(context.Context) error {
	return func(ctx context.Context) error {
		s.add(name, ctx)
		return nil
	}
}

func (s *seen) add(name string, ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.steps = append(s.steps, name+"="+identity(ctx))
}

func (s *seen) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]string(nil), s.steps...)
}

// newTenantHarness is newHarness with a scoping tenant propagator and a user one.
func newTenantHarness(t *testing.T, opts ...func(*workflow.Options)) *harness {
	t.Helper()

	h := newHarness(t, opts...)
	if err := h.q.Propagate(propagator("tenant", tenantKey{}, true), propagator("user", userKey{}, false)); err != nil {
		t.Fatal(err)
	}

	return h
}

// approval is a flow that waits for a token between two recorded steps.
func approval(s *seen, tokens chan<- string, timeout time.Duration) workflow.Registration {
	return workflow.Handle("approval", func(run *workflow.Run, _ struct{}) error {
		if err := run.Do("before", s.step("before")); err != nil {
			return err
		}

		_, err := workflow.Wait[string](run, "approve", workflow.WaitOptions{
			Timeout: timeout,
			OnToken: func(_ context.Context, token string) error {
				tokens <- token
				return nil
			},
		})
		if err != nil && !errors.Is(err, workflow.ErrWaitTimeout) {
			return err
		}

		return run.Do("after", s.step("after"))
	})
}

func startAs(t *testing.T, h *harness, ctx context.Context, name string) string {
	t.Helper()

	id, err := h.eng.StartNamed(ctx, name, struct{}{})
	if err != nil {
		t.Fatalf("StartNamed() = %v", err)
	}

	return id
}

func TestSecurity_A01_WorkflowResumeNeverRunsAsTheCaller(t *testing.T) {
	t.Parallel()

	h := newTenantHarness(t)
	s := &seen{}
	tokens := make(chan string, 1)

	if err := h.eng.Register(approval(s, tokens, 0)); err != nil {
		t.Fatal(err)
	}

	starter := asUser(asTenant(t.Context(), "a"), "ana")
	startAs(t, h, starter, "approval")
	h.drain(t)

	// Another tenant holding the token is refused and does not burn it.
	token := <-tokens
	intruder := asUser(asTenant(t.Context(), "b"), "bob")
	if err := workflow.Resume(intruder, h.eng, token, "yes"); !errors.Is(err, workflow.ErrInvalidToken) {
		t.Fatalf("Resume(other tenant) = %v, want ErrInvalidToken", err)
	}

	h.drain(t)

	if diff := cmp.Diff([]string{"before=a/ana"}, s.all()); diff != "" {
		t.Fatalf("steps after a refused resume (-want +got):\n%s", diff)
	}

	// Another user of the tenant resumes it; the run goes on as its starter.
	if err := workflow.Resume(asUser(asTenant(t.Context(), "a"), "amy"), h.eng, token, "yes"); err != nil {
		t.Fatalf("Resume(same tenant) = %v", err)
	}

	h.drain(t)

	if diff := cmp.Diff([]string{"before=a/ana", "after=a/ana"}, s.all()); diff != "" {
		t.Fatalf("steps (-want +got):\n%s", diff)
	}
}

func TestSecurity_A01_WorkflowResumeWithoutScopeRunsAsTheRun(t *testing.T) {
	t.Parallel()

	h := newTenantHarness(t)
	s := &seen{}
	tokens := make(chan string, 1)

	if err := h.eng.Register(approval(s, tokens, 0)); err != nil {
		t.Fatal(err)
	}

	startAs(t, h, asUser(asTenant(t.Context(), "a"), "ana"), "approval")
	h.drain(t)

	// An e-mail link or a webhook has no tenant; its own user value must not replace the run's.
	if err := workflow.Resume(asUser(t.Context(), "webhook"), h.eng, <-tokens, "yes"); err != nil {
		t.Fatalf("Resume(no scope) = %v", err)
	}

	h.drain(t)

	if diff := cmp.Diff([]string{"before=a/ana", "after=a/ana"}, s.all()); diff != "" {
		t.Fatalf("steps (-want +got):\n%s", diff)
	}
}

func TestSecurity_A01_WorkflowRecoveryKeepsTheTenant(t *testing.T) {
	t.Parallel()

	h := newTenantHarness(t)
	s := &seen{}

	if err := h.eng.Register(workflow.Handle("nap", func(run *workflow.Run, _ struct{}) error {
		if err := run.Sleep("nap", time.Hour); err != nil {
			return err
		}

		return run.Do("after", s.step("after"))
	})); err != nil {
		t.Fatal(err)
	}

	startAs(t, h, asUser(asTenant(t.Context(), "a"), "ana"), "nap")
	h.drain(t)

	// The delayed advance job is lost, so only the scheduler's recovery can wake the run.
	if _, err := h.db.ExecContext(t.Context(), `DELETE FROM jobs`); err != nil {
		t.Fatal(err)
	}

	h.clk.Advance(2 * time.Hour)

	if n, err := h.eng.RecoverStalled(t.Context()); n != 1 || err != nil {
		t.Fatalf("RecoverStalled() = %d, %v, want 1", n, err)
	}

	h.drain(t)

	if diff := cmp.Diff([]string{"after=a/ana"}, s.all()); diff != "" {
		t.Fatalf("steps (-want +got):\n%s", diff)
	}
}

func TestSecurity_A01_WorkflowRetrySleepAndTimeoutKeepTheTenant(t *testing.T) {
	t.Parallel()

	h := newTenantHarness(t)
	s := &seen{}
	tokens := make(chan string, 1)

	var failures int

	if err := h.eng.Register(
		approval(s, tokens, time.Hour),
		workflow.Handle("flaky", func(run *workflow.Run, _ struct{}) error {
			if err := run.Do("once", func(ctx context.Context) error {
				s.add("once", ctx)

				if failures++; failures == 1 {
					return errors.New("transient")
				}

				return nil
			}); err != nil {
				return err
			}

			if err := run.Sleep("nap", time.Minute); err != nil {
				return err
			}

			return run.Do("woke", s.step("woke"))
		}),
	); err != nil {
		t.Fatal(err)
	}

	startAs(t, h, asTenant(t.Context(), "a"), "flaky")
	startAs(t, h, asTenant(t.Context(), "b"), "approval")

	for range 4 {
		h.drain(t)
		h.clk.Advance(2 * time.Hour)
	}

	got := s.all()
	want := map[string]int{"once=a/": 2, "woke=a/": 1, "before=b/": 1, "after=b/": 1}
	count := map[string]int{}

	for _, step := range got {
		count[step]++
	}

	if diff := cmp.Diff(want, count); diff != "" {
		t.Fatalf("steps %v (-want +got):\n%s", got, diff)
	}
}

func TestSecurity_A01_WorkflowInspectCancelListAreScoped(t *testing.T) {
	t.Parallel()

	h := newTenantHarness(t)
	tokens := make(chan string, 3)

	if err := h.eng.Register(approval(&seen{}, tokens, 0)); err != nil {
		t.Fatal(err)
	}

	a := asTenant(t.Context(), "a")
	b := asTenant(t.Context(), "b")
	idA := startAs(t, h, a, "approval")
	idNone := startAs(t, h, t.Context(), "approval")
	h.drain(t)

	for name, ctx := range map[string]context.Context{"other tenant": b, "no scope": t.Context()} {
		if _, err := h.eng.Inspect(ctx, idA); !errors.Is(err, workflow.ErrRunNotFound) {
			t.Errorf("Inspect(%s) = %v, want ErrRunNotFound", name, err)
		}

		if err := h.eng.Cancel(ctx, idA); !errors.Is(err, workflow.ErrRunNotFound) {
			t.Errorf("Cancel(%s) = %v, want ErrRunNotFound", name, err)
		}
	}

	if _, err := h.eng.Inspect(a, idNone); !errors.Is(err, workflow.ErrRunNotFound) {
		t.Errorf("Inspect(tenant, unscoped run) = %v, want ErrRunNotFound", err)
	}

	ids := func(ctx context.Context) []string {
		t.Helper()

		runs, err := h.eng.List(ctx, workflow.ListFilter{})
		if err != nil {
			t.Fatal(err)
		}

		out := []string{}
		for i := range runs {
			out = append(out, runs[i].ID)
		}

		return out
	}

	for name, tt := range map[string]struct {
		ctx  context.Context
		want []string
	}{
		"owner":        {a, []string{idA}},
		"other tenant": {b, []string{}},
		"no scope":     {t.Context(), []string{idNone}},
	} {
		if diff := cmp.Diff(tt.want, ids(tt.ctx)); diff != "" {
			t.Errorf("List(%s) (-want +got):\n%s", name, diff)
		}
	}

	if info, err := h.eng.Inspect(a, idA); err != nil || info.Status != workflow.StatusWaiting {
		t.Fatalf("Inspect(owner) = %v, %v, want waiting", info.Status, err)
	}

	if err := h.eng.Cancel(a, idA); err != nil {
		t.Fatalf("Cancel(owner) = %v", err)
	}
}

// Administration has its own, explicitly unscoped, methods.
func TestSecurity_A01_WorkflowUnscopedAdministration(t *testing.T) {
	t.Parallel()

	h := newTenantHarness(t)
	tokens := make(chan string, 2)

	if err := h.eng.Register(approval(&seen{}, tokens, 0)); err != nil {
		t.Fatal(err)
	}

	idA := startAs(t, h, asTenant(t.Context(), "a"), "approval")
	startAs(t, h, asTenant(t.Context(), "b"), "approval")
	h.drain(t)

	runs, err := h.eng.ListUnscoped(t.Context(), workflow.ListFilter{})
	if err != nil || len(runs) != 2 {
		t.Fatalf("ListUnscoped() = %d runs, %v, want 2", len(runs), err)
	}

	if _, err := h.eng.InspectUnscoped(t.Context(), idA); err != nil {
		t.Fatalf("InspectUnscoped() = %v", err)
	}

	if err := h.eng.CancelUnscoped(t.Context(), idA); err != nil {
		t.Fatalf("CancelUnscoped() = %v", err)
	}

	if info, err := h.eng.Inspect(asTenant(t.Context(), "a"), idA); err != nil || info.Status != workflow.StatusCancelled {
		t.Fatalf("Inspect() = %v, %v, want cancelled", info.Status, err)
	}

	if _, err := h.eng.InspectUnscoped(t.Context(), "nope"); !errors.Is(err, workflow.ErrRunNotFound) {
		t.Fatalf("InspectUnscoped(unknown) = %v, want ErrRunNotFound", err)
	}
}

// A run whose stored values are gone or do not match its scope never advances.
func TestSecurity_A01_WorkflowUnreadableValuesFailTheRun(t *testing.T) {
	t.Parallel()

	for name, corrupt := range map[string]string{
		"emptied":      `UPDATE workflow_runs SET carried = ''`,
		"other tenant": `UPDATE workflow_runs SET carried = '{"v":1,"meta":{"tenant":"b"}}'`,
	} {
		for _, path := range []string{"recovery", "advance", "resume"} {
			t.Run(name+"/"+path, func(t *testing.T) {
				t.Parallel()

				h := newTenantHarness(t)
				s := &seen{}
				tokens := make(chan string, 1)

				if err := h.eng.Register(approval(s, tokens, time.Hour)); err != nil {
					t.Fatal(err)
				}

				id := startAs(t, h, asTenant(t.Context(), "a"), "approval")
				h.drain(t)

				if _, err := h.db.ExecContext(t.Context(), corrupt); err != nil {
					t.Fatal(err)
				}

				h.clk.Advance(30 * time.Minute)

				switch path {
				case "resume":
					err := workflow.Resume(t.Context(), h.eng, <-tokens, "yes")
					if !errors.Is(err, queue.ErrValuesLost) {
						t.Fatalf("Resume() = %v, want ErrValuesLost", err)
					}
				case "recovery":
					h.clk.Advance(time.Hour)

					if n, err := h.eng.RecoverStalled(t.Context()); n != 0 || !errors.Is(err, queue.ErrValuesLost) {
						t.Fatalf("RecoverStalled() = %d, %v, want 0 and ErrValuesLost", n, err)
					}
				case "advance":
					h.clk.Advance(time.Hour)
				}

				h.drain(t)

				if diff := cmp.Diff([]string{"before=a/"}, s.all()); diff != "" {
					t.Fatalf("steps (-want +got):\n%s", diff)
				}

				info, err := h.eng.InspectUnscoped(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}

				// A refused resume changes nothing; the workers fail the run.
				want := workflow.StatusFailed
				if path == "resume" {
					want = workflow.StatusWaiting
				}

				if info.Status != want {
					t.Fatalf("Status = %q (%s), want %q", info.Status, info.LastError, want)
				}
			})
		}
	}
}

// A process that does not register the tenant propagator runs no step of a tenant, and loses nothing.
func TestSecurity_A01_WorkflowProcessWithoutPropagatorIsRefused(t *testing.T) {
	t.Parallel()

	h := newTenantHarness(t)
	s := &seen{}

	nap := workflow.Handle("nap", func(run *workflow.Run, _ struct{}) error {
		if err := run.Sleep("nap", time.Hour); err != nil {
			return err
		}

		return run.Do("after", s.step("after"))
	})
	if err := h.eng.Register(nap); err != nil {
		t.Fatal(err)
	}

	id := startAs(t, h, asTenant(t.Context(), "a"), "nap")
	h.drain(t)
	h.clk.Advance(2 * time.Hour)

	// A second process on the same tables, without Propagate.
	bare := queue.New(h.qd, slog.New(slog.DiscardHandler))
	bare.SetClock(h.clk.Now)

	eng, err := workflow.New(h.db, bare, workflow.Options{Now: h.clk.Now, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	if err := eng.Register(nap); err != nil {
		t.Fatal(err)
	}

	if n, err := eng.RecoverStalled(t.Context()); n != 0 || !errors.Is(err, queue.ErrValuesLost) {
		t.Fatalf("RecoverStalled() = %d, %v, want 0 and ErrValuesLost", n, err)
	}

	if err := bare.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
		t.Fatal(err)
	}

	info, err := h.eng.InspectUnscoped(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}

	if info.Status != workflow.StatusSleeping || len(s.all()) != 0 {
		t.Fatalf("Status = %q, steps = %v, want sleeping and none", info.Status, s.all())
	}

	// The configured process takes it up again.
	if n, err := h.eng.RecoverStalled(t.Context()); n != 1 || err != nil {
		t.Fatalf("RecoverStalled() = %d, %v, want 1", n, err)
	}

	h.drain(t)

	if diff := cmp.Diff([]string{"after=a/"}, s.all()); diff != "" {
		t.Fatalf("steps (-want +got):\n%s", diff)
	}
}

// An advance job that does not carry the scope of the run never runs it.
func TestSecurity_A01_WorkflowForeignAdvanceJobIsRefused(t *testing.T) {
	t.Parallel()

	h := newTenantHarness(t)
	s := &seen{}

	if err := h.eng.Register(workflow.Handle("one", func(run *workflow.Run, _ struct{}) error {
		return run.Do("step", s.step("step"))
	})); err != nil {
		t.Fatal(err)
	}

	id := startAs(t, h, asTenant(t.Context(), "a"), "one")
	if _, err := h.db.ExecContext(t.Context(), `DELETE FROM jobs`); err != nil {
		t.Fatal(err)
	}

	for _, ctx := range []context.Context{asTenant(t.Context(), "b"), t.Context()} {
		if err := h.q.DispatchKind(ctx, "vukem.workflow.advance", map[string]string{"run_id": id}); err != nil {
			t.Fatal(err)
		}
	}

	h.drain(t)

	if got := s.all(); len(got) != 0 {
		t.Fatalf("steps = %v, want none", got)
	}

	failed, err := h.qd.Failed(t.Context())
	if err != nil || len(failed) != 2 {
		t.Fatalf("Failed() = %d jobs, %v, want 2", len(failed), err)
	}
}

// With the sync driver the job runs in the caller's goroutine, but not with the caller's context.
func TestSecurity_A01_WorkflowSyncDriverHidesTheCallerContext(t *testing.T) {
	t.Parallel()

	db, err := database.Open(t.Context(), "file:"+filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	q := queue.New(queue.Sync{}, slog.New(slog.DiscardHandler))
	if err := q.Propagate(propagator("tenant", tenantKey{}, true), propagator("user", userKey{}, false)); err != nil {
		t.Fatal(err)
	}

	eng, err := workflow.New(db, q, workflow.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	if err := eng.CreateTables(t.Context()); err != nil {
		t.Fatal(err)
	}

	s := &seen{}
	tokens := make(chan string, 1)

	if err := eng.Register(approval(s, tokens, 0)); err != nil {
		t.Fatal(err)
	}

	// The run has no tenant; the signed-in user who approves must not lend it theirs.
	if _, err := eng.StartNamed(t.Context(), "approval", struct{}{}); err != nil {
		t.Fatal(err)
	}

	approver := asUser(asTenant(t.Context(), "b"), "bob")
	if err := workflow.Resume(approver, eng, <-tokens, "yes"); err != nil {
		t.Fatalf("Resume() = %v", err)
	}

	if diff := cmp.Diff([]string{"before=/", "after=/"}, s.all()); diff != "" {
		t.Fatalf("steps (-want +got):\n%s", diff)
	}
}
