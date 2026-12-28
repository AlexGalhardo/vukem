package queue_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/queue"
)

// hintOf is a best-effort value, as a trace context is.
func hintOf(key string) queue.Propagator {
	p := valueOf(key)
	p.Optional = true

	return p
}

// idsOf records the id of the job a handler runs.
func idsOf(ctx context.Context, ids *[]string) {
	if m, ok := queue.MessageFrom(ctx); ok {
		*ids = append(*ids, m.ID)
	}
}

// metaDatabase returns a database driver with the current tables.
func metaDatabase(t *testing.T) queue.Driver {
	t.Helper()
	return newDatabaseDriver(t, openSQLite(t), queue.DatabaseOptions{})
}

// oldDatabase returns a database driver on tables without the meta column.
func oldDatabase(t *testing.T) (*database.DB, *queue.Database) {
	t.Helper()

	db := openSQLite(t)
	oldSchema(t, db, "jobs", "failed_jobs")

	d, err := queue.NewDatabase(db, queue.DatabaseOptions{}) // no CreateTables: the app owns the schema
	if err != nil {
		t.Fatal(err)
	}

	return db, d
}

func TestOptionalValuesReachTheJobWithoutMarkingIt(t *testing.T) {
	t.Parallel()

	drivers := map[string]func(t *testing.T) queue.Driver{
		"sync":     func(*testing.T) queue.Driver { return queue.Sync{} },
		"memory":   func(*testing.T) queue.Driver { return queue.NewMemory() },
		"database": metaDatabase,
	}

	for name, driver := range drivers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var seen, ids []string

			q := newQueue(t, driver(t), queue.Handle(func(ctx context.Context, _ sendInvoice) error {
				seen = append(seen, valueIn(ctx, "trace"))
				idsOf(ctx, &ids)

				return nil
			}))
			if err := q.Propagate(hintOf("trace")); err != nil {
				t.Fatal(err)
			}

			if err := q.Dispatch(with(t.Context(), "trace", "t-1"), sendInvoice{}); err != nil {
				t.Fatal(err)
			}

			drain(t, q)

			if diff := cmp.Diff([]string{"t-1"}, seen); diff != "" {
				t.Errorf("handler saw (-want +got):\n%s", diff)
			}

			// The mark makes the values mandatory: a hint never adds it.
			if len(ids) != 1 || strings.HasSuffix(ids[0], "+v") {
				t.Errorf("job ids = %q, want one unmarked", ids)
			}
		})
	}
}

// A hint never changes what an app without the migration can do.
func TestOptionalValuesAreDroppedWithoutTheMetaColumn(t *testing.T) {
	t.Parallel()

	db, d := oldDatabase(t)
	runs := 0

	var seen []string

	q := newQueue(t, d, queue.Handle(func(ctx context.Context, _ sendInvoice) error {
		runs++
		seen = append(seen, valueIn(ctx, "trace"))

		if runs < 2 {
			return errors.New("no")
		}

		return nil
	}, queue.Retries(0)))
	if err := q.Propagate(hintOf("trace")); err != nil {
		t.Fatal(err)
	}

	ctx := with(t.Context(), "trace", "t-1")

	if err := q.Dispatch(ctx, sendInvoice{}); err != nil {
		t.Fatalf("Dispatch() = %v", err)
	}

	err := db.Tx(ctx, func(tx *database.Tx) error {
		return q.DispatchTx(ctx, tx, sendInvoice{}, queue.OnQueue("other"))
	})
	if err != nil {
		t.Fatalf("DispatchTx() = %v", err)
	}

	if err := q.Dispatch(ctx, sendInvoice{}, queue.Unique("k"), queue.OnQueue("other")); err != nil {
		t.Fatalf("Dispatch(Unique) = %v", err)
	}

	for range 2 {
		if err := q.Dispatch(
			ctx, sendInvoice{}, queue.OnQueue("debounced"), queue.Debounce("d", time.Nanosecond, time.Second),
		); err != nil {
			t.Fatalf("Dispatch(Debounce) = %v", err)
		}
	}

	drain(t, q)

	// The first job failed: it must stay retryable.
	if n, err := d.Retry(t.Context()); n != 1 || err != nil {
		t.Fatalf("Retry() = %d, %v, want 1", n, err)
	}

	drain(t, q)

	if diff := cmp.Diff([]string{"", ""}, seen); diff != "" {
		t.Errorf("handler saw (-want +got):\n%s", diff)
	}
}

// Required values keep failing closed when a hint travels next to them.
func TestSecurity_A01_OptionalValuesDoNotRelaxRequiredOnes(t *testing.T) {
	t.Parallel()

	_, d := oldDatabase(t)
	q := newQueue(t, d, queue.Handle(func(context.Context, sendInvoice) error { return nil }))
	if err := q.Propagate(valueOf("tenant"), hintOf("trace")); err != nil {
		t.Fatal(err)
	}

	ctx := with(with(t.Context(), "tenant", "acme"), "trace", "t-1")

	for name, opts := range map[string][]queue.Option{"plain": nil, "unique": {queue.Unique("k")}} {
		if err := q.Dispatch(ctx, sendInvoice{}, opts...); !errors.Is(err, queue.ErrNoMetaColumn) {
			t.Errorf("Dispatch(%s) = %v, want ErrNoMetaColumn", name, err)
		}
	}

	if n, err := d.Pending(t.Context()); n != 0 || err != nil {
		t.Errorf("Pending() = %d, %v, want 0", n, err)
	}
}

