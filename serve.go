package vukem

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/AlexGalhardo/vukem/sse"
)

// ErrWarmupRun is returned by Boot (and so Run) on a KindWarmup app: it is
// built only to read its routes and may lack APP_KEY, so it never opens
// connections or serves. Never expose a warmup app's Router or Handler.
var ErrWarmupRun = errors.New("vukem: a warmup app cannot boot or run")

// Run boots the app, starts every runner and blocks until ctx is cancelled
// or a runner fails; then it shuts everything down gracefully within
// SHUTDOWN_TIMEOUT. A cancelled ctx is a clean exit (nil error). Runners
// that have not returned SHUTDOWN_TIMEOUT (plus three seconds) after the
// cancel are logged and left behind: shutdown hooks and providers run
// anyway, so one runner ignoring ctx cannot hold the process forever.
func (a *App) Run(ctx context.Context) error {
	if err := a.Boot(ctx); err != nil {
		return err
	}

	if a.Kind == KindWeb && !a.noHTTP {
		r, err := a.httpRunner()
		if err != nil {
			// Boot succeeded, so everything it started must be stopped.
			shutCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), a.Config.ShutdownTimeout)
			defer stop()

			return errors.Join(err, a.Shutdown(shutCtx))
		}

		a.AddRunner("http", r)
	}

	a.mu.Lock()
	runners := slices.Clone(a.runners)
	a.mu.Unlock()

	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
		running  = map[string]int{}
	)

	for _, r := range runners {
		running[r.name]++

		if t, ok := r.runner.(*tickRunner); ok {
			t.log = a.Log.With("runner", r.name)
		}
	}

	for _, r := range runners {
		wg.Go(func() {
			err := r.runner.Run(runCtx)

			errMu.Lock()
			defer errMu.Unlock()

			running[r.name]--
			if running[r.name] == 0 {
				delete(running, r.name)
			}

			if err != nil && !errors.Is(err, context.Canceled) {
				if firstErr == nil {
					firstErr = fmt.Errorf("vukem: runner %s: %w", r.name, err)
				}

				cancel(err)
			}
		})
	}

	<-runCtx.Done()
	a.Log.InfoContext(ctx, "shutting down", "cause", context.Cause(runCtx))

	// Runners observe runCtx and stop on their own; wait for them first.
	cancel(nil)

	if !waitTimeout(&wg, a.Config.ShutdownTimeout+runnerGrace) {
		errMu.Lock()
		stuck := slices.Sorted(maps.Keys(running))
		errMu.Unlock()

		a.Log.ErrorContext(ctx, "runners still running after SHUTDOWN_TIMEOUT: shutting down without them",
			"runners", stuck, "shutdown_timeout", a.Config.ShutdownTimeout)
	}

	shutCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), a.Config.ShutdownTimeout)
	defer stop()

	errMu.Lock()
	runErr := firstErr
	errMu.Unlock()

	// Nothing else runs now but what AfterStop finishes, so it sees the last
	// requests, and their background tasks, with the database still open.
	// Shutdown reports the tasks that outlive the limit.
	_ = a.background.wait(shutCtx)

	afterErr := a.afterStop(shutCtx, runners)

	return errors.Join(runErr, afterErr, a.Shutdown(shutCtx))
}

// afterStop calls every AfterStopper runner and waits for them until ctx is
// done.
func (a *App) afterStop(ctx context.Context, runners []namedRunner) error {
	var wg sync.WaitGroup

	errs := make([]error, len(runners))

	for i, r := range runners {
		s, ok := r.runner.(AfterStopper)
		if !ok {
			continue
		}

		wg.Go(func() {
			done := make(chan error, 1)
			go func() { done <- s.AfterStop(ctx) }()

			var err error

			select {
			case err = <-done:
			case <-ctx.Done():
				err = fmt.Errorf("still running: %w", ctx.Err())
			}

			if err != nil {
				errs[i] = fmt.Errorf("vukem: runner %s: after stop: %w", r.name, err)
				a.Log.ErrorContext(ctx, "runner failed after stopping", "runner", r.name, "err", err)
			}
		})
	}

	wg.Wait()

	return errors.Join(errs...)
}

