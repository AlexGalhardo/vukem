// Package task runs functions concurrently and waits for all of them: the
// first error cancels the others, a panic becomes an error and no
// goroutine outlives the call.
//
//	err := task.Run(ctx, loadUsers, loadOrders)
//	parts, err := task.Map(ctx, chunks, cpu.Count(), transcribe)
//	err = task.Each(ctx, files, 4, convert)
//
// [Run] starts every function at once. [Map] and [Each] run at most limit
// items at a time and start them in order. Each call gives its functions a
// context that is cancelled when one of them fails (the cause is that
// error) and when the call returns, so functions must honor it.
//
// It is for work the caller waits for. Work that outlives the request
// belongs to app.Background, and work that must survive a restart to the
// queue.
//
// See https://github.com/AlexGalhardo/vukem/blob/main/docs/subsystems.md#concurrent-work.
package task

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
)

// PanicError is the error of a function that panicked. Its message carries
// the stack, so logging the error is enough to find the panic.
type PanicError struct {
	// Value is what the function panicked with.
	Value any
	// Stack is the stack of the goroutine that panicked.
	Stack []byte
}

// Error implements error.
func (e *PanicError) Error() string {
	return fmt.Sprintf("task: panic: %v\n\n%s", e.Value, e.Stack)
}

// Unwrap returns Value when the function panicked with an error.
func (e *PanicError) Unwrap() error {
	err, _ := e.Value.(error)
	return err
}

var errExited = errors.New("task: the function ended its goroutine without returning")

// Run calls every function concurrently and waits for all of them. It
// returns the first error, which also cancels the context of the others. A
// function is not started once ctx is done. With no functions it returns
// nil.
func Run(ctx context.Context, fns ...func(ctx context.Context) error) error {
	return run(ctx, len(fns), len(fns), func(ctx context.Context, i int) error { return fns[i](ctx) })
}

// Map calls fn for every item, at most limit at a time, and returns the
// results in the order of the items. On the first error it cancels the
// context of the running calls, starts no new one, waits for them and
// returns nil and that error. A limit below 1 is an error. With no items it
// returns an empty slice.
func Map[T, R any](ctx context.Context, items []T, limit int,
	fn func(ctx context.Context, item T) (R, error),
) ([]R, error) {
	out := make([]R, len(items))

	err := each(ctx, len(items), limit, func(ctx context.Context, i int) (err error) {
		out[i], err = fn(ctx, items[i])
		return err
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}

// Each is [Map] for a function without a result.
func Each[T any](ctx context.Context, items []T, limit int, fn func(ctx context.Context, item T) error) error {
	return each(ctx, len(items), limit, func(ctx context.Context, i int) error { return fn(ctx, items[i]) })
}

func each(ctx context.Context, n, limit int, fn func(ctx context.Context, i int) error) error {
	if limit < 1 {
		return fmt.Errorf("task: limit %d must be at least 1", limit)
	}

	return run(ctx, n, limit, fn)
}

// run calls fn for the indexes below n on at most workers goroutines.
func run(ctx context.Context, n, workers int, fn func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var (
		wg    sync.WaitGroup
		once  sync.Once
		first error
		next  atomic.Int64
	)

	fail := func(err error) {
		once.Do(func() {
			first = err
			cancel(err)
		})
	}

	for range min(workers, n) {
		wg.Go(func() {
			returned := false

			defer func() {
				if returned {
					return
				}

				// Neither a panic nor runtime.Goexit may look like success.
				if v := recover(); v != nil {
					fail(&PanicError{Value: v, Stack: debug.Stack()})
					return
				}

				fail(errExited)
			}()

			for i := int(next.Add(1)) - 1; i < n; i = int(next.Add(1)) - 1 {
				if ctx.Err() != nil {
					fail(cancelled(ctx))
					break
				}

				if err := fn(ctx, i); err != nil {
					fail(err)
					break
				}
			}

			returned = true
		})
	}

	wg.Wait()

	return first
}

// cancelled is the error of a cancelled ctx: errors.Is matches both its
// Err and its cause.
func cancelled(ctx context.Context) error {
	err, cause := ctx.Err(), context.Cause(ctx)
	if errors.Is(cause, err) {
		return cause
	}

	return fmt.Errorf("%w: %w", err, cause)
}
