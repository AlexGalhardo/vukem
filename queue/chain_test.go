package queue_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/queue"
)

type stepA struct{ N int }

func (stepA) Kind() string { return "step_a" }

type stepB struct{ N int }

func (stepB) Kind() string { return "step_b" }

type stepC struct{ N int }

func (stepC) Kind() string { return "step_c" }

type stepFailed struct{ N int }

func (stepFailed) Kind() string { return "step_failed" }

// chainLog records the steps that ran; fail decides which of them error.
type chainLog struct {
	runs []string
	fail map[string]error
}

func (l *chainLog) add(ctx context.Context, n int) error {
	m, _ := queue.MessageFrom(ctx)
	l.runs = append(l.runs, fmt.Sprintf("%s:%d@%s", m.Kind, n, m.Queue))

	return l.fail[m.Kind]
}

func (l *chainLog) regs(opts ...queue.Option) []queue.Registration {
	return []queue.Registration{
		queue.Handle(func(ctx context.Context, j stepA) error { return l.add(ctx, j.N) }, opts...),
		queue.Handle(func(ctx context.Context, j stepB) error { return l.add(ctx, j.N) }, opts...),
		queue.Handle(func(ctx context.Context, j stepC) error { return l.add(ctx, j.N) }, opts...),
		queue.Handle(func(ctx context.Context, _ stepFailed) error {
			f, ok := queue.FailureFrom(ctx)
			l.runs = append(l.runs, fmt.Sprintf("caught %v %s %s", ok, f.Kind, f.Error))

			return nil
		}, opts...),
	}
}

func abc() queue.JobChain { return queue.Chain(stepA{1}, stepB{2}, stepC{3}) }

func chainDrivers() map[string]func(t *testing.T) queue.Driver {
	return map[string]func(t *testing.T) queue.Driver{
		"sync":   func(*testing.T) queue.Driver { return queue.Sync{} },
		"memory": func(*testing.T) queue.Driver { return queue.NewMemory() },
		"database": func(t *testing.T) queue.Driver {
			t.Helper()

			return newDatabaseDriver(t, openSQLite(t), queue.DatabaseOptions{})
		},
	}
}

func TestChainRunsStepsInOrder(t *testing.T) {
	t.Parallel()

	for name, driver := range chainDrivers() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			l := &chainLog{}
			q := newQueue(t, driver(t), l.regs()...)

			if err := q.DispatchChain(t.Context(), abc().Catch(stepFailed{}), queue.OnQueue("media")); err != nil {
				t.Fatal(err)
			}

			if err := q.Work(
				t.Context(), queue.WorkOptions{Queues: []string{"media"}, StopWhenEmpty: true},
			); err != nil {
				t.Fatal(err)
			}

			want := []string{"step_a:1@media", "step_b:2@media", "step_c:3@media"}
			if diff := cmp.Diff(want, l.runs); diff != "" {
				t.Errorf("runs (-want +got):\n%s", diff)
			}
		})
	}
}

// A failure that will not be retried stops the chain and runs Catch.
func TestChainStopsAndCatches(t *testing.T) {
	t.Parallel()

	for name, driver := range chainDrivers() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			l := &chainLog{fail: map[string]error{"step_b": fmt.Errorf("no audio: %w", queue.ErrPermanent)}}
			q := newQueue(t, driver(t), l.regs()...)

			err := q.DispatchChain(t.Context(), abc().Catch(stepFailed{}))
			if (name == "sync") != errors.Is(err, queue.ErrPermanent) {
				t.Fatalf("DispatchChain() = %v", err)
			}

			drain(t, q)

			want := []string{
				"step_a:1@default", "step_b:2@default",
				"caught true step_b no audio: " + queue.ErrPermanent.Error(),
			}
			if diff := cmp.Diff(want, l.runs); diff != "" {
				t.Errorf("runs (-want +got):\n%s", diff)
			}
		})
	}
}