// runnerGrace lets runners that stop at SHUTDOWN_TIMEOUT themselves (the
// HTTP drain, the scheduler, the queue worker) return before Run stops
// waiting for them.
const runnerGrace = 3 * time.Second

// waitTimeout waits for wg up to d and reports whether it finished.
func waitTimeout(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()

	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

// Shutdown waits for the background work of the app ([App.Background], cache
// refreshes), then runs shutdown hooks and providers' Shutdown in reverse
// order. It is idempotent.
func (a *App) Shutdown(ctx context.Context) error {
	a.mu.Lock()
	if a.shutdown {
		a.mu.Unlock()
		return nil
	}

	a.shutdown = true
	hooks := slices.Clone(a.hooks)
	a.mu.Unlock()

	errs := []error{a.drain(ctx)}

	for _, fn := range slices.Backward(hooks) {
		if err := fn(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	for _, p := range slices.Backward(a.providers) {
		s, ok := p.(Shutdowner)
		if !ok || !runsIn(p, a.Kind) || a.Kind == KindWarmup {
			continue
		}

		if err := s.Shutdown(ctx, a); err != nil {
			errs = append(errs, fmt.Errorf("vukem: shutdown %T: %w", p, err))
		}
	}

	return errors.Join(errs...)
}

// Server timeouts applied by NewHTTPServer. Zero timeouts are never used
// (Slowloris protection, docs/security.md A02).
const (
	DefaultReadHeaderTimeout = 10 * time.Second
	DefaultReadTimeout       = 30 * time.Second
	DefaultWriteTimeout      = 60 * time.Second
	DefaultIdleTimeout       = 120 * time.Second
	// DefaultMaxHeaderBytes is 64 KiB, not Go's 1 MiB
	// (http.DefaultMaxHeaderBytes, which is only the ceiling
	// HTTP_MAX_HEADER_BYTES accepts): it bounds the
	// memory each connection can make the server buffer, and is still far
	// above what browsers send and common proxies forward (nginx 8 KiB per
	// line, Node.js 16 KiB in total). HTTP_MAX_HEADER_BYTES overrides it.
	DefaultMaxHeaderBytes = 64 << 10
)

// minMaxHeaderBytes is the smallest HTTP_MAX_HEADER_BYTES accepted: below
// it ordinary browser requests with a few cookies fail.
const minMaxHeaderBytes = 4 << 10

// HTTPServer runs an *http.Server as a Runner with graceful shutdown.
type HTTPServer struct {
	Server *http.Server
	// ShutdownTimeout bounds the graceful drain of in-flight requests.
	ShutdownTimeout time.Duration
	// Listener, when set, is used instead of listening on Server.Addr and
	// served as given: Server.TLSConfig turns on TLS only for a listener Run
	// opens itself, so wrap a TLS Listener with tls.NewListener.
	Listener net.Listener
	// Ready, when set, receives the bound address once listening.
	Ready chan<- string

	// onListen runs with the bound address once listening, before Ready.
	onListen func(addr string)
}

// NewHTTPServer returns an HTTPServer for handler on addr with secure
// timeouts.
func NewHTTPServer(addr string, handler http.Handler) *HTTPServer {
	return &HTTPServer{
		Server: &http.Server{
			Addr:              addr,
			Handler:           handler,
			ReadHeaderTimeout: DefaultReadHeaderTimeout,
			ReadTimeout:       DefaultReadTimeout,
			WriteTimeout:      DefaultWriteTimeout,
			IdleTimeout:       DefaultIdleTimeout,
			MaxHeaderBytes:    DefaultMaxHeaderBytes,
		},
		ShutdownTimeout: 15 * time.Second,
	}
}

// Run listens and serves until ctx is done, then drains in-flight requests.
func (s *HTTPServer) Run(ctx context.Context) error {
	ln := s.Listener
	if ln == nil {
		var err error

		var lc net.ListenConfig
		if ln, err = lc.Listen(ctx, "tcp", s.Server.Addr); err != nil {
			return err
		}
	}

	// In-flight handlers observe the base context; it is not cancelled on
	// shutdown so requests can finish, but carries the app's values.
	// Server-sent event streams end when shutdown starts, so Shutdown does
	// not wait on connections that never finish by themselves.
	stopping := make(chan struct{})
	s.Server.RegisterOnShutdown(sync.OnceFunc(func() { close(stopping) }))

	base := sse.WithShutdown(context.WithoutCancel(ctx), stopping)
	s.Server.BaseContext = func(net.Listener) context.Context { return base }

	if s.onListen != nil {
		s.onListen(ln.Addr().String())
	}

	if s.Ready != nil {
		s.Ready <- ln.Addr().String()
	}

	errc := make(chan error, 1)

	go func() {
		if s.Listener == nil && s.Server.TLSConfig != nil {
			// Certificates come from TLSConfig; ServeTLS adds ALPN h2 per Protocols.
			errc <- s.Server.ServeTLS(ln, "", "")
		} else {
			errc <- s.Server.Serve(ln)
		}
	}()

	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}

		return err
	case <-ctx.Done():
	}

	shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.ShutdownTimeout)
	defer cancel()

	if err := s.Server.Shutdown(shutCtx); err != nil {
		// Handlers still running would outlive the providers Run shuts down
		// next (the database pool): closing the connections cancels them.
		_ = s.Server.Close()

		return fmt.Errorf("vukem: http drain timed out after %s, open connections closed: %w", s.ShutdownTimeout, err)
	}

	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}

	return nil
}

