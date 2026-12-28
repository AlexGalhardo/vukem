package queue_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/queue"
)

// debounceRig is a queue on a fake clock that records the orders it runs and when.
type debounceRig struct {
	q     *queue.Queue
	db    *database.DB
	clock *fakeClock
	runs  []string
	fail  bool
}

func debounceRigs() []string { return []string{"memory", "database"} }

func newDebounceRig(t *testing.T, name string) *debounceRig {
	t.Helper()

	r := &debounceRig{clock: &fakeClock{now: retryStart}, db: openSQLite(t)}

	var d queue.Driver

	if name == "memory" {
		m := queue.NewMemory()
		m.SetClock(r.clock.Now)
		d = m
	} else {
		d = newDatabaseDriver(t, r.db, queue.DatabaseOptions{Now: r.clock.Now})
	}

	r.q = newQueue(t, d, queue.Handle(func(_ context.Context, j sendInvoice) error {
		r.runs = append(r.runs, fmt.Sprintf("%d@%v", j.OrderID, r.clock.Now().Sub(retryStart)))
		if r.fail {
			return errors.New("no")
		}

		return nil
	}, queue.Retries(2), queue.Backoff(queue.Constant(time.Hour))))
	r.q.SetClock(r.clock.Now)

	return r
}

func (r *debounceRig) advance(t *testing.T, d time.Duration) {
	t.Helper()

	r.clock.Advance(d)
	drain(t, r.q)
}

func (r *debounceRig) wantRuns(t *testing.T, want ...string) {
	t.Helper()

	if diff := cmp.Diff(want, r.runs); diff != "" {
		t.Errorf("runs (-want +got):\n%s", diff)
	}
}

// report debounces order n: 30s of quiet, at most a minute of pushing back.
func report(n int64) (queue.Job, queue.Option) {
	return sendInvoice{OrderID: n}, queue.Debounce("report", 30*time.Second, time.Minute)
}

func TestDebounceRunsTheNewestOnceAfterTheQuiet(t *testing.T) {
	t.Parallel()

	for _, name := range debounceRigs() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newDebounceRig(t, name)
			ids := map[string]bool{}

			for n := range int64(3) {
				j, opt := report(n)

				id, err := r.q.DispatchID(t.Context(), j, opt, queue.Delay(time.Hour)) // Debounce replaces Delay
				if err != nil {
					t.Fatal(err)
				}

				ids[id] = true
				r.advance(t, 10*time.Second)
			}

			r.advance(t, 19*time.Second) // 49s: the last dispatch was at 20s
			r.wantRuns(t)
			r.advance(t, time.Second)
			r.wantRuns(t, "2@50s")

			if len(ids) != 1 {
				t.Errorf("DispatchID returned %v, want the id of the one job", ids)
			}
		})
	}
}

// A constant stream still runs: the maximum wait counts from the first dispatch.
func TestDebounceMaximumWait(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		maxWait time.Duration
		want    time.Duration
	}{
		{name: "explicit", maxWait: time.Minute, want: time.Minute},
		{name: "ten delays by default", want: 5 * time.Minute},
		{name: "never below the delay", maxWait: time.Second, want: 30 * time.Second},
	}

	for _, name := range debounceRigs() {
		for _, tt := range tests {
			t.Run(name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()

				r := newDebounceRig(t, name)

				for n := int64(0); len(r.runs) == 0; n++ {
					if r.clock.Now().Sub(retryStart) > time.Hour {
						t.Fatal("the job never ran")
					}

					err := r.q.Dispatch(t.Context(), sendInvoice{OrderID: n},
						queue.Debounce("report", 30*time.Second, tt.maxWait))
					if err != nil {
						t.Fatal(err)
					}

					r.advance(t, 5*time.Second)
				}

				_, at := cutAt(t, r.runs[0])
				if at != tt.want {
					t.Errorf("first run at %v, want %v", at, tt.want)
				}
			})
		}
	}
}

// cutAt splits a "n@duration" run.
func cutAt(t *testing.T, run string) (string, time.Duration) {
	t.Helper()

	var (
		n  string
		at string
	)

	for i := range run {
		if run[i] == '@' {
			n, at = run[:i], run[i+1:]
		}
	}

	d, err := time.ParseDuration(at)
	if err != nil {
		t.Fatal(err)
	}

	return n, d
}

// A running job is not touched: the next dispatch waits behind it.
func TestDebounceLeavesARunningJobAlone(t *testing.T) {
	t.Parallel()

	for _, name := range debounceRigs() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newDebounceRig(t, name)
			j, opt := report(1)

			if err := r.q.Dispatch(t.Context(), j, opt); err != nil {
				t.Fatal(err)
			}

			r.clock.Advance(30 * time.Second)

			running, err := r.q.Driver().Pop(t.Context(), []string{"default"})
			if err != nil || running == nil {
				t.Fatalf("Pop() = %v, %v", running, err)
			}

			for n := int64(2); n <= 3; n++ {
				j, opt := report(n)
				if err := r.q.Dispatch(t.Context(), j, opt); err != nil {
					t.Fatal(err)
				}
			}

			if err := r.q.Process(t.Context(), running); err != nil {
				t.Fatal(err)
			}

			r.advance(t, 30*time.Second)
			r.wantRuns(t, "1@30s", "3@1m0s")
		})
	}
}