// A retried step does not start the next one, and queue:retry of a failed step resumes the chain there.
func TestChainRetryAndResume(t *testing.T) {
	t.Parallel()

	l := &chainLog{fail: map[string]error{"step_b": errors.New("flaky")}}
	d := newDatabaseDriver(t, openSQLite(t), queue.DatabaseOptions{})
	q := newQueue(t, d, l.regs(queue.Retries(1), queue.Backoff(queue.Constant(0)))...)

	if err := q.DispatchChain(t.Context(), abc()); err != nil {
		t.Fatal(err)
	}

	drain(t, q)

	want := []string{"step_a:1@default", "step_b:2@default", "step_b:2@default"}
	if diff := cmp.Diff(want, l.runs); diff != "" {
		t.Fatalf("runs (-want +got):\n%s", diff)
	}

	failed, err := d.Failed(t.Context())
	if err != nil || len(failed) != 1 || failed[0].Kind != "vukem.chain:step_b" {
		t.Fatalf("Failed() = %+v, %v, want step_b with the rest of the chain", failed, err)
	}

	l.fail, l.runs = nil, nil

	if n, err := d.Retry(t.Context()); n != 1 || err != nil {
		t.Fatalf("Retry() = %d, %v", n, err)
	}

	drain(t, q)

	if diff := cmp.Diff([]string{"step_b:2@default", "step_c:3@default"}, l.runs); diff != "" {
		t.Errorf("runs after queue:retry (-want +got):\n%s", diff)
	}
}

// The next step is stored in the transaction that removes the one before: when that transaction fails, the step is
// still there to run again, and the next one is stored once.
func TestChainStepAndNextAreOneTransaction(t *testing.T) {
	t.Parallel()

	db := openSQLite(t)
	clock := &fakeClock{now: retryStart}
	d := newDatabaseDriver(t, db, queue.DatabaseOptions{Now: clock.Now})
	l := &chainLog{}
	q := newQueue(t, d, l.regs()...)
	q.SetClock(clock.Now)

	if err := q.DispatchChain(t.Context(), abc()); err != nil {
		t.Fatal(err)
	}

	exec(t, db, `CREATE TRIGGER crash BEFORE INSERT ON jobs BEGIN SELECT RAISE(ABORT, 'crash'); END`)

	if err := q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err == nil {
		t.Fatal("Work() = nil, want the settle error")
	}

	if n, err := d.Pending(t.Context()); n != 1 || err != nil {
		t.Fatalf("Pending() = %d, %v, want the first step still there", n, err)
	}

	exec(t, db, `DROP TRIGGER crash`)
	clock.Advance(time.Hour) // the reservation expires
	drain(t, q)

	want := []string{"step_a:1@default", "step_a:1@default", "step_b:2@default", "step_c:3@default"}
	if diff := cmp.Diff(want, l.runs); diff != "" {
		t.Errorf("runs (-want +got):\n%s", diff)
	}

	if n, err := d.Pending(t.Context()); n != 0 || err != nil {
		t.Errorf("Pending() = %d, %v, want 0", n, err)
	}
}

func TestChainCancelStopsIt(t *testing.T) {
	t.Parallel()

	l := &chainLog{}
	d := queue.NewMemory()
	q := queue.New(d, slog.New(slog.DiscardHandler))

	regs := l.regs()
	regs[0] = queue.Handle(func(ctx context.Context, _ stepA) error {
		m, _ := queue.MessageFrom(ctx)
		if err := q.Cancel(m.ID); err != nil {
			return err
		}

		return ctx.Err()
	})

	if err := q.Register(regs...); err != nil {
		t.Fatal(err)
	}

	if err := q.DispatchChain(t.Context(), abc().Catch(stepFailed{})); err != nil {
		t.Fatal(err)
	}

	drain(t, q)

	if len(l.runs) != 1 || d.Pending() != 0 || len(d.Failed()) != 1 {
		t.Errorf("runs %v pending %d failed %d, want only the catch job", l.runs, d.Pending(), len(d.Failed()))
	}
}

