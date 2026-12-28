package queue_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/AlexGalhardo/vukem/cache"
	"github.com/AlexGalhardo/vukem/queue"
	"github.com/AlexGalhardo/vukem/ratelimit"
)

type SendInvoice struct{ OrderID int64 }

func (SendInvoice) Kind() string { return "send_invoice" }

func Example() {
	ctx := context.Background()

	// Sync runs jobs inline; apps use the database or Redis driver and a
	// worker (vukem queue:work).
	q := queue.New(queue.Sync{}, slog.New(slog.DiscardHandler))

	err := q.Register(queue.Handle(func(_ context.Context, j SendInvoice) error {
		fmt.Println("sending invoice for order", j.OrderID)
		return nil
	}, queue.Retries(5), queue.Backoff(queue.Exponential(time.Second))))
	if err != nil {
		fmt.Println(err)
		return
	}

	err = q.Dispatch(ctx, SendInvoice{OrderID: 1}, queue.OnQueue("billing"))
	fmt.Println(err)
	// Output:
	// sending invoice for order 1
	// <nil>
}

// A handler that cannot succeed reports a permanent failure instead of
// being retried, and reads its attempt number from the context to settle
// the work it owns before its retries run out.
func ExampleErrPermanent() {
	ctx := context.Background()
	q := queue.New(queue.Sync{}, slog.New(slog.DiscardHandler))

	err := q.Register(queue.Handle(func(ctx context.Context, j SendInvoice) error {
		a, _ := queue.AttemptFrom(ctx)
		fmt.Printf("attempt %d of %d (last: %v)\n", a.Number, a.MaxRetries+1, a.Last())

		if j.OrderID == 0 {
			return fmt.Errorf("order %d does not exist: %w", j.OrderID, queue.ErrPermanent)
		}

		return nil
	}, queue.Retries(5)))
	if err != nil {
		fmt.Println(err)
		return
	}

	// Sync runs the job once, so its single attempt is the last one.
	fmt.Println(errors.Is(q.Dispatch(ctx, SendInvoice{}), queue.ErrPermanent))
	// Output:
	// attempt 1 of 1 (last: true)
	// true
}

func ExampleFake() {
	ctx := context.Background()
	fake := queue.NewFake()
	q := queue.New(fake, slog.New(slog.DiscardHandler))

	// Dispatch only accepts registered kinds; the Fake stores the job
	// instead of running it.
	_ = q.Register(queue.Handle(func(context.Context, SendInvoice) error { return nil }))
	_ = q.Dispatch(ctx, SendInvoice{OrderID: 7})

	for _, j := range queue.Dispatched[SendInvoice](fake) {
		fmt.Println("dispatched order", j.OrderID)
	}
	// Output: dispatched order 7
}

// A handler that knows when to come back says so: the delay replaces the
// backoff of this attempt, which still counts.
func ExampleRetryAfter() {
	err := queue.RetryAfter(30*time.Second, errors.New("429 too many requests"))

	if e, ok := errors.AsType[*queue.RetryAfterError](err); ok {
		fmt.Println(e.Delay, e)
	}
	// Output: 30s 429 too many requests
}

// Middleware wraps every attempt of a kind. A job held back by the lock or
// by the limiter goes back to the queue without using an attempt.
func ExampleUse() {
	locks := cache.New(cache.NewMemory(0), "")
	limiter := ratelimit.NewMemory(100, time.Minute)

	q := queue.New(queue.Sync{}, slog.New(slog.DiscardHandler))
	_ = q.Register(queue.Handle(func(_ context.Context, j SendInvoice) error {
		fmt.Println("sending", j.OrderID)

		return nil
	}, queue.Use(
		queue.WithoutOverlapping(locks, func(_ context.Context, j SendInvoice) string {
			return strconv.FormatInt(j.OrderID, 10)
		}, 0),
		queue.Throttle(limiter, "billing-api"),
	)))

	_ = q.Dispatch(context.Background(), SendInvoice{OrderID: 1})
	// Output: sending 1
}

// Each step is queued when the one before it succeeded; Catch runs when one
// fails for good.
func ExampleQueue_DispatchChain() {
	ctx := context.Background()

	q := queue.New(queue.NewMemory(), slog.New(slog.DiscardHandler))
	_ = q.Register(queue.Handle(func(_ context.Context, j SendInvoice) error {
		fmt.Println("invoice", j.OrderID)
		return nil
	}))

	_ = q.DispatchChain(ctx, queue.Chain(SendInvoice{OrderID: 1}, SendInvoice{OrderID: 2}))
	_ = q.Work(ctx, queue.WorkOptions{StopWhenEmpty: true})
	// Output:
	// invoice 1
	// invoice 2
}

// A burst of dispatches with one key runs once, with the newest payload.
func ExampleDebounce() {
	ctx := context.Background()
	d := queue.NewMemory()

	q := queue.New(d, slog.New(slog.DiscardHandler))
	_ = q.Register(queue.Handle(func(context.Context, SendInvoice) error { return nil }))

	for id := range int64(3) {
		_ = q.Dispatch(ctx, SendInvoice{OrderID: id}, queue.Debounce("invoices", 30*time.Second, 5*time.Minute))
	}

	fmt.Println(d.Pending())
	// Output: 1
}

// DispatchBatch runs jobs in parallel and queues Then and Finally once they finish.
func ExampleQueue_DispatchBatch() {
	ctx := context.Background()

	q := queue.New(queue.NewMemory(), slog.New(slog.DiscardHandler))
	_ = q.Register(
		queue.Handle(func(_ context.Context, j SendInvoice) error {
			fmt.Println("invoice", j.OrderID)
			return nil
		}),
		queue.HandleKind("batch_done", func(ctx context.Context, _ struct{}) error {
			_, ok := queue.BatchIDFrom(ctx)
			fmt.Println("done", ok)
			return nil
		}),
	)

	id, _ := q.DispatchBatch(ctx, queue.Batch{
		Name: "invoices",
		Jobs: []queue.Job{SendInvoice{OrderID: 1}, SendInvoice{OrderID: 2}},
		Then: batchDone{},
	})

	_ = q.Work(ctx, queue.WorkOptions{StopWhenEmpty: true})

	st, _ := q.BatchStatus(ctx, id)
	fmt.Println(st.Total, st.Pending, st.Failed, st.Finished())
	// Output:
	// invoice 1
	// invoice 2
	// done true
	// 2 0 0 true
}

type batchDone struct{}

func (batchDone) Kind() string { return "batch_done" }