// A job waiting for a retry is superseded by the newer payload, with fresh attempts.
func TestDebounceSupersedesAJobWaitingForRetry(t *testing.T) {
	t.Parallel()

	for _, name := range debounceRigs() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newDebounceRig(t, name)
			r.fail = true
			j, opt := report(1)

			if err := r.q.Dispatch(t.Context(), j, opt); err != nil {
				t.Fatal(err)
			}

			r.advance(t, 30*time.Second) // fails, retries in an hour
			r.fail = false

			j, opt = report(2)
			if err := r.q.Dispatch(t.Context(), j, opt); err != nil {
				t.Fatal(err)
			}

			r.advance(t, 30*time.Second)
			r.advance(t, 2*time.Hour)
			r.wantRuns(t, "1@30s", "2@1m0s")
		})
	}
}

// Dispatches at the same time leave one job.
func TestDebounceConcurrentDispatchesLeaveOneJob(t *testing.T) {
	t.Parallel()

	for _, name := range debounceRigs() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newDebounceRig(t, name)

			var wg sync.WaitGroup

			for n := range int64(20) {
				wg.Go(func() {
					j, opt := report(n)
					if err := r.q.Dispatch(context.Background(), j, opt); err != nil {
						t.Error(err)
					}
				})
			}

			wg.Wait()
			r.advance(t, time.Minute)

			if len(r.runs) != 1 {
				t.Errorf("runs = %v, want one", r.runs)
			}
		})
	}
}

func TestDebounceWithDispatchTx(t *testing.T) {
	t.Parallel()

	for _, name := range debounceRigs() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newDebounceRig(t, name)
			rollback := errors.New("rollback")

			dispatch := func(n int64, end error) {
				t.Helper()

				err := r.db.Tx(t.Context(), func(tx *database.Tx) error {
					j, opt := report(n)
					if err := r.q.DispatchTx(t.Context(), tx, j, opt); err != nil {
						return err
					}

					return end
				})
				if !errors.Is(err, end) {
					t.Fatalf("Tx() = %v, want %v", err, end)
				}
			}

			dispatch(1, nil)
			dispatch(2, rollback) // the waiting job keeps its payload
			r.advance(t, 30*time.Second)
			r.wantRuns(t, "1@30s")
		})
	}
}

func TestDebounceErrors(t *testing.T) {
	t.Parallel()

	noop := queue.Handle(func(context.Context, sendInvoice) error { return nil })
	stepped := queue.Handle(func(context.Context, stepA) error { return nil })

	tests := []struct {
		name   string
		driver queue.Driver
		opts   []queue.Option
		want   error
	}{
		{name: "no delay", opts: []queue.Option{queue.Debounce("k", 0, 0)}, want: queue.ErrDebounceOption},
		{
			name: "with unique", want: queue.ErrDebounceOption,
			opts: []queue.Option{queue.Debounce("k", time.Second, 0), queue.Unique("k")},
		},
		{
			name: "sync cannot wait", driver: queue.Sync{}, want: queue.ErrInlineDelay,
			opts: []queue.Option{queue.Debounce("k", time.Second, 0)},
		},
		{
			name: "driver without support", driver: bareDriver{queue.NewMemory()}, want: queue.ErrDebounceUnsupported,
			opts: []queue.Option{queue.Debounce("k", time.Second, 0)},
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

			q := newQueue(t, driver, noop, stepped)

			if err := q.Dispatch(t.Context(), sendInvoice{}, tt.opts...); !errors.Is(err, tt.want) {
				t.Errorf("Dispatch() = %v, want %v", err, tt.want)
			}

			if memory.Pending() != 0 {
				t.Errorf("Pending() = %d, want 0", memory.Pending())
			}
		})
	}

	q := newQueue(t, queue.NewMemory(), noop, stepped)

	err := q.DispatchChain(t.Context(), queue.Chain(stepA{}, stepA{}), queue.Debounce("k", time.Second, 0))
	if !errors.Is(err, queue.ErrChainOption) {
		t.Errorf("DispatchChain(Debounce) = %v, want ErrChainOption", err)
	}
}

// Each tenant debounces its own jobs.
func TestSecurity_A01_QueueDebounceIsPerTenant(t *testing.T) {
	t.Parallel()

	for _, name := range debounceRigs() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newDebounceRig(t, name)
			if err := r.q.Propagate(scoped("tenant")); err != nil {
				t.Fatal(err)
			}

			for i, tenant := range []string{"acme", "globex", "acme"} {
				j, opt := report(int64(i))
				if err := r.q.Dispatch(with(t.Context(), "tenant", tenant), j, opt); err != nil {
					t.Fatal(err)
				}
			}

			r.advance(t, 30*time.Second)

			if len(r.runs) != 2 {
				t.Errorf("runs = %v, want one for acme and one for globex", r.runs)
			}
		})
	}
}

