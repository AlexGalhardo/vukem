# Testing

How the framework itself is tested, and the testing toolkit it ships to apps. Decisions `Q1`, `Q2` in [brainstorming.md](brainstorming.md).

## Policy (framework)

- **Every exported feature has tests.** A PR adding a feature without tests is not merged.
- **Coverage gate:** ≥ 80% per package in core (measured on `ubuntu/stable`), ≥ 90% for `router`, `validate` (package `z`), `session`, `orm`, `schema`, `auth`, `config` and the security boundaries `api`, `auth/hash`, `auth/totp`, `authz`, `challenge`, `crypt`, `csrf`, `httpclient`, `middleware`, `ratelimit`, `security/crawlers`, `signed`, `social`, `storage`. `go run ./internal/tools/covergate coverage.out` checks it (also in `task cover`); `cmd/`, `internal/tools`, `internal/bench`, `internal/testutil`, `internal/cli` (covered by e2e tests outside `-short`) and the conformance helpers (`cachetest`, `queuetest`, `storagetest`, `dbtest`, `sessiontest`, `ssetest`, `presencetest`) are exempt. Every other package under `internal/` is production code and holds the 80% gate.
- **Race detector** on in CI (`-race`); Windows contributors may run without it locally (needs cgo).
- **No network, no Docker** in unit tests. Integration tests are behind `//go:build integration`.
- **Assertions:** stdlib `testing` + `github.com/google/go-cmp/cmp`. No testify in core.
- Tests use `t.Context()`, `t.TempDir()`, `t.Setenv` only where unavoidable (prefer injected `getenv`), `t.Parallel()` where safe.
- SQLite files go in `testutil.TempDir(t)` (`internal/testutil`), not `t.TempDir()`: on Windows, Defender and the indexer briefly hold just-written files, so removing the directory can fail with "directory is not empty"; the helper retries the removal for a few seconds. Close the database in a `t.Cleanup` registered after the directory is created.

## Test types

