package vukem

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/AlexGalhardo/vukem/router"
	"github.com/AlexGalhardo/vukem/task"
)

// Boot runs every provider's Boot hook once, in order, then the
// WithRoutesAfterBoot functions. Boot is not retryable: later calls return
// the first call's error (nil after a successful boot). A KindWarmup app
// never boots: Boot returns [ErrWarmupRun].
func (a *App) Boot(ctx context.Context) error {
	if a.Kind == KindWarmup {
		return ErrWarmupRun
	}

	a.bootMu.Lock()
	defer a.bootMu.Unlock()

	a.mu.Lock()
	booted := a.booted
	a.booted = true
	a.mu.Unlock()

	if booted {
		return a.bootErr
	}

	a.bootErr = a.boot(ctx)

	return a.bootErr
}

func (a *App) boot(ctx context.Context) error {
	if err := a.checkMailConfig(); err != nil {
		return err
	}

	if err := a.prepareDatabaseQueue(ctx); err != nil {
		return err
	}

	var started []Provider

	for _, p := range a.providers {
		b, ok := p.(Booter)
		if !ok || !runsIn(p, a.Kind) {
			continue
		}

		if err := b.Boot(ctx, a); err != nil {
			return a.unwindBoot(ctx, fmt.Errorf("vukem: boot %T: %w", p, err), started)
		}

		started = append(started, p)
	}

	if err := a.addBootRoutes(); err != nil {
		return a.unwindBoot(ctx, err, started)
	}

	return nil
}

// unwindBoot shuts down the providers whose Boot returned nil, in reverse
// order, after a failed boot, and returns bootErr (joined with any shutdown
// error). The provider that failed is not shut down: it never finished
// booting. Hooks are not run: Run and RunMain never reach them on a boot
// failure, and App.Shutdown would also stop providers that never started.
// A cancelled ctx (the usual cause of a boot failure under a signal) must
// not skip the cleanup, so it runs on a context without the cancellation,
// bounded by SHUTDOWN_TIMEOUT.
func (a *App) unwindBoot(ctx context.Context, bootErr error, started []Provider) error {
	// The unwind is the shutdown: a later App.Shutdown (a deferred call, a
	// test cleanup) must not stop these providers, or the one that failed to
	// boot, again.
	a.mu.Lock()
	a.shutdown = true
	a.mu.Unlock()

	ctx = context.WithoutCancel(ctx)

	if t := a.Config.ShutdownTimeout; t > 0 {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, t)
		defer cancel()
	}

	errs := []error{bootErr}

	for _, p := range slices.Backward(started) {
		s, ok := p.(Shutdowner)
		if !ok {
			continue
		}

		if err := s.Shutdown(ctx, a); err != nil {
			errs = append(errs, fmt.Errorf("vukem: shutdown %T: %w", p, err))
		}
	}

	if len(errs) == 1 {
		return bootErr
	}

	return errors.Join(errs...)
}

// addBootRoutes runs the WithRoutesAfterBoot functions once.
func (a *App) addBootRoutes() error {
	a.mu.Lock()
	fns := a.bootRoutes
	a.bootRoutes = nil
	a.mu.Unlock()

	if len(fns) == 0 {
		return nil
	}

	if a.Router.Compiled() {
		return ErrRoutesCompiled
	}

	for _, fn := range fns {
		if err := a.runBootRoutes(fn); err != nil {
			return err
		}
	}

	return nil
}

// runBootRoutes runs fn. In warmup a panic (typically a nil client that
// only Boot sets) becomes an error naming the cause, so codegen:routes
// reports it instead of crashing.
func (a *App) runBootRoutes(fn func(r *router.Router, app *App) error) (err error) {
	if a.Kind == KindWarmup {
		defer func() {
			if v := recover(); v != nil {
				err = fmt.Errorf("vukem: routes after boot panicked: %v "+
					"(route registration must not use booted services during warmup; "+
					"check app.Kind == vukem.KindWarmup)", v)
			}
		}()
	}

	if err := fn(a.Router, a); err != nil {
		return fmt.Errorf("vukem: routes after boot: %w", err)
	}

	return nil
}

// pendingBootRoutes reports whether WithRoutesAfterBoot functions have not
// run yet.
func (a *App) pendingBootRoutes() bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	return len(a.bootRoutes) > 0
}

// Provider registers services into the App. Register must not perform I/O;
// use Boot for work that needs other services.
type Provider interface {
	Register(app *App) error
}

// NamedProvider is implemented by providers that can only be registered
// once: New fails when two providers report the same non-empty name.
type NamedProvider interface {
	Provider
	Name() string
}

// Booter is implemented by providers that need a boot phase. Boot runs after
// every provider registered.
type Booter interface {
	Boot(ctx context.Context, app *App) error
}

// Shutdowner is implemented by providers that release resources. Shutdown
// runs in reverse provider order.
type Shutdowner interface {
	Shutdown(ctx context.Context, app *App) error
}

