package queue_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/queue"
)

type ctxKey string

// valueOf carries ctx value key under the same name.
func valueOf(key string) queue.Propagator {
	return queue.Propagator{
		Key: key,
		Extract: func(ctx context.Context) (string, bool) {
			v, ok := ctx.Value(ctxKey(key)).(string)
			return v, ok
		},
		Inject: func(ctx context.Context, v string) context.Context {
			return context.WithValue(ctx, ctxKey(key), v)
		},
	}
}

func with(ctx context.Context, key, value string) context.Context {
	return context.WithValue(ctx, ctxKey(key), value)
}

func valueIn(ctx context.Context, key string) string {
	v, _ := ctx.Value(ctxKey(key)).(string)
	return v
}

func TestPropagatedValuesReachTheJobOnEveryDriver(t *testing.T) {
	t.Parallel()

	drivers := map[string]func(t *testing.T) queue.Driver{
		"sync":   func(*testing.T) queue.Driver { return queue.Sync{} },
		"memory": func(*testing.T) queue.Driver { return queue.NewMemory() },
		"database": func(t *testing.T) queue.Driver {
			t.Helper()

			return newDatabaseDriver(t, openSQLite(t), queue.DatabaseOptions{})
		},
	}

	for name, driver := range drivers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var seen []string

			q := newQueue(t, driver(t), queue.Handle(func(ctx context.Context, _ sendInvoice) error {
				seen = append(seen, valueIn(ctx, "tenant")+"/"+valueIn(ctx, "request"))
				return nil
			}))
			if err := q.Propagate(valueOf("tenant"), valueOf("request")); err != nil {
				t.Fatal(err)
			}

			ctx := with(with(t.Context(), "tenant", "acme"), "request", "r-1")
			if err := q.Dispatch(ctx, sendInvoice{}); err != nil {
				t.Fatal(err)
			}

			if err := q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
				t.Fatal(err)
			}

			if diff := cmp.Diff([]string{"acme/r-1"}, seen); diff != "" {
				t.Errorf("handler saw (-want +got):\n%s", diff)
			}
		})
	}
}

// The values survive a retry, the failed jobs and queue:retry.
func TestPropagatedValuesSurviveRetryAndFailedJobs(t *testing.T) {
	t.Parallel()

	var seen []string

	d := newDatabaseDriver(t, openSQLite(t), queue.DatabaseOptions{})
	q := newQueue(t, d, queue.Handle(func(ctx context.Context, _ sendInvoice) error {
		seen = append(seen, valueIn(ctx, "tenant"))
		return errors.New("no")
	}, queue.Retries(1), queue.Backoff(queue.Constant(0))))

	if err := q.Propagate(valueOf("tenant")); err != nil {
		t.Fatal(err)
	}

	if err := q.Dispatch(with(t.Context(), "tenant", "acme"), sendInvoice{}); err != nil {
		t.Fatal(err)
	}

	work := func() {
		t.Helper()

		if err := q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
			t.Fatal(err)
		}
	}

	work()

	failed, err := d.Failed(t.Context())
	if err != nil || len(failed) != 1 || failed[0].Meta["tenant"] != "acme" {
		t.Fatalf("Failed() = %+v, %v, want the job with its tenant", failed, err)
	}

	if n, err := d.Retry(t.Context()); n != 1 || err != nil {
		t.Fatalf("Retry() = %d, %v", n, err)
	}

	work()

	if diff := cmp.Diff([]string{"acme", "acme", "acme", "acme"}, seen); diff != "" {
		t.Errorf("handler saw (-want +got):\n%s", diff)
	}
}