// A hint that does not fit is left out instead of failing the dispatch.
func TestOptionalValuesOverTheLimitAreLeftOut(t *testing.T) {
	t.Parallel()

	var seen []string

	q := newQueue(t, queue.NewMemory(), queue.Handle(func(ctx context.Context, _ sendInvoice) error {
		seen = append(seen, valueIn(ctx, "tenant")+"/"+valueIn(ctx, "big")+valueIn(ctx, "small"))
		return nil
	}))
	if err := q.Propagate(hintOf("big"), valueOf("tenant"), hintOf("small")); err != nil {
		t.Fatal(err)
	}

	ctx := with(with(with(t.Context(), "tenant", "acme"), "big", strings.Repeat("x", queue.MaxMetaBytes)), "small", "s")
	if err := q.Dispatch(ctx, sendInvoice{}); err != nil {
		t.Fatal(err)
	}

	drain(t, q)

	if diff := cmp.Diff([]string{"acme/s"}, seen); diff != "" {
		t.Errorf("handler saw (-want +got):\n%s", diff)
	}
}

func TestPropagateRefusesAnOptionalScopeAndTheReservedPrefix(t *testing.T) {
	t.Parallel()

	q := queue.New(queue.NewMemory(), nil)

	scoped := hintOf("trace")
	scoped.Scope = true

	if err := q.Propagate(scoped); err == nil {
		t.Error("Propagate(Optional and Scope) = nil, want an error")
	}

	if err := q.Propagate(valueOf("~trace")); err == nil {
		t.Error(`Propagate("~trace") = nil, want an error`)
	}
}

func TestOptionalValuesFollowChains(t *testing.T) {
	t.Parallel()

	var seen, ids []string

	q := newQueue(t, newDatabaseDriver(t, openSQLite(t), queue.DatabaseOptions{}),
		queue.Handle(func(ctx context.Context, _ sendInvoice) error {
			seen = append(seen, valueIn(ctx, "trace"))
			idsOf(ctx, &ids)

			return nil
		}))
	if err := q.Propagate(hintOf("trace")); err != nil {
		t.Fatal(err)
	}

	err := q.DispatchChain(with(t.Context(), "trace", "t-1"), queue.Chain(sendInvoice{}, sendInvoice{OrderID: 2}))
	if err != nil {
		t.Fatal(err)
	}

	drain(t, q)

	if diff := cmp.Diff([]string{"t-1", "t-1"}, seen); diff != "" {
		t.Errorf("handlers saw (-want +got):\n%s", diff)
	}

	for _, id := range ids {
		if strings.HasSuffix(id, "+v") {
			t.Errorf("step id = %q, want unmarked", id)
		}
	}
}

// valueObserver records the hint and the required value in the context of each report.
type valueObserver struct {
	mu   sync.Mutex
	seen []string
}

func (o *valueObserver) ObserveJob(ctx context.Context, e queue.JobEvent) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.seen = append(o.seen, string(e.Status)+" "+valueIn(ctx, "trace")+"/"+valueIn(ctx, "tenant"))
}

// A tracer needs the hint of the job when it reports an attempt.
func TestObserversSeeTheOptionalValuesOfAnAttempt(t *testing.T) {
	t.Parallel()

	q := newQueue(t, queue.NewMemory(),
		queue.Handle(func(context.Context, sendInvoice) error { return nil }),
		queue.HandleKind("broken", func(context.Context, sendInvoice) error { return errors.New("no") },
			queue.Retries(0)))
	if err := q.Propagate(valueOf("tenant"), hintOf("trace")); err != nil {
		t.Fatal(err)
	}

	obs := &valueObserver{}
	q.SetObserver(obs)

	ctx := with(with(t.Context(), "tenant", "acme"), "trace", "t-1")
	if err := q.Dispatch(ctx, sendInvoice{}); err != nil {
		t.Fatal(err)
	}

	if err := q.DispatchKind(ctx, "broken", sendInvoice{}); err != nil {
		t.Fatal(err)
	}

	if err := q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true, Concurrency: 1}); err != nil {
		t.Fatal(err)
	}

	want := []string{"dispatched t-1/acme", "dispatched t-1/acme", "processed t-1/", "failed t-1/"}
	if diff := cmp.Diff(want, obs.seen); diff != "" {
		t.Errorf("observer saw (-want +got):\n%s", diff)
	}
}

// A panic while restoring a hint for an observer must not stop the worker.
func TestObserverContextSurvivesAPanickingInject(t *testing.T) {
	t.Parallel()

	d := queue.NewMemory()
	q := newQueue(t, d, queue.Handle(func(context.Context, sendInvoice) error { return nil }, queue.Retries(0)))
	p := hintOf("trace")
	p.Inject = func(context.Context, string) context.Context { panic("bad inject") }

	if err := q.Propagate(p); err != nil {
		t.Fatal(err)
	}

	q.SetObserver(&valueObserver{})

	if err := q.Dispatch(with(t.Context(), "trace", "t-1"), sendInvoice{}); err != nil {
		t.Fatal(err)
	}

	drain(t, q)

	if failed := d.Failed(); len(failed) != 1 || !strings.Contains(failed[0].LastError, "bad inject") {
		t.Errorf("Failed() = %+v, want the panic of the attempt", failed)
	}
}