// A worker that lost the handler of a step keeps the whole rest of the chain in the failed jobs.
func TestChainUnknownKindKeepsTheRest(t *testing.T) {
	t.Parallel()

	d := newDatabaseDriver(t, openSQLite(t), queue.DatabaseOptions{})
	l := &chainLog{}
	full := newQueue(t, d, l.regs()...)
	partial := newQueue(t, d, l.regs()[:1]...) // a deploy without step_b

	if err := full.DispatchChain(t.Context(), abc()); err != nil {
		t.Fatal(err)
	}

	drain(t, partial)

	failed, err := d.Failed(t.Context())
	if err != nil || len(failed) != 1 {
		t.Fatalf("Failed() = %+v, %v", failed, err)
	}

	if _, err := d.Retry(t.Context()); err != nil {
		t.Fatal(err)
	}

	drain(t, full)

	want := []string{"step_a:1@default", "step_b:2@default", "step_c:3@default"}
	if diff := cmp.Diff(want, l.runs); diff != "" {
		t.Errorf("runs (-want +got):\n%s", diff)
	}
}

// bareDriver hides every optional interface of the driver it wraps.
type bareDriver struct{ queue.Driver }

func TestDispatchChainErrors(t *testing.T) {
	t.Parallel()

	bare := func() queue.Driver { return bareDriver{queue.NewMemory()} }

	tests := []struct {
		name   string
		driver queue.Driver
		chain  queue.JobChain
		opts   []queue.Option
		want   error
	}{
		{name: "empty", chain: queue.Chain(), want: queue.ErrEmptyChain},
		{name: "nil step", chain: queue.Chain(stepA{}, nil), want: queue.ErrEmptyChain},
		{name: "unknown kind", chain: queue.Chain(stepA{}, unknownJob{}), want: queue.ErrUnknownKind},
		{name: "unknown catch", chain: queue.Chain(stepA{}).Catch(unknownJob{}), want: queue.ErrUnknownKind},
		{name: "unique", chain: abc(), opts: []queue.Option{queue.Unique("k")}, want: queue.ErrChainOption},
		{name: "driver without support", driver: bare(), chain: abc(), want: queue.ErrChainUnsupported},
		{
			name: "catch needs support too", driver: bare(), chain: queue.Chain(stepA{}).Catch(stepFailed{}),
			want: queue.ErrChainUnsupported,
		},
		{
			name: "delay on sync", driver: queue.Sync{}, chain: abc(),
			opts: []queue.Option{queue.Delay(time.Hour)}, want: queue.ErrInlineDelay,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			memory := queue.NewMemory()

			driver := tt.driver
			if driver == nil {
				driver = memory
			}

			l := &chainLog{}
			q := newQueue(t, driver, l.regs()...)

			if err := q.DispatchChain(t.Context(), tt.chain, tt.opts...); !errors.Is(err, tt.want) {
				t.Errorf("DispatchChain() = %v, want %v", err, tt.want)
			}

			if len(l.runs) != 0 || memory.Pending() != 0 {
				t.Errorf("runs %v pending %d, want nothing", l.runs, memory.Pending())
			}
		})
	}
}

// A chain of one job is a plain job: any driver takes it, and any worker reads it.
func TestChainOfOneIsAPlainJob(t *testing.T) {
	t.Parallel()

	d := queue.NewFake()
	l := &chainLog{}
	q := newQueue(t, bareDriver{d}, l.regs()...)

	if err := q.DispatchChain(t.Context(), queue.Chain(stepA{7})); err != nil {
		t.Fatal(err)
	}

	if m := d.Messages(); len(m) != 1 || m[0].Kind != "step_a" || string(m[0].Payload) != `{"N":7}` {
		t.Errorf("Messages() = %+v", m)
	}
}

func TestRegisterRefusesAReservedKind(t *testing.T) {
	t.Parallel()

	q := queue.New(queue.NewMemory(), slog.New(slog.DiscardHandler))

	err := q.Register(queue.HandleKind("vukem.chain:x", func(context.Context, int) error { return nil }))
	if err == nil {
		t.Error("Register(reserved kind) = nil, want an error")
	}
}

