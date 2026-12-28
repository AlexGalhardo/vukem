package vukem

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/router"
	"github.com/AlexGalhardo/vukem/web"
)

func newBackgroundApp(t *testing.T, env map[string]string, logs io.Writer, opts ...Option) *App {
	t.Helper()

	app, err := New(append([]Option{
		WithSource(testSource(env)), WithLogger(slog.New(slog.NewTextHandler(logs, nil))), WithoutHTTP(),
	}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}

	return app
}

type backgroundKey struct{}

func TestBackgroundOutlivesTheRequest(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	got := make(chan error, 1)

	var app *App

	app = newBackgroundApp(t, nil, io.Discard, WithRoutes(func(r *router.Router, _ *App) error {
		r.Get("/posts/1", func(c *web.Ctx) error {
			ctx := context.WithValue(c.Context(), backgroundKey{}, "req-1")

			err := app.Background(ctx, "count-view", func(ctx context.Context) error {
				<-release

				if v := ctx.Value(backgroundKey{}); v != "req-1" {
					return errors.New("the values of the request are gone")
				}

				got <- ctx.Err()

				return nil
			})
			if err != nil {
				return err
			}

			return c.NoContent()
		})

		return nil
	}))

	handler, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(handler)
	defer server.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/posts/1", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	res.Body.Close()

	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", res.StatusCode)
	}

	close(release) // the response is already here

	select {
	case err := <-got:
		if err != nil {
			t.Errorf("ctx.Err() = %v after the response, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the task did not finish")
	}
}

func TestBackgroundTimeoutErrorAndPanicAreLogged(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer

		app := newBackgroundApp(t, map[string]string{"BACKGROUND_TIMEOUT": "2s", "BACKGROUND_CONCURRENCY": "1"}, &logs)

		for name, fn := range map[string]func(context.Context) error{
			"slow-task":    func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
			"failing-task": func(context.Context) error { return errors.New("database is down") },
			"panic-task":   func(context.Context) error { panic("nil map") },
		} {
			// One slot: each accepted call proves the one before it freed it.
			if err := app.Background(t.Context(), name, fn); err != nil {
				t.Fatalf("Background(%s) = %v", name, err)
			}

			start := time.Now()

			if err := app.WaitBackground(t.Context()); err != nil {
				t.Fatalf("WaitBackground() = %v", err)
			}

			if name == "slow-task" && time.Since(start) != 2*time.Second {
				t.Errorf("the slow task ended after %v, want BACKGROUND_TIMEOUT", time.Since(start))
			}

			if !strings.Contains(logs.String(), "task="+name) {
				t.Errorf("no log names %s:\n%s", name, logs.String())
			}
		}

		for _, want := range []string{context.DeadlineExceeded.Error(), "database is down", "nil map"} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("logs do not mention %q:\n%s", want, logs.String())
			}
		}
	})
}

func TestSecurity_A06_BackgroundIsBounded(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		app := newBackgroundApp(t, map[string]string{"BACKGROUND_CONCURRENCY": "2"}, io.Discard)

		release := make(chan struct{})
		block := func(context.Context) error { <-release; return nil }

		for range 2 {
			if err := app.Background(t.Context(), "block", block); err != nil {
				t.Fatalf("Background() = %v", err)
			}
		}

		err := app.Background(t.Context(), "one-too-many", func(context.Context) error {
			t.Error("a task above the limit ran")
			return nil
		})
		if !errors.Is(err, ErrBackgroundFull) || !strings.Contains(err.Error(), "one-too-many") {
			t.Errorf("Background() = %v, want ErrBackgroundFull naming the task", err)
		}

		close(release)
		synctest.Wait()

		if err := app.Background(t.Context(), "after", block); err != nil {
			t.Errorf("Background() = %v once a slot is free, want nil", err)
		}
	})

	// The defaults are bounded too.
	app := newBackgroundApp(t, nil, io.Discard)
	if app.background.limit != 64 || app.background.timeout != 30*time.Second {
		t.Errorf("defaults = %d tasks, %v, want 64, 30s", app.background.limit, app.background.timeout)
	}
}

func TestBackgroundConfigIsChecked(t *testing.T) {
	t.Parallel()

	for key, value := range map[string]string{
		"BACKGROUND_CONCURRENCY": "0",
		"BACKGROUND_TIMEOUT":     "0s",
	} {
		_, err := New(WithSource(testSource(map[string]string{key: value})), WithLogger(discardLogger()))
		if err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("New(%s=%s) = %v, want an error naming it", key, value, err)
		}
	}
}

func TestShutdownDrainsBackgroundTasks(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		rec := &recorder{}
		app := newBackgroundApp(t, nil, io.Discard)
		app.OnShutdown(func(context.Context) error { rec.add("db closed"); return nil })

		err := app.Background(t.Context(), "slow", func(ctx context.Context) error {
			time.Sleep(time.Second)
			rec.add("task done")

			return ctx.Err()
		})
		if err != nil {
			t.Fatal(err)
		}

		done := make(chan error)
		go func() { done <- app.Shutdown(t.Context()) }()

		synctest.Wait()

		late := app.Background(t.Context(), "late", func(context.Context) error {
			t.Error("a task started during the shutdown")
			return nil
		})
		if !errors.Is(late, ErrBackgroundClosed) {
			t.Errorf("Background() during shutdown = %v, want ErrBackgroundClosed", late)
		}

		if err := <-done; err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}

		if want, got := []string{"task done", "db closed"}, rec.get(); !slices.Equal(got, want) {
			t.Errorf("order = %v, want %v", got, want)
		}

		if err := app.Background(t.Context(), "after", func(context.Context) error { return nil }); !errors.Is(
			err, ErrBackgroundClosed) {
			t.Errorf("Background() after shutdown = %v, want ErrBackgroundClosed", err)
		}
	})
}

