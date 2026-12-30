// Package vukemtest is Vukem's testing toolkit: boot an app for a test with
// an isolated in-memory database, send in-process HTTP requests with a
// fluent client, and assert on responses, sessions and the database.
//
//	func TestCreatePost(t *testing.T) {
//		app := vukemtest.New(t, bootstrap.New)
//
//		app.Client(t).
//			PostForm("/posts", url.Values{"title": {"Hello"}}).
//			AssertRedirect("/posts").
//			AssertSessionHas("success")
//
//		vukemtest.AssertDatabaseHas(t, app, "posts", map[string]any{"title": "Hello"})
//	}
//
// [New] returns an [App] wrapping the booted app, its handler and fakes
// (mail through [App.Mails], social logins through [FakeSocial]); a
// [Client] sends requests and returns a [Response] with Assert helpers;
// [FakeClock] controls time in tests.
//
// See https://github.com/AlexGalhardo/vukem/blob/main/docs/testing.md.
package vukemtest

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	vukem "github.com/AlexGalhardo/vukem"
	"github.com/AlexGalhardo/vukem/config"
	"github.com/AlexGalhardo/vukem/mail"
	"github.com/AlexGalhardo/vukem/social"
)

// App is an application booted for one test.
type App struct {
	*vukem.App

	t       testing.TB
	handler http.Handler
	logs    *logBuffer
}

// Options tune New.
type Options struct {
	// Env adds or overrides configuration values. It beats the test defaults
	// and any default the app sets with vukem.WithEnvDefaults. SESSION_DRIVER
	// is "cookie" unless one of them sets it.
	Env map[string]string
	// Clock replaces the app clock (see FakeClock).
	Clock func() time.Time
	// SkipMigrations does not run registered migrations.
	SkipMigrations bool
	// SchemaCache copies a pre-migrated SQLite template database into the
	// test's temporary directory instead of running migrations from scratch
	// on every test (ignored when Env sets DATABASE_URL or SkipMigrations is
	// true).
	SchemaCache *SchemaCache
	// AppOptions are extra vukem options passed to build.
	AppOptions []vukem.Option
}

var nonWord = regexp.MustCompile(`\W+`)

// New builds the app with build (usually bootstrap.New) in the test
// environment: APP_ENV=test, a random APP_KEY, a private in-memory SQLite
// database, MAIL_MAILER=array, temporary STORAGE_DIR and UPLOADS_DIR
// directories, and no HTTP listener. Registered migrations run, and the app
// shuts down in t.Cleanup. Any build, boot or migration error fails the
// test; use [Build] to assert on it instead.
func New(tb testing.TB, build vukem.BuildFunc, opts ...Options) *App {
	tb.Helper()

	app, err := Build(tb, build, opts...)
	if err != nil {
		tb.Fatalf("%v", err)
	}

	return app
}

// Build is [New] returning the build, boot, migration or route error
// instead of failing the test, so a test can check that a bad
// configuration fails closed. It applies the same test defaults.
func Build(tb testing.TB, build vukem.BuildFunc, opts ...Options) (*App, error) {
	tb.Helper()

	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}

	logs := &logBuffer{}

	env := map[string]string{
		"APP_ENV": "test",
		"APP_KEY": config.GenerateKey(),
		"DATABASE_URL": "file:" + nonWord.ReplaceAllString(
			tb.Name(),
			"_",
		) + "_" + rand.Text()[:8] + "?mode=memory&cache=shared",
		"MAIL_MAILER": "array",
	}
	maps.Copy(env, o.Env)

	usedSchemaCache := false
	if o.SchemaCache != nil && !o.SkipMigrations {
		if _, hasURL := o.Env["DATABASE_URL"]; !hasURL {
			clonedURL, cloneErr := o.SchemaCache.cloneInto(tb.Context(), tb.TempDir(), o.AppOptions)
			if cloneErr != nil {
				return nil, cloneErr
			}

			env["DATABASE_URL"] = clonedURL
			usedSchemaCache = true
		}
	}

	// Isolate local storage paths to test-owned temp directories so tests
	// never pollute the working directory or fail on read-only mounts.
	// Allocated before registering app.Shutdown so Shutdown closes any
	// os.Root handles before TempDir cleanup removes the directories.
	if _, ok := env["STORAGE_DIR"]; !ok {
		env["STORAGE_DIR"] = tb.TempDir()
	}

	if _, ok := env["UPLOADS_DIR"]; !ok {
		env["UPLOADS_DIR"] = tb.TempDir()
	}

	// A default, not a value: a default the app sets with WithEnvDefaults
	// replaces it, and an explicit Options.Env entry beats both.
	src := config.MapSource(env)
	src.SetDefaults(map[string]string{"SESSION_DRIVER": "cookie"})

	appOpts := []vukem.Option{
		vukem.WithSource(src),
		vukem.WithKind(vukem.KindTest),
		vukem.WithoutHTTP(),
		vukem.WithLogOutput(logs),
		vukem.WithStdout(io.Discard),
	}

	if o.Clock != nil {
		appOpts = append(appOpts, vukem.WithClock(o.Clock))
	}

	app, err := build(append(appOpts, o.AppOptions...)...)
	if err != nil {
		return nil, fmt.Errorf("vukemtest: build app: %w", err)
	}

	tb.Cleanup(func() { _ = app.Shutdown(context.Background()) })

	if err := app.Boot(tb.Context()); err != nil {
		return nil, fmt.Errorf("vukemtest: boot: %w", err)
	}

	if !o.SkipMigrations && !usedSchemaCache {
		m, err := app.Migrator()
		if err != nil {
			return nil, fmt.Errorf("vukemtest: open database: %w", err)
		}

		if _, err := m.Up(tb.Context()); err != nil {
			return nil, fmt.Errorf("vukemtest: migrate: %w", err)
		}
	}

	h, err := app.Handler()
	if err != nil {
		return nil, fmt.Errorf("vukemtest: routes: %w", err)
	}

	return &App{App: app, t: tb, handler: h, logs: logs}, nil
}

