package task_test

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/task"
)

var errBoom = errors.New("boom")

func TestRunRunsEveryFunction(t *testing.T) {
	t.Parallel()

	var ran atomic.Int64

	count := func(context.Context) error {
		ran.Add(1)
		return nil
	}

	fns := []func(context.Context) error{count, count, count}
	if err := task.Run(t.Context(), fns...); err != nil {
		t.Fatalf("Run() = %v, want nil", err)
	}

	if got := ran.Load(); got != 3 {
		t.Errorf("Run() ran %d functions, want 3", got)
	}
}

func TestRunRunsAllAtOnce(t *testing.T) {
	t.Parallel()

	const n = 8

	synctest.Test(t, func(t *testing.T) {
		var started sync.WaitGroup

		started.Add(n)

		fns := make([]func(context.Context) error, n)
		for i := range fns {
			// Every function waits for the others: a limit would deadlock.
			fns[i] = func(context.Context) error {
				started.Done()
				started.Wait()

				return nil
			}
		}

		if err := task.Run(t.Context(), fns...); err != nil {
			t.Fatalf("Run() = %v, want nil", err)
		}
	})
}

func TestFirstErrorCancelsTheOthersAndWaits(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var (
			ended atomic.Int64
			cause atomic.Value
		)

		waits := func(ctx context.Context) error {
			<-ctx.Done()
			cause.Store(context.Cause(ctx))
			ended.Add(1)

			return ctx.Err()
		}
		fails := func(context.Context) error {
			synctest.Wait() // the others are blocked on ctx
			return errBoom
		}

		fns := []func(context.Context) error{waits, waits, fails}

		err := task.Run(t.Context(), fns...)
		if !errors.Is(err, errBoom) || errors.Is(err, context.Canceled) {
			t.Errorf("Run() = %v, want only %v", err, errBoom)
		}

		if got := ended.Load(); got != 2 {
			t.Errorf("Run() returned with %d of 2 siblings ended", got)
		}

		if got, _ := cause.Load().(error); !errors.Is(got, errBoom) {
			t.Errorf("context.Cause(ctx) = %v, want %v", got, errBoom)
		}
	})
}

func TestContextIsCancelledWhenTheCallReturns(t *testing.T) {
	t.Parallel()

	var ctxErr func() error

	err := task.Run(t.Context(), func(ctx context.Context) error {
		ctxErr = ctx.Err
		return nil
	})
	if err != nil {
		t.Fatalf("Run() = %v, want nil", err)
	}

	if ctxErr() == nil {
		t.Error("the context is still live after Run returned")
	}
}

func TestPanicBecomesAnErrorWithTheStack(t *testing.T) {
	t.Parallel()

	err := task.Run(t.Context(), func(context.Context) error { panic("kaboom") })

	p, ok := errors.AsType[*task.PanicError](err)
	if !ok {
		t.Fatalf("Run() = %v (%T), want a *task.PanicError", err, err)
	}

	if p.Value != "kaboom" {
		t.Errorf("Value = %v, want kaboom", p.Value)
	}

	if !strings.Contains(string(p.Stack), "task_test.go") {
		t.Errorf("Stack does not point at the panic:\n%s", p.Stack)
	}

	if msg := err.Error(); !strings.Contains(msg, "kaboom") || !strings.Contains(msg, "task_test.go") {
		t.Errorf("Error() = %q, want the value and the stack", msg)
	}
}

func TestPanicWithAnErrorUnwraps(t *testing.T) {
	t.Parallel()

	_, err := task.Map(t.Context(), []int{1}, 1, func(context.Context, int) (int, error) { panic(errBoom) })
	if !errors.Is(err, errBoom) {
		t.Errorf("Map() = %v, want it to unwrap to %v", err, errBoom)
	}
}

func TestGoexitIsNotSuccess(t *testing.T) {
	t.Parallel()

	got, err := task.Map(t.Context(), []int{1, 2}, 2, func(_ context.Context, n int) (int, error) {
		if n == 1 {
			runtime.Goexit()
		}

		return n, nil
	})
	if err == nil || got != nil {
		t.Errorf("Map() = %v, %v, want nil and an error", got, err)
	}
}

func TestParentCancellation(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())

		var started atomic.Int64

		go func() {
			synctest.Wait()
			cancel()
		}()

		err := task.Each(ctx, []int{1, 2, 3, 4}, 2, func(ctx context.Context, _ int) error {
			started.Add(1)
			<-ctx.Done()

			return nil // ignores the cancellation on purpose
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Each() = %v, want %v", err, context.Canceled)
		}

		if got := started.Load(); got != 2 {
			t.Errorf("Each() started %d items, want 2: nothing starts after the cancellation", got)
		}
	})
}

