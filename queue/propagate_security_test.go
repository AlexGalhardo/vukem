package queue_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/queue"
)

// scoped is valueOf marked as separating jobs, like a tenant.
func scoped(key string) queue.Propagator {
	p := valueOf(key)
	p.Scope = true

	return p
}

// tenantQueue records the tenant each run saw; fail makes the runs error.
type tenantQueue struct {
	*queue.Queue

	seen []string
	fail bool
}

func newTenantQueue(t *testing.T, d queue.Driver, opts ...queue.Option) *tenantQueue {
	t.Helper()

	tq := &tenantQueue{}
	tq.Queue = newQueue(t, d, queue.Handle(func(ctx context.Context, _ sendInvoice) error {
		tq.seen = append(tq.seen, valueIn(ctx, "tenant"))
		if tq.fail {
			return errors.New("no")
		}

		return nil
	}, opts...))

	if err := tq.Propagate(scoped("tenant")); err != nil {
		t.Fatal(err)
	}

	return tq
}

func (tq *tenantQueue) dispatchAs(t *testing.T, tenant string, opts ...queue.Option) string {
	t.Helper()

	id, err := tq.DispatchID(with(t.Context(), "tenant", tenant), sendInvoice{}, opts...)
	if err != nil {
		t.Fatal(err)
	}

	return id
}

func exec(t *testing.T, db *database.DB, stmt string) {
	t.Helper()

	if _, err := db.ExecContext(t.Context(), stmt); err != nil {
		t.Fatal(err)
	}
}

// A job dispatched for a tenant never runs without it, whatever lost the value on the way.
func TestSecurity_A01_QueueJobNeverRunsWithoutItsTenant(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// lose breaks the tables before the job fails.
		before []string
		// after changes the failed job, as an older release would.
		after []string
		want  error
	}{
		{
			name:   "the failed table has no meta column",
			before: []string{`ALTER TABLE failed_jobs DROP COLUMN meta`},
			want:   queue.ErrValuesLost,
		},
		{
			name:  "a worker of an older release copied the job without it",
			after: []string{`UPDATE failed_jobs SET meta = NULL`},
			want:  queue.ErrValuesLost,
		},
		{
			name:  "the jobs table cannot hold it",
			after: []string{`ALTER TABLE jobs DROP COLUMN meta`},
			want:  queue.ErrNoMetaColumn,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			db := openSQLite(t)
			d := newDatabaseDriver(t, db, queue.DatabaseOptions{})
			q := newTenantQueue(t, d, queue.Retries(0))
			q.fail = true

			q.dispatchAs(t, "acme")

			for _, stmt := range tt.before {
				exec(t, db, stmt)
			}

			drain(t, q.Queue) // fails into the failed jobs

			for _, stmt := range tt.after {
				exec(t, db, stmt)
			}

			n, err := d.Retry(t.Context())
			if n != 0 || !errors.Is(err, tt.want) {
				t.Fatalf("Retry() = %d, %v, want 0 and %v", n, err, tt.want)
			}

			q.fail = false

			drain(t, q.Queue)

			if diff := cmp.Diff([]string{"acme"}, q.seen); diff != "" {
				t.Errorf("runs saw (-want +got):\n%s", diff)
			}

			if failed, err := d.Failed(t.Context()); err != nil || len(failed) != 1 {
				t.Errorf("Failed() = %d, %v, want the job kept", len(failed), err)
			}
		})
	}
}

// Once the migration ran, a job the jobs table could not take is retried with its tenant.
func TestRetryAfterTheMigrationKeepsTheTenant(t *testing.T) {
	t.Parallel()

	db := openSQLite(t)
	d := newDatabaseDriver(t, db, queue.DatabaseOptions{})
	q := newTenantQueue(t, d, queue.Retries(0))
	q.fail = true

	q.dispatchAs(t, "acme")
	drain(t, q.Queue)
	exec(t, db, `ALTER TABLE jobs DROP COLUMN meta`)

	if _, err := d.Retry(t.Context()); !errors.Is(err, queue.ErrNoMetaColumn) {
		t.Fatalf("Retry() = %v", err)
	}

	exec(t, db, `ALTER TABLE jobs ADD COLUMN meta TEXT`)

	q.fail = false

	if n, err := d.Retry(t.Context()); n != 1 || err != nil {
		t.Fatalf("Retry() = %d, %v", n, err)
	}

	drain(t, q.Queue)

	if diff := cmp.Diff([]string{"acme", "acme"}, q.seen); diff != "" {
		t.Errorf("runs saw (-want +got):\n%s", diff)
	}
}

