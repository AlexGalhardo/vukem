# Subsystems

Mail, cache, storage, events, queue, scheduler, encryption, rate limiting, i18n, logging and observability. All follow the **manager/driver** pattern: one typed config section, an interface, several drivers selected by config, a fake for tests. Drivers with heavy dependencies live in `drivers/*` modules.

| Subsystem | Phase | Core drivers | Driver modules | Fake |
| --- | --- | --- | --- | --- |
| Logging (`log/slog`) | Prototype / ALPHA | text (dev), JSON (prod), multi; **Telegram** handler (ALPHA) | — | capture handler |
| Health | Prototype | `/up` + per-service checks | — | — |
| Mail | ALPHA | SMTP (`net/smtp`), **Resend** and **Mailtrap** (HTTP APIs), log, array | — | ✅ |
| Cache | ALPHA | memory (LRU + TTL), database | redis | ✅ |
| Feature flags | v0.27 | code + `FLAG_<NAME>`, database (cached) | — | any `flags.Store` |
| Storage | ALPHA / BETA | local (`os.Root`), memory | s3 (AWS, R2, RustFS…) | ✅ |
| Events | ALPHA | in-process sync/async | — | ✅ (`events.NewFake`) |
| Queue | BETA | sync, memory, database (SQLite/Postgres, `FOR UPDATE SKIP LOCKED` on PG) | redis | ✅ (`queue.Fake`) |
| Scheduler | BETA | in-process cron | — | clock |
| Encryption | BETA | AES-256-GCM with key rotation | — | — |
| Rate limiting | ALPHA / BETA | memory (GCRA) | redis | ✅ (memory + `synctest`) |
| i18n | BETA | JSON files, CLDR plural rules subset | — | `i18n.New` + `Add` |
| SSE | BETA | in-process hub | redis pub/sub | — |
| Tracing (OpenTelemetry) | BETA | — | otel | `tracetest` recorder |

## Logging & observability

