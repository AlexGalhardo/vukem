package vukem

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// startApp runs app and returns a stop function that cancels it and returns
// Run's error.
func startApp(t *testing.T, app *App) (stop func() error) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- app.Run(ctx) }()

	return func() error {
		cancel()
		return <-done
	}
}

func newTickApp(t *testing.T, logs *bytes.Buffer, opts ...Option) *App {
	t.Helper()

	app, err := New(append([]Option{
		WithSource(testSource(map[string]string{"SHUTDOWN_TIMEOUT": "5s"})),
		WithLogger(slog.New(slog.NewTextHandler(logs, nil))), WithoutHTTP(),
	}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}

	return app
}

func TestTickCountsTheIntervalFromTheEndOfTheRun(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()

		var (
			starts  []time.Duration
			running atomic.Int64
		)

		r := Tick(10*time.Second, func(context.Context) error {
			if running.Add(1) != 1 {
				t.Error("two runs overlap")
			}
			defer running.Add(-1)

			starts = append(starts, time.Since(start))
			time.Sleep(25 * time.Second) // longer than the interval

			return nil
		})

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)

		go func() { done <- r.Run(ctx) }()

		time.Sleep(100 * time.Second)
		cancel()

		if err := <-done; err != nil {
			t.Fatalf("Run() = %v, want nil on a cancelled context", err)
		}

		want := []time.Duration{10 * time.Second, 45 * time.Second, 80 * time.Second}
		if !slices.Equal(starts, want) {
			t.Errorf("runs started at %v, want %v", starts, want)
		}
	})
}

func TestTickSurvivesErrorsAndPanics(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var (
			logs bytes.Buffer
			n    int
		)

		app := newTickApp(t, &logs, WithRunner("flush-views", Tick(time.Second, func(context.Context) error {
			n++

			switch n {
			case 1:
				return errors.New("database is down")
			case 2:
				panic("nil map")
			}

			return nil
		})))
		stop := startApp(t, app)

		time.Sleep(3500 * time.Millisecond)

		if err := stop(); err != nil {
			t.Fatalf("Run() = %v, want nil", err)
		}

		if n != 3 {
			t.Errorf("ran %d times, want 3", n)
		}

		for _, want := range []string{"database is down", "nil map", "runner=flush-views", "tick_test.go"} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("logs do not mention %q:\n%s", want, logs.String())
			}
		}
	})
}

// The final run must see what the other runners did while they drained, and
// must happen while the database (an OnShutdown hook) is still open.
func TestTickOnStopRunsAfterTheRunnersAndBeforeShutdown(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var (
			logs    bytes.Buffer
			rec     = &recorder{}
			stopped atomic.Bool
		)

		flush := Tick(time.Hour, func(ctx context.Context) error {
			if err := ctx.Err(); err != nil {
				t.Errorf("the final run got a cancelled context: %v", err)
			}

			if d, ok := ctx.Deadline(); !ok || time.Until(d) > 5*time.Second {
				t.Errorf("deadline = %v, %v, want within SHUTDOWN_TIMEOUT", d, ok)
			}

			if !stopped.Load() {
				t.Error("the final run started while a runner was still draining")
			}

			rec.add("flush")

			return nil
		}, TickOnStop())

		app := newTickApp(t, &logs,
			WithProviders(&testProvider{name: "p", rec: rec}),
			WithRunner("flush", flush),
			WithRunner("server", RunnerFunc(func(ctx context.Context) error {
				<-ctx.Done()
				time.Sleep(2 * time.Second) // in-flight requests
				rec.add("drained")
				stopped.Store(true)

				return nil
			})))
		app.OnShutdown(func(context.Context) error { rec.add("db closed"); return nil })

		stop := startApp(t, app)

		synctest.Wait()

		if err := stop(); err != nil {
			t.Fatalf("Run() = %v, want nil", err)
		}

		want := []string{"register:p", "boot:p", "drained", "flush", "db closed", "shutdown:p"}
		if got := rec.get(); !slices.Equal(got, want) {
			t.Errorf("order = %v, want %v", got, want)
		}
	})
}

func TestTickWithoutTickOnStopDoesNotRunAtShutdown(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer

		app := newTickApp(t, &logs, WithRunner("tick", Tick(time.Hour, func(context.Context) error {
			t.Error("ran")
			return nil
		})))
		stop := startApp(t, app)

		synctest.Wait()

		if err := stop(); err != nil {
			t.Fatalf("Run() = %v, want nil", err)
		}
	})
}