| Type | Location | Command | Notes |
| --- | --- | --- | --- |
| Unit | `*_test.go` next to code | `go test ./...` | Table-driven subtests |
| Example | `example_test.go` | `go test ./...` | Doubles as pkg.go.dev docs |
| Golden | `testdata/*.golden` | `go test ./... -update` | Generators, codemods, error pages, CLI output |
| Fuzz | `Fuzz*` | `go test -fuzz=FuzzX ./router` | Router patterns, `.env` parser, validator tags, multipart |
| Integration | `//go:build integration` | `task test:integration` | Needs `DATABASE_URL`, `MYSQL_URL`, `MARIADB_URL`, `REDIS_URL`, `MONGO_URL`, `S3_ENDPOINT` |
| End-to-end | `internal/cli/cli_test.go` (plus the slow tests in `openapi`, `apidocs`, `contrib/engine`) | `task test:e2e` | `vukem new` → build → boot → HTTP checks; skipped by `-short`, so `task test` stays fast; the CI `Test` job runs them (no `-short`) on all OSes |
| Load tests | Go scenarios (`vukem.BenchScenario`) | `vukem bench`, `./app bench:run --threshold ...` | Throughput and latency of the app, with thresholds and baselines as a CI gate ([performance.md](performance.md#load-testing)) |
| Benchmarks | `Benchmark*` with `b.Loop()` | `task bench` | Router, `web.Ctx`, ORM; comparisons with net/http, chi and echo in `internal/bench` ([performance.md](performance.md)) |

Time-dependent code (sessions, rate limits, queues, scheduler) is tested with `testing/synctest` instead of sleeps.

## Toolkit for apps (package `vukemtest`)

### HTTP client

```go
func TestCreatePost(t *testing.T) {
	app := vukemtest.New(t, bootstrap.New) // APP_ENV=test, private in-memory SQLite, migrations run

	db, err := app.DB()
	if err != nil {
		t.Fatal(err)
	}

	user, err := factories.User.CreateOne(t.Context(), db) // a factory.Factory[models.User]
	if err != nil {
		t.Fatal(err)
	}

	app.Client(t).
		ActingAs("web", user). // user implements AuthID() string
		PostForm("/posts", url.Values{"title": {"Hello"}, "body": {"World"}}).
		AssertRedirectRoute("posts.index").
		AssertFlash("success", "Post created.")

	vukemtest.AssertDatabaseHas(t, app, "posts", map[string]any{"title": "Hello"})
}
```

`vukemtest.New` fails the test on any build, boot or migration error. `vukemtest.Build(t, build, opts...)` applies the same test defaults and returns `(*vukemtest.App, error)` instead, so a test can assert that a bad configuration fails closed (`errors.Is` works on the wrapped error).

Each `app.Client(t)` keeps its own cookie jar between requests. Assertions are methods on the returned `*vukemtest.Response` and chain.

| Group | Methods |
| --- | --- |
| Requests | `Get`, `GetJSON`, `PostForm`, `PostJSON`, `PutJSON`, `PatchJSON`, `Delete`, `Do(method, target, body, contentType)` |
| Client state | `WithHeader`, `WithToken`, `WithCookie`, `CookieValue`, `AcceptJSON()`, `ActingAs(guard, user)` (what `SessionGuard.Login` stores, session version included), `WithSession(values)` (adds session values, keeping the current ones), `HTMX()` (htmx headers), `Inertia(version)` |
| Status | `AssertStatus(n)`, `AssertOK`, `AssertCreated`, `AssertNoContent`, `AssertNotFound`, `AssertForbidden`, `AssertUnauthorized`, `AssertUnprocessable` |
| Redirects | `AssertRedirect(url)` (3xx or `HX-Location`), `AssertRedirectRoute(name, params...)` |
| Body and headers | `AssertSee(text)`, `AssertDontSee`, `AssertHeader`, `AssertHeaderContains`, `AssertHeaderMissing` |
| JSON and APIs | `JSON(&v)` (decodes into a struct and fails the test if the body does not decode — prefer it to `json.Unmarshal([]byte(res.Body()), &v)`, whose error branch is easy to leave out, and without which a body that did not decode reads as a zero value), `AssertJSON(v)`, `AssertJSONPath("data.title", "x")`, `AssertJSONCount(path, n)`, `JSONPath(path)`, `AssertProblem(status)`, `AssertJSONValidationErrors(fields...)`, `AssertMatchesOpenAPI()` |
| Session | `AssertSessionHas`, `AssertSessionMissing`, `AssertSessionHasErrors("title")`, `Session()` |
| Flash | `AssertFlash(key, v)`, `AssertNoFlash(key)` (web and Inertia flash, session or page) |
| HTMX | `AssertHXTrigger("post-created")`, `AssertFragment()` (no `<html>` document) |
| Inertia | `AssertInertia(component)` returns an `InertiaPage`: `HasProp(path, count...)`, `MissingProp`, `PropEquals`, `Prop`, `Page`, `FlashEquals`, `MissingFlash` (these two read only `page.flash`) |
| Raw | `Status()`, `Body()`, `Header(key)`, `Recorder()` |

Requests run in-process via `httptest` (no ports). Each assertion failure prints the request, status, headers and a trimmed body.

### Database

- Default test connection: SQLite in memory, one private database per `vukemtest.New` call (unique `file:<test>_<random>?mode=memory&cache=shared` name), with the registered migrations run on it (`Options.SkipMigrations` turns that off). Isolation comes from the private database, not from transactions.
- `app.Logs()` returns the log output of the test app as text (the last 64 KiB), for asserting that a message was logged.
- `app.RefreshDatabase(t)` (a method on `*vukemtest.App`) drops every table and runs the migrations again (`Migrator.Fresh`), for a test that needs a clean database mid-way. There is no per-test transaction wrapper: the app's handlers run their own transactions on the shared pool, and SQLite's single writer connection would deadlock on a held outer transaction.
- Postgres: `pgtest.Database(t, adminURL)` (module `drivers/postgres`, package `pgtest`) creates an empty `pgtest_<random>` database per test from an admin URL (`TEST_DATABASE_URL`, then `POSTGRES_URL`), returns its URL for `vukemtest.Options.Env["DATABASE_URL"]` and drops it in `t.Cleanup` after terminating its connections. An unreachable server fails the test; apps opt in with `testing.Short`, an env check or a build tag.
- Assertions: `vukemtest.AssertDatabaseHas(t, app, table, where)`, `AssertDatabaseMissing`, `AssertDatabaseCount(t, app, table, n)`. A soft-deleted row is asserted with `AssertDatabaseMissing(t, app, "posts", map[string]any{"id": id, "deleted_at": nil})`.
- Factories: `factory.New(def)` with `Make`/`MakeOne` (no database) and `Create`/`CreateOne(ctx, db)` (see [database.md](database.md)).

### Fakes

Fakes replace services **on the app instance** (no globals), through the same options production code uses:

```go
outbox := mail.NewArray()
jobs := queue.NewFake()
clock := vukemtest.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

app := vukemtest.New(t, bootstrap.New, vukemtest.Options{
	Clock: clock.Now,
	AppOptions: []vukem.Option{
		vukem.WithMailTransport(outbox),
		vukem.WithQueueDriver(jobs),
		vukem.WithCacheStore(cache.NewMemory(1000)),
	},
})

// ... exercise code ...

sent := outbox.SentTo("a@b.c")             // []mail.Message
invoices := queue.Dispatched[jobs.SendInvoice](jobs)
clock.Advance(24 * time.Hour)
```

`vukemtest` runs on cookie sessions unless the app says otherwise: `SESSION_DRIVER=cookie` is a default, not a fixed value. A default the app sets with `vukem.WithEnvDefaults` (for example `SESSION_DRIVER=database`) replaces it, so the tests run on the driver the app ships with, and an explicit `Options.Env` entry beats both. Apps that set no default keep cookie sessions.

| Subsystem | Fake | Notes |
| --- | --- | --- |
| Mail | `mail.NewArray()` | `Sent()`, `SentTo(addr)`, `Reset()` |
| Queue | `queue.NewFake()` | `queue.Dispatched[J](fake)`; `Work(ctx, WorkOptions{StopWhenEmpty: true})` runs jobs |
| Events | `events.NewFake()` with `vukem.WithEventsFake` (or as an `events.Dispatcher`) | `App.Events` records instead of running listeners; `events.Dispatched[E](fake)` |
| Outbound HTTP | `httpclient.NewFake()` | `On`, `OnOnce`, `JSON`, `Text`, `Error`, `Client()`, `Requests()`, `Reset()`; unmatched requests fail with `httpclient.ErrUnexpectedRequest` |
| Notifications | `notify.NewFake()` with `Notifier.RecordTo` (or `fake.Channel()`) | `notify.Sent[N](fake)`, `notify.SentTo[N](fake, userID)`, `Records()`, `Reset()`; transactional sends record only on commit |
| Broadcast | `broadcast.NewFake()` with `Server.RecordTo` (or directly as `notify.Publisher`) | `broadcast.Dispatched[E](fake)`, `Messages()`, `OnChannel(ch)`, `Reset()` |
| External binaries | `engine.NewFake(name)` (module `contrib/engine`) | implements `engine.Runner` and bridges to `*engine.Tool` via `fake.Tool()`; `On`, `OnOnce`, `OnFunc`, `Calls()`, `Reset()`; unmatched calls fail with `engine.ErrUnexpectedCall` |
| Cache | `cache.NewMemory(n)` | LRU + TTL, same `cache.Store` contract (`cache/cachetest`) |
| Storage | `storage.NewMemory(base)` | same `storage.Disk` contract (`storage/storagetest`); the app has no disk service, the starter uses `UPLOADS_DISK=memory` |
| SSE broker | an in-process `sse.Broker` (the suite itself uses one) | every broker passes `sse/ssetest`; a shared presence store passes `broadcast/presencetest` |
| Rate limiting | `vukem.WithRateLimiters(factory)` (e.g. over `ratelimit.NewMemory`) | replaces the `RATE_LIMIT_STORE` factory; drive time with `testing/synctest` |
| Social login | `social.Fake(name, callback, user)` | with `vukemtest.FakeSocial` |
| Password hashing | `hash.Fake()` | fast parameters |
| Clock | `vukemtest.NewFakeClock(t0)` | `Now`, `Advance`, `Set`; pass `clock.Now` as `vukemtest.Options.Clock`; sessions (cookie, `memory`, `database`) expire by it |

## Starter journey

`TestNewInertiaProjectEndToEnd` (package `internal/cli`, skipped under
`go test -short`) is the clean-clone check. It generates an Inertia app in a
temp directory, so there is no previous `.env`, database, global install, or
`node_modules`. It writes `APP_KEY` with `key:generate --if-missing`, runs the
generated `TestHome` Inertia request, migrates SQLite in that directory, and
for the React app installs from the lockfile with `npm ci`. Playwright is not
part of this test and is not required for `go test`.

## Platform assertions

A permission that is a Unix contract stays a Unix assertion.
`TestDBBackupSnapshotsAndRestores` expects mode `0600` when `GOOS` is not
`windows`. On Windows, `os.Chmod` only changes the read-only bit, so that
test expects the file to be writable and does not claim an owner-only ACL.
Do not widen the POSIX check so Windows can share it. Use `filepath` for
paths. A shell example is not a Go test. A Linux production image does not
mean an optional native tool (LilyPond, FFmpeg) runs on Windows.

## CI matrix

| Job | Matrix |
| --- | --- |
| unit + e2e (`Test`) | `ubuntu`, `windows`, `macos` × Go `stable`, `-race`, no `-short` (`oldstable` joins once Go 1.28 ships, since 1.27 is the minimum) |
| integration (one job per driver) | `ubuntu` + services `postgres:17`, `mysql:8.4`, `mariadb:11.8`, `redis:7` (and Valkey), `mongo:9.0.4`, RustFS (S3) |
| coverage | `ubuntu/stable`; `coverage.out` is uploaded as an artifact and to [Codecov](https://app.codecov.io/gh/AlexGalhardo/vukem). A Codecov rejection does not fail the job. The gate is enforced by `internal/tools/covergate` |
