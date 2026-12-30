package vukem_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	vukem "github.com/AlexGalhardo/vukem"
	"github.com/AlexGalhardo/vukem/config"
	"github.com/AlexGalhardo/vukem/errs"
	"github.com/AlexGalhardo/vukem/middleware"
	"github.com/AlexGalhardo/vukem/queue"
	"github.com/AlexGalhardo/vukem/router"
	"github.com/AlexGalhardo/vukem/web"
)

type failJob struct{}

func (failJob) Kind() string { return "fail.job" }

func TestAppOnErrorCoversHTTPPanicQueueAndDirectReports(t *testing.T) {
	t.Parallel()

	var (
		mu     sync.Mutex
		events []vukem.ErrorEvent
	)

	record := func(_ context.Context, ev vukem.ErrorEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	app, err := vukem.New(
		vukem.WithSource(config.MapSource(map[string]string{
			"APP_ENV":          "test",
			"APP_KEY":          config.GenerateKey(),
			"QUEUE_CONNECTION": "sync",
		})),
		vukem.WithKind(vukem.KindTest),
		vukem.WithoutHTTP(),
		vukem.WithOnError(record),
		vukem.WithOnError(func(_ context.Context, _ vukem.ErrorEvent) {
			panic("hook panic must be recovered")
		}),
		vukem.WithJobs(queue.Handle(func(_ context.Context, _ failJob) error {
			return fmt.Errorf("job boom: %w", queue.ErrPermanent)
		})),
		vukem.WithRoutes(func(r *router.Router, _ *vukem.App) error {
			r.UseServer(middleware.Recover(), middleware.RequestID())
			r.Get("/client-err", func(_ *web.Ctx) error {
				return errs.New(http.StatusNotFound, "missing")
			})
			r.Get("/server-err", func(_ *web.Ctx) error {
				return errors.New("db down")
			}).Name("server.err")
			r.Get("/panic-err", func(_ *web.Ctx) error {
				panic("unexpected crash")
			})

			return nil
		}),
	)
	if err != nil {
		t.Fatalf("vukem.New() = %v", err)
	}
	t.Cleanup(func() { _ = app.Shutdown(context.Background()) })

	h, err := app.Handler()
	if err != nil {
		t.Fatalf("app.Handler() = %v", err)
	}

	// 404 must NOT trigger OnError.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/client-err", http.NoBody))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /client-err = %d, want 404", rec.Code)
	}

	// 500 triggers ErrorSourceHTTP.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/server-err", http.NoBody))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("GET /server-err = %d, want 500", rec.Code)
	}

	// Panic triggers ErrorSourcePanic.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/panic-err", http.NoBody))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("GET /panic-err = %d, want 500", rec.Code)
	}

	// Failed queue job triggers ErrorSourceQueue.
	q, err := app.Queue()
	if err != nil {
		t.Fatalf("app.Queue() = %v", err)
	}
	if err := q.Dispatch(t.Context(), failJob{}); err == nil {
		t.Fatal("Dispatch(fail.job) = nil, want error")
	}

	// Explicit ReportError triggers ErrorSourceApp.
	app.ReportError(t.Context(), vukem.ErrorEvent{Err: errors.New("desktop crash")})

	mu.Lock()
	got := append([]vukem.ErrorEvent(nil), events...)
	mu.Unlock()

	if len(got) != 4 {
		t.Fatalf("OnError events len = %d, want 4 (%+v)", len(got), got)
	}
	if got[0].Source != vukem.ErrorSourceHTTP || got[0].Status != 500 || got[0].Route != "server.err" {
		t.Errorf("event[0] = %+v, want http 500 server.err", got[0])
	}
	if got[1].Source != vukem.ErrorSourcePanic || got[1].Status != 500 {
		t.Errorf("event[1] = %+v, want panic 500", got[1])
	}
	if got[2].Source != vukem.ErrorSourceQueue || got[2].Job != "fail.job" {
		t.Errorf("event[2] = %+v, want queue fail.job", got[2])
	}
	if got[3].Source != vukem.ErrorSourceApp || got[3].Err == nil || got[3].At.IsZero() {
		t.Errorf("event[3] = %+v, want app event with timestamp", got[3])
	}
}