// BuildFunc builds the application; bootstrap.New implements it.
type BuildFunc func(opts ...Option) (*App, error)

// RunMain is the testable body of main: it builds the app with the given
// environment and runs the command in args (default "serve", see [WithDefaultCommand]). A command can fail with an [*ExitError], which carries
// the exit code Main uses (bench:run uses 3 and 4): a caller that runs RunMain itself must read the code from it.
func RunMain(ctx context.Context, args []string, getenv func(string) (string, bool), build BuildFunc,
	opts ...Option,
) error {
	cmd, rest := defaultCommandOf(opts), []string(nil)
	if len(args) > 1 {
		cmd, rest = args[1], args[2:]
	}

	if cmd == keyGenerateName {
		return runKeyGenerate(rest, opts)
	}

	// Like key:generate, bench:run is resolved before build: it builds the app itself, on its own database.
	if cmd == benchRunName {
		return runBench(ctx, rest, getenv, build, opts, stdinIsTerminal())
	}

	if handled, err := dispatchBeforeBuild(ctx, cmd, rest, opts); handled {
		return err
	}

	base := []Option{WithEnv(osDirFS("."), getenv)}
	switch {
	case isWarmupCommand(cmd):
		base = append(base, WithKind(KindWarmup))
	case cmd != "serve":
		base = append(base, WithKind(KindConsole), withDeferMissingKey())
	}

	app, err := build(append(base, opts...)...)
	if err != nil {
		return unknownIfUnbuilt(cmd, opts, err)
	}

	switch cmd {
	case "serve":
		if err := serveFlags(app, rest); err != nil {
			return err
		}

		return app.Run(ctx)
	default:
		return runCommand(ctx, app, cmd, rest)
	}
}

// Main runs the application from os.Args and the process environment and
// returns the exit code. Use it as: func main() { os.Exit(vukem.Main(bootstrap.New)) }.
func Main(build BuildFunc) int {
	return MainWith(build)
}

// MainWith is Main with Options passed to build (which must forward them to
// New), e.g. WithVersion or WithReady:
//
//	func main() { os.Exit(vukem.MainWith(bootstrap.New, vukem.WithVersion(version))) }
func MainWith(build BuildFunc, opts ...Option) int {
	ctx, stop := signalContext()
	defer stop()

	err := RunMain(ctx, osArgs(), lookupEnv, build, opts...)
	reportError(stderr(), err)

	return exitCodeOf(err)
}

// reportError prints err to w, except a usage error (already explained) and
// an [*ExitError] without a cause returned as is, which sets the exit code and
// nothing else. A wrapped one keeps the context its wrapper added.
func reportError(w io.Writer, err error) {
	if err == nil || errors.Is(err, errUsage) {
		return
	}

	if ee, ok := err.(*ExitError); ok && ee.Err == nil { //nolint:errorlint // only the top-level error is silent
		return
	}

	fmt.Fprintln(w, err)
}
