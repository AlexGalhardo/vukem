package queuetest

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/AlexGalhardo/vukem/queue"
)

type retryJob struct{}

func (retryJob) Kind() string { return "queuetest_retry_job" }

// testRetryAfter checks that the driver keeps the delay a handler asked for.
func testRetryAfter(t *testing.T, d queue.Driver, o Options, now func() time.Time) {
	t.Helper()

	if o.Advance == nil {
		t.Skip("no clock control")
	}

	ctx := t.Context()
	runs := 0

	q := queue.New(d, slog.New(slog.DiscardHandler))
	q.SetClock(now)

	if err := q.Register(queue.Handle(func(context.Context, retryJob) error {
		runs++
		if runs == 1 {
			return queue.RetryAfter(time.Hour, errors.New("rate limited"))
		}

		return nil
	}, queue.Retries(1), queue.Backoff(queue.Constant(time.Second)))); err != nil {
		t.Fatal(err)
	}

	if err := q.Dispatch(ctx, retryJob{}); err != nil {
		t.Fatal(err)
	}

	work := func() {
		t.Helper()

		if err := q.Work(ctx, queue.WorkOptions{StopWhenEmpty: true}); err != nil {
			t.Fatal(err)
		}
	}

	work()
	o.Advance(30 * time.Minute)
	work()

	if runs != 1 {
		t.Fatalf("handler ran %d times before the delay passed, want 1", runs)
	}

	o.Advance(31 * time.Minute)
	work()

	if runs != 2 {
		t.Fatalf("handler ran %d times after the delay, want 2", runs)
	}

	if n, err := o.Pending(ctx); err != nil || n != 0 {
		t.Fatalf("pending = %d, %v, want 0", n, err)
	}
}
