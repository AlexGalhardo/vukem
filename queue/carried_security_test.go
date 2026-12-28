package queue_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/queue"
)

// identityQueue records the "tenant/user" each run of sendInvoice saw.
func identityQueue(t *testing.T, d queue.Driver, seen *[]string, run func(n int) error) *queue.Queue {
	t.Helper()

	q := newQueue(t, d, queue.Handle(func(ctx context.Context, _ sendInvoice) error {
		*seen = append(*seen, valueIn(ctx, "tenant")+"/"+valueIn(ctx, "user"))

		if run == nil {
			return nil
		}

		return run(len(*seen))
	}, queue.Retries(0)))
	if err := q.Propagate(scoped("tenant"), valueOf("user")); err != nil {
		t.Fatal(err)
	}

	return q
}

func identityCtx(ctx context.Context, tenant, user string) context.Context {
	return with(with(ctx, "tenant", tenant), "user", user)
}

// A job dispatched with carried values takes nothing from the dispatching context, on every driver.
func TestSecurity_A01_CarriedDispatchIgnoresTheCallerContext(t *testing.T) {
	t.Parallel()

	drivers := map[string]func(t *testing.T, db *database.DB) queue.Driver{
		"sync":   func(*testing.T, *database.DB) queue.Driver { return queue.Sync{} },
		"memory": func(*testing.T, *database.DB) queue.Driver { return queue.NewMemory() },
		"database": func(t *testing.T, db *database.DB) queue.Driver {
			t.Helper()

			return newDatabaseDriver(t, db, queue.DatabaseOptions{})
		},
	}

	for name, driver := range drivers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var seen []string

			var leaked []any

			db := openSQLite(t)
			q := newQueue(t, driver(t, db), queue.Handle(func(ctx context.Context, _ sendInvoice) error {
				seen = append(seen, valueIn(ctx, "tenant")+"/"+valueIn(ctx, "user"))
				// A value the app never registered: an inline job must not find it either.
				leaked = append(leaked, ctx.Value(ctxKey("session")))

				return nil
			}))
			if err := q.Propagate(scoped("tenant"), valueOf("user")); err != nil {
				t.Fatal(err)
			}

			carried, err := q.Carry(identityCtx(t.Context(), "a", "ana"))
			if err != nil {
				t.Fatal(err)
			}

			stored, err := carried.Encode()
			if err != nil {
				t.Fatal(err)
			}

			restored, err := queue.DecodeCarried(stored)
			if err != nil {
				t.Fatal(err)
			}

			// Another tenant, or nobody, dispatches the later job.
			other := with(identityCtx(t.Context(), "b", "bob"), "session", "bob's")
			for _, ctx := range []context.Context{other, t.Context()} {
				if err := q.DispatchKindCarriedTx(ctx, db, restored, "send_invoice", sendInvoice{}); err != nil {
					t.Fatal(err)
				}
			}

			drain(t, q)

			if diff := cmp.Diff([]string{"a/ana", "a/ana"}, seen); diff != "" {
				t.Errorf("jobs saw (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff([]any{nil, nil}, leaked); diff != "" {
				t.Errorf("unregistered values of the caller (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSecurity_A08_CarriedValuesFailClosed(t *testing.T) {
	t.Parallel()

	db := openSQLite(t)
	d := newDatabaseDriver(t, db, queue.DatabaseOptions{})

	var seen []string

	q := identityQueue(t, d, &seen, nil)

	carried, err := q.Carry(identityCtx(t.Context(), "a", "ana"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := (queue.Carried{}).Encode(); !errors.Is(err, queue.ErrValuesLost) {
		t.Errorf("Encode(zero) = %v, want ErrValuesLost", err)
	}

	for _, stored := range []string{"", "{", "null", `{"v":2}`, `{"v":1,"scope":"abc"}`} {
		if _, err := queue.DecodeCarried(stored); !errors.Is(err, queue.ErrValuesLost) {
			t.Errorf("DecodeCarried(%q) = %v, want ErrValuesLost", stored, err)
		}
	}

	// A process without the tenant propagator, or where it no longer scopes, cannot restore the scope.
	noTenant := newQueue(t, d, queue.Handle(func(context.Context, sendInvoice) error { return nil }))
	unscoped := newQueue(t, d, queue.Handle(func(context.Context, sendInvoice) error { return nil }))

	if err := unscoped.Propagate(valueOf("tenant")); err != nil {
		t.Fatal(err)
	}

	for name, tt := range map[string]struct {
		q *queue.Queue
		c queue.Carried
	}{
		"zero value":         {q, queue.Carried{}},
		"propagator removed": {noTenant, carried},
		"no longer scopes":   {unscoped, carried},
	} {
		err := tt.q.DispatchKindCarriedTx(t.Context(), db, tt.c, "send_invoice", sendInvoice{})
		if !errors.Is(err, queue.ErrValuesLost) {
			t.Errorf("%s: DispatchKindCarriedTx() = %v, want ErrValuesLost", name, err)
		}
	}

	if n, err := d.Pending(t.Context()); n != 0 || err != nil {
		t.Errorf("Pending() = %d, %v, want nothing stored", n, err)
	}
}

// The steps of a chain, and a step re-queued by queue:retry, keep the values of the chain's dispatch.
func TestSecurity_A01_ChainStepsKeepTheDispatchValues(t *testing.T) {
	t.Parallel()

	d := newDatabaseDriver(t, openSQLite(t), queue.DatabaseOptions{})

	var seen []string

	q := identityQueue(t, d, &seen, func(n int) error {
		if n == 2 {
			return errors.New("boom")
		}

		return nil
	})

	chain := queue.Chain(sendInvoice{}, sendInvoice{}, sendInvoice{}).Catch(sendInvoice{})
	if err := q.DispatchChain(identityCtx(t.Context(), "a", "ana"), chain); err != nil {
		t.Fatal(err)
	}

	// The worker and the operator running queue:retry belong to another tenant.
	other := identityCtx(t.Context(), "b", "bob")
	if err := q.Work(other, queue.WorkOptions{StopWhenEmpty: true}); err != nil {
		t.Fatal(err)
	}

	if n, err := d.Retry(other); n != 1 || err != nil {
		t.Fatalf("Retry() = %d, %v", n, err)
	}

	if err := q.Work(other, queue.WorkOptions{StopWhenEmpty: true}); err != nil {
		t.Fatal(err)
	}

	// First step, failed second step, Catch, second step again, third step.
	if diff := cmp.Diff([]string{"a/ana", "a/ana", "a/ana", "a/ana", "a/ana"}, seen); diff != "" {
		t.Errorf("jobs saw (-want +got):\n%s", diff)
	}
}

// A batch callback queued by a cancel takes the values of the batch dispatch, not those of the canceller.
func TestSecurity_A01_BatchCancelCallbackKeepsTheDispatchValues(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"memory", "database"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			d, clk := batchDrivers(t)[name](t)

			var seen []string

			q := identityQueue(t, d, &seen, nil)
			q.SetClock(clk.Now)

			id, err := q.DispatchBatch(identityCtx(t.Context(), "a", "ana"), queue.Batch{
				Jobs:    []queue.Job{sendInvoice{}},
				Finally: sendInvoice{},
			}, queue.Delay(time.Hour))
			if err != nil {
				t.Fatal(err)
			}

			if err := q.CancelBatch(identityCtx(t.Context(), "a", "carl"), id); err != nil {
				t.Fatal(err)
			}

			drain(t, q)

			if diff := cmp.Diff([]string{"a/ana"}, seen); diff != "" {
				t.Errorf("Finally saw (-want +got):\n%s", diff)
			}
		})
	}
}

// A debounced job runs the newest payload with the values of that same dispatch, one job per tenant.
func TestSecurity_A01_DebouncedJobKeepsItsDispatchValues(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"memory", "database"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			d, clk := batchDrivers(t)[name](t)

			var seen []string

			q := identityQueue(t, d, &seen, nil)
			q.SetClock(clk.Now)

			for _, ctx := range []context.Context{
				identityCtx(t.Context(), "a", "ana"),
				identityCtx(t.Context(), "b", "bob"),
				identityCtx(t.Context(), "a", "amy"),
			} {
				if err := q.Dispatch(ctx, sendInvoice{}, queue.Debounce("k", time.Minute, 0)); err != nil {
					t.Fatal(err)
				}
			}

			clk.Advance(time.Hour)
			drain(t, q)

			want := map[string]int{"a/amy": 1, "b/bob": 1}
			got := map[string]int{}

			for _, s := range seen {
				got[s]++
			}

			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("jobs saw (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSecurity_A01_PruneBatchesRefusesAScopedCaller(t *testing.T) {
	t.Parallel()

	d, clk := batchDrivers(t)["memory"](t)

	var seen []string

	q := identityQueue(t, d, &seen, nil)
	q.SetClock(clk.Now)

	id, err := q.DispatchBatch(identityCtx(t.Context(), "a", "ana"), queue.Batch{Jobs: []queue.Job{sendInvoice{}}})
	if err != nil {
		t.Fatal(err)
	}

	drain(t, q)
	clk.Advance(time.Hour)

	if _, err := q.PruneBatches(
		identityCtx(t.Context(), "b", "bob"), clk.Now(),
	); !errors.Is(err, queue.ErrScopedPrune) {
		t.Fatalf("PruneBatches(tenant b) = %v, want ErrScopedPrune", err)
	}

	if _, err := q.BatchStatus(identityCtx(t.Context(), "a", "ana"), id); err != nil {
		t.Fatalf("batch of tenant a after the refused prune = %v", err)
	}

	if n, err := q.PruneBatches(t.Context(), clk.Now()); n != 1 || err != nil {
		t.Errorf("PruneBatches(no scope) = %d, %v, want 1", n, err)
	}
}