// A value dispatched inside a job travels on to the next one, and DispatchTx carries it too.
func TestPropagatedValuesTravelFromJobToJob(t *testing.T) {
	t.Parallel()

	db := openSQLite(t)
	d := newDatabaseDriver(t, db, queue.DatabaseOptions{})

	var (
		q    *queue.Queue
		seen []string
	)

	q = newQueue(t, d, queue.Handle(func(ctx context.Context, j sendInvoice) error {
		seen = append(seen, valueIn(ctx, "tenant"))
		if j.OrderID == 0 {
			return nil
		}

		return q.Dispatch(ctx, sendInvoice{OrderID: j.OrderID - 1})
	}))
	if err := q.Propagate(valueOf("tenant")); err != nil {
		t.Fatal(err)
	}

	ctx := with(t.Context(), "tenant", "acme")

	err := db.Tx(ctx, func(tx *database.Tx) error { return q.DispatchTx(ctx, tx, sendInvoice{OrderID: 2}) })
	if err != nil {
		t.Fatal(err)
	}

	if err := q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff([]string{"acme", "acme", "acme"}, seen); diff != "" {
		t.Errorf("handlers saw (-want +got):\n%s", diff)
	}
}

// Only the registered values are stored: a secret sitting in the same context never reaches the tables.
func TestSecurity_A09_QueuePropagationIsAllowlisted(t *testing.T) {
	t.Parallel()

	const secret = "s3cr3t-session-token"

	db := openSQLite(t)
	d := newDatabaseDriver(t, db, queue.DatabaseOptions{})
	q := newQueue(t, d, queue.Handle(func(context.Context, sendInvoice) error { return errors.New("no") },
		queue.Retries(0)))
	ctx := with(with(t.Context(), "tenant", "acme"), "token", secret)

	stored := func(t *testing.T, table string) string {
		t.Helper()

		var id, payload string

		var meta any

		err := db.QueryRowContext(t.Context(), "SELECT id, payload, meta FROM "+table).Scan(&id, &payload, &meta)
		if err != nil {
			t.Fatal(err)
		}

		return fmt.Sprintf("%s %s %v", id, payload, meta)
	}

	// Nothing travels by default.
	if err := q.Dispatch(ctx, sendInvoice{}); err != nil {
		t.Fatal(err)
	}

	if row := stored(t, "jobs"); !strings.HasSuffix(row, " <nil>") || strings.Contains(row, "acme") {
		t.Errorf("row without propagators = %q, want a NULL meta", row)
	}

	if err := q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
		t.Fatal(err)
	}

	if _, err := d.Forget(t.Context()); err != nil {
		t.Fatal(err)
	}

	if err := q.Propagate(valueOf("tenant")); err != nil {
		t.Fatal(err)
	}

	if err := q.Dispatch(ctx, sendInvoice{}); err != nil {
		t.Fatal(err)
	}

	for _, table := range []string{"jobs", "failed_jobs"} {
		row := stored(t, table)
		if !strings.Contains(row, `{"tenant":"acme"}`) || strings.Contains(row, secret) {
			t.Errorf("%s row = %q, want only the tenant", table, row)
		}

		if err := q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPropagateRefusesBadRegistrationsAndLargeValues(t *testing.T) {
	t.Parallel()

	d := queue.NewMemory()
	q := newQueue(t, d, queue.Handle(func(context.Context, sendInvoice) error { return nil }))

	if err := q.Propagate(queue.Propagator{Key: "half", Extract: valueOf("half").Extract}); err == nil {
		t.Error("Propagate(no Inject) = nil, want an error")
	}

	if err := q.Propagate(valueOf("tenant")); err != nil {
		t.Fatal(err)
	}

	if err := q.Propagate(valueOf("tenant")); !errors.Is(err, queue.ErrDuplicatePropagator) {
		t.Errorf("Propagate(twice) = %v, want ErrDuplicatePropagator", err)
	}

	big := strings.Repeat("x", queue.MaxMetaBytes)

	err := q.Dispatch(with(t.Context(), "tenant", big), sendInvoice{})
	if !errors.Is(err, queue.ErrMetaTooLarge) || d.Pending() != 0 {
		t.Errorf("Dispatch() = %v, pending %d, want ErrMetaTooLarge and nothing stored", err, d.Pending())
	}
}

// A panic in Inject fails the attempt, not the worker.
func TestPropagatorPanicIsRecovered(t *testing.T) {
	t.Parallel()

	d := queue.NewMemory()
	q := newQueue(t, d, queue.Handle(func(context.Context, sendInvoice) error { return nil }, queue.Retries(0)))
	p := valueOf("tenant")
	p.Inject = func(context.Context, string) context.Context { panic("bad inject") }

	if err := q.Propagate(p); err != nil {
		t.Fatal(err)
	}

	if err := q.Dispatch(with(t.Context(), "tenant", "acme"), sendInvoice{}); err != nil {
		t.Fatal(err)
	}

	if err := q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
		t.Fatal(err)
	}

	if failed := d.Failed(); len(failed) != 1 || !strings.Contains(failed[0].LastError, "bad inject") {
		t.Errorf("Failed() = %+v, want the panic", failed)
	}
}