- `app.Log` is a `*slog.Logger`; the request line (`middleware.Logger`, message `request`) has `method`, `path`, `status`, `duration`, `bytes`, `request_id`, `peer`, `ip` and the matched `route` pattern, at ERROR for 5xx, WARN for 4xx, INFO otherwise; `web.AddLogAttrs(ctx, attrs...)` adds more fields (a hashed user id) from any middleware or handler under it. Site page: `/docs/deployment/logging` (also `WithLogger`, dedup, scheduler log lines); release and stability policy: `/docs/deployment/releases-and-stability`.
- In a handler, `c.Log()` returns the app logger.
- `Secret` values are redacted via `LogValuer`.
- Error aggregation: `logging.NewDedup(next, opts)` is a stdlib `slog.Handler` that writes the first ERROR record of a kind (same level, message, handler attributes and `event` / `error` / `err` values) and counts the repeats inside a window; when the window ends (a timer per window, or `Close`), one `repeated` record carries `message`, `count` and `window`. Untracked kinds beyond 1024 per window pass through. The default logger uses it in production with a 1-minute window, in front of Telegram, and `app.Shutdown` flushes pending summaries; `LOG_DEDUP_WINDOW` changes the window (`0` disables, any duration enables it outside production). Loggers passed with `WithLogger` are used as given.
- OpenTelemetry: `drivers/otel` (BETA) traces every request **in a separate module** to keep OTel out of core ([OpenTelemetry](#opentelemetry)).
- `/up` returns 200 when the app booted (liveness, no dependency touched). `app.AddHealthCheck` / `AddHealthCheckTimeout` register readiness checks (`app.DB()` adds `db`); `app.ReadyHandler()` (mount it at `/ready`) and `/up?checks=1` run them in parallel, each with its own timeout (default 3s), and answer 200 or 503 with `ok`/`fail` per check, never the error text. `app.CheckHealth(ctx)` returns the raw errors.

## Telegram logging

A `slog.Handler` (package `logging/telegram`) that sends selected records to Telegram chats, ported from the maintainer's TypeScript [telegram-logger](https://github.com/AlexGalhardo/telegram-logger). Stdlib only (`net/http`).

Apps turn it on with environment variables; the app logger then fans out to stderr and Telegram (`slog.NewMultiHandler`):

```sh
TELEGRAM_BOT_TOKEN=123456:ABC...   # config.Secret, never logged
TELEGRAM_CHAT_ID=-1001234567890
TELEGRAM_MIN_LEVEL=error           # debug, info, warn, error
TELEGRAM_THREAD_ID=42              # optional forum topic
TELEGRAM_LOG=true                  # false: no log forwarding, app.Telegram only for Send/Contact
TELEGRAM_RATE_LIMIT=20             # optional cap on forwarded log records per minute (0: none)
TELEGRAM_API_URL=https://api.telegram.org  # optional: self-hosted Bot API server or a fake; https outside development/test
```

```go
app.Telegram.Contact(ctx, map[string]string{"name": in.Name, "message": in.Message}) // never filtered by level
app.Telegram.Send(ctx, "<b>Deploy</b> finished")                                     // pre-formatted HTML

// In a queued job: deliver now and return the error so the job retries.
err := app.Telegram.ContactSync(ctx, fields) // or SendSync; telegram.ErrDisabled when not configured

// Only forward the records you mark (Filter sees log records, never Send/Contact).
vukem.WithTelegram(func(c *telegram.Config) {
	c.Filter = func(_ context.Context, r slog.Record) bool { return r.Level >= telegram.LevelFatal }
})

// Panics carry panic=true (middleware.Recover). Send them to their own chat with a
// second handler, and keep them out of the main one:
panics := telegram.NewHandler(telegram.Config{
	BotToken: token, ChatID: "-300", MinLevel: slog.LevelError, MinLevelSet: true,
	Filter: func(_ context.Context, r slog.Record) bool { return hasPanicAttr(r) },
})
// hasPanicAttr walks r.Attrs for the "panic" key; negate it in the main handler's Filter.

// Standalone: per-level routing, silent mode, custom error handling.
tg := telegram.NewHandler(telegram.Config{
	BotToken: token, ChatID: "-100", ChatIDs: map[slog.Level]string{telegram.LevelFatal: "-200"},
	MinLevel: slog.LevelWarn, AppName: "Shop", Env: "production", Silent: true, OnError: report,
})
defer tg.Close(ctx)
```

| Feature | Detail |
| --- | --- |
| Levels | debug, info, warn, error plus `telegram.LevelSuccess` and `telegram.LevelFatal`; `MinLevel` filter (`slog.LevelInfo` is the zero value: set `MinLevelSet` in a standalone config; `vukem.New` does it for `TELEGRAM_MIN_LEVEL`) |
| Routing | per-level chat ids, forum topic (`ThreadID`), `Silent` |
| Format | Telegram HTML: emoji and level, app name, environment, UTC time, then the message and attributes (groups dotted, error chains as "caused by") in a `<pre>` block; all content escaped; truncated to 4096 characters without cutting tags or entities; `Send`/`SendSync` truncate the caller's HTML outside tags and entities and close the tags left open |
| Reliability | bounded queue (`QueueSize`, drops and reports when full), per-request `Timeout`, one retry after HTTP 429 honouring `retry_after` capped by `MaxRetryAfter`, `OnError` (never reentrant; records logged from it or carrying its error are not forwarded, so it may log through the app logger), drained by `app.Shutdown`; `SendSync` / `ContactSync` skip the queue and return the error (bounded by `Timeout` per request and by ctx) |
| Log forwarding | on by default for records at `MinLevel`+; `TELEGRAM_LOG=false` turns it off; `Filter` and `RateLimit`/`RatePeriod` (`TELEGRAM_RATE_LIMIT` per minute, `ErrRateLimited` reported once per window) narrow it; `vukem.WithTelegram` edits the config in code |
| Security | token held as `config.Secret`; request errors are redacted, also from `SendSync`/`ContactSync` (`TestSecurity_A09_TelegramTokenRedacted`, `TestSecurity_A09_TelegramSyncErrorRedactsToken`); `vukem about` shows only on/off; disabled when token or chat is missing (`app.Telegram` is then a disabled handler, never nil: `Configured()` is false, `Send` drops, `SendSync` returns `ErrDisabled`); `TELEGRAM_API_URL` (default `https://api.telegram.org`, the token travels in its path) must be https outside development and test, without credentials, query or fragment, and a bad value fails boot without echoing it (`TestSecurity_A04_TelegramAPIURLRequiresHTTPS`); `WithTelegram` setting `BaseURL` still wins |

## Mail

```go
// app/mail/welcome.go — vukem make:mail Welcome (also creates resources/views/mail/welcome.html)
type Welcome struct{ User models.User }

func (m Welcome) Envelope() mail.Envelope {
	return mail.Envelope{To: []string{m.User.Email}, Subject: "Welcome!", Tags: map[string]string{"kind": "welcome"}}
}

func (m Welcome) Content() mail.Content { return mail.View("mail/welcome", m) }

mailer, err := app.Mailer()
err = mailer.Send(ctx, Welcome{User: u})
```

- Content: `mail.View(name, data)` renders the app's `html/template` view; the text part comes from `<name>_text` when it exists, otherwise from the HTML (links become `text (url)`). `mail.HTML(html, text)` and `mail.Text(text)` for literal bodies. Mail views use `{{/* layout: none */}}` or a mail layout.
- React Email: `vukem make:mail <Name> --react` writes a `.tsx` component whose default props are Go template actions (`go(".Name")`, `t("key")`); `email export --dir resources/js/emails --outDir resources/emails` (react-email 6.11.16, @react-email/components 1.0.12, pinned exactly) renders it at build time, `vukem.WithReactEmails(fsys)` serves the files without layouts and `mail.React(name, props)` sends them, so `html/template` escapes every prop (`TestSecurity_A03_ReactPropsEscaped`) and no Node process runs on send. HTML comments, including Outlook `<!--[if mso]>` hints, are dropped; the text part is derived without the preview text. Site: [Mail](https://alexgalhardo.github.io/vukem/docs/digging-deeper/mail#react-email-templates).
- Attachments: implement `Attachments() []mail.Attachment`; inline parts set `Inline` and `ContentID` and are referenced as `cid:...`.
- Context: implement `EnvelopeContext(ctx) mail.Envelope` (`mail.ContextEnveloper`) to build the envelope from the send's context, e.g. a subject in the request locale with `i18n.T(ctx, key)`. The Mailer calls it instead of `Envelope`, which stays required as the context-free fallback. `SendLater` renders before queueing, so it uses the context of the call. Outside a request (a job, a command) set the recipient's locale first, `ctx = i18n.WithLocale(i18n.WithBundle(ctx, app.I18n), user.Locale)`: the envelope and the view's `t`/`locale` functions read it.
- Addresses go through `net/mail` (no header injection); subjects, tags and content ids with line breaks are rejected (`TestSecurity_A05_MailHeaderInjection`); `Mailer.Render` checks tags for every transport (non-empty name, no line break or colon), and the Resend transport also enforces Resend's charset (ASCII letters, digits, `_`, `-`) before the request. `Bcc` is never written as a header. `mail.ParseResendEvent` decodes a verified Resend webhook body into a typed `mail.Event` (`Suppress()` for complaints and permanent bounces) and `Mailer.SetSuppression` drops suppressed addresses in `Render`, failing closed when the check errors (`TestSecurity_A04_SuppressionCheckFailsClosed`); the list itself stays in the app. `Envelope.Headers` (extra headers, copied to `Message.Headers`) are checked for every transport (ASCII token names, no control characters in values, mailer-owned names and `X-Tag-*` refused, no case-insensitive duplicates) and forwarded as Resend/Mailtrap `headers`, SMTP headers and on the Array transport; `Envelope.ListUnsubscribe(httpsURL, mailto)` sets RFC 2369 `List-Unsubscribe` and RFC 8058 `List-Unsubscribe-Post` and rejects non-https URLs and URIs with spaces, commas or angle brackets (`TestSecurity_A05_MailHeadersInjection`).
- Previews in development: `r.Handle("/_mail/", http.StripPrefix("/_mail/", mail.Preview(mailer, map[string]mail.Mailable{"welcome": sample})))`.
- Tests: `MAIL_MAILER=array` by default in `vukemtest`; `app.Mails().SentTo("ana@example.com")`.
- Queued mail: `mailer.SendLater(ctx, mailable, opts...)` (or `app.MailLater`) renders now and sends from a retried queue job whose payload is encrypted with `app.Crypt` (see [Queue](#queue)). A `*mail.Mailer` built with `mail.New` needs `SetEnqueue`; otherwise `SendLater` returns `mail.ErrNoQueue`. `mailer.SendLaterTx(ctx, tx, mailable)` (or `app.MailLaterTx`) queues it only if the transaction commits (`SetEnqueueTx`, `Queue.DispatchKindTx`).

| `MAIL_MAILER` | Transport | Settings |
| --- | --- | --- |
| `smtp` | `net/smtp`, STARTTLS required (or implicit TLS on 465), AUTH PLAIN; multipart/mixed → related → alternative MIME, base64 parts | `SMTP_HOST`, `SMTP_PORT` (587), `SMTP_USERNAME`, `SMTP_PASSWORD` (secret), `SMTP_INSECURE` (local catchers only; refused in production unless `SMTP_HOST` is loopback) |
| `resend` | Resend HTTP API (`POST /emails`): tags, reply-to, attachments with content ids, the message id as `Idempotency-Key`, retries on 429 (honouring `Retry-After`, capped), 5xx and network errors (safe thanks to the idempotency key), typed `*mail.ResendError` | `RESEND_API_KEY` (secret, never logged: `TestSecurity_A09_ResendKeyRedacted`) |
| `mailtrap` | Mailtrap Email API (`POST send.api.mailtrap.io/api/send`, or `sandbox.api.mailtrap.io/api/send/{inbox}` with `MAILTRAP_INBOX_ID`): cc/bcc, one reply-to, attachments and inline images (`disposition: inline` + `content_id`), the `category` tag as `category` and other tags as `custom_variables`, retries on 429 (honouring `Retry-After`, capped), 5xx and failed connections (DNS, refused: the request never left; a reset or timeout after sending is not retried), a 2xx with `success: false` is a non-retryable error, typed `*mail.MailtrapError` (never the body or token; may quote addresses; at most 5 one-line items of 200 characters), redirects not followed. A sandbox inbox in production logs a warning. No idempotency key: a 5xx answered after delivery may send twice | `MAILTRAP_API_TOKEN` (secret, required, never logged: `TestSecurity_A09_MailtrapTokenRedacted`), `MAILTRAP_INBOX_ID` (sandbox) |
| `log` | logs recipients and subject (bodies at debug) | default outside production |
| `array` | in-memory (tests) | default in `vukemtest` |

`mail.Failover(primary, backups...)` wraps multiple transports (wire with `vukem.WithMailTransport`). It moves to the next transport only when the error proves nothing was sent (refused connection, DNS failure, HTTP 429/5xx, SMTP connect failure or explicit 4xx reply); rejected messages (4xx, SMTP 5xx) and ambiguous network failures after the body went on the wire return without switching so mail is never sent twice. Each switch logs transport names, attempt, message id and a redacted reason — never message content or addresses (`TestSecurity_A09_FailoverLogRedactsMessageContent`). When all attempted transports fail, the error joins every cause (`errors.Join`).

`MAIL_FROM` sets the default sender and `MAIL_REPLY_TO` the default Reply-To (used when the envelope sets none). Production must set `MAIL_MAILER` explicitly; a missing or unknown value is an error, never silent loss of mail. An explicit `MAIL_MAILER` that cannot work (`resend` without `RESEND_API_KEY`, `mailtrap` without `MAILTRAP_API_TOKEN` or with a negative `MAILTRAP_INBOX_ID`, an unknown name) fails `app.Boot`, so `serve`, workers and commands stop at startup instead of at the first email. `WithMailTransport` skips the check.

An **unset** `MAIL_MAILER` in production is refused where mail is actually sent:

| Process | When it is refused |
| --- | --- |
| `serve` | at boot, as soon as anything asks for `app.Mailer()` |
| `queue:work`, `schedule:work` | at boot, through `app.RequireMailer()` — a worker sends queued mail as its normal work |
| any other command | at the `Send` call, with the same message |

The last row is the point: `install:auth` registers routes that build a mailer, so refusing at construction stopped **every** command. `about`, whose whole job is to report configuration, exited 1 for a reason unrelated to what it does, and a freshly generated image could not smoke-test itself (`docker run <image> about`). An app that sends no mail never needs to configure one. Call `app.RequireMailer()` at the start of any long-running process of your own that sends mail, so it fails at deploy time rather than per job. Hosts that block outbound SMTP (Railway on some plans, other PaaS) time out on `smtp`; use an HTTP transport (`resend` or `mailtrap`) there.

## Cache

```go
c, err := app.Cache() // CACHE_STORE=memory (default) or database; CACHE_PREFIX, CACHE_TABLE, CACHE_MAX_ENTRIES

user, err := cache.Remember(ctx, c, "user:42", time.Hour, func(ctx context.Context) (models.User, error) {
	return orm.QueryOf[models.User](db).Find(ctx, 42)
})

err = c.Put(ctx, "settings", settings, 10*time.Minute)
v, ok, err := cache.Get[Settings](ctx, c, "settings")
n, err := c.Increment(ctx, "visits", 1, 24*time.Hour)

lock := c.NewLock("reports:daily", time.Minute)
if ok, _ := lock.TryAcquire(ctx); ok {
	defer lock.Release(ctx) // only the owner can release
}
```

- Values are JSON. `cache.Add[T]` is the atomic exclusive claim (one winner across servers; use `NewLock` only when an owner or early release is needed); `cache.Pull[T]` is get+forget and **not** atomic, so claim with `Add` when one caller must act. `Remember` runs `fn` once for concurrent misses of a key in the process (singleflight) and never caches errors. Waiters share the leader's error, except when the leader's own context ended while a waiter's is live: that waiter calls `Remember` again and computes the value itself. A panic in the leader's function continues in the leader, and the waiters get the error `cache: Remember callback panicked`.
- `cache.Flexible(ctx, c, key, fresh, stale, fn)` is stale-while-revalidate: below `fresh` the value is returned; up to `stale` it is returned at once and one caller refreshes it in the background; after that the caller computes it, as in `Remember`. The refresh keeps the values of `ctx` without its cancellation, has `cache.DefaultRefreshTimeout` (30s, `cache.RefreshTimeout(d)`), logs errors and panics (`Cache.SetLogger`; `app.Cache` sets the app logger) and keeps the old value when it fails. A short store lock keeps it to one refresh across servers. Entries have their own keys (`<key>:~flexible`, value and age), which `Forget` and `ForgetPrefix` delete too; a refresh does not write an entry that was forgotten meanwhile. `Cache.Shutdown(ctx)` waits for refreshes and cancels them when `ctx` ends; `app.Shutdown` calls it before the `OnShutdown` hooks.
- `Cache.AddObserver(obs)` reports each store call of the Cache (`cache.Event{Op, Key, Hit, Duration, Err}`; not `Store()` calls or locks) to a `cache.Observer`; without one there is no extra work or allocation, and a panicking observer is logged and skipped. The key may hold personal data.
- Stores implement `cache.Store` (`Get`, `Set`, atomic `Add`, `Delete`, owner-checked `DeleteIf`, `Increment`, `Flush`; optional `cache.PrefixDeleter` (`DeletePrefix`) backs `Cache.ForgetPrefix`, implemented by memory, database and Redis, `cache.ErrPrefixUnsupported` otherwise): `cache.NewMemory(maxEntries)` (LRU + TTL) and `cache.NewDatabase(db, table)` (SQLite, Postgres and MySQL upserts; `Increment` is one atomic upsert, so concurrent servers never read the same count; `CreateTable` indexes `expires_at`, and `cache.Migrations` ships the same DDL for apps that manage the `cache` table with `migrate` ([tables the framework owns](database.md#tables-the-framework-owns)); `Prune` removes expired rows in batches and every app with `CACHE_STORE=database` schedules `cache:prune` hourly). Redis comes with `drivers/redis` ([Redis](#redis)). `cache.Buffer[K]` (`Add`, `Swap`, `Restore`, `Flush(ctx, write)`) adds hot-path counts in memory for a scheduled task to write in one batch, restoring them when the write fails; `MaxKeys` caps the pending keys (oldest dropped first, reported to `OnDrop`). `cache/cachetest.Run` is the conformance suite (concurrent `Increment` included), run on memory, SQLite, Postgres, MySQL, MariaDB and Redis.
- Shared stores: `cache.Shared(store)` reports whether every server sees the same entries; `OnOneServer()` and `RATE_LIMIT_STORE=cache` use it. A store declares it by implementing `cache.Sharer` (`Shared() bool`): memory `false`, database and Redis `true`. A wrapper (metrics, tracing) forwards it with its own `Shared()` or by exposing the inner store with `Unwrap() cache.Store`; a store with neither is not shared (fail closed). `cachetest.Run` requires `cache.Sharer`.

## Feature flags

Typed flags declared in code with a default, overridden by configuration and by stored values; inspired by Laravel Pennant, without its per-flag resolver closures.

```go
// app/features/features.go (vukem install:flags)
var (
	NewCheckout    = flags.Bool("new_checkout", false).Describe("Serve the new checkout")
	UploadLimitMB  = flags.Int("upload_limit_mb", 10)
	AdminTwoFactor = flags.Bool("admin_two_factor", true).Lock() // never switchable
)

func All() []flags.AnyFlag { return []flags.AnyFlag{NewCheckout, UploadLimitMB, AdminTwoFactor} }

// bootstrap: vukem.WithFlags(features.All()...)
ff, err := app.Flags()
if ff.Enabled(ctx, features.NewCheckout) { ... }
limit := flags.Get(ctx, ff, features.UploadLimitMB)

r.Group("/checkout/v2", func(g *router.Group) { g.Use(ff.Require(features.NewCheckout)) }) // 404 while off
ctx = flags.WithScope(ctx, flags.Scope("user:"+u.AuthID()))                             // per-user values
_, err = flags.Put(ctx, ff, "tenant:7", features.UploadLimitMB, 50)
```

- **Kinds**: `flags.Bool`, `flags.Int`, `flags.String` (at most 1024 bytes), constrained by `flags.Type`. Names are lowercase letters, digits and `_` (up to 100). `Describe` adds the admin panel text, `Lock` pins the code default.
- **Resolution**, lowest first: code default, `FLAG_<NAME>` (`FLAG_NEW_CHECKOUT=true`), the stored global value, the stored value of the request scope (`flags.WithScope(ctx, scope)`, one `flags.Scope` per request, such as `user:42` or `tenant:7`). Locked flags always have their code default.
- **Scopes** are internal ids, never raw user input: 1 to 191 bytes of `a-z 0-9 : . _ -` (`flags.Global` is `""`). A read with an invalid scope returns the default and logs a warning; a write fails with `ErrInvalid`.
- **Boot errors** (`vukem.New`): invalid or duplicate names, a `FLAG_<NAME>` value of the wrong kind, `FLAG_<NAME>` for a locked flag, and `FLAG_*` keys in `.env` files that name no registered flag, also when no flag is registered at all (process variables cannot be listed, so a typo there is not caught). Reading a flag that was not registered returns its code default and logs an error once per name; `Require` and `Share` log it when called, at boot, and treat the flag as off.
- **Store**: `flags.Store` (`Load`, `Save`, `Delete` by scope). `app.Flags()` uses `flags.NewDatabaseStore` over `DB()`, table `feature_flags` (`flags.Migration`, added by `vukem install:flags`; `name`, `scope` (`""` = global), `value`, `updated_at`, unique `(name, scope)`; SQLite, Postgres and MySQL upserts). Without registered flags `app.Flags()` opens neither the database nor the cache.
- **Cache**: stored values per scope are read through `app.Cache()` with `flags.DefaultTTL` (30 s), under a key that carries a per-scope generation; `Set`, `Put` and `Reset` bump it, so a load that was in flight during a write cannot cache the old values again. Instances sharing the cache (`CACHE_STORE=database` or Redis) see a change at once; with the default memory cache each instance sees it **within the TTL**, so use a shared cache when a flag is a kill switch that must apply immediately everywhere.
- Known limit: a read costs one or two cache lookups (generation and values) plus a JSON decode of the scope's map; hot loops should read a flag once per request.
- **Fail closed**: when the store or the cache errors, reads return the default (the code default, or `FLAG_<NAME>` when set), never a stored value. A kill switch must therefore default to its safe value in code (or be `Lock`ed): during an outage the code default wins over what the admin stored. A failed read logs a warning (deduplicated by the app logger) and never fails a request and `Require` responds 404. A stored value that no longer parses as the flag's kind is ignored. `Set`/`Reset` return `ErrUnknown`, `ErrLocked`, `ErrInvalid`, `ErrNoStore` or the store's error; `States` (the admin view) returns the store's error instead of guessing. `ff.All()` describes the registered flags as `[]flags.Info`.
- **Audit**: `Change` holds the value before and after a write; `Sensitive` is true for string flags, which must be logged or audited only redacted (the admin panel records length and a SHA-256 prefix).
- **Views and Inertia**: `ff.Expose(ctx, features.NewCheckout)` returns `map[string]any{"new_checkout": false}` for view data; `ff.Share(features.NewCheckout)` (after `inertia`'s middleware) adds it as the `flags` prop of every page. Only the flags passed are exposed, never all of them.
- **Admin panel**: `admin.Config{Flags: ff}` adds `/admin/_flags` behind the `manageFlags` gate ability ([admin.md](admin.md#feature-flags)).
- **Tests**: set `FLAG_<NAME>` in `vukemtest.Options.Env`, or `flags.Put(ctx, ff, flags.Global, features.X, true)` against the test database.
- Out of scope: percentage rollouts, A/B variants and rule engines; build them in app code over `WithScope` and a flag's value.

## Notifications

Package `notify`: in-app notifications per user (the bell icon), with optional mail and real-time fan-out. Stdlib only; site page `digging-deeper/notifications`.

- `notify.Migration(id)` creates `notifications` (`id` ULID primary key, `user_id` string, `kind`, `data` JSON, `read_at` nullable, `created_at`; index `(user_id, id)`).
- A notification is any value with `Kind() string` (at most `notify.MaxKind` = 100 bytes); its JSON encoding is stored as `data`.
- `nf := notify.New(db, now)`; `nf.Send(ctx, userID, n, channels...)` and `nf.SendTx(ctx, tx, userID, n, channels...)` run each channel in order and return the `notify.Stored` row; no channel is `notify.ErrNoChannels`, an empty user id or kind is an error.
- Channels: `notify.Database` (insert, inside the transaction with `SendTx`), `notify.Mail(mailer, build)` (`Mailer.SendLaterTx`: queued only on commit; `build` returning a nil mailable skips; needs a queue, `mail.ErrNoQueue` otherwise), `notify.Broadcast(publisher, channelFor)` (`*broadcast.Server` fits: publishes event `Kind` with the `Stored` row; inside `SendTx` after the commit, and a publish error then is dropped because the row is the source of truth). A `notify.Channel` is a plain func, so apps add their own.
- Reads and writes always take the user id (`TestSecurity_A01_NotifyScopedToUser`): `Unread(ctx, userID)`, `List(ctx, userID, cursor, limit)` (newest first, keyset on the ULID id, limit 1..100 with 0 = 20, next cursor `""` on the last page), `MarkRead(ctx, userID, ids...)` (other users' ids are ignored), `MarkAllRead(ctx, userID)`.
- `Prune(ctx, cutoff)` deletes rows created before `cutoff`, read or not; schedule it: `s.Func("notify:prune", func(ctx context.Context) error { _, err := nf.Prune(ctx, time.Now().AddDate(0, 0, -90)); return err }).Daily()`.
- Non-goals: per-user channel preferences (decide in `build` or before `Send`), SMS and push.

## Storage

```go
disk, err := storage.NewLocal("storage/app/public", "/storage") // os.Root: no "..", no escaping symlinks
r.Handle("/storage/", http.StripPrefix("/storage", storage.Handler(disk, nil)))

path, err := storage.PutUploaded(ctx, disk, fileHeader, "avatars", storage.Images(2<<20))
url := disk.URL(path)

private, _ := storage.NewLocal("storage/app/private", "")
r.Handle("/files/", http.StripPrefix("/files", storage.Handler(private, signer)))
link, err := storage.TemporaryURL(signer, "/files", "invoices/42.pdf", 15*time.Minute)
```

- `storage.Disk`: `Put` (atomic rename on local disks, through a hidden `.name.tmp-…` file that `List` and `Handler` skip), `Open`, `Exists`, `Delete`, `List`, `URL`; helpers `storage.Get` and `storage.PutBytes`. Disks: `NewLocal` and `NewMemory` (tests); S3 in `drivers/s3` ([S3](#s3)). `storage/storagetest` holds the conformance and traversal suites (`TestSecurity_A01_StorageTraversal`).
- `PutUploaded` never uses the client's file name: random name, extension from the type detected in the content (`http.DetectContentType`), size checked from the header and again while copying, 422 for disallowed types or sizes. `UploadRules.Types` is required: an empty list is an error, not "any type" (`TestSecurity_A05_PutUploadedRequiresTypes`).
- `Handler` never serves dotfiles or directories, sends the file's real modification time as `Last-Modified` (none when the disk cannot report it) so `If-Modified-Since` answers 304 (non-seekable bodies too: an `ETag() string` method sets `ETag` for `If-None-Match`, a `ModTime() time.Time` method sets `Last-Modified`; the S3 driver's objects have both), sends `X-Content-Type-Options: nosniff`, and with a `signed.Signer` only answers signed, unexpired URLs. `HandlerWith(disk, signer, storage.Options{CacheControl: ...})` adds `Cache-Control` to responses that serve a file (200, 206, 304), never to errors.
- `storage.Check(ctx, disk)` is the readiness check for a disk: it writes a small object under a unique key below `.vukem-health/`, reads it back, compares the bytes and deletes it, with the delete running through `context.WithoutCancel` so an abandoned probe leaves nothing behind. Use it from `vukem.WithHealthCheck`/`app.AddHealthCheck`, never in a liveness probe. The round trip is the point: the obvious check — does a known object exist? — **passes when nothing works**, because with the wrong credentials several S3 implementations answer "object does not exist" rather than refusing, and reading the bytes back also catches a disk that is up and returning the wrong object. Every error wraps `storage.ErrUnhealthy` and none wraps the driver's, which carries the endpoint, the bucket and sometimes the access key.
- Decision: instead of `storage:link` (a symlink, which needs extra privileges on Windows), public files are served by `storage.Handler` from the disk itself.

### S3

`go get github.com/AlexGalhardo/vukem/drivers/s3`: a `storage.Disk` on Amazon S3 or any S3-compatible service (Cloudflare R2, DigitalOcean Spaces, Backblaze B2, RustFS, SeaweedFS, Garage). No AWS SDK: requests are signed by a stdlib Signature Version 4 implementation verified against the AWS test suite.

```go
cfg, err := config.Load[s3.Config](app.Source)
disk, err := s3.New(cfg) // validates config, no I/O

err = disk.Put(ctx, "videos/intro.mp4", file)            // one PUT up to S3_PART_SIZE, multipart above
info, err := disk.Stat(ctx, "videos/intro.mp4")          // HEAD: Size, ETag, ContentType, LastModified
up, err := disk.PresignPut("uploads/avatar.png", 5*time.Minute) // browser uploads straight to the bucket
up, err := disk.PresignPutWith("uploads/avatar.png", 5*time.Minute, s3.PresignPutOptions{
	ContentType: "image/png", ContentLength: size, // signed: the upload must send exactly these
})
link, err := disk.PresignGet("invoices/42.pdf", time.Hour)
```

| Variable | Default | Meaning |
| --- | --- | --- |
| `S3_BUCKET` | — | bucket name (DNS-compatible: 3–63 of `a-z 0-9 . -`) |
| `S3_REGION` | `us-east-1` | signing region (`auto` for R2) |
| `S3_ENDPOINT` | `https://s3.<region>.amazonaws.com` | bare origin of an S3-compatible service |
| `S3_ACCESS_KEY_ID`, `S3_SECRET_ACCESS_KEY` | — | required; `S3_SESSION_TOKEN` for temporary credentials |
| `S3_USE_PATH_STYLE` | `false` | `endpoint/bucket/key` instead of `bucket.endpoint/key` (most self-hosted servers) |
| `S3_INSECURE_HTTP` | `false` | allow an `http://` endpoint (local development only) |
| `S3_PART_SIZE` | 8 MiB | multipart part size, 5 MiB to 5 GiB |
| `S3_PUBLIC_URL` | — | prefix for `disk.URL` (CDN or public bucket); empty = private |

- `Put` buffers at most one part: small bodies go in one signed `PUT`, larger ones become a multipart upload that is aborted on any failure (part error, reader error, cancelled context, a `200` that carries an `<Error>`), so no orphaned parts are billed. Content type comes from the extension, else from the first bytes.
- `Open` streams the object; `List` uses ListObjectsV2 and follows continuation tokens; folder placeholder keys (ending in `/`) are skipped. Missing objects match `fs.ErrNotExist`; other failures are `*s3.Error` (`StatusCode`, `Code`, `Message`, `RequestID`).
- `disk.CreateBucket(ctx)` creates the bucket in `S3_REGION` (a `LocationConstraint`, except for `us-east-1` and `auto`), for dev setup and tests against a fresh local S3 (RustFS, MinIO). A bucket the credentials already own is not an error; a name taken by another account is an `*s3.Error` with `Code` `BucketAlreadyExists`.
- Keys go through `storage.Clean`: no empty key, no leading `/` (so `/a` and `a` cannot name different objects), no `..`, backslash or `:`.
- Presigned URLs expire after 1 s to 7 days (the SigV4 maximum). `PresignGet` and `PresignPut` sign only the `host` header, so a `PresignPut` URL accepts any type and size. `PresignPutWith` also signs `Content-Type` and/or `Content-Length` (`s3.PresignPutOptions`): the uploader must send exactly those values or S3 answers 403. Browsers set `Content-Length` from the body but must send the `Content-Type` header explicitly (`fetch(url, {method: "PUT", headers: {"Content-Type": type}, body: file})`); invalid options return `s3.ErrInvalidPresign`. A signed `Content-Length` is an exact size, not a ceiling: pass the real file size the client declared (after checking it against your maximum), never the maximum itself, or every smaller file gets 403. Credentials are `config.Secret`; errors and `%+v` never show them.
- Integration tests run against RustFS (`rustfs/rustfs`, pinned in `.config/compose.yaml`; `task services:up`, port 59000); the driver passes `storagetest.Run` and `storagetest.RunTraversal`.

## Uploads

Package `upload` (BETA, stdlib only) goes beyond `storage.PutUploaded`: it never buffers a whole file.

```go
rules := upload.Images(5 << 20) // MaxFileSize + Types are required: zero Rules reject everything
rules.MaxFiles, rules.Dir = 3, "photos"
rules.Scanner = upload.ClamAV("127.0.0.1:3310") // optional

form, err := upload.Receive(c, disk, rules) // form.Values, form.Files[i].Path/Name/Type/Size/SHA256
```

- `Receive` reads `r.MultipartReader()` part by part and streams each file to the `storage.Disk` (a 64 MiB upload allocates about 100 KiB). `Rules` bound the file size, the whole request (`MaxSize`, default `MaxFiles*MaxFileSize + 1 MiB`; it replaces the router-wide body limit for that route), the file count, and field count/size. Sizes fail with 413, types/extensions/count with 422; on any error every file already written is deleted.
- Type checks: `http.DetectContentType` on the first 512 bytes must be in `Types`, and the client's extension must be one of those known for that type (`upload.Extensions("image/jpeg")` → `.jpg`, `.jpeg`), plus `Extensions` when set. The client's `Content-Type` is ignored. Stored names are random with the canonical extension; the sanitized client name (`upload.SanitizeName`) is metadata only.
- **`Rules.Types` is only as strong as the detector, and says so.** Detection is `http.DetectContentType`, whose vocabulary is narrow: `image/avif`, `image/heic`, `image/heif`, `image/jxl` and `image/tiff` are **not** in it (measured on Go 1.27.2 — the detector answers `application/octet-stream` for all five). A rule naming one of them used to be accepted and then match nothing, so the application believed it accepted AVIF and accepted none. Those types are now an `upload.ErrUndetectableType` configuration error listing `upload.DetectableTypes()`. The escape hatch is explicit: `application/octet-stream` **is** detectable (it is what the detector says when it cannot tell), so a service handling AVIF or TIFF allows that and checks the type itself with a real sniffer. Doing it deliberately is the point; a rule that quietly matches nothing is not.
- `upload.Save(ctx, disk, rules, field, filename, r)` applies the same checks to any reader (finished tus uploads, imports).
- Scanning: with `Rules.Scanner`, files are written to `QuarantineDir/.<random>` (dot-named, so `storage.Handler` never serves them), scanned, then copied to `Dir` and the quarantined copy deleted. `ErrInfected` → deleted + 422; a scanner error → deleted + 503 (fail closed), with the scanner error kept as the `*errs.HTTPError` cause for the log. `upload.ClamAV(addr)` speaks clamd's `INSTREAM` over TCP with per-operation timeouts.
- Nothing may read the body before `Receive`: `middleware.MethodOverride` leaves multipart bodies unread (multipart forms put `_method` in the query string) and handlers must not call `c.Input()`/`c.FormFile()` first.

Resumable uploads implement tus 1.0 core with the creation, expiration and termination extensions:

```go
tus, err := upload.Tus(upload.TusConfig{
	Dir: "storage/app/tus", BasePath: "/uploads/tus/", MaxSize: 2 << 30,
	Authorize: func(r *http.Request) error { /* session or token check */ return nil },
	OnComplete: func(ctx context.Context, info upload.TusInfo, open func() (io.ReadCloser, error)) error {
		rc, err := open()
		if err != nil {
			return err
		}
		defer rc.Close()
		_, err = upload.Save(ctx, disk, rules, "file", info.Filename(), rc)
		return err
	},
})
r.Handle("/uploads/tus/", tus)
app.OnShutdown(func(context.Context) error { return tus.Close() })
```

- `OPTIONS` advertises `Tus-Version`, `Tus-Max-Size`, `Tus-Extension`; `POST` checks `Upload-Length` (≤ `MaxSize`) and `Upload-Metadata` (≤ 4 KiB, 32 pairs) and answers 201 with `Location: BasePath + <26-char random id>`; `HEAD` returns `Upload-Offset`/`Upload-Length` with `Cache-Control: no-store`; `PATCH` needs `Tus-Resumable: 1.0.0` (412 otherwise), `Content-Type: application/offset+octet-stream` (415) and the current `Upload-Offset` (409), and appends the body as it streams — an interrupted request keeps what arrived, and the client resumes from the offset `HEAD` reports. Concurrent `PATCH`es on one upload get 423.
- Partial data lives in `Dir` through `os.Root`. The id is the capability, so `Authorize` is required (boot error when nil; return `nil` explicitly to allow everyone). Abandoned uploads expire after `Expiry` (24h): requests on them get 404 and `tus.Cleanup(ctx)` (schedule it) deletes them. When the last byte arrives `OnComplete` runs; its error is sent to the client (422 for validation; 5xx errors are also logged with their cause through the request logger) and the partial data is deleted either way. Validation means `*errs.ValidationError`, `z.FieldError` or `z.Issues` (the first message is the response text; a plain `Refine` error reads "The value field is invalid."); an `Authorize` error keeps its 4xx status (422 for z errors, anything else 403) but never its text.

Direct-to-storage uploads skip the app server: `upload.Presigner` (`PresignPut(ctx, key, contentType, maxSize, ttl)`) is an interface you implement for your storage provider; wrap `drivers/s3`'s `PresignPutWith(key, ttl, s3.PresignPutOptions{ContentType: contentType, ContentLength: maxSize})` and return `Content-Type` in `headers`, so the bucket enforces the type and size; plain `PresignPut(key, expires)` signs only the host. Despite its name, `Direct` passes the client's declared `size` (already checked against `Rules.MaxFileSize`) as `maxSize`, which is what a signed `Content-Length` needs: it is an exact size, so a wrapper that signed `Rules.MaxFileSize` would reject every smaller file with 403. The client must send exactly the size it declared. `upload.Direct(DirectConfig{Presigner, Rules, Authorize})` answers `POST {"filename","content_type","size"}` with `{"key","url","method":"PUT","headers","expires_at"}` after checking the declared type, extension and size, under a random key in `Rules.Dir` (TTL 15 minutes, at most 1 hour). The declared type cannot be trusted, so call `upload.Verify(ctx, disk, key, rules)` when the client reports the upload done: it sniffs the stored object and deletes it when it breaks the rules.

The HTMX starter ships `resources/views/components/upload.html` (a `data-upload` form with a `<progress>`) and a `/uploads` demo page. `resources/js/app.ts` swaps htmx 4's `fetch` for `XMLHttpRequest` on those forms (`htmx:before:request`) to report upload progress; no inline scripts, so the CSP holds. The demo stores files under `UPLOADS_DIR` (default `storage/app/uploads`); `UPLOADS_DISK=memory` swaps in `storage.NewMemory` for tests (refused in production), so the generated `TestUploads` never writes to the filesystem: on Windows, antivirus filters briefly recreate just-deleted files, which can make `t.TempDir` cleanup fail with "directory is not empty". Use a memory disk the same way in your own upload tests. Validate files received through `c.Input()` with [`z.File()`](validation.md#schemas).

## Archives

```go
entries, err := archive.Zip(readerAt, size, archive.Policy{
	MaxEntries: 512, MaxTotalSize: 64 << 20, MaxEntrySize: 8 << 20,
})
// entries[i].Key is safe to use as an identifier; Open() is bounded by Size.
```

`archive.Zip` reads the central directory under a policy and returns entries whose names are already safe keys. Every application that accepts a user-supplied archive needs the same defences, and getting any one wrong is a vulnerability rather than a bug, so they are here:

| Defence | What it does |
| --- | --- |
| entry count | `MaxEntries`, checked before anything is read |
| declared size | `MaxEntrySize` and `MaxTotalSize`, read from the **central directory**, so a bomb is refused on its claim rather than by inflating it |
| no paths | `Zip` takes no path of any kind and returns a key, so an entry name can never be an argument to a file operation (`TestSecurity_A01_ArchiveTakesNoPath` pins the signature) |
| name length and shape | `MaxNameLength`, plus a refusal for control characters and direction-changing runes — the name does not reach a path, but it does reach the metadata and from there a consumer's asset loader |
| key collisions | two entries resolving to one key are refused |
| bounded reads | `Entry.Open` is held to the declared size, so the declared total bounds what the archive can ever yield |

The collision one is the finding's own argument, and it is the one that **corrupts instead of failing**: `walk/frame.png` and `jump/frame.png` collapse to one key once the directory is dropped, so an app writes both frames under one name while its metadata describes one — every later frame off by one, a wrong result delivered as a correct one.

An escaping raw name (`../../etc/passwd`, an absolute path, a drive letter) is refused before `Policy.Key` sees it. The default `Key` is `path.Base`, which would quietly turn that into the perfectly valid key `passwd`: safe to use, an archive that should never have been accepted, and nothing in the log to say so.

`Zip` also refuses symbolic links, devices and encrypted entries (`ErrUnsafeEntry`) and, with `Policy.MaxRatio`, an entry compressed past that ratio; `Entry.Mode` and `Entry.CompressedSize` are exposed.

What stays with the application is the per-entry content rule: what a frame may contain, how big an image may be, which types are acceptable. Errors (`ErrPolicy`, `ErrTooManyEntries`, `ErrTooLarge`, `ErrNameTooLong`, `ErrUnsafeName`, `ErrDuplicateKey`, `ErrUnsafeEntry`, `ErrRatio`) never carry the raw entry name, which is attacker-controlled text a naive handler would put in a response body.

## Media types an app produces

`mediatype.Extension("image/avif")` → `.avif`, `mediatype.Label("image/avif")` → `AVIF image`, `mediatype.ByExtension(".avif")` → `image/avif`. This is the other direction from `upload.Extensions`: what to call a file the application **generated** and hands back as a download, independent of what any detector can recognise.

It is deliberately **not** a set of types an application accepts, and it is built so it cannot be used as one — three lookups, no exported list, no iterator, no `Known` predicate, pinned by `TestNoExportedListToMistakeForAnInputAllowlist`. An input policy is per application and is often the only thing keeping a vulnerable decoder unreachable: an app may rely on "no tool here accepts XML input", and a shared list that grew a type would take that argument away with no edit to the app. Validate input with `upload.Rules` or a detector of your own.

## Exports

Package `export` (stdlib only) streams downloads row by row from any `iter.Seq2[T, error]`, such as `orm` `Query.Each`, so large exports never sit in memory. Guide: [Exports](https://alexgalhardo.github.io/vukem/docs/digging-deeper/exports).

- `export.CSV(w, r, name, header, rows, record)`, `export.JSON` (one array), `export.NDJSON` (`application/x-ndjson`), and `export.WriteCSV(w, r, name, fn)` for multi-section CSV files. `export.EncodeCSV(w io.Writer, header, rows, record, opts...)` writes the same bytes (same `SafeCell`, `WithBOM`, `InsecureRawCells`) to any writer outside a request: a ZIP entry, a storage upload, a queued job; `export.EncodeNDJSON(w, rows)` does the same for NDJSON; a JSON array there is plain `encoding/json`.
- Attachments with `export.ContentDisposition(name)` (RFC 6266, RFC 5987 `filename*` for non-ASCII), `Cache-Control: no-store` and `nosniff`.
- CSV cells go through `export.SafeCell` (OWASP CSV injection); `InsecureRawCells()` opts out.
- Nothing is sent before the first row, so an early query error reaches the error handler. A failure after the first byte drops the connection: HTTP/1.x connections are hijacked and closed and the error wraps `export.ErrIncomplete`; where hijacking is impossible (HTTP/2) the function panics with `http.ErrAbortHandler`, which net/http recovers to reset the stream. A cancelled request context (client gone) returns an error with status 499, logged below error level.
- `FlushEvery(n)` (500 rows), `WriteTimeout(d)` (1 minute, renewed before writes to the client at most every `d/4` or 1s, cleared at the end, so long exports outlive the server `WriteTimeout`), `WithBOM()` for Excel (CSV only).
- The file-name sanitizer lives in `internal/disposition` and is shared with `web.Ctx.Download`.

## Sitemaps

Package `llmstxt` (stdlib only) renders `/llms.txt` (<https://llmstxt.org>: H1 title, `>` summary, details, H2 link lists, `## Optional`) and `/llms-full.txt` (header, then each `Link.Content` Markdown after a `---` rule with a `Source:` line) from a `llmstxt.Doc`. `llmstxt.Register(r, doc)` adds both GET routes (`text/plain; charset=utf-8`, `Cache-Control: public, max-age=3600`, `Last-Modified` from `Doc.LastModified`); `llms.txt` is rendered once with a strong ETag and 304s, `llms-full.txt` streams per request and ends with `TruncatedNote` past `Doc.MaxFullBytes` (16 MiB default); a `Content` error is a bare 500 before the first byte and an aborted connection after. Titles, notes and summary are flattened to one line with link brackets escaped, URLs must be absolute http(s) or root-relative and are percent-escaped (`TestSecurity_A03_LLMsTxtMarkdownInjection`). Site page: `site/content/docs/digging-deeper/llms-txt.mdx`.

Package `robots` (stdlib plus `router`) renders `/robots.txt` (RFC 9309) from a `robots.File` (`Groups` of `UserAgents`, `Allow`, `Disallow`; `Sitemaps`); `robots.Register(r, f)` serves it with an ETag and `Cache-Control: public, max-age=3600`. Values must be single-line paths (`/` or `*`, no `#`) and sitemaps absolute http(s) URLs (`TestSecurity_A03_RobotsRefusesInjectedLines`). `File.NoIndex` serves `robots.DisallowAll`; `NOINDEX` (`Config.NoIndex`) adds `middleware.NoIndex()` (`X-Robots-Tag: noindex, nofollow`) to the default server stack. Site page: `site/content/docs/digging-deeper/sitemaps.mdx`.

Package `sitemap` (stdlib only) streams XML sitemaps for catalogues too large to build in memory (<https://www.sitemaps.org/protocol.html>):

- `sitemap.NewWriter(w)` writes one `<urlset>`; `Add(sitemap.URL{Loc, LastMod, Alternates})` writes a URL with `<lastmod>` (RFC 3339, UTC) and `xhtml:link` hreflang alternates; `Close()` ends it. Wrap `w` in `gzip.NewWriter` for `.xml.gz` chunks.
- `Add` returns `sitemap.ErrFull` (nothing written) at `MaxURLs` (50,000) or `MaxBytes` (50 MiB uncompressed): close the chunk and start the next one. `sitemap.WriteIndex(w, []sitemap.Sitemap{...})` writes the index of the chunks.
- Only absolute `http`/`https` URLs of at most 2048 bytes and hreflang tags of letters, digits and `-` are accepted; values are XML-escaped (`TestWriterRejectsInvalidAndStopsWhenFull`). Site page: `site/content/docs/digging-deeper/sitemaps.mdx`.

## Events

```go
// app/events/order_shipped.go — vukem make:event OrderShipped
type OrderShipped struct{ OrderID int64 }

// app/listeners/notify_customer.go — vukem make:listener NotifyCustomer --event OrderShipped [--async]
func NotifyCustomer(ctx context.Context, e events.OrderShipped) error { ... }

// app/listeners/registry.go (make:listener appends), passed to vukem.WithListeners(listeners.All()...)
func All() []events.Registration { return []events.Registration{events.OnAsync(NotifyCustomer)} }

err := app.Events.Dispatch(ctx, events.OrderShipped{OrderID: 42})
```

- Typed by generics: `events.On(fn)` infers the event type from the function. Synchronous listeners run in registration order and the first error stops the chain and is returned (a panic is recovered, logged as `listener panicked` and returned as an error); listeners are named by their function (`listeners.SendWelcome`) or, when queued, their job kind; async ones (`OnAsync`) run on a bounded pool with a context detached from the request, log their errors and panics, and are drained by `app.Shutdown`; one dispatched while the bus is closing is dropped with a `WARN` log, so none starts after `Shutdown` returns.
- Tests: `events.NewFake()` records dispatches; `events.Dispatched[OrderShipped](fake)`.
- Queued listeners: `events.OnQueued("kind", fn)` enqueues the event and runs `fn` in a queue worker (see [Queue](#queue)).

## Rate limiting

```go
limiters, err := app.RateLimiters() // RATE_LIMIT_STORE=memory (default) or cache
loginIP, _ := auth.ThrottleKeys("email") // per email and IP; the second key is per email only
login := ratelimit.Middleware(limiters("login", 5, time.Minute), loginIP)
r.Post("/login", h.Login).Use(login)
```

Limiters are keyed by `ratelimit.ByIP` (default), `ByToken` (after `auth.Required` only), `ByUser(guard)` or your own `KeyFunc`; responses include `RateLimit-*` headers, `429` adds `Retry-After`; a failing store denies.

Choosing the key is the whole decision:

| Key | Bucket | When |
| --- | --- | --- |
| `ByIP` | client address (IPv6 grouped by `web.Services.IPv6Prefix`) | anything reachable unauthenticated |
| `ByToken` | the bearer token, hashed; the IP when there is none | API routes, behind an IP limit |
| `ByUser(guard)` | the account the guard authenticated; the IP when nobody is | an authenticated action whose budget belongs to the account |

`ByUser` is the key for a limit like "10 new API keys an hour". `ByIP` punishes everybody behind one NAT while an attacker rotates addresses, and `ByToken` finds no bearer token on a session request, so it falls back to the IP and a stolen session can mint keys faster than the owner can revoke them. An unauthenticated caller gets its IP key, never a shared one: a constant key would let any caller exhaust everybody's budget and an empty one would skip the limit entirely — so put an IP limit in front as well when the route is reachable without authentication. `install:auth` and `install:api` throttle logins, mails and tokens by default, through `app.RateLimiters()`. `vukem.WithRateLimiters(factory)` replaces the `RATE_LIMIT_STORE` factory (a limiter of your own, or a fake in tests).

| Store | Algorithm | Shared by servers |
| --- | --- | --- |
| `ratelimit.NewMemory(limit, window)` (`RATE_LIMIT_STORE=memory`; a window of zero or less is one second, here and in the Redis limiter) | GCRA, bursts up to `limit` (`ratelimit.NewMemoryBurst(rate, window, burst)` sets the burst apart) | no |
| `ratelimit.NewWindow(counter, name, limit, window)` (`RATE_LIMIT_STORE=cache`) | fixed window on `Increment`; up to 2×`limit` around a window boundary | yes, with `CACHE_STORE=database` (SQLite, PostgreSQL, MySQL) or a Redis cache store |
| `rc.RateLimiter(prefix, limit, window)` ([Redis](#redis)) | GCRA in a Lua script | yes |

GCRA needs compare-and-set, which `cache.Store` lacks, so the store-agnostic limiter uses fixed windows: correct with an atomic `Increment` alone (`cache.Database.Increment` is one upsert, so concurrent servers never read the same count). Window keys are hashed, limiter names are 1–64 of `A-Z a-z 0-9 . _ -`, and `RATE_LIMIT_STORE=cache` over the memory cache is a boot error.

## Bot challenge

`challenge.Middleware(verifier, when)` verifies a browser challenge on unsafe requests (signup, login, contact). `challenge.Turnstile(secret)` and `challenge.HCaptcha(secret)` return a `*SiteVerify` (siteverify protocol over `httpclient.Safe`, optional `Hostname` and `Action` checks; `Action` is the Turnstile widget's `data-action`, see <https://developers.cloudflare.com/turnstile/get-started/server-side-validation/>, read 2026-10-29); the token comes from the widget's form field or the `X-Challenge-Token` header (Inertia, JSON). A rejected token is a validation error on `challenge` (422 / redirect back), a provider failure a 503 (fail closed). `when` (nil: always) limits the check to suspicious clients, e.g. after a soft `ratelimit` budget runs out. Any type with `Verify(*web.Ctx) error` is a `Verifier` (errors wrapping `challenge.ErrRejected` are rejections). `challenge.TurnstileConfig` (env `TURNSTILE_SITE_KEY`, `TURNSTILE_SECRET_KEY`, `TURNSTILE_HOSTNAME`, `TURNSTILE_TIMEOUT`, `TURNSTILE_INSECURE_FAIL_OPEN`; off until both keys are set) renders the nonce'd script (`Script`) and widget (`Widget`), returns CSP sources (`CSPSources`) and a per-action verifier (`Verifier`, `Protect`); siteverify calls carry `remoteip` and an `idempotency_key` and retry once on a network error or 5xx (<https://developers.cloudflare.com/turnstile/get-started/server-side-validation/>, read 2026-11-01). `challenge.StepUp` is the step-up hook: `Require(c)` serves a `noindex`, `no-store` interstitial unless the client holds a signed clearance cookie bound to its IP prefix and User-Agent; `Handle` verifies, sets the cookie and redirects to a local path (`LocalPath`). Site page: `/docs/security/bot-challenge`.

## Queue

```go
type SendInvoice struct{ OrderID int64 }
func (SendInvoice) Kind() string { return "send_invoice" }

// app/jobs/registry.go; bootstrap passes vukem.WithJobsFunc(jobs.All)
func All(app *vukem.App) []queue.Registration {
	return []queue.Registration{
		queue.Handle(HandleSendInvoice(app),
			queue.Retries(5), queue.Backoff(queue.Exponential(time.Second)), queue.Timeout(time.Minute)),
	}
}

q, err := app.Queue()
err = q.Dispatch(ctx, SendInvoice{OrderID: 1}, queue.OnQueue("billing"), queue.Delay(5*time.Minute))
err = q.DispatchTx(ctx, tx, SendInvoice{OrderID: 1}) // exists only if tx commits (every driver)
err = q.Dispatch(ctx, SendInvoice{OrderID: 1}, queue.Unique("order-1")) // no-op while one is queued, running or retrying
```

- Payloads are JSON; `Kind()` maps to the registered handler (no reflection-based class names). Registering a kind twice is a boot error.
- A handler that knows when to try again returns `queue.RetryAfter(delay, err)` (a `429` with `Retry-After`): the delay replaces the backoff of that attempt, found through any wrapping (`errors.AsType[*queue.RetryAfterError]`, and `errors.Is` still reaches `err`). The attempt still counts, so the last one fails the job whatever the delay; `queue.ErrPermanent` wins; a negative delay is zero and one above `queue.MaxRetryAfter` (24h) is cut to it. Memory, database and Redis store the time in the released job; `sync` has no retries and returns the error to the `Dispatch` caller.
- **Job middleware.** `queue.Use(mw...)` is a handler option (ignored on `Dispatch`: a function is not stored with the job); `type Middleware func(ctx, next func(context.Context) error) error`, the first one outermost, inside the job timeout and the panic recovery. `queue.MessageFrom(ctx)` gives a middleware or a handler the job being run. Two come with the package, over core `ratelimit` and `cache`: `queue.Throttle(limiter, key)` and `queue.WithoutOverlapping(cache, func(ctx, J) string, wait)` (lock TTL is the job timeout plus one minute; both fail closed when the limiter or the store does). Their keys are global, not per tenant: a provider's limit and a shared account are one resource; put the tenant in the lock key (the ctx has it) to separate them. A job they hold back goes to the queue with `ErrThrottled` or `ErrOverlapping` and **uses no attempt** for up to `queue.MaxDeferral` (24h) from the first hold, kept in `LastError`, so no driver needs a schema change; after that each hold uses an attempt.
- **Context propagation.** Nothing of the dispatching context reaches the job unless the app registers a `queue.Propagator{Key, Extract, Inject}` (or an instrumentation provider does: `drivers/otel` registers its trace context) with `vukem.WithQueuePropagator` (or `q.Propagate`): an explicit allowlist for a tenant or a request id, never a secret, since the values are stored in clear. They are read at dispatch (also `DispatchTx`), kept through retries, the failed jobs and `queue:retry`, injected into the context before the middleware, and travel on to jobs dispatched from that job. Bounded to `queue.MaxMetaBytes` (8 KiB). The database driver keeps them in the nullable `meta` column that `CreateTables` and `queue.Migrations` add; a table without it keeps working for jobs with nothing to carry and refuses the others with `queue.ErrNoMetaColumn`. Memory and Redis store the field with the message. Old workers on an upgraded table ignore the column: during a rolling deploy their jobs run without the values. A job dispatched with values has an id ending in `+v`, the one thing every release and driver keeps: a worker that gets it without values fails it for good with `queue.ErrValuesLost` instead of running it, and `Database.Retry` leaves it in the failed jobs (or returns `ErrNoMetaColumn` when only the jobs table cannot hold them) while re-queuing the others. `Propagator.Scope` marks a value that separates jobs, such as a tenant: `queue.Unique` keys are then per value. Without a scoping value the unique id is unchanged. Work that spans several jobs takes the values once with `q.Carry(ctx)`, stores `Carried.Encode()`, and dispatches the later jobs with `q.DispatchKindCarriedTx` after `queue.DecodeCarried`: the zero value, unreadable input and propagators that no longer give the stored scope fail with `queue.ErrValuesLost` before anything is stored. `FailedStore` (`queue:failed`, `queue:retry`, `queue:forget`) spans every scope: it is for operators, never for a tenant's request.
- **Job chains.** `q.DispatchChain(ctx, queue.Chain(a, b, c).Catch(d), opts...)` (and `DispatchChainTx`) queues `a`; each next step is stored in the same driver operation that removes the one before (`queue.Chainer`: `AckAndPush`/`FailAndPush`, one transaction on the database driver), so a crash neither loses nor repeats a step, and a retried step never starts the next twice. A step that fails for good (`ErrPermanent`, retries exhausted, `Cancel`, unknown kind) stops the chain and queues `Catch`, which reads the failed step with `queue.FailureFrom(ctx)`; the remaining steps stay with the failed job, so `queue:retry` resumes there (and `Catch` runs again if it fails again). Every kind is checked at dispatch; options apply to every step, `Delay` to the first; `Unique` is refused. Memory, database, `queue.Fake` support it; `sync` runs the chain inline until the first error; other drivers (Redis) return `queue.ErrChainUnsupported`. The remaining steps travel in the payload under the stored kind `vukem.chain:<kind>`, with no schema change: a worker of an older release does not know that kind and fails the job with everything in it, rather than running one step and dropping the rest.
- **Job batches.** `id, err := q.DispatchBatch(ctx, queue.Batch{Name, Jobs, Then, Catch, Finally, AllowFailures}, opts...)` (and `DispatchBatchTx`) creates a tracked batch and enqueues its member jobs in one atomic operation (`queue.Batcher`). `Then`, `Catch` and `Finally` are jobs, not functions, so they survive a restart; member jobs and callbacks read the batch id with `queue.BatchIDFrom(ctx)` and `Catch`/`Finally` read the first failed member with `queue.FailureFrom(ctx)`. `q.BatchStatus(ctx, id)` returns `Total`, `Pending`, `Failed`, `Cancelled`, `Finished()` and `Progress()`. Each member job settles atomically with a per-index bitset, so concurrent workers, stale-reservation takeovers and retried failed jobs never double-count or fire `Then`/`Catch`/`Finally` more than once. An empty batch finishes immediately and queues `Then` and `Finally`. With `AllowFailures` false (the default), the first final failure cancels the batch and drops waiting member jobs; `q.CancelBatch(ctx, id)` drops waiting jobs, cancels in-process running member jobs with `ErrCancelled` and queues `Finally` once in-flight jobs finish. Scoping propagators (`Propagator.Scope`) isolate `BatchStatus` and `CancelBatch` per tenant (`ErrBatchNotFound` across scopes), and callbacks inherit the batch's propagated metadata. `q.PruneBatches(ctx, before)` deletes finished or cancelled batches older than `before`, of every scope, and leaves active ones untouched; a context with a scope is refused with `queue.ErrScopedPrune`. The database driver keeps batches in `job_batches` (`DatabaseOptions.BatchesTable`, created by `CreateTables` and `queue.Migrations` as `BatchMigrationID`; missing table fails closed with `ErrNoBatchTable` while regular jobs keep working). Memory, database and `queue.Fake` implement `Batcher`; `sync` runs batches inline and returns `ErrBatchUnsupported` for status/cancel/prune; Redis returns `ErrBatchUnsupported`. Member jobs and callbacks travel under the reserved kind `vukem.batch:<kind>`, so older workers never silently skip counter updates.
- **Debounce.** `queue.Debounce(key, delay, maxWait)` keeps one waiting job per kind and key: a new dispatch replaces its payload and pushes it `delay` ahead, but never past `maxWait` after the first dispatch of the waiting job (0 means ten delays). A running job is not touched (the next dispatch stores a new one); a job waiting for a retry is superseded, with fresh attempts. Scoping propagators make it per tenant. It replaces `Delay`, and is refused with `Unique` or in a chain; `sync` returns `ErrInlineDelay` and a driver that is not a `queue.Debouncer` (Redis) `ErrDebounceUnsupported`. The database driver needs no schema change: the key is the primary key (`d:…:<slot>`), one slot per job of the key that is running at once, so concurrent dispatches leave one job; a dispatch racing the end of a running one can leave two (one extra run). `DispatchID` returns the id of the stored job.
- `queue.Unique(key)` makes a dispatch idempotent (stable id from kind and key; the driver's primary key refuses the second copy; free again after ack or failure, no window). `queue.Jitter(fn, fraction)` spreads a backoff by ±fraction.
- Defaults: queue `default`, 3 retries with exponential backoff from 1s (capped at 1h), 1-minute timeout per attempt; options on `Handle` set the defaults, options on `Dispatch` override them.
- `QUEUE_CONNECTION`: `sync` (default; the job runs inside `Dispatch` and its error is returned; a delayed job is refused with `queue.ErrInlineDelay` instead of running early, so use `memory`, `database` or `queue.Fake` where jobs are delayed), `memory` (in process; `serve` runs workers, `QUEUE_CONCURRENCY` default 4, `QUEUE_NAMES` in priority order, `QUEUE_LIMITS=ingest=2` caps the running jobs of a queue per process so a slow queue cannot take every worker; same for every driver and for `queue:work`), `database` (SQLite, Postgres or MySQL; see below). Any other value is an `app.Queue()` error. `vukem.WithQueueWork(queue.WorkOptions{Sleep: 200 * time.Millisecond, ...})` sets the worker that `serve` runs in code: a field that is set (Queues, Concurrency, Limits, Sleep, StopTimeout) replaces the `QUEUE_*` value, and `Sleep` is the polling interval (1s by default). Redis is not a `QUEUE_CONNECTION` value: wire it with `vukem.WithQueueDriver` / `WithQueueDriverFunc` ([Redis](#redis)).
- `serve` runs a queue worker: always for `memory`, and for `database` and custom drivers (`WithQueueDriver`, e.g. Redis) unless `QUEUE_IN_SERVE=false` (default `true`, mirroring `SCHEDULE_IN_SERVE`). A worker in `serve` next to `queue:work` processes is safe (atomic reservations with an owner token), it only adds workers. The runner exits at once for an inline driver.
- **Permanent failures:** a handler that wraps `queue.ErrPermanent` (`fmt.Errorf("convert %d: %w: %w", id, err, queue.ErrPermanent)`) skips its remaining retries. The job is *failed*, not acked: it lands in the failed jobs with the handler's error, so `queue:failed` still shows it and `queue:retry` can re-run it once the input is fixed — acking would delete a job nobody ever saw fail. It beats both the retry budget and the free-interruption grace, since the handler's verdict is better information than either. On an Inline driver (`sync`) there are no retries to skip and the error reaches the `Dispatch` caller unchanged, wrapping the sentinel.
- **Attempt in the handler's context:** `a, ok := queue.AttemptFrom(ctx)` returns `queue.Attempt{Number, MaxRetries}` plus `a.Last()` (`Number > MaxRetries`), so a handler can settle the row it owns on its last attempt instead of leaving it `running` forever when the retries run out. `ok` is false outside a worker (a handler function called directly in a test), where a zero `Attempt` would read as a last attempt. The context carries it because every handler already takes `ctx` first: the alternative — a wider handler signature — would break `queue.Handle`/`HandleKind` and every registered handler, including the framework's own (queued mail, queued listeners, webhook delivery). With an Inline driver (`sync`) the job gets exactly one attempt, so `MaxRetries` is 0 and `Last()` is true whatever `Retries` says; a handler that relies on `Last()` therefore behaves the same in `sync` development and in a worker.
- Workers (`q.Work`) recover panics, retry with backoff, then move the job to the failed jobs with its last error. On shutdown they stop reserving and let running jobs finish (their context is not cancelled; the job timeout still applies) for up to `WorkOptions.StopTimeout` (`SHUTDOWN_TIMEOUT` in `serve` and `queue:work`); then their context is cancelled. A job that fails with that cancellation (`context.Canceled`/`DeadlineExceeded`) is released without using an attempt, `queue.MaxFreeInterruptions` (3) times in a row (the count is kept in `LastError`, so no driver needs a schema change); later interruptions use attempts and other errors are retried or failed as usual. Interrupted jobs run again from the start: handlers must be idempotent and honor `ctx`. Each `Ack`/`Release`/`Fail` of a worker is bounded by 10s, so a hanging store cannot hold `queue:work` or the shutdown.
- **Long jobs that must not run twice** (a render, an export). Delivery is at least once, the progress a handler reports is not stored, and `Cancel` only reaches a job running in the same process (next item). State that must survive a restart or be reached from another process belongs in your own table: dispatch with `queue.Retries(0)` so a failure is not retried, then start the handler with a conditional claim such as `UPDATE renders SET state = 'running' WHERE id = ? AND state = 'queued'` and do the work only when one row changed. Write progress to that row from the handler, and cancel by setting a `cancel_requested` flag the handler polls between steps. A job interrupted by shutdown is released without using an attempt (see above), so it runs again: the claim must tell a second delivery of the same job from a duplicate, for example by resetting the row to `queued` when the handler sees its context cancelled.
- **Progress and cancel of a running job.** `queue.Progress(ctx, fraction, message)` in a handler reports how far the job is (fraction clamped to [0, 1], NaN ignored; a no-op outside a queue handler). It reaches the hook set with `queue.WithProgress(func(ctx, queue.JobProgress))` on `Handle`/`HandleKind` (a handler option: a function is not stored with the job, so on `Dispatch` it is ignored) and every observer that also implements `queue.ProgressObserver` (`ObserveProgress`). `q.DispatchID(ctx, job, opts...)` (and `DispatchKindID`) is `Dispatch` that returns the job id (the id of the existing job for a `Unique` one). `q.Cancel(id)` cancels the context of that job's running attempt in this process, with `context.Cause` = `queue.ErrCancelled`; a handler that honours its context returns, and the job fails with `ErrCancelled` and `ErrPermanent` (no retries: it moves to the failed jobs); a handler that returns nil anyway completes normally. It returns `queue.ErrNotRunning` when the job is not running here. Limits: progress is not persisted or queryable (the hook decides what to keep; a restart loses it), there is no cross-process cancel (a worker in another process, or a job only queued, is `ErrNotRunning`; a queued job is not removed), and a job run inline by `Sync` finishes before `Dispatch` returns, so only the `JobDispatched` event of an observer shows its id in time. Handlers keep honouring `ctx`: a cancel cannot stop code that ignores it.
- Time: `queue.Delay`, retry backoff and the drivers' availability checks use one clock. `app.Queue()` sets the app clock (`WithClock`) with `Queue.SetClock` and on drivers implementing `queue.Clock` (`Memory`, `Database`, Redis `Queue`), so fake clocks make delayed jobs due.
- **Database driver** (`QUEUE_CONNECTION=database`, SQLite, Postgres and MySQL): tables `jobs` and `failed_jobs` (`QUEUE_TABLE`, `QUEUE_FAILED_TABLE`; `jobs` collides with the obvious name for a domain table, see [tables the framework owns](database.md#tables-the-framework-owns)) are created at `Boot` (on first use when the app is not booted; an unreachable database then fails the boot of every command with an error naming `QUEUE_CONNECTION=database`), so the first `app.Queue()` never runs DDL inside a transaction (on SQLite that would wait for the writer connection the transaction holds). Jobs available and created in the same millisecond pop in push order within one process: the jobs table has a `seq BIGINT NOT NULL DEFAULT 0` column, a per-driver counter seeded by the wall clock, and `Pop` orders by `available_at, created_at, seq, id`; across processes same-millisecond jobs interleave roughly by real time. `CreateTables` adds `seq` to a table created before v0.26.0 (existing rows keep 0 and still pop first, since they are older; any probe error other than an unknown column, such as a permission or connection error, fails `CreateTables` instead of triggering the `ALTER`). `queue:retry` gives a retried batch one `seq`, so retried jobs of the same millisecond pop in id order. A table created by your own migration needs the column, or `Push` fails; `queue.Migrations` (or `stores.Migrations`, see [managing them with migrate](database.md#managing-them-with-migrate)) ships the right DDL, and the boot-time creation stays as the fallback for apps that do not register it. With `StopWhenEmpty` (`queue:work -once`, `-stop-when-empty`) a reserve error ends `Work` with that error instead of looking like an empty queue. Workers reserve a job atomically (one `UPDATE … RETURNING`; Postgres and MySQL use `FOR UPDATE SKIP LOCKED`), so any number of `queue:work` processes can share them. A job whose worker died is taken over after its timeout plus one minute: delivery is at least once, so make handlers idempotent.
- `q.DispatchTx(ctx, tx, job)` ties the job to the caller's transaction: it exists only if the transaction commits. The database driver inserts it in the transaction; drivers without transactional storage (`sync`, `memory`, `queue.Fake`, Redis) dispatch it from `database.Tx.AfterCommit`, so the same code works in tests and development. On `sync` the job then runs right after the commit and a handler error is logged (the caller already returned). Errors known up front (unknown kind, `ErrInlineDelay`) are returned inside the transaction; with a `*database.DB` the job is dispatched at once.
- `JobEvent` carries `Attempt`, `MaxRetries` and `Final`, so a dashboard can tell a failure that will be retried from one that killed the job: `Final` is true only when the job moved to the failed jobs (permanent, or out of retries), and false for an attempt a shutdown gave back — which `Attempt` and `MaxRetries` alone cannot distinguish from an exhausted one, since the free attempt is counted before it is given back.
- Job observers (`queue.Observer`: dispatched, processed, failed; never the payload): `q.AddObserver` appends, `q.SetObserver` replaces them all; `app.Queue()` adds devtools and the `app.Instrument` hooks. Nil observers, typed nil pointers included, are ignored. A panicking observer is logged (observer type, job kind and id, panic value) and skipped: the dispatch or attempt goes on and the observers after it still run.
- **The queue does not store progress** (decided, not an omission). `queue.Progress` above hands each report to the process running the job; keeping it is the app's job. The queue's contract is delivery: `Push`/`Pop`/`Ack`/`Release`/`Fail` plus the retry policy. A long job's percentage, phase and byte counters belong to the job's own domain row, not to the message, for four reasons:
  - The reader is the HTTP layer, usually in another process (`serve` and `queue:work` are separate services), so progress needs shared, queryable storage with its own shape and retention — which is a table, and the app already has one for the work being tracked. The message is deleted on `Ack`, exactly when a UI still wants to show "done".
  - `queue.WithProgress` and `queue.ProgressObserver` do not replace it: they run in the worker process, on the handler's goroutine, so a value only reaches the web process if the hook writes it somewhere shared.
  - Delivery is at least once and an interrupted or taken-over job runs again from the start, so a counter the queue owns would go backwards or lie after a retry. A row the handler owns is reset by the handler, in the same transaction as the work it describes.
  - Carrying progress in the message would need a new `Driver` method, breaking every driver (including third-party ones) for data the queue itself never reads.

  The pattern that works, and the one to copy: the handler writes its own progress row (`UPDATE conversions SET phase = $1, done_bytes = $2 WHERE id = $3`) with `app.DB()`; HTTP reads that row, and streams it with [`sse.Hub`](frontend.md#sse) plus an `sse.Broker` when the producer and the consumer are different processes. Stamp `queue.AttemptFrom(ctx)` into the row so a restarted attempt is visible instead of looking like progress going backwards, and close the row on `queue.ErrPermanent` or on `Attempt.Last()` so it never stays `running` after the job is gone.
- Commands: `queue:work [-queue high,default] [-concurrency 4] [-once] [-stop-when-empty] [-sleep 1s]` (Ctrl+C drains running jobs), `queue:failed [-json] [-limit 100]`, `queue:retry <ids…|all>`, `queue:forget <ids…|all>`. They run in their own process, so they need a shared driver (`database`, Redis): `queue:work` on `sync` exits at once with `QUEUE_CONNECTION=sync runs jobs during Dispatch, so queue:work has nothing to process`, and the failed-job commands on `sync` or `memory` (whose failed jobs live in the serving process) return an error wrapping `vukem.ErrNoFailedStore` that names the setting.
- The `database/dbtest` conformance suite covers the driver (exactly-once processing with concurrent workers, `DispatchTx` rollback, failed/retry/forget, takeover of abandoned jobs) on SQLite and Postgres.
- `vukem make:job SendInvoice` writes `app/jobs/send_invoice.go` (job type, `Kind`, and `HandleSendInvoice(app *vukem.App)` returning the handler) and registers `queue.Handle(HandleSendInvoice(app))` in `app/jobs/registry.go`, whose `All(app)` `bootstrap` passes to `vukem.WithJobsFunc`. Handlers reach `app.DB()`, `app.Now()` and `app.Mailer()` without globals; the function runs once, inside the first `app.Queue()` call (a panic in it becomes that call's error). It may get `app.DB()`, `app.Mailer()`, `app.Crypt` and `app.Now()`, but must not dispatch: `app.Queue()`, `app.Events.Dispatch` with queued listeners, `SendLater`/`MailLater` or running scheduled jobs wait for the queue being built and deadlock (handlers may do all of that when they run). Projects whose `All()` takes no app keep getting dependency-free handlers registered with `WithJobs`.
- **Queued mail:** `mailer.SendLater(ctx, mailable)` / `app.MailLater(ctx, mailable)` renders now and sends from a job (retried; the message ID is stable across retries). The payload is the rendered message sealed with `app.Crypt`, so mail bodies and addresses never reach the jobs tables in clear text. Clear-text mail jobs (queued before v0.24.0) fail unless `QUEUE_ALLOW_LEGACY_MAIL=true`, an upgrade window that logs a warning per job: drain the queue before upgrading, or set the flag until the old jobs are gone. The additional data is fixed, so someone with write access to the jobs table can replay a sealed mail (accepted: that access allows worse).
- **Queued listeners:** `events.OnQueued("update_stock", listeners.UpdateStock)` (or `make:listener UpdateStock --event OrderShipped --queued`) enqueues the event as JSON and runs the listener in a worker; `Dispatch` returns only enqueue errors.
- **Outgoing webhooks:** `webhook.Sender` registers a `webhook.deliver` job (`s.Job()`) and `s.Send(ctx, q, webhook.Delivery{Endpoint, Payload})` enqueues it. Each attempt looks the endpoint up by id (URL and secret never enter the jobs tables), signs it with the Standard Webhooks scheme and posts through `httpclient.Safe`: 2xx succeeds, 410 Gone stops (`OnGone`), anything else retries (8 times, exponential from 30s). `webhook.SQLDeliveryLog` records each attempt in its own table; apps with an existing deliveries table implement `webhook.DeliveryLog` (or wrap a function in `webhook.DeliveryLogFunc`) and map `Attempt` onto their columns. See [security.md](security.md#building-blocks).
- **Testing:** pass `vukem.WithQueueDriver(fake)` with `fake := queue.NewFake()`; `queue.Dispatched[jobs.SendInvoice](fake)` returns the dispatched jobs, and `q.Work(ctx, queue.WorkOptions{StopWhenEmpty: true})` runs them when the test wants to.
- Inspired by River (typed workers, transactional enqueue) and goqite (SQLite).

## Durable workflows (`contrib/workflow`, experimental)

Separate module `github.com/AlexGalhardo/vukem/contrib/workflow` built on `queue` and `database` (core never imports it). Flows that span hours or days (send welcome, sleep 72h, wait for approval, send follow-up) run as plain Go code:

```go
eng, err := workflow.New(db, q, workflow.Options{})
err = eng.CreateTables(ctx) // or register workflow.Migrations(opts)
err = eng.Register(workflow.Define[Onboard]())
id, err := eng.Start(ctx, Onboard{UserID: 42})
```

- **Replay and step persistence.** `run.Do(name, fn)` and `workflow.Step[T](run, name, fn)` commit each completed step to `workflow_steps` (JSON output); on crash, retry, sleep wake or restart, completed steps return their stored output without re-running. Steps execute at least once if a crash occurs between an external side effect and commit — pass `run.IdempotencyKey(stepName)` to external APIs.
- **Durable sleep and typed resume tokens.** `run.Sleep(name, d)` parks the run in `StatusSleeping` and schedules a delayed advance job without holding a worker. `workflow.Wait[T](run, name, workflow.WaitOptions{Timeout, OnToken})` generates a cryptographically random, single-use resume token (`<waitID>.<secret>`), stores only the SHA-256 hash of `secret` in `workflow_waits`, and pauses until `workflow.Resume[T](ctx, eng, token, payload)` verifies the hash in constant time (`crypto/subtle.ConstantTimeCompare`), consumes the token atomically and re-enqueues the run (or `Timeout` elapses with `workflow.ErrWaitTimeout`). Raw tokens are never stored, logged or echoed in errors.
- **Exclusive leases and recovery.** Advancing a run claims a time-bounded `lease_owner` on `workflow_runs` (`Options.LeaseTTL`, default 5m), so two workers never advance one run concurrently; every step commit verifies `lease_owner` (`ErrLeaseLost`). `eng.RecoverStalled(ctx)` re-queues expired leases, overdue sleeps and timed-out waits.
- **A run belongs to whoever started it.** `Start` stores the values of the queue's propagators on the run (`queue.Carried`, columns `scope` and `carried` of `workflow_runs`), and every advance job takes them from there with `queue.Queue.DispatchKindCarriedTx`: resume, retry, sleep, timeout and recovery never use the caller's context, also with `sync`. A step therefore sees the starter's tenant, user and request id.
- **Scope.** Propagators with `Scope: true` also scope `Inspect`, `List` and `Cancel` (`ErrRunNotFound` across scopes; a caller without a scope reaches only runs started without one). Administration uses `InspectUnscoped`, `ListUnscoped`, `CancelUnscoped` and `PruneUnscoped`.
- **Who may resume.** The token is the authorization: a context without a scope (an e-mail link, a webhook) resumes any run. A context with a scope is refused on the run of another scope with `ErrInvalidToken`, and the token stays usable. A run without a scope accepts any caller.
- **Fail closed.** A run whose stored values are missing or disagree with its scope is failed by `RecoverStalled` or the worker (`queue.ErrValuesLost`). A process that did not register the scoping propagator runs nothing: its `RecoverStalled` and `Resume` return `queue.ErrValuesLost` and change nothing, and an advance job it picks goes to the failed jobs while the run waits for `queue:retry` or the next recovery. Removing a scoping propagator, or changing `Scope` on a key, strands the stored runs the same way.
- **Determinism rules.** Repeating a step name (`ErrDuplicateStepName`), changing the order, name or kind of recorded steps, or returning early before recorded history (`ErrStepMismatch`, both wrapping `ErrNonDeterministic`) fails the run permanently without corrupting its history.
- **Lifecycle.** `StartTx`/`StartNamedTx` tie workflow creation to a database transaction; `Cancel(ctx, id)` marks the run cancelled, invalidates open resume tokens and cancels any in-process attempt; `Inspect`, `List` and `PruneUnscoped` inspect and clean up runs. Parallel steps and inboxes are out of scope in the first version.

## Scheduler

```go
// routes/schedule.go (bootstrap passes it to vukem.WithSchedule)
func Schedule(s *schedule.Schedule, app *vukem.App) {
	s.Command("reports:send", "--daily").DailyAt("08:00").WithoutOverlapping()
	s.Job(jobs.PruneSessions{}).Hourly()
	s.Func("ping", func(ctx context.Context) error { ... }).EveryFiveMinutes()
	s.Func("invoices", sendInvoices).Cron("30 9 1 * *").In(saoPaulo)
}
```

- Expressions: five-field cron (`*`, values, ranges, steps, lists, `JAN`/`MON` names, `@daily`-style macros; Vixie semantics: the day fields combine with OR only when both are restricted, and with AND when either starts with `*`, such as `*/2`) or helpers: `EverySeconds(n)` (positive divisors of 60 under 60: `1, 2, 3, 4, 5, 6, 10, 12, 15, 20, 30`, clock-aligned), `EveryMinute`, `EveryFiveMinutes`, `Every(15*time.Minute)` (whole minutes dividing an hour, or exactly `24*time.Hour`), `Hourly`, `HourlyAt`, `Daily`, `DailyAt("HH:MM")`, `Weekdays`, `WeeklyOn`, `MonthlyOn`. Bad expressions panic at boot. The parser is fuzzed.
- Time zone: `SCHEDULE_TIMEZONE` (IANA name, default UTC; the zone database is embedded, so it works on Windows hosts without one) or `.In(loc)` per task.
- Daylight saving time follows Vixie cron: a task with a fixed hour runs once per wall-clock day, so it does not run twice when the clock goes back and runs right after the jump when the clock skips its time; a task with a wildcard hour (`*/15 * * * *`) follows real time. `Next` does not apply this rule.
- `WithoutOverlapping()` takes a lock (`schedule:<app>:<task>`) in `App.Cache` (use `CACHE_STORE=database` or Redis when several servers run the schedule); a run is skipped while the previous one holds it.
- `OnOneServer()` takes a per-occurrence lock (`schedule:one:<app>:<task>:<minute>`, never released, expires after 1h; sub-minute tasks add the second `:<second>` and expire after 5m, keeping minute-level keys unchanged) in `App.Cache`: one scheduler runs the occurrence, the others skip it. It fails closed: with a lock store `cache.Shared` does not report as shared (the memory cache, or a store without `cache.Sharer`) `Schedule.Validate` returns `schedule.ErrLocksNotShared`, `app.Schedule()` fails (so `serve`, `schedule:work` and `schedule:run` do not start) and the task refuses to run.
- Lock keys carry `<app>`, the normalized `APP_NAME` (`schedule.Options.Namespace`), so apps sharing one Redis or cache table keep their locks apart: give each app a unique `APP_NAME` (or `CACHE_PREFIX`). Upgrading changes the keys, so a run in progress during that deploy is not seen by the new version.
- `serve` runs the scheduler in process by default (`SCHEDULE_IN_SERVE=true`), so a single-process deploy still runs the hourly `session:prune`/`cache:prune`; it starts only when tasks exist and stops with the app (stops ticking, gives running tasks `SHUTDOWN_TIMEOUT`, then cancels their `ctx`; `schedule.Options.StopTimeout`, default 30s outside the app). Tasks must honor `ctx`: one that ignores it holds shutdown. Set `SCHEDULE_IN_SERVE=false` when a dedicated process runs the schedule instead: `vukem schedule:work` (ticks at each clock-aligned occurrence, drains running tasks on shutdown within `SHUTDOWN_TIMEOUT`) or one cron entry: `* * * * * cd /app && ./app schedule:run`. `schedule:run` refuses schedules containing sub-minute tasks (`schedule.ErrSubMinuteNeedsWork`) rather than running them silently once a minute. `vukem schedule:list` shows each task's expression (e.g. `every 10s`) and next run.
- Several replicas: each process running the scheduler fires every due task (no leader election). Tasks without `WithoutOverlapping()` run once per replica; `WithoutOverlapping()` with a shared lock store only skips a run while another replica still holds the lock, so a short task can still run on several replicas in the same minute (with the in-memory cache, locks are per process). Built-in prune tasks are idempotent; for run-once tasks use `OnOneServer()` with a shared cache, or set `SCHEDULE_IN_SERVE=false` and run a single `schedule:work`.
- Tasks run concurrently; failures and panics are logged and do not stop other tasks. Command tasks run in the same process through `App.Call`.

## Concurrent work

```go
err := task.Run(ctx, loadUsers, loadOrders)                  // every function at once
parts, err := task.Map(ctx, chunks, cpu.Count(), transcribe) // at most cpu.Count() at a time
err = task.Each(ctx, files, 4, convert)                      // Map without results
```

- The first error cancels the context of the other functions (its cause is that error), nothing new starts, and the call returns it only after every started function ended: no goroutine outlives the call. Functions must honor `ctx`; one that ignores it holds the call.
- A panic becomes a `*task.PanicError` with `Value` and `Stack`; its message carries the stack, and it unwraps to the panic value when that is an error. `runtime.Goexit` is an error too, never success.
- `Map` returns the results in input order, and `nil` on error: there are no partial results. A limit below 1 is an error, never "no limit".
- A cancelled parent context starts nothing more; the call returns an error matching both `ctx.Err()` and `context.Cause(ctx)`. When every item had already succeeded, it returns `nil`.
- `vukem update:deps` uses `task.Map` to query the registries.

This is for work the caller waits for. See [Background work after the response](#background-work-after-the-response) and [Queue](#queue) for work it does not wait for.

## Ticks

```go
vukem.WithRunner("flush-views", vukem.Tick(10*time.Second, flushViews, vukem.TickOnStop()))
```

- `vukem.Tick(every, fn, opts...)` returns an ordinary `vukem.Runner` for work of one process, such as writing a `cache.Buffer`. Work that only one server must do belongs to the [scheduler](#scheduler).
- The first call comes `every` after the start and the interval counts from the end of each call, so calls never overlap. `TickJitter(d)` adds a random delay below `d` to each interval.
- An error or a panic is logged (`tick failed`, with the runner name) and the next call still happens. A non-positive interval, a nil `fn` or a negative jitter panics at declaration.
- `TickOnStop` calls `fn` once more at shutdown. `Run` makes that call through the optional `vukem.AfterStopper` interface: after every runner returned (the HTTP server has drained) and before the `OnShutdown` hooks and providers, so the database is still open. Its context is not cancelled and ends with `SHUTDOWN_TIMEOUT`, which the hooks share; its error is part of `Run`'s. A periodic call still running at that point is never overlapped: the final one is skipped and reported.
- Ticks run with `serve` (`App.Run`), not in `queue:work`, `schedule:work` or other commands. What async event listeners do after the runners stopped is not seen by the final call.

## Background work after the response

```go
err := app.Background(c.Context(), "count-view", func(ctx context.Context) error {
	return countView(ctx, post.ID)
})
```

- `fn` gets the values of the context (request id, tenant, logger fields) without its cancellation, and is cancelled after `BACKGROUND_TIMEOUT` (30s). Errors and panics are logged with the name (`background task failed`).
- At most `BACKGROUND_CONCURRENCY` (64) tasks run; above that the call returns `vukem.ErrBackgroundFull`. Nothing waits in a queue.
- At shutdown the app waits for the running tasks after the runners stopped (so requests still being answered can start one) and before the `AfterStop` calls and the hooks, within `SHUTDOWN_TIMEOUT`; then it cancels them and reports the error. From then on the call returns `vukem.ErrBackgroundClosed`.
- It does not know about transactions: it starts at once, even inside `db.Tx`, and may not see uncommitted rows. Use `tx.AfterCommit(func(ctx context.Context) { ... app.Background(ctx, ...) })` to run it only after the commit; a rollback then drops it.
- The work is lost in a crash and never retried. What must happen is a [queue](#queue) job.
- `app.WaitBackground(ctx)` waits for the running tasks without refusing new ones, for tests.

## Redis

`go get github.com/AlexGalhardo/vukem/drivers/redis` (go-redis v9; works with Redis 7+ and Valkey 8+, both run in CI).

```go
rc, err := redis.Open(ctx, os.Getenv("REDIS_URL")) // redis://localhost:6379/0; any other host needs rediss:// (or ?insecure_plaintext=true)

app, err := vukem.New(
	vukem.WithCacheStore(rc.CacheStore("cache:")),   // also backs scheduler and cache locks
	vukem.WithSessionStore(rc.SessionStore("")),     // "session:" keys with TTL; revoke and list per user
	vukem.WithQueueDriver(rc.Queue(redis.QueueOptions{})),
)

limiter := rc.RateLimiter("api:", 60, time.Minute) // ratelimit.Limiter shared by every server
msgs, err := rc.Subscribe(ctx, "orders")          // pub/sub (SSE fan-out); rc.Publish(ctx, "orders", b)
presence := rc.PresenceStore("presence:", 0)      // broadcast.Config.Presence: cluster-wide "here" lists
```

- `os.Getenv` runs before `vukem.New` loads `.env` and `vukemtest` sources. `vukem.WithCacheStoreFunc`, `WithSessionStoreFunc` and `WithQueueDriverFunc` take `func(*App) (store, error)` instead, called on the first `app.Cache()` / `app.Sessions()` / `app.Queue()` after configuration loaded, so the URL comes from `app.Source.Get("REDIS_URL")`; the function's error is returned by that call. The last of the eager and lazy option wins.
- A lazy function returns `nil, vukem.ErrUseDefault` (directly or through single `%w` wraps), e.g. when `REDIS_URL` is empty, to keep the store `CACHE_STORE` / `SESSION_DRIVER` / `QUEUE_CONNECTION` chooses (memory cache, cookie sessions, sync queue by default); the app logs the choice, at `WARN` in production. Only that sentinel falls back: any other error (malformed URL, `redis.Open` against a server that is down), also one joined with the sentinel (`errors.Join`, several `%w`), fails the accessor, so a configured but broken Redis is a boot error or, with `OpenLazy`, a failing readiness check, never a silent switch. `nil, nil` and a store returned with `ErrUseDefault` are errors. The fallback store keeps its `cache.Sharer` answer (memory: `OnOneServer` and `RATE_LIMIT_STORE=cache` fail at boot). With `QUEUE_CONNECTION=database`, boot runs the queue function once and creates the queue tables only when it falls back (its error fails the boot).
- Risk: a missing or misspelled `REDIS_URL` in production also falls back, to per-process stores. Return `ErrUseDefault` only when `!app.Config.IsProduction()` and an error otherwise, so production without Redis fails at boot.
- The queue keeps jobs in sorted sets under `{queue}:` (one Cluster slot) and reserves them with one Lua script; abandoned jobs are taken over after their timeout plus one minute (each `Pop` records the reservation deadline it handed the worker, and `Ack`, `Release` and `Fail` act only while that is still the job's: a worker that lost its reservation gets `queue.ErrReservationLost` and its result is dropped), failed jobs support `queue:failed`, `queue:retry` and `queue:forget`.
- `Flush` deletes only the store's prefix (`SCAN` + `DEL`), never the whole database, and refuses an empty prefix.
- `rc.PresenceStore(prefix, ttl)` is a `broadcast.PresenceStore` (`broadcast.Config{Broker: rc, Presence: rc.PresenceStore("presence:", 0)}`): each presence channel keeps three keys (a hash of member JSON and a hash of member IDs, both by connection, and a sorted set of expiry times) that one Lua script updates atomically, so "first connection" and "last connection" are exact when instances race. A connection not touched for `ttl` (default 60 s; the broadcast heartbeat is 20 s, keep it under a third of `ttl`) is dropped, so the members of an instance that died disappear and nothing is announced for them. Redis Cluster is not supported (three keys per channel), and the expiry uses the app clocks, so keep them in sync (recommended). Each join and leave scans the channel's connections, fine for rooms up to a few thousand.
- `Open` pings the server, so the app does not boot while Redis is down; a malformed URL always fails. `redis.OpenLazy(url)` only parses the URL and connects on first use, so the process starts and `rc.Ping` reports the outage in a readiness check (`app.AddHealthCheck("redis", rc.Ping)`). go-redis retries a failed command 3 times with backoff, so that `Ping` takes seconds while Redis is down; for a fast readiness answer set `?dial_timeout=1s&max_retries=-1` on the URL (or open a separate client with those options just for the check).
- The driver passes the `cachetest` and `queuetest` conformance suites.

## OpenTelemetry

`go get github.com/AlexGalhardo/vukem/drivers/otel` (OpenTelemetry Go SDK v1.47, OTLP/HTTP exporter, semantic conventions v1.43).

```go
app, err := vukem.New(
	vukem.WithProviders(otel.New(otel.Config{})), // before routes: its middleware wraps the whole stack
	vukem.WithRoutes(routes),
)

r.UseServer(otel.Middleware(tp)) // or bring your own trace.TracerProvider
```

- `otel.Middleware(tp, opts...)` is `func(http.Handler) http.Handler`: one server span per request, the trace continued from the incoming `traceparent` (W3C TraceContext + Baggage by default, `otel.WithPropagator` to change it).
- The span is named `METHOD /route/{param}` after the matched ServeMux pattern, or just `METHOD` when nothing matched; raw paths never become span names. Installed with both `Router.UseServer` and `Router.Use` (what the provider does), the route-level copy names the span even when middleware in between replaced the request.
- Attributes: `http.request.method` (unknown methods as `_OTHER`), `http.route`, `http.response.status_code`, `url.scheme`, `server.address`, `server.port`, `network.protocol.version`, `user_agent.original`. Paths and query strings are not recorded: they can carry tokens and signatures.
- 5xx responses and panics set the span status to Error with `error.type`; 4xx stay unset, as the HTTP conventions ask. Panics are re-raised for `middleware.Recover`.
- The provider reads `OTEL_*` settings from `app.Source`, so `.env` files work as well as the process environment: `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` (used as is) or `OTEL_EXPORTER_OTLP_ENDPOINT` (`/v1/traces` appended); `OTEL_EXPORTER_OTLP_[TRACES_]HEADERS` (`key=value,...`, percent-decoded; collector API keys), `OTEL_EXPORTER_OTLP_[TRACES_]TIMEOUT` (milliseconds) and `OTEL_EXPORTER_OTLP_[TRACES_]COMPRESSION` (`gzip` or `none`); `OTEL_TRACES_SAMPLER` / `OTEL_TRACES_SAMPLER_ARG` (`always_on`, `always_off`, `traceidratio`, `parentbased_always_on`, `parentbased_always_off`, `parentbased_traceidratio`); `OTEL_RESOURCE_ATTRIBUTES`. A non-http(s) endpoint or a malformed value is a boot error that names the variable, never its value. With no endpoint tracing is off; `OTEL_SDK_DISABLED=true` turns everything off.
- The resource carries `deployment.environment.name` (`APP_ENV`), then `OTEL_RESOURCE_ATTRIBUTES`, and `service.name` from `Config.ServiceName`, else `OTEL_SERVICE_NAME`, else the attributes, else `APP_NAME`, and `service.version` from `Config.ServiceVersion`, else `OTEL_SERVICE_VERSION`, else the attributes. Spans and metrics are batched and flushed by `app.Shutdown`, which `app.Run` calls after the HTTP server and queue worker have drained (within `SHUTDOWN_TIMEOUT`); called with a context without deadline, the flush gives up after 10s.
- `Config.Exporter` replaces OTLP (tests use `tracetest.NewInMemoryExporter`), `Config.Sampler` wins over `OTEL_TRACES_SAMPLER` (default `ParentBased(AlwaysSample)`), and `Config.Global` also sets the OpenTelemetry globals for libraries instrumented through them (off by default: no package-level state); only signals that are on are installed (tracer and propagator with tracing, meter with metrics), so a disabled one never replaces an existing global with a no-op.
- Log correlation: `otel.LogHandler(next)` adds `trace_id` and `span_id` (hex) to records whose context carries a valid span; the provider wraps `app.Log` and the router's `web.Ctx.Log()` logger with it when tracing is on, so request logs and `c.Log().InfoContext(c.Context(), ...)` records link to their trace. Log with the `*Context` methods; records logged without a context are not correlated.

### Database, queue, mail and outbound HTTP

Core exposes neutral hook points and never imports OpenTelemetry: `app.Instrument(vukem.Instrumentation{Queries, Jobs, Mail, Cache, Propagators})` adds a `database.QueryObserver`, a `queue.Observer`, a mail transport wrapper and a `cache.Observer` next to devtools, and registers queue propagators after the app's own; and `httpclient.Options.WrapTransport` wraps a `Safe` client's transport; `httpclient.Throttle` (per-host rate and in-flight bound), `httpclient.Retry` (idempotent requests, `Retry-After`, jittered backoff) and `httpclient.Breaker` (per-host circuit, `ErrCircuitOpen`) are such wrappers, composed outermost-first as `Retry(Breaker(Throttle(rt)))`. The wrapper must delegate to the transport it is given, where the SSRF check runs; one returning nil fails every request with `httpclient.ErrNilTransport` instead of falling back to `http.DefaultTransport`. `Instrument` must run before `DB()`, `Queue()`, `Mailer()` or `Cache()` is first used, so call it from a provider's `Register`; a late hook fails with `vukem.ErrInstrumentTooLate`. The otel provider treats that as a boot error, not a warning (list `otel.New` first in `WithProviders`): a silently partial trace is harder to notice than a failed boot, and the providers it built are shut down.

The provider attaches an `otel.Observer` (build one with `otel.NewObserver(tp, opts...)` for a custom setup):

| Source | Span | Attributes (never values, addresses or payloads) |
| --- | --- | --- |
| `DB()` statements | client span named after the operation (`SELECT`, `INSERT`...) | `db.system.name` (from the `DATABASE_URL` scheme: `postgresql`, `mysql`, `mariadb`, `sqlite`; `Config.DBSystem` / `otel.WithDBSystem` to set it), `db.operation.name`; `db.query.text` only with `Config.QueryText` / `otel.WithQueryText()` |
| `Queue()` dispatch | producer `send <queue>` | `messaging.system=vukem`, `messaging.destination.name`, `messaging.message.id`, `vukem.job.kind` |
| `Queue()` attempt | consumer `process <queue>` | as above plus `vukem.job.attempt`; failures set Error and `error.type` |
| `Mailer()` sends | client `mail send` | none (no recipient, subject or body) |
| `Cache()` operations | client `cache <operation>` | `vukem.cache.operation`, `vukem.cache.hit` on a get; `vukem.cache.key` only with `Config.CacheKeys` / `otel.WithCacheKeys()` |
| `p.Transport(rt)` / `observer.Transport(rt)` | client `METHOD` | `http.request.method`, `url.scheme`, `server.address`, `server.port`, `http.response.status_code`; 4xx/5xx set Error |

Database, job and cache reports arrive after the work is done, so those spans are back-dated by the reported duration and parented to the caller's context (a query inside a request is a child of the request span). A job continues the trace of its dispatch: the provider registers `otel.TracePropagator()`, an `Optional` propagator that stores `traceparent` and `tracestate` (never baggage) with the job; a jobs table without the `meta` column keeps working and its jobs start a new trace. Outbound requests never get the path or query string recorded, and `traceparent`/`baggage` are injected only with `otel.WithClientPropagation()` (trace ids and baggage would otherwise reach third parties).

```go
client := &http.Client{Transport: tracing.Transport(nil)}                     // tracing := otel.New(cfg)
safe := httpclient.Safe(httpclient.Options{WrapTransport: tracing.Transport}) // user-supplied URLs
```

### Metrics

Metrics are on when `Config.MetricReader` is set, or else when `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` (used as is) or else `OTEL_EXPORTER_OTLP_ENDPOINT` (`/v1/metrics` appended) selects an OTLP/HTTP collector: as in the OpenTelemetry spec, `OTEL_METRICS_EXPORTER` defaults to `otlp` and the generic endpoint applies to every signal (since v0.27; before, metrics also needed `OTEL_METRICS_EXPORTER=otlp`). `OTEL_METRICS_EXPORTER=none` turns metrics off. On Railway (`RAILWAY_ENVIRONMENT` or `RAILWAY_SERVICE_ID` set) the shared endpoint is traces only — the receiver accepts neither logs nor metrics — so metric export stays off unless `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` is set, even when `OTEL_METRICS_EXPORTER` is empty or `otlp`. Logs on Railway are the process JSON on stdout and stderr (standard error in production); resource and HTTP metrics are Railway's built-in metrics. Values other than `otlp` and `none` fail the boot. `OTEL_EXPORTER_OTLP_[METRICS_]HEADERS`, `_TIMEOUT` and `_COMPRESSION` follow the traces rules, and `OTEL_METRIC_EXPORT_INTERVAL` (milliseconds, default 60000) sets the export period. The provider builds a `MeterProvider` with the same resource and records, through the same hooks:

| Metric | Kind | Attributes |
| --- | --- | --- |
| `http.server.request.duration` (s) | histogram | method, `http.route`, status code, `url.scheme`, `error.type` on 5xx and panics |
| `http.client.request.duration` (s) | histogram | method, `server.address`, `server.port`, status code, `error.type` |
| `db.client.operation.duration` (s) | histogram | `db.system.name`, `db.operation.name`, `error.type` |
| `messaging.process.duration` (s) | histogram | `messaging.destination.name`, `vukem.job.kind`, `error.type` |
| `vukem.queue.job.failures` | counter | as above |
| `vukem.cache.operation.duration` (s) | histogram | `vukem.cache.operation`, `vukem.cache.hit`, `error.type` |
| `vukem.cache.lookups` | counter | `vukem.cache.operation=get`, `vukem.cache.hit` (the hit ratio) |

Histogram counts are the request, query, job and cache operation counts. The module ships the OTLP/HTTP metric exporter (`otlpmetrichttp`) used by the endpoint variables above; for another backend, pass `Config.MetricReader` (`sdkmetric.NewPeriodicReader(exporter)` with that backend's exporter), which wins over the variables. `otel.Middleware(tp, otel.WithMeterProvider(mp))` records the server metric without the provider. Without a reader (and without an endpoint) the provider does nothing. Application metrics use the same provider: `p.MeterProvider().Meter("app/area")` taken inside `WithRoutes` or `WithJobsFunc` (after `Register`; before it the provider is a no-op and instruments made from it never record) exports through the same reader and resource.

## Encryption

Package `crypt`, stdlib only. `app.Crypt` is built at boot from a key derived with HKDF from `APP_KEY` (`app.Key.Derive("crypt", 32)`), plus the keys derived from `APP_PREVIOUS_KEYS` ([configuration.md](configuration.md#app_key)).

```go
token := app.Crypt.EncryptString("4111 1111 1111 1111")
plain, err := app.Crypt.DecryptString(token) // err is crypt.ErrInvalid on any failure

// Additional data binds a token to its purpose; Open needs the same bytes.
token = app.Crypt.Seal(payload, []byte("invoice:42"))
payload, err = app.Crypt.Open(token, []byte("invoice:42"))

if app.Crypt.NeedsRotation(token) { // sealed with a previous key
	token, err = app.Crypt.Rotate(token, []byte("invoice:42"))
}

// Encrypted cookies: the name is the additional data.
err = app.Crypt.SetCookie(w, r, http.Cookie{Name: "cart", Value: "3", Path: "/"})
cart, err := app.Crypt.Cookie(r, "cart") // http.ErrNoCookie or crypt.ErrInvalid
```

- AES-256-GCM with a random 96-bit nonce per token (`cipher.NewGCMWithRandomNonce`); keys must be 32 bytes (`crypt.New(current, previous...)`).
- Token: unpadded base64url of `version (1) | key id (4) | nonce (12) | ciphertext | tag (16)`. The key id (truncated SHA-256 of the key) selects the key; the header is authenticated with the additional data.
- Every failure (malformed, tampered, unknown key, other additional data) returns `crypt.ErrInvalid`, without telling which.
- `SetCookie` always sets `HttpOnly`, defaults `SameSite` to Lax, adds `Secure` when the request came over TLS (set `Secure` yourself behind a TLS-terminating proxy), refuses `SameSite=None` without `Secure` and values over 4 KB (`crypt.ErrCookieTooLarge`).
- Database columns: [`orm.Encrypted[T]`](database.md#encrypted-columns).
- Key rotation: `app.Crypt` opens tokens sealed with any `APP_PREVIOUS_KEYS` entry and seals with `APP_KEY`. Other keyed features take their previous keys from `app.DerivePreviousKeys(purpose, n)`; see [Key rotation](security.md#key-rotation) for the full procedure and `vukem key:rotate`.

## i18n

Package `i18n`, stdlib only. One JSON catalog per locale in `resources/lang/<locale>.json` (`en.json`, `pt-BR.json`; `pt_BR.json` is accepted); any other `.json` name at the root of the folder fails `i18n.Load` with `file name is not a locale`. Keys are nested objects or dotted names; values are strings with `{name}` placeholders, or plural objects.

```json
{
  "welcome": "Hello, {name}!",
  "posts": {
    "created": "Post created.",
    "count": { "zero": "No posts", "one": "{count} post", "other": "{count} posts" }
  }
}
```

```go
app, err := vukem.New(
	vukem.WithTranslations(os.DirFS("resources/lang")), // App.I18n; APP_LOCALE is the default (en)
	vukem.WithViews(resources.Views()),
	vukem.WithRoutes(routes), // routes call vukem.DefaultMiddleware
)

c.Flash("status", i18n.T(c.Context(), "posts.created"))   // handlers
b.T("pt-BR", "posts.count", "count", 3)                   // a Bundle directly
```

```html
<html lang="{{locale}}">
<p>{{t "welcome" "name" .User.Name}} · {{t "posts.count" "count" (len .Posts)}}</p>
```

- **Fallback chain:** the locale, its shorter forms, then the default (`pt-BR` → `pt` → `en`). A missing key returns the key and calls `Options.OnMissing` when set; translating never panics.
- **Plurals:** an object whose keys are CLDR categories (`zero`, `one`, `two`, `few`, `many`, `other`; `other` required: such an object without `other` fails the load) is a plural message, chosen by the numeric `count` argument. Rules cover en, de, nl, sv, da, nb, fi, et, it, ca, es, el, hu, tr, bg, pt, pt-PT, fr, ru, uk, be, pl, cs, sk, ar, he, and ja, zh, ko, th, vi, id, ms (only `other`); other languages use the English rule. An explicit `zero` form wins for 0 in every language. When a key falls back to another locale, the plural form is chosen with the rules of the locale the message came from, not the requested one. `i18n.PluralCategory(locale, n)` exposes the rules.
- **Arguments:** key/value pairs (`"name", "Ana"`) or one `map[string]any`; unknown placeholders stay as written. Output is plain text, so `html/template` escapes it.
- **Locale resolution:** `i18n.Middleware(bundle, i18n.MiddlewareConfig{})` returns `(middleware, error)`; the middleware checks, in order, `?lang=`, the `lang` cookie, the session value `locale` (when the session middleware runs first), `Accept-Language` (RFC 9110 q-values, at most 16 entries) and the default. Candidates must be valid tags matching an available catalog (`Bundle.Match`: exact, shorter form, then same language); invalid input is ignored. It stores the bundle and locale in the context (`i18n.Locale`, `i18n.WithLocale`, `i18n.BundleFrom`), sets `Content-Language`, adds `Vary: Cookie` when the cookie or session was consulted and `Vary: Accept-Language` when the header was. Rename or disable (`"-"`) sources with `Query`, `Cookie`, `SessionKey`; `Order` (`i18n.SourceQuery`, `SourceCookie`, `SourceSession`, `SourceHeader`) picks the sources and their order (left out = off) and `Locales` limits the selectable locales (must include the default). `MiddlewareConfig.Validate(bundle)` reports bad entries (`i18n.Middleware` returns them; `i18n.NewMiddleware` is a deprecated `//go:fix inline` alias); `vukem.MiddlewareOptions.I18n` passes the config to the default stack and validates it at boot. Apps persist a choice by setting the cookie or session value themselves.
- **Locale URL prefixes:** `MiddlewareConfig.PathPrefixes` (`{"pt-br": "pt-BR"}`) plus `i18n.SourcePath` (first in a nil `Order`): `i18n.StripPathPrefix`, installed on the server stack by `DefaultMiddlewareWith`/`APIMiddlewareWith`, removes an exact first segment before routing (`/pt-br/games` routes as `/games`, `/pt-br` as `/`) and records it; the resolver picks its locale without `Vary`; `i18n.PathPrefix(ctx)` and `i18n.LocalizePath(ctx, "/games")` re-add it to generated URLs. Prefixes must be one plain segment of an available (and allowed) locale, or the boot fails (`FuzzStripPathPrefix`).
- **App wiring:** `WithTranslations` loads the bundle at boot (bad JSON or file names fail `New`), gives views the `t` and `locale` functions (`view.Config.I18n`) and makes `DefaultMiddleware` install the middleware after sessions.
- **Validation:** the middleware also translates `web.Parse`/`Bind` messages from `validation.*` keys ([validation.md](validation.md#translated-messages)).
- **Framework messages:** errors from `auth`, `social` and `orm.Unique`/`Exists` carry message keys (`auth.failed`, `auth.unauthenticated`, `auth.unverified`, `auth.token_ability` with `{ability}`, `social.unknown_provider`, `social.state`, `social.denied`, `social.failed`, `social.not_allowed`, `auth.not_allowed`, `validation.unique`, `validation.exists` with `{field}`) and keep their English text as the fallback. `WithTranslations` adds the built-in English, Spanish and Brazilian Portuguese catalogs (`Bundle.AddBuiltin`) to the catalogs the app already has (pt-BR messages fill `pt-BR` and `pt`, not `pt-PT`; no catalog is created), never overriding a key the app defines for that locale or its language. The middleware installs `Bundle.Translator(locale)` as the request's `errs.Translator`: the error handler shows `errs.NewKey(status, key, fallback, params)` errors through `HTTPError.LocalizedText`, and code with a context calls `errs.Translate(ctx, key, fallback, params)`. Login and reset messages stay generic in every locale (no user enumeration).
- Starters do not ship catalogs yet; add `resources/lang/en.json` and pass `WithTranslations`.

## External binaries (`contrib/engine`)

Separate module (`github.com/AlexGalhardo/vukem/contrib/engine`), standard library only and no core dependency. For an app that shells out to ffmpeg, yt-dlp, Ghostscript or ImageMagick.

```go
tool, err := engine.Find(ctx, engine.Config{
	Name: "ffmpeg", VersionArgs: []string{"-version"}, Log: app.Log,
	CPUCount: cpu.Count(),                                 // vukem/cpu
	Limits: engine.Limits{CPUTime: 10 * time.Minute, AddressSpace: 2 << 30},
})
res, err := tool.Run(ctx, jobDir, "-i", in, "-threads", strconv.Itoa(tool.CPUCount()), out)
```

`Find` is a boot call: a missing binary, or limits that cannot be applied here, stops the process instead of surfacing on the first request. It logs the resolved path and version, and the probe reads **stderr as well as stdout**, taking the first non-blank line — poppler's `pdftotext` and `pdftoppm` answer `-v` on stderr with exit 0, so a stdout-only probe records "unknown" for a tool that works.

Six things it does that are traps rather than preferences:

| | What, and why it is not a preference |
| --- | --- |
| no inherited environment | `os.Environ()` holds the database URL and the bucket credentials. The child sees `PATH`, the platform minimum (`SystemRoot`/`windir` on Windows), `LANG`/`LC_ALL` when set, `HOME`, the temp triple, and `Config.Env` — so widening it is a visible decision in the app's code |
| pinned temp directory | `TMPDIR`, `TEMP` and `TMP` point at the run's own directory. See below |
| native resource limits | `syscall.Setrlimit` applies to the **caller** and Go has no pre-exec hook, so a limit set in the parent bounds the server. Linux: `prlimit` applies them and then execs. Windows: every run is assigned to a Job Object: `AddressSpace` becomes `ProcessMemoryLimit` (committed memory per process; an allocation over it fails), `Processes` becomes `ActiveProcessLimit` (per run, counting the tool itself), `CPUTime` becomes `PerProcessUserTimeLimit` (user-mode time, rounded to 100 ns), and the job has kill-on-close, so cancelling a run, or a run that ends with a helper still alive, takes the whole tree down (this replaces the `taskkill` tree kill; `taskkill` stays only as the fallback when a run without limits cannot join its job). `FileSize` has no Job Object equivalent and is refused on Windows. The process is created suspended, put in the job and only then resumed, so it runs no code (spawns nothing, allocates nothing) before its limits apply; if it cannot join a limited job it is killed and the run fails. macOS keeps `ErrLimitsUnsupported`: `RLIMIT_AS` is not enforced there and there is no `prlimit` or job mechanism that bounds a child instead of the server. `Find` **refuses** limits it cannot apply: silently unlimited execution is the outcome worth refusing |
| `Config.Prepare` | not a trap: a hook that receives each run's finished `*exec.Cmd` before it starts, for what this package does not provide (`SysProcAttr`, or a macOS limit set by your own code). The Windows Job Object is built in and needs no hook |
| process-group cancellation | ffmpeg and yt-dlp spawn children; killing the parent leaves them holding the working directory open, which on Windows also blocks its removal |
| `Cmd.Cancel` + `Cmd.WaitDelay` | not a watcher goroutine, so the context stays on the call |
| bounded capture | `Run` keeps a **tail** (`MaxOutput`, default 64 KiB) with an `[earlier output dropped]` marker, because a progress line every 200 ms for a 40-minute transcode is megabytes per run. When the tool's product **is** its stdout, `RunStream` never buffers it; `RunStreams` also copies stderr to a writer while the tool runs (progress lines), and still keeps the tail. `RunWith(ctx, RunOptions{Dir, Stdin, Stdout, Stderr}, args...)` adds a per-run standard input for a tool that reads a pipe (`ffmpeg -i pipe:0`): the child sees end of file when the reader returns `io.EOF`, while a reader error or a cancelled context kills the process tree and ends the run with an error (a failed reader never looks like a finished stream). A reader blocked in `Read` must return once the context is done. A run whose context has no deadline stops after `Config.Timeout` (5 minutes by default), shorter than a long ingest or transcode: pass a context with the deadline you want |

### Why the temp directory is pinned

Measured, not assumed. The same hostile PostScript document writing to an absolute `/tmp` path, the same `-dSAFER`:

| Ghostscript | `TMPDIR` | Result |
| --- | --- | --- |
| 10.05.1 | `/tmp` (the default) | **wrote the file and reported success** |
| 10.05.1 | the run's directory | refused, `Last OS error: Permission denied`, exit 1 |
| 10.08.0 | either | refused |

So `-dSAFER` is not inert: on 10.05.1 it permits writes under whatever `TMPDIR` names, and `TMPDIR` defaults to `/tmp`, which made the whole tree writable by a document. 10.08.0 fixed it.

Do not read that as a workaround that expired. Pinning is worth having whatever the tool: ffmpeg's muxers, yt-dlp's fragments and ImageMagick's scratch files all land in the temp directory, so pinning keeps a run's temporary files inside the directory the caller is about to delete, keeps two concurrent runs from colliding on a shared name in `/tmp`, and contains a tool that writes where it should not by default rather than by a flag the next release might reinterpret.

### Threads are the caller's to place

`Tool.CPUCount()` reports the budget and this package never puts it in the arguments. It cannot: `-threads` is **positional** in ffmpeg (before an input it bounds that input's decoder, after the inputs it bounds the encoder, and the wrong one gives "at least one of its streams received no packets" with no cause named), and SVT-AV1 ignores `-threads` entirely and needs `-svtav1-params lp=`. Set `Config.CPUCount` from [`cpu.Count()`](architecture.md#sizing-work-to-the-containers-cpu-quota), never from `runtime.GOMAXPROCS`, which rounds the quota up and never drops below 2.

Progress parsing is deliberately **not** here: it is the shape of a progress subsystem, not of a subprocess seam.

## Stripe (`contrib/stripe`)

Separate module (`github.com/AlexGalhardo/vukem/contrib/stripe`), standard library only (no stripe-go). Use a restricted key (`rk_…`).

- `stripe.New(key, stripe.WithRetries(2))`: every request pins `Stripe-Version: 2026-08-26.dahlia` (`stripe.APIVersion`), every POST carries an `Idempotency-Key` (generated per call, or yours: `CreatePaymentIntent(ctx, params, "order-42")`, or `stripe.IdempotencyKey("order-42-transfer")` on `Call` and the Connect methods; GETs never send one) so retries on 429/5xx/network errors are safe, honouring `Retry-After` and `Stripe-Should-Retry`. Errors are `*stripe.Error{Status, Type, Code, DeclineCode, Message, Param, RequestID}`; test them with `errors.Is(err, stripe.ErrCardDeclined)` (also `ErrInvalid`, `ErrRateLimited`, `ErrAuth`, `ErrNotFound`). The client prints as `rk_…abcd`, never the key (`TestSecurity_A09_StripeKeyRedacted`).
- Resources: `CreateCustomer/GetCustomer/UpdateCustomer`, `CreateCheckoutSession/GetCheckoutSession` (never pass `payment_method_types`; dynamic payment methods come from the Dashboard), `ListCheckoutSessions/ExpireCheckoutSession` (expire a customer's open sessions before a new Checkout), `ListSubscriptions/GetSubscription/UpdateSubscription/CancelSubscription` (`ListSubscriptions` needs `status: "all"` to include canceled ones; `Subscription.Created` and `CheckoutSession.Created` are Unix times), `CreatePortalSession`, `CreatePaymentIntent/GetPaymentIntent`, `CreateRefund/GetRefund` (`Refund{Status, FailureReason, TransferReversal, …}`; pass `IdempotencyKey`, and `OnAccount` for a direct charge's refund), and `Call(ctx, method, path, params, &out, opts...)` for any other endpoint (the path must start with `/v1/` or `/v2/` and contain no `..`, `%2e`, `?`, `#`, `\` or control characters, or the call fails with `stripe.ErrInvalidRequestOption`; a `/v2/...` path is API v2: writes are JSON, a `nil` value is JSON `null`, and POST and DELETE carry an `Idempotency-Key`; a DELETE without params sends no body) (`Do` is deprecated in favour of `Call`; `go fix` inlines it). Expandable ids (`customer`, `subscription`, `payment_intent`, `latest_charge`, `on_behalf_of`, `transfer_data.destination`, a transfer's `destination`/`destination_payment`/`source_transaction`, `price.product`) stay strings: when you pass `expand[]` the typed structs decode the expanded object's `id`; decode into your own struct or `*json.RawMessage` for the full object. A generated key only protects the client's own retries; pass `IdempotencyKey` tied to the business operation when a retried job must never charge or pay twice, e.g. `c.Call(ctx, http.MethodPost, "/v1/checkout/sessions", params, &cs, stripe.IdempotencyKey("order-42-checkout"))`. `stripe.Params` nests (`line_items[0][price]`).
- Connect, Accounts v2 ([Stripe's current connected-account API](https://docs.stripe.com/connect/accounts-v2); the marketplace showcase saw v1 account creation refused on a new platform): `CreateAccountV2` (POST `/v2/core/accounts`, JSON: `dashboard=express`, `defaults.responsibilities.fees_collector`/`losses_collector=application`, `identity.country`, `configuration.merchant`/`recipient` capabilities, `include`), `GetAccountV2(ctx, "acct_…", []string{"configuration.recipient", "requirements"})` (sent as `include[0]=…`; v2 returns configurations and requirements only when included, so a nil `Configuration.Recipient` means not included), `UpdateAccountV2`, `CreateAccountLinkV2` (`account`, `use_case.type=account_onboarding|account_update` and its `refresh_url`, `return_url` and `configurations`, which the pinned `2026-08-26.dahlia` requires and `2026-09-30.endive` removes). `AccountV2` types the merchant (`card_payments`, `stripe_balance.payouts`) and recipient (`stripe_balance.stripe_transfers`, which must be `active` before transfers) capabilities with their `status_details`, and `Requirements.Entries`/`Summary.MinimumDeadline`; v2 timestamps decode as `time.Time`. Every request (v1 and v2) pins the same `Stripe-Version`, which [v2 requires](https://docs.stripe.com/api-v2-overview). v2 errors keep the `{"error":{…}}` envelope; the client maps the v2 type `rate_limit` to `rate_limit_error` and an empty or unknown type (e.g. code `invalid_fields`) to the HTTP status, so `ErrInvalid`, `ErrAuth`, `ErrRateLimited` and the new `ErrNotFound` (any 404: v1 `resource_missing`, v2 `not_found`) match both APIs. A v2 account id works with the v1 endpoints below.
- Connect, v1 (still supported; Stripe still requires v1 for OAuth, Treasury and card issuing, and discourages keeping both versions indefinitely): `CreateAccount` (pass `controller[stripe_dashboard][type]=express`, `controller[fees][payer]=application`, `controller[losses][payments]=application`, or the legacy `type=express`), `GetAccount` (`ChargesEnabled`, `DetailsSubmitted`, `Requirements`), `CreateAccountLink` (`account`, `type=account_onboarding`, `refresh_url`, `return_url`; single-use, give it only to the signed-in account holder), `CreateLoginLink(ctx, "acct_…")` (Express dashboard), `CreateTransfer/GetTransfer` (separate charges and transfers: `destination`, `transfer_group`, `source_transaction`), `CreateTransferReversal(ctx, "tr_…", params)/GetTransferReversal` (reverse the seller's share before refunding the buyer; pass `IdempotencyKey`). Destination charges are plain params: `application_fee_amount` and `transfer_data[destination]` on a PaymentIntent, or `payment_intent_data[application_fee_amount]` on a Checkout Session; `PaymentIntent` decodes `ApplicationFeeAmount`, `TransferData`, `OnBehalfOf`, `TransferGroup`. Act as a connected account (direct charges, reads) with `c.ForAccount("acct_…")` or the per-request `stripe.OnAccount("acct_…")`, which send `Stripe-Account`. The Connect methods (`CreateAccount`, `GetAccount`, `CreateAccountLink`, `CreateLoginLink`, `CreateTransfer`, `GetTransfer`, the `…AccountV2`/`CreateAccountLinkV2` methods and the transfer reversals) act on the platform account, so through `ForAccount` or with `OnAccount` they fail with `stripe.ErrInvalidRequestOption` instead of acting on the wrong account (`TestSecurity_A01_StripePlatformOnlyRefusesAccountScope`). Account ids must be `acct_` + alphanumerics (likewise `tr_` transfers, `trr_` reversals, `re_`/`pyr_` refunds) and idempotency keys printable ASCII up to 255 bytes; anything else fails with `stripe.ErrInvalidRequestOption` before a request is sent (`TestSecurity_A03_StripeRequestHeadersValidated`).
- Webhooks: `stripe.WebhookHandler(stripe.WebhookConfig{Secret, Store, Bus})` verifies `Stripe-Signature` (HMAC-SHA256 of `t.payload`, any of several `v1` signatures, ±5 min tolerance), claims the event id in a `cache.Store` (memory, database or Redis) so a duplicate delivery is acknowledged without processing, dispatches `stripe.Received{Event}` on the `events.Bus` and only then marks it done; a failing listener releases the claim and answers 500 so Stripe redelivers (`TestSecurity_A08_StripeWebhookSignature`). Decode the object with `stripe.Decode[stripe.CheckoutSession](ev)`. For Connect, add the Connect endpoint's secret to `Secrets` (a platform endpoint and a Connect endpoint sign with different secrets even on the same URL; the payload must verify against one of them) and read the connected account from `Event.Account` (`""` for platform events), e.g. `account.updated` decoded with `stripe.Decode[stripe.Account]`. Mount it outside CSRF protection; fulfil orders from `checkout.session.completed`/`checkout.session.async_payment_succeeded`, never from the success page. `stripe.SignForTest` signs payloads for app tests.
- `vukem install:billing` scaffolds subscriptions on top of this module (plans, Checkout, Billing Portal, webhook sync, `Subscribed`/`OnPlan` middleware): see [billing.md](billing.md).