func TestDispatchChainTxFollowsTheTransaction(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"database", "memory"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			db := openSQLite(t)

			var driver queue.Driver = queue.NewMemory()
			if name == "database" {
				driver = newDatabaseDriver(t, db, queue.DatabaseOptions{})
			}

			l := &chainLog{}
			q := newQueue(t, driver, l.regs()...)
			rollback := errors.New("rollback")

			err := db.Tx(t.Context(), func(tx *database.Tx) error {
				if err := q.DispatchChainTx(t.Context(), tx, abc()); err != nil {
					return err
				}

				return rollback
			})
			if !errors.Is(err, rollback) {
				t.Fatalf("Tx() = %v", err)
			}

			drain(t, q)

			if len(l.runs) != 0 {
				t.Fatalf("runs after rollback = %v", l.runs)
			}

			err = db.Tx(t.Context(), func(tx *database.Tx) error { return q.DispatchChainTx(t.Context(), tx, abc()) })
			if err != nil {
				t.Fatal(err)
			}

			drain(t, q)

			if len(l.runs) != 3 {
				t.Errorf("runs after commit = %v, want 3", l.runs)
			}
		})
	}
}

// Delay holds back the chain, not every step; propagated values reach every step.
func TestChainDelayAndMeta(t *testing.T) {
	t.Parallel()

	clock := &fakeClock{now: retryStart}
	d := queue.NewFake()
	d.SetClock(clock.Now)

	var tenants []string

	l := &chainLog{}
	regs := l.regs()
	regs[2] = queue.Handle(func(ctx context.Context, j stepC) error {
		tenants = append(tenants, valueIn(ctx, "tenant"))
		return l.add(ctx, j.N)
	})

	q := newQueue(t, d, regs...)
	q.SetClock(clock.Now)

	if err := q.Propagate(valueOf("tenant")); err != nil {
		t.Fatal(err)
	}

	if err := q.DispatchChain(with(t.Context(), "tenant", "acme"), abc(), queue.Delay(time.Hour)); err != nil {
		t.Fatal(err)
	}

	drain(t, q)

	if len(l.runs) != 0 {
		t.Fatalf("runs before the delay = %v", l.runs)
	}

	clock.Advance(time.Hour)
	drain(t, q)

	if len(l.runs) != 3 || len(tenants) != 1 || tenants[0] != "acme" {
		t.Errorf("runs %v tenants %v, want three steps and the tenant in the last", l.runs, tenants)
	}

	if got := queue.Dispatched[stepC](d); len(got) != 1 || got[0].N != 3 {
		t.Errorf("Dispatched[stepC] = %v", got)
	}
}

// A step that lost its tenant runs neither itself, nor the rest, nor the Catch job.
func TestSecurity_A01_QueueChainWithoutItsValuesRunsNothing(t *testing.T) {
	t.Parallel()

	db := openSQLite(t)
	d := newDatabaseDriver(t, db, queue.DatabaseOptions{})
	l := &chainLog{}
	q := newQueue(t, d, l.regs()...)

	if err := q.Propagate(valueOf("tenant")); err != nil {
		t.Fatal(err)
	}

	err := q.DispatchChain(with(t.Context(), "tenant", "acme"), abc().Catch(stepFailed{}))
	if err != nil {
		t.Fatal(err)
	}

	exec(t, db, `UPDATE jobs SET meta = NULL`)
	drain(t, q)

	if n, err := d.Pending(t.Context()); len(l.runs) != 0 || n != 0 || err != nil {
		t.Errorf("runs %v pending %d %v, want nothing", l.runs, n, err)
	}

	if _, err := d.Retry(t.Context()); !errors.Is(err, queue.ErrValuesLost) {
		t.Errorf("Retry() = %v, want ErrValuesLost", err)
	}
}