func TestParentCancellationCauseIsKept(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(errBoom)

	err := task.Run(ctx, func(context.Context) error {
		t.Error("a function started on a cancelled context")
		return nil
	})
	if !errors.Is(err, context.Canceled) || !errors.Is(err, errBoom) {
		t.Errorf("Run() = %v, want context.Canceled and the cause", err)
	}
}

func TestEverythingDoneBeforeTheCancellationIsSuccess(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	got, err := task.Map(ctx, []int{1}, 1, func(_ context.Context, n int) (int, error) {
		cancel() // the last item finishes its work anyway
		return n, nil
	})
	if err != nil || !slices.Equal(got, []int{1}) {
		t.Errorf("Map() = %v, %v, want [1], nil", got, err)
	}
}

func TestEmptyInput(t *testing.T) {
	t.Parallel()

	if err := task.Run(t.Context()); err != nil {
		t.Errorf("Run() = %v, want nil", err)
	}

	got, err := task.Map(t.Context(), nil, 4, func(context.Context, int) (int, error) { return 0, errBoom })
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("Map(nil) = %#v, %v, want an empty slice, nil", got, err)
	}

	if err := task.Each(t.Context(), []int{}, 4, func(context.Context, int) error { return errBoom }); err != nil {
		t.Errorf("Each(empty) = %v, want nil", err)
	}
}

func TestLimitBelowOneIsAnError(t *testing.T) {
	t.Parallel()

	for _, limit := range []int{0, -1} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			t.Parallel()

			called := func(context.Context, int) error {
				t.Error("fn was called")
				return nil
			}

			if err := task.Each(t.Context(), []int{1}, limit, called); err == nil {
				t.Errorf("Each(limit %d) = nil, want an error", limit)
			}

			// Also with nothing to do: the mistake must not depend on the data.
			if _, err := task.Map(t.Context(), nil, limit, func(context.Context, int) (int, error) {
				return 0, nil
			}); err == nil {
				t.Errorf("Map(nil, limit %d) = nil error, want an error", limit)
			}
		})
	}
}

func TestLimit(t *testing.T) {
	t.Parallel()

	for _, limit := range []int{1, 3, 100} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				var running, peak atomic.Int64

				gate := make(chan struct{})

				items := make([]int, 10)

				go func() {
					synctest.Wait() // as many as can run are blocked on the gate
					peak.Store(running.Load())
					close(gate)
				}()

				err := task.Each(t.Context(), items, limit, func(context.Context, int) error {
					running.Add(1)
					defer running.Add(-1)

					<-gate

					return nil
				})
				if err != nil {
					t.Fatalf("Each() = %v", err)
				}

				if want := int64(min(limit, len(items))); peak.Load() != want {
					t.Errorf("%d items ran at once, want %d", peak.Load(), want)
				}
			})
		})
	}
}

func TestMapKeepsTheOrder(t *testing.T) {
	t.Parallel()

	items := make([]int, 500)
	for i := range items {
		items[i] = i
	}

	got, err := task.Map(t.Context(), items, 16, func(_ context.Context, n int) (string, error) {
		if n%3 == 0 {
			runtime.Gosched()
		}

		return strconv.Itoa(n), nil
	})
	if err != nil {
		t.Fatalf("Map() = %v", err)
	}

	want := make([]string, len(items))
	for i := range want {
		want[i] = strconv.Itoa(i)
	}

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Map() mismatch (-want +got):\n%s", diff)
	}
}

func TestMapReturnsNothingOnError(t *testing.T) {
	t.Parallel()

	got, err := task.Map(t.Context(), []int{1, 2, 3}, 1, func(_ context.Context, n int) (int, error) {
		if n == 2 {
			return 0, errBoom
		}

		if n == 3 {
			t.Error("an item started after the first error")
		}

		return n, nil
	})
	if !errors.Is(err, errBoom) || got != nil {
		t.Errorf("Map() = %v, %v, want nil, %v", got, err, errBoom)
	}
}

func TestManyFailuresReturnOneError(t *testing.T) {
	t.Parallel()

	items := make([]int, 200)
	for i := range items {
		items[i] = i
	}

	err := task.Each(t.Context(), items, 32, func(_ context.Context, n int) error {
		if n%2 == 0 {
			panic(n)
		}

		return errBoom
	})

	if _, panicked := errors.AsType[*task.PanicError](err); !panicked && !errors.Is(err, errBoom) {
		t.Errorf("Each() = %v, want the first failure", err)
	}
}