// oldSchema creates the tables of a release without the meta column.
func oldSchema(t *testing.T, db *database.DB, tables ...string) {
	t.Helper()

	for _, table := range tables {
		extra := "reserved_at BIGINT NOT NULL DEFAULT 0, seq BIGINT NOT NULL DEFAULT 0"
		if strings.HasPrefix(table, "failed") {
			extra = "failed_at BIGINT NOT NULL"
		}

		_, err := db.ExecContext(t.Context(), "CREATE TABLE "+table+` (id TEXT PRIMARY KEY, queue TEXT NOT NULL,
			kind TEXT NOT NULL, payload TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0,
			max_retries INTEGER NOT NULL DEFAULT 0, timeout_ms BIGINT NOT NULL DEFAULT 0,
			available_at BIGINT NOT NULL, created_at BIGINT NOT NULL, last_error TEXT NOT NULL DEFAULT '', `+extra+")")
		if err != nil {
			t.Fatal(err)
		}
	}
}

// An app that did not run the migration keeps working; only a job that has values to carry is refused.
func TestDatabaseWithoutMetaColumn(t *testing.T) {
	t.Parallel()

	db := openSQLite(t)
	oldSchema(t, db, "jobs", "failed_jobs")

	d, err := queue.NewDatabase(db, queue.DatabaseOptions{}) // no CreateTables: the app owns the schema
	if err != nil {
		t.Fatal(err)
	}

	runs := 0
	q := newQueue(t, d, queue.Handle(func(context.Context, sendInvoice) error {
		runs++
		if runs < 3 {
			return errors.New("no")
		}

		return nil
	}, queue.Retries(1), queue.Backoff(queue.Constant(0))))

	if err := q.Propagate(valueOf("tenant")); err != nil {
		t.Fatal(err)
	}

	work := func() {
		t.Helper()

		if err := q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
			t.Fatal(err)
		}
	}

	if err := q.Dispatch(t.Context(), sendInvoice{}); err != nil {
		t.Fatalf("Dispatch() without values = %v", err)
	}

	work()

	if n, err := d.Retry(t.Context()); n != 1 || err != nil {
		t.Fatalf("Retry() = %d, %v", n, err)
	}

	work()

	if runs != 3 {
		t.Errorf("runs = %d, want 3", runs)
	}

	err = q.Dispatch(with(t.Context(), "tenant", "acme"), sendInvoice{})
	if !errors.Is(err, queue.ErrNoMetaColumn) {
		t.Errorf("Dispatch() with a value = %v, want ErrNoMetaColumn", err)
	}

	if n, err := d.Pending(t.Context()); n != 0 || err != nil {
		t.Errorf("Pending() = %d, %v, want 0", n, err)
	}
}

// A worker of the previous release names its columns: it works on the upgraded table and leaves meta alone.
func TestOldStatementsStillFitTheUpgradedTable(t *testing.T) {
	t.Parallel()

	db := openSQLite(t)
	oldSchema(t, db, "jobs", "failed_jobs")

	d := newDatabaseDriver(t, db, queue.DatabaseOptions{}) // upgrades

	_, err := db.ExecContext(t.Context(), `INSERT INTO jobs (id, queue, kind, payload, attempts, max_retries,
		timeout_ms, available_at, created_at, last_error, seq) VALUES ('old', 'default', 'send_invoice', '{}', 0, 0,
		1000, 0, 0, '', 0)`)
	if err != nil {
		t.Fatal(err)
	}

	m, err := d.Pop(t.Context(), []string{"default"})
	if err != nil || m == nil || m.ID != "old" || m.Meta != nil {
		t.Fatalf("Pop() = %+v, %v, want the old row", m, err)
	}
}