// A failed debounced job retried while a newer one waits is replaced by it.
func TestDebounceRetryYieldsToANewerJob(t *testing.T) {
	t.Parallel()

	d := newDatabaseDriver(t, openSQLite(t), queue.DatabaseOptions{})
	q := newQueue(t, d, queue.Handle(func(context.Context, sendInvoice) error {
		return errors.New("no")
	}, queue.Retries(0)))

	opt := queue.Debounce("report", time.Millisecond, 0)

	dispatch(t, q, sendInvoice{OrderID: 1}, opt)
	time.Sleep(5 * time.Millisecond)
	drain(t, q)
	dispatch(t, q, sendInvoice{OrderID: 2}, queue.Debounce("report", time.Hour, 0))

	n, err := d.Retry(t.Context())
	if n != 0 || err != nil {
		t.Errorf("Retry() = %d, %v, want the old job dropped", n, err)
	}

	if n, err := d.Pending(t.Context()); n != 1 || err != nil {
		t.Errorf("Pending() = %d, %v, want the newer job only", n, err)
	}
}

// Replacing a waiting debounced job with one that carries no propagated values
// clears the stored metadata so the newer payload never inherits a stale identity.
func TestSecurity_A01_QueueDebounceClearsStaleMeta(t *testing.T) {
	t.Parallel()

	for _, name := range debounceRigs() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clock := &fakeClock{now: retryStart}
			db := openSQLite(t)

			var driver queue.Driver
			if name == "memory" {
				m := queue.NewMemory()
				m.SetClock(clock.Now)
				driver = m
			} else {
				driver = newDatabaseDriver(t, db, queue.DatabaseOptions{Now: clock.Now})
			}

			var seen []string

			q := newQueue(t, driver, queue.Handle(func(ctx context.Context, j sendInvoice) error {
				seen = append(seen, fmt.Sprintf("%d:%s", j.OrderID, valueIn(ctx, "actor")))
				return nil
			}))
			q.SetClock(clock.Now)

			if err := q.Propagate(valueOf("actor")); err != nil {
				t.Fatal(err)
			}

			opt := queue.Debounce("report", 30*time.Second, time.Minute)

			// First dispatch carries an unscoped identity; second carries none.
			if err := q.Dispatch(with(t.Context(), "actor", "alice"), sendInvoice{OrderID: 1}, opt); err != nil {
				t.Fatal(err)
			}

			if err := q.Dispatch(t.Context(), sendInvoice{OrderID: 2}, opt); err != nil {
				t.Fatal(err)
			}

			clock.Advance(30 * time.Second)
			drain(t, q)

			if diff := cmp.Diff([]string{"2:"}, seen); diff != "" {
				t.Errorf("runs saw (-want +got):\n%s", diff)
			}

			// Same check when the replacement happens inside DispatchTx.
			seen = nil

			if err := q.Dispatch(with(t.Context(), "actor", "bob"), sendInvoice{OrderID: 3}, opt); err != nil {
				t.Fatal(err)
			}

			err := db.Tx(t.Context(), func(tx *database.Tx) error {
				return q.DispatchTx(t.Context(), tx, sendInvoice{OrderID: 4}, opt)
			})
			if err != nil {
				t.Fatal(err)
			}

			clock.Advance(30 * time.Second)
			drain(t, q)

			if diff := cmp.Diff([]string{"4:"}, seen); diff != "" {
				t.Errorf("DispatchTx runs saw (-want +got):\n%s", diff)
			}
		})
	}
}

// Debouncing without propagated values keeps working on an unmigrated jobs
// table that has no meta column, while a dispatch with values still fails closed.
func TestDebounceWithoutMetaColumn(t *testing.T) {
	t.Parallel()

	clock := &fakeClock{now: retryStart}
	db := openSQLite(t)
	d := newDatabaseDriver(t, db, queue.DatabaseOptions{Now: clock.Now})
	exec(t, db, `ALTER TABLE jobs DROP COLUMN meta`)

	var seen []int64

	q := newQueue(t, d, queue.Handle(func(_ context.Context, j sendInvoice) error {
		seen = append(seen, j.OrderID)
		return nil
	}))
	q.SetClock(clock.Now)

	if err := q.Propagate(valueOf("actor")); err != nil {
		t.Fatal(err)
	}

	opt := queue.Debounce("report", 30*time.Second, time.Minute)

	if err := q.Dispatch(t.Context(), sendInvoice{OrderID: 1}, opt); err != nil {
		t.Fatal(err)
	}

	if err := db.Tx(t.Context(), func(tx *database.Tx) error {
		return q.DispatchTx(t.Context(), tx, sendInvoice{OrderID: 2}, opt)
	}); err != nil {
		t.Fatal(err)
	}

	err := q.Dispatch(with(t.Context(), "actor", "alice"), sendInvoice{OrderID: 3}, opt)
	if !errors.Is(err, queue.ErrNoMetaColumn) {
		t.Errorf("Dispatch with meta = %v, want ErrNoMetaColumn", err)
	}

	clock.Advance(30 * time.Second)
	drain(t, q)

	if diff := cmp.Diff([]int64{2}, seen); diff != "" {
		t.Errorf("runs saw (-want +got):\n%s", diff)
	}
}