func TestTickOnStopFailureIsReturned(t *testing.T) {
	t.Parallel()

	for name, fn := range map[string]func(context.Context) error{
		"error": func(context.Context) error { return errors.New("write failed") },
		"panic": func(context.Context) error { panic("write failed") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer

				closed := false
				app := newTickApp(t, &logs, WithRunner("flush", Tick(time.Hour, fn, TickOnStop())))
				app.OnShutdown(func(context.Context) error { closed = true; return nil })

				stop := startApp(t, app)

				synctest.Wait()

				err := stop()
				if err == nil || !strings.Contains(err.Error(), "runner flush") ||
					!strings.Contains(err.Error(), "write failed") {
					t.Errorf("Run() = %v, want the failure of the final run", err)
				}

				if !closed {
					t.Error("the shutdown hooks did not run")
				}
			})
		})
	}
}

func TestTickOnStopIsBoundedByTheShutdownTimeout(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer

		release := make(chan struct{})
		app := newTickApp(t, &logs, WithRunner("flush", Tick(time.Hour, func(context.Context) error {
			<-release // ignores ctx

			return nil
		}, TickOnStop())))
		stop := startApp(t, app)

		synctest.Wait()

		start := time.Now()

		err := stop()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Run() = %v, want context.DeadlineExceeded", err)
		}

		if waited := time.Since(start); waited != 5*time.Second {
			t.Errorf("Run waited %v, want SHUTDOWN_TIMEOUT (5s)", waited)
		}

		close(release)
	})
}

// A periodic run that outlives the shutdown must never run next to the final
// one.
func TestTickOnStopNeverOverlapsARunStillGoing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var (
			logs bytes.Buffer
			runs atomic.Int64
		)

		release := make(chan struct{})
		app := newTickApp(t, &logs, WithRunner("flush", Tick(time.Second, func(context.Context) error {
			runs.Add(1)
			<-release // ignores ctx

			return nil
		}, TickOnStop())))
		stop := startApp(t, app)

		time.Sleep(2 * time.Second)

		if err := stop(); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Run() = %v, want context.DeadlineExceeded", err)
		}

		if got := runs.Load(); got != 1 {
			t.Errorf("ran %d times, want 1: the run still going holds the tick", got)
		}

		close(release)
	})
}

// A periodic run that returns once cancelled is followed by the final run.
func TestTickOnStopFollowsACancelledRun(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var (
			logs bytes.Buffer
			got  []bool // whether each run started with a live context and was cancelled
		)

		app := newTickApp(t, &logs, WithRunner("flush", Tick(time.Second, func(ctx context.Context) error {
			if len(got) == 0 {
				got = append(got, true)
				<-ctx.Done()

				return ctx.Err()
			}

			got = append(got, ctx.Err() == nil)

			return nil
		}, TickOnStop())))
		stop := startApp(t, app)

		time.Sleep(2 * time.Second)

		if err := stop(); err != nil {
			t.Fatalf("Run() = %v, want nil: the cancelled run is not a failure", err)
		}

		if !slices.Equal(got, []bool{true, true}) {
			t.Errorf("runs = %v, want the cancelled run and a live final run", got)
		}

		if strings.Contains(logs.String(), "level=ERROR") {
			t.Errorf("a run cancelled by the shutdown was logged as a failure:\n%s", logs.String())
		}
	})
}

func TestTickJitter(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		last := time.Now()

		var gaps []time.Duration

		r := Tick(10*time.Second, func(context.Context) error {
			gaps = append(gaps, time.Since(last))
			last = time.Now()

			return nil
		}, TickJitter(5*time.Second))

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)

		go func() { done <- r.Run(ctx) }()

		time.Sleep(20 * time.Minute)
		cancel()
		<-done

		for _, g := range gaps {
			if g < 10*time.Second || g >= 15*time.Second {
				t.Fatalf("interval %v, want in [10s, 15s)", g)
			}
		}

		if slices.Min(gaps) == slices.Max(gaps) {
			t.Errorf("all %d intervals are %v: no jitter", len(gaps), gaps[0])
		}
	})
}

func TestTickPanicsOnAWrongDeclaration(t *testing.T) {
	t.Parallel()

	ok := func(context.Context) error { return nil }

	for name, declare := range map[string]func(){
		"zero interval":     func() { Tick(0, ok) },
		"negative interval": func() { Tick(-time.Second, ok) },
		"nil function":      func() { Tick(time.Second, nil) },
		"negative jitter":   func() { Tick(time.Second, ok, TickJitter(-1)) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			defer func() {
				if recover() == nil {
					t.Error("no panic")
				}
			}()

			declare()
		})
	}
}
