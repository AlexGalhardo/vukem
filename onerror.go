package vukem

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/AlexGalhardo/vukem/errs"
	"github.com/AlexGalhardo/vukem/queue"
	"github.com/AlexGalhardo/vukem/web"
)

// ErrorSource identifies which subsystem reported an [ErrorEvent].
const (
	ErrorSourceHTTP  = "http"
	ErrorSourcePanic = "panic"
	ErrorSourceQueue = "queue"
	ErrorSourceApp   = "app"
)

// ErrorEvent describes an unexpected failure observed across the HTTP layer
// (5xx responses and recovered panics), the job queue (failed attempts), or
// explicit [App.ReportError] calls. Vukem stays agnostic about storage and
// transport: applications decide whether to redact and save locally or ship
// to an external error tracker.
type ErrorEvent struct {
	// Source is one of ErrorSourceHTTP, ErrorSourcePanic, ErrorSourceQueue,
	// or ErrorSourceApp (or a custom subsystem tag).
	Source string
	// Err is the underlying error.
	Err error
	// Status is the HTTP status code when Source is ErrorSourceHTTP or
	// ErrorSourcePanic (0 otherwise).
	Status int
	// Method, Route and RequestID identify the HTTP request when present.
	Method    string
	Route     string
	RequestID string
	// Job, Queue, JobID and Final identify a failed queue job when Source is
	// ErrorSourceQueue.
	Job   string
	Queue string
	JobID string
	Final bool
	// Panic holds the recovered panic value when reported explicitly.
	Panic any
	// Stack holds an optional stack trace when captured.
	Stack []byte
	// At is the timestamp of the failure (defaults to app.Now()).
	At time.Time
}

// ErrorHook receives unexpected failures registered with [WithOnError] or
// [App.OnError].
type ErrorHook func(ctx context.Context, ev ErrorEvent)

// WithOnError registers a global error hook at build time. Multiple hooks run
// in registration order; a panic inside a hook is recovered and logged.
func WithOnError(fn ErrorHook) Option {
	return func(o *options) error {
		if fn == nil {
			return errors.New("vukem: WithOnError needs a non-nil hook")
		}

		o.errorHooks = append(o.errorHooks, fn)

		return nil
	}
}

// OnError registers a global error hook covering HTTP 5xx errors, recovered
// HTTP panics, failed queue jobs, and explicit [App.ReportError] calls.
// Passing nil is a no-op.
func (a *App) OnError(fn ErrorHook) {
	if fn == nil {
		return
	}

	a.mu.Lock()
	a.errorHooks = append(a.errorHooks, fn)
	a.mu.Unlock()
}

// ReportError dispatches ev to every hook registered with [WithOnError] or
// [App.OnError]. Panics inside a hook are recovered so telemetry never brings
// down the application.
func (a *App) ReportError(ctx context.Context, ev ErrorEvent) {
	if a == nil {
		return
	}

	a.mu.Lock()
	hooks := slices.Clone(a.errorHooks)
	a.mu.Unlock()

	if len(hooks) == 0 {
		return
	}

	if ev.Source == "" {
		ev.Source = ErrorSourceApp
	}

	if ev.At.IsZero() {
		ev.At = a.Now()
	}

	if ctx == nil {
		ctx = context.Background()
	}

	for _, hook := range hooks {
		a.runErrorHook(ctx, hook, ev)
	}
}

func (a *App) runErrorHook(ctx context.Context, hook ErrorHook, ev ErrorEvent) {
	defer func() {
		if p := recover(); p != nil && a.Log != nil {
			a.Log.ErrorContext(ctx, "vukem: error hook panicked", "source", ev.Source, "panic", fmt.Sprint(p))
		}
	}()

	hook(ctx, ev)
}

func (a *App) installHTTPErrorHook() {
	a.errorHookOnce.Do(func() {
		services := a.Router.Services()
		inner := services.Errors
		if inner == nil {
			inner = web.DefaultErrorHandler
		}

		services.Errors = func(c *web.Ctx, err error) {
			status := errs.Status(err)
			if status >= http.StatusInternalServerError {
				source := ErrorSourceHTTP
				if isRecoveredPanic(err) {
					source = ErrorSourcePanic
				}

				route := c.RouteName()
				if route == "" && c.Request() != nil {
					route = c.Request().Pattern
				}

				method := ""
				if c.Request() != nil {
					method = c.Request().Method
				}

				a.ReportError(c.Context(), ErrorEvent{
					Source:    source,
					Err:       err,
					Status:    status,
					Method:    method,
					Route:     route,
					RequestID: web.RequestID(c.Context()),
				})
			}

			inner(c, err)
		}
	})
}

func isRecoveredPanic(err error) bool {
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		if strings.HasPrefix(cur.Error(), "panic: ") {
			return true
		}
	}

	return false
}

type appErrorQueueObserver struct {
	app *App
}

func (o appErrorQueueObserver) ObserveJob(ctx context.Context, e queue.JobEvent) {
	if e.Status != queue.JobFailed || e.Err == nil {
		return
	}

	o.app.ReportError(ctx, ErrorEvent{
		Source: ErrorSourceQueue,
		Err:    e.Err,
		Job:    e.Kind,
		Queue:  e.Queue,
		JobID:  e.ID,
		Final:  e.Final,
	})
}