// Retrying all re-queues the healthy jobs and leaves only the ones that lost their values.
func TestRetryAllLeavesOnlyTheJobsWithoutValues(t *testing.T) {
	t.Parallel()

	db := openSQLite(t)
	d := newDatabaseDriver(t, db, queue.DatabaseOptions{})
	q := newTenantQueue(t, d, queue.Retries(0))
	q.fail = true

	lost := q.dispatchAs(t, "acme")
	q.dispatchAs(t, "globex")
	drain(t, q.Queue)
	exec(t, db, `UPDATE failed_jobs SET meta = NULL WHERE id = '`+lost+`'`)

	n, err := d.Retry(t.Context())
	if n != 1 || !errors.Is(err, queue.ErrValuesLost) {
		t.Fatalf("Retry() = %d, %v, want 1 and ErrValuesLost", n, err)
	}

	failed, err := d.Failed(t.Context())
	if err != nil || len(failed) != 1 || failed[0].ID != lost {
		t.Errorf("Failed() = %+v, %v, want only %s", failed, err, lost)
	}
}

// forgetful drops the values when it releases a job, as a driver or a worker of an older release does.
type forgetful struct{ *queue.Memory }

func (d forgetful) Release(ctx context.Context, m *queue.Message) error {
	m.Meta = nil

	return d.Memory.Release(ctx, m)
}

func TestSecurity_A01_QueueDriverThatDropsValuesIsRefused(t *testing.T) {
	t.Parallel()

	d := forgetful{queue.NewMemory()}
	q := newTenantQueue(t, d, queue.Retries(3), queue.Backoff(queue.Constant(0)))
	q.fail = true

	q.dispatchAs(t, "acme")
	drain(t, q.Queue)

	if diff := cmp.Diff([]string{"acme"}, q.seen); diff != "" {
		t.Errorf("runs saw (-want +got):\n%s", diff)
	}

	if failed := d.Failed(); len(failed) != 1 || failed[0].Attempts != 2 {
		t.Errorf("Failed() = %+v, want the job failed at once on its second delivery", failed)
	}
}

// The Unique key of one tenant never swallows the job of another.
func TestSecurity_A01_QueueUniqueIsPerTenant(t *testing.T) {
	t.Parallel()

	drivers := map[string]func(t *testing.T) queue.Driver{
		"memory": func(*testing.T) queue.Driver { return queue.NewMemory() },
		"database": func(t *testing.T) queue.Driver {
			t.Helper()

			return newDatabaseDriver(t, openSQLite(t), queue.DatabaseOptions{})
		},
	}

	for name, driver := range drivers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			q := newTenantQueue(t, driver(t))
			if err := q.Propagate(valueOf("request")); err != nil {
				t.Fatal(err)
			}

			key := queue.Unique("report")
			acme := q.dispatchAs(t, "acme", key)
			globex := q.dispatchAs(t, "globex", key)

			// The same tenant again, from another request: still one job.
			ctx := with(with(t.Context(), "tenant", "acme"), "request", "r-2")

			again, err := q.DispatchID(ctx, sendInvoice{}, key)
			if err != nil {
				t.Fatal(err)
			}

			none, err := q.DispatchID(t.Context(), sendInvoice{}, key)
			if err != nil {
				t.Fatal(err)
			}

			if acme == globex || acme != again || none == acme || none == globex {
				t.Errorf("ids: acme %s globex %s acme again %s without tenant %s", acme, globex, again, none)
			}

			drain(t, q.Queue)

			if len(q.seen) != 3 {
				t.Errorf("runs saw %v, want one job for each of acme, globex and no tenant", q.seen)
			}
		})
	}
}

// Without a scoping propagator, or without its value, the id of a unique job is what it always was.
func TestUniqueIDIsUnchangedWithoutAScope(t *testing.T) {
	t.Parallel()

	id := func(propagators ...queue.Propagator) string {
		q := newQueue(t, queue.NewMemory(), queue.Handle(func(context.Context, sendInvoice) error { return nil }))
		if err := q.Propagate(propagators...); err != nil {
			t.Fatal(err)
		}

		got, err := q.DispatchID(with(t.Context(), "request", "r-1"), sendInvoice{}, queue.Unique("k"))
		if err != nil {
			t.Fatal(err)
		}

		return got
	}

	plain := id()
	if got := id(valueOf("request")); got != plain {
		t.Errorf("id with an unscoped value = %s, want %s", got, plain)
	}

	if got := id(scoped("tenant")); got != plain {
		t.Errorf("id with no tenant in the context = %s, want %s", got, plain)
	}
}

// Two scopes never encode alike.
func TestSecurity_A01_QueueUniqueScopeIsUnambiguous(t *testing.T) {
	t.Parallel()

	q := newQueue(t, queue.NewMemory(), queue.Handle(func(context.Context, sendInvoice) error { return nil }))
	if err := q.Propagate(scoped("a"), scoped("b")); err != nil {
		t.Fatal(err)
	}

	id := func(a, b string) string {
		t.Helper()

		got, err := q.DispatchID(with(with(t.Context(), "a", a), "b", b), sendInvoice{}, queue.Unique("k"))
		if err != nil {
			t.Fatal(err)
		}

		return got
	}

	ids := map[string]string{}

	for _, pair := range [][2]string{{"x", "y"}, {"xy", ""}, {"", "xy"}, {"x\x00b", "y"}, {"y", "x"}} {
		got := id(pair[0], pair[1])
		if other, ok := ids[got]; ok {
			t.Errorf("scope %q has the id of %s", pair, other)
		}

		ids[got] = pair[0] + "|" + pair[1]
	}
}