func TestShutdownCancelsBackgroundTasksAtTheLimit(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		app := newBackgroundApp(t, nil, io.Discard)

		var cancelled atomic.Bool

		err := app.Background(t.Context(), "stuck", func(ctx context.Context) error {
			<-ctx.Done()
			cancelled.Store(errors.Is(ctx.Err(), context.Canceled))

			return ctx.Err()
		})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()

		if err := app.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Shutdown() = %v, want context.DeadlineExceeded", err)
		}

		synctest.Wait()

		if !cancelled.Load() {
			t.Error("the task was not cancelled")
		}
	})
}

// Requests that finish while the server drains still get their work, and
// the last tick sees it.
func TestRunDrainsBackgroundAfterTheRunners(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		rec := &recorder{}

		var app *App

		app = newBackgroundApp(t, nil, io.Discard,
			WithRunner("server", RunnerFunc(func(ctx context.Context) error {
				<-ctx.Done()

				return app.Background(context.WithoutCancel(ctx), "count", func(context.Context) error {
					time.Sleep(time.Second)
					rec.add("counted")

					return nil
				})
			})),
			WithRunner("flush", Tick(time.Hour, func(ctx context.Context) error {
				rec.add("flushed")

				// The final run may still use it.
				return app.Background(ctx, "after-flush", func(context.Context) error {
					rec.add("after flush")
					return nil
				})
			}, TickOnStop())))
		stop := startApp(t, app)

		synctest.Wait()

		if err := stop(); err != nil {
			t.Fatalf("Run() = %v", err)
		}

		if want, got := []string{"counted", "flushed", "after flush"}, rec.get(); !slices.Equal(got, want) {
			t.Errorf("order = %v, want %v", got, want)
		}
	})
}

// Background does not know about transactions: it starts at once. The
// after-commit form is Tx.AfterCommit.
func TestBackgroundAndTransactions(t *testing.T) {
	t.Parallel()

	db, err := database.Open(t.Context(), "sqlite:"+filepath.ToSlash(filepath.Join(t.TempDir(), "app.db")))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	app := newBackgroundApp(t, nil, io.Discard)

	var (
		mu  sync.Mutex
		ran []string
	)

	note := func(name string) func(context.Context) error {
		return func(context.Context) error {
			mu.Lock()
			defer mu.Unlock()

			ran = append(ran, name)

			return nil
		}
	}
	after := func(name string) func(context.Context) {
		return func(ctx context.Context) {
			if err := app.Background(ctx, name, note(name)); err != nil {
				t.Error(err)
			}
		}
	}

	rollback := errors.New("rollback")

	for _, result := range []error{nil, rollback} {
		name := "committed"
		if result != nil {
			name = "rolled back"
		}

		err := db.Tx(t.Context(), func(tx *database.Tx) error {
			tx.AfterCommit(after("after commit of " + name))

			if err := app.Background(t.Context(), name, note("inside "+name)); err != nil {
				return err
			}

			// It runs while the transaction is still open.
			if err := app.WaitBackground(t.Context()); err != nil {
				return err
			}

			mu.Lock()
			defer mu.Unlock()

			if !slices.Contains(ran, "inside "+name) || slices.Contains(ran, "after commit of "+name) {
				t.Errorf("before the commit ran = %v", ran)
			}

			return result
		})
		if !errors.Is(err, result) {
			t.Fatalf("Tx() = %v, want %v", err, result)
		}

		if err := app.WaitBackground(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	want := []string{"inside committed", "after commit of committed", "inside rolled back"}
	if !slices.Equal(ran, want) {
		t.Errorf("ran = %v, want %v", ran, want)
	}
}

func TestBackgroundConcurrentUse(t *testing.T) {
	t.Parallel()

	app := newBackgroundApp(t, map[string]string{"BACKGROUND_CONCURRENCY": "8"}, io.Discard)

	var accepted, ran, running, over atomic.Int64

	var wg sync.WaitGroup

	for range 200 {
		wg.Go(func() {
			err := app.Background(t.Context(), "n", func(context.Context) error {
				if running.Add(1) > 8 {
					over.Add(1)
				}

				ran.Add(1)
				running.Add(-1)

				return nil
			})

			switch {
			case err == nil:
				accepted.Add(1)
			case !errors.Is(err, ErrBackgroundFull) && !errors.Is(err, ErrBackgroundClosed):
				t.Error(err)
			}
		})
	}

	wg.Go(func() {
		if err := app.WaitBackground(t.Context()); err != nil {
			t.Error(err)
		}
	})
	wg.Go(func() {
		if err := app.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
	})
	wg.Wait()

	// A second wait covers the calls that were accepted before the close.
	if err := app.WaitBackground(t.Context()); err != nil {
		t.Fatal(err)
	}

	if accepted.Load() != ran.Load() || over.Load() != 0 {
		t.Errorf("accepted %d, ran %d, %d above the limit", accepted.Load(), ran.Load(), over.Load())
	}
}
