package vukem

import (
	"context"
	"errors"
	"testing"

	"github.com/AlexGalhardo/vukem/queue"
	"github.com/AlexGalhardo/vukem/tenancy"
)

type tenantJob struct{}

func (tenantJob) Kind() string { return "tenant_job" }

func tenantPropagator() queue.Propagator {
	return queue.Propagator{
		Key: "tenant",
		Extract: func(ctx context.Context) (string, bool) {
			id, ok := tenancy.From(ctx)
			return string(id), ok
		},
		Inject: func(ctx context.Context, v string) context.Context { return tenancy.With(ctx, tenancy.ID(v)) },
	}
}

func TestWithQueuePropagatorCarriesTheTenant(t *testing.T) {
	t.Parallel()

	var got tenancy.ID

	app := newTestApp(t, WithQueuePropagator(tenantPropagator()),
		WithJobs(queue.Handle(func(ctx context.Context, _ tenantJob) error {
			got, _ = tenancy.From(ctx)
			return nil
		})))

	q, err := app.Queue()
	if err != nil {
		t.Fatal(err)
	}

	if err := q.Dispatch(tenancy.With(t.Context(), "acme"), tenantJob{}); err != nil {
		t.Fatal(err)
	}

	if got != "acme" {
		t.Errorf("tenant in the job = %q, want acme", got)
	}
}

func TestWithQueuePropagatorRefusesAKeyTwice(t *testing.T) {
	t.Parallel()

	first := WithQueuePropagator(tenantPropagator())
	second := WithQueuePropagator(tenantPropagator())
	app := newTestApp(t, first, second)

	if _, err := app.Queue(); !errors.Is(err, queue.ErrDuplicatePropagator) {
		t.Errorf("Queue() = %v, want ErrDuplicatePropagator", err)
	}
}
