package queue_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"testing"
	"time"

	"github.com/AlexGalhardo/vukem/queue"
)

// retryStart is the fake time the delays of these tests are measured from.
var retryStart = time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)

func TestRetryAfterSetsTheDelayOfTheNextAttempt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		delay time.Duration
		want  time.Duration
	}{
		{name: "handler delay replaces the backoff", delay: 90 * time.Second, want: 90 * time.Second},
		{name: "negative means now", delay: -time.Hour, want: 0},
		{name: "lowest duration means now", delay: math.MinInt64, want: 0},
		{name: "absurd delay is bounded", delay: math.MaxInt64, want: queue.MaxRetryAfter},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			clock := &fakeClock{now: retryStart}
			d := &releaseSpy{Memory: queue.NewMemory()}
			d.SetClock(clock.Now)

			q := newQueue(t, d, queue.Handle(func(context.Context, sendInvoice) error {
				// Wrapped by the handler: the delay must survive it.
				return fmt.Errorf("call the API: %w", queue.RetryAfter(tt.delay, io.ErrUnexpectedEOF))
			}, queue.Retries(1), queue.Backoff(queue.Constant(time.Minute))))
			q.SetClock(clock.Now)

			if err := q.Dispatch(t.Context(), sendInvoice{OrderID: 1}); err != nil {
				t.Fatal(err)
			}

			m, err := d.Pop(t.Context(), []string{"default"})
			if err != nil || m == nil {
				t.Fatalf("Pop() = %v, %v", m, err)
			}

			if err := q.Process(t.Context(), m); err != nil {
				t.Fatal(err)
			}

			if got := d.released.AvailableAt.Sub(retryStart); got != tt.want {
				t.Errorf("next attempt in %v, want %v", got, tt.want)
			}

			if d.released.Attempts != 1 {
				t.Errorf("Attempts = %d, want 1: RetryAfter still uses an attempt", d.released.Attempts)
			}
		})
	}
}

// releaseSpy records the message a worker released.
type releaseSpy struct {
	*queue.Memory

	released queue.Message
}

func (d *releaseSpy) Release(ctx context.Context, m *queue.Message) error {
	d.released = *m

	return d.Memory.Release(ctx, m)
}

// A RetryAfterError built by hand is bounded like one from RetryAfter, and one without a cause does not panic.
func TestRetryAfterErrorBuiltByHandIsBounded(t *testing.T) {
	t.Parallel()

	clock := &fakeClock{now: retryStart}
	d := &releaseSpy{Memory: queue.NewMemory()}
	d.SetClock(clock.Now)

	q := newQueue(t, d, queue.Handle(func(context.Context, sendInvoice) error {
		return &queue.RetryAfterError{Delay: math.MaxInt64}
	}, queue.Retries(1)))
	q.SetClock(clock.Now)

	if err := q.Dispatch(t.Context(), sendInvoice{OrderID: 1}); err != nil {
		t.Fatal(err)
	}

	if err := q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
		t.Fatal(err)
	}

	if got := d.released.AvailableAt.Sub(retryStart); got != queue.MaxRetryAfter {
		t.Errorf("next attempt in %v, want %v", got, queue.MaxRetryAfter)
	}

	if d.released.LastError == "" {
		t.Error("LastError is empty, want a generic cause")
	}
}

func TestRetryAfterKeepsTheCause(t *testing.T) {
	t.Parallel()

	err := fmt.Errorf("handler: %w", queue.RetryAfter(time.Minute, fmt.Errorf("api: %w", io.ErrUnexpectedEOF)))

	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("errors.Is(%v, io.ErrUnexpectedEOF) = false", err)
	}

	got, ok := errors.AsType[*queue.RetryAfterError](err)
	if !ok || got.Delay != time.Minute {
		t.Errorf("errors.AsType = %v, %v, want a delay of 1m", got, ok)
	}

	if want := "handler: api: unexpected EOF"; err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}

	// A nil cause must never turn a retry into success.
	if queue.RetryAfter(time.Minute, nil) == nil {
		t.Error("RetryAfter(1m, nil) = nil, want an error")
	}
}

// ErrPermanent and the retry limit both win over the delay.
func TestRetryAfterDoesNotExtendTheRetries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		retries int
		err     error
	}{
		{name: "permanent wins", retries: 3, err: queue.RetryAfter(time.Minute, queue.ErrPermanent)},
		{name: "last attempt fails", retries: 0, err: queue.RetryAfter(time.Minute, io.ErrUnexpectedEOF)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			d := queue.NewMemory()
			q := newQueue(t, d, queue.Handle(func(context.Context, sendInvoice) error { return tt.err },
				queue.Retries(tt.retries)))

			if err := q.Dispatch(t.Context(), sendInvoice{OrderID: 1}); err != nil {
				t.Fatal(err)
			}

			if err := q.Work(t.Context(), queue.WorkOptions{StopWhenEmpty: true}); err != nil {
				t.Fatal(err)
			}

			if d.Pending() != 0 || len(d.Failed()) != 1 {
				t.Errorf("pending %d failed %d, want 0 and 1", d.Pending(), len(d.Failed()))
			}
		})
	}
}

// Sync has no retries: the caller gets the error, delay included.
func TestRetryAfterOnSyncReturnsTheError(t *testing.T) {
	t.Parallel()

	runs := 0
	q := newQueue(t, queue.Sync{}, queue.Handle(func(context.Context, sendInvoice) error {
		runs++

		return queue.RetryAfter(time.Minute, io.ErrUnexpectedEOF)
	}))

	err := q.Dispatch(t.Context(), sendInvoice{OrderID: 1})
	if _, ok := errors.AsType[*queue.RetryAfterError](err); !ok || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("Dispatch() = %v, want the RetryAfterError", err)
	}

	if runs != 1 {
		t.Errorf("handler ran %d times, want 1", runs)
	}
}