// Logs returns the app's log output so far, as text. It keeps only the last
// 64 KiB, so assert on a specific message rather than on the whole log.
func (a *App) Logs() string {
	return a.logs.String()
}

// Mails returns the in-memory mail transport (MAIL_MAILER=array, the
// default in tests) to assert on sent messages.
func (a *App) Mails() *mail.Array {
	a.t.Helper()

	m, err := a.Mailer()
	if err != nil {
		a.t.Fatalf("vukemtest: mailer: %v", err)
	}

	arr, ok := m.Transport().(*mail.Array)
	if !ok {
		a.t.Fatalf("vukemtest: mail transport is %T, not *mail.Array", m.Transport())
	}

	return arr
}

// FakeSocial returns Options.Env entries that make apps scaffolded with
// install:auth --social sign in u through a fake provider (test apps only).
func FakeSocial(u social.User) map[string]string {
	verified := "false"
	if u.EmailVerified {
		verified = "true"
	}

	return map[string]string{
		"SOCIAL_FAKE_ID": u.ID, "SOCIAL_FAKE_EMAIL": u.Email, "SOCIAL_FAKE_NAME": u.Name,
		"SOCIAL_FAKE_EMAIL_VERIFIED": verified,
	}
}

// Handler returns the compiled HTTP handler.
func (a *App) Handler() http.Handler { return a.handler }

// RefreshDatabase drops every table and re-runs the migrations.
func (a *App) RefreshDatabase(tb testing.TB) {
	tb.Helper()

	m, err := a.Migrator()
	if err != nil {
		tb.Fatalf("vukemtest: %v", err)
	}

	if _, err := m.Fresh(tb.Context()); err != nil {
		tb.Fatalf("vukemtest: refresh database: %v", err)
	}
}

// FakeClock is a controllable clock; pass clock.Now as Options.Clock.
type FakeClock struct {
	mu  sync.Mutex
	now time.Time
}

// NewFakeClock returns a clock fixed at start.
func NewFakeClock(start time.Time) *FakeClock { return &FakeClock{now: start} }

// Now returns the clock's time.
func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

// Advance moves the clock forward.
func (c *FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = c.now.Add(d)
}

// Set moves the clock to t.
func (c *FakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = t
}

// AssertDatabaseHas fails unless a row of table matches every column value.
func AssertDatabaseHas(tb testing.TB, app *App, table string, where map[string]any) {
	tb.Helper()

	if n := countRows(tb, app, table, where); n == 0 {
		tb.Fatalf("vukemtest: no row in %s matches %v", table, where)
	}
}

// AssertDatabaseMissing fails if a row of table matches every column value.
func AssertDatabaseMissing(tb testing.TB, app *App, table string, where map[string]any) {
	tb.Helper()

	if n := countRows(tb, app, table, where); n != 0 {
		tb.Fatalf("vukemtest: %d row(s) in %s match %v, want none", n, table, where)
	}
}

// AssertDatabaseCount fails unless table has exactly n rows.
func AssertDatabaseCount(tb testing.TB, app *App, table string, n int64) {
	tb.Helper()

	if got := countRows(tb, app, table, nil); got != n {
		tb.Fatalf("vukemtest: %s has %d rows, want %d", table, got, n)
	}
}

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func countRows(tb testing.TB, app *App, table string, where map[string]any) int64 {
	tb.Helper()

	db, err := app.DB()
	if err != nil {
		tb.Fatalf("vukemtest: %v", err)
	}

	if !identRe.MatchString(table) {
		tb.Fatalf("vukemtest: invalid table %q", table)
	}

	d := db.Dialect()

	var (
		conds []string
		args  []any
	)

	for _, col := range slices.Sorted(maps.Keys(where)) {
		if !identRe.MatchString(col) {
			tb.Fatalf("vukemtest: invalid column %q", col)
		}

		if where[col] == nil {
			conds = append(conds, d.Quote(col)+" IS NULL")
			continue
		}

		args = append(args, where[col])
		conds = append(conds, d.Quote(col)+" = "+d.Placeholder(len(args)))
	}

	q := "SELECT COUNT(*) FROM " + d.Quote(table)
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}

	var count int64
	if err := db.QueryRowContext(tb.Context(), q, args...).Scan(&count); err != nil {
		tb.Fatalf("vukemtest: count %s: %v", table, err)
	}

	return count
}