// KindFilter limits a provider to some runtime kinds. Providers that do not
// implement it run everywhere.
type KindFilter interface {
	Kinds() []Kind
}

func runsIn(p Provider, k Kind) bool {
	f, ok := p.(KindFilter)
	if !ok {
		return true
	}

	return slices.Contains(f.Kinds(), k)
}

// ProviderFunc adapts a function to a Provider with only a Register phase.
type ProviderFunc func(app *App) error

// Register calls f.
func (f ProviderFunc) Register(app *App) error { return f(app) }

// Runner is a long-running component (HTTP server, queue worker, scheduler).
// Run blocks until ctx is done or the runner fails, and must return after
// releasing its resources.
type Runner interface {
	Run(ctx context.Context) error
}

// RunnerFunc adapts a function to a Runner.
type RunnerFunc func(ctx context.Context) error

// Run calls f.
func (f RunnerFunc) Run(ctx context.Context) error { return f(ctx) }

type namedRunner struct {
	name   string
	runner Runner
}

// AfterStopper is a [Runner] with work left once every runner has returned.
// [App.Run] calls AfterStop after the runners stop (the HTTP server has
// drained) and before the OnShutdown hooks and the providers, so the
// database is still open. ctx is not cancelled and ends with
// SHUTDOWN_TIMEOUT, which the hooks share; a call that outlives it is left
// behind. The runners are called concurrently, and their errors are part of
// Run's error.
type AfterStopper interface {
	Runner
	AfterStop(ctx context.Context) error
}

// TickOption configures [Tick].
type TickOption func(*tickRunner)

// TickOnStop runs the function once more when the app stops, after the
// other runners (see [AfterStopper]), so what they did last is not lost.
func TickOnStop() TickOption {
	return func(t *tickRunner) { t.onStop = true }
}

// TickJitter adds a random delay in [0, d) to each interval, so servers
// that started together spread their runs. It panics when d is negative.
func TickJitter(d time.Duration) TickOption {
	if d < 0 {
		panic(fmt.Sprintf("vukem: TickJitter(%s) must not be negative", d))
	}

	return func(t *tickRunner) { t.jitter = d }
}

// Tick returns a [Runner] that calls fn again and again, for work of this
// process, such as flushing a [cache.Buffer]:
//
//	vukem.WithRunner("flush-views", vukem.Tick(10*time.Second, flushViews, vukem.TickOnStop()))
//
// The first call comes every after the start, and the interval then counts
// from the end of each call, so calls never overlap. An error or a panic is
// logged and the next call still happens. fn gets the runner's context,
// which is cancelled when the app stops.
//
// The ticks of an app run with [App.Run] (serve). Commands such as
// queue:work do not start them. For work that only one server must do, use
// [WithSchedule]. Tick panics on an interval below or equal to zero and on a
// nil fn.
func Tick(every time.Duration, fn func(ctx context.Context) error, opts ...TickOption) Runner {
	if every <= 0 || fn == nil {
		panic(fmt.Sprintf("vukem: Tick(%s) needs a positive interval and a function", every))
	}

	t := &tickRunner{every: every, fn: fn, busy: make(chan struct{}, 1)}
	for _, opt := range opts {
		opt(t)
	}

	return t
}

type tickRunner struct {
	every  time.Duration
	jitter time.Duration
	onStop bool
	fn     func(ctx context.Context) error
	// log is set by App.Run before the runners start.
	log *slog.Logger
	// busy is held while fn runs: the final run never overlaps a periodic
	// one that outlived the shutdown.
	busy chan struct{}
}

// Run implements Runner.
func (t *tickRunner) Run(ctx context.Context) error {
	timer := time.NewTimer(t.delay())
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}

		if ctx.Err() != nil {
			return nil
		}

		t.tick(ctx)
		timer.Reset(t.delay())
	}
}

// tick makes one periodic call and logs its failure.
func (t *tickRunner) tick(ctx context.Context) {
	t.busy <- struct{}{}
	defer func() { <-t.busy }()

	err := task.Run(ctx, t.fn) // a panic becomes an error with its stack
	// A call cut short by the shutdown is not a failure.
	if err != nil && (ctx.Err() == nil || !errors.Is(err, context.Canceled)) {
		t.logger().ErrorContext(ctx, "tick failed", "err", err)
	}
}

// AfterStop implements AfterStopper: the final run of TickOnStop.
func (t *tickRunner) AfterStop(ctx context.Context) error {
	if !t.onStop {
		return nil
	}

	select {
	case t.busy <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("final tick not run, the previous one is still running: %w", ctx.Err())
	}

	defer func() { <-t.busy }()

	return task.Run(ctx, t.fn)
}

func (t *tickRunner) delay() time.Duration {
	if t.jitter == 0 {
		return t.every
	}

	return t.every + rand.N(t.jitter) //nolint:gosec // jitter, not a secret
}

func (t *tickRunner) logger() *slog.Logger {
	return cmp.Or(t.log, slog.Default())
}
