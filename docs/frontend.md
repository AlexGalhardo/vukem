# Frontend

Views, HTMX v4 (default), Inertia v3 (optional, React), and Vite. Decisions `F1`–`F5` in [brainstorming.md](brainstorming.md).

## Views

```go
// web.Renderer is implemented by view.Engine (html/template).
type Renderer interface {
	Render(ctx context.Context, w io.Writer, name string, data any) error
	RenderBlock(ctx context.Context, w io.Writer, name, block string, data any) error
	Has(name string) bool
}

// web.View is satisfied by templ.Component.
type View interface {
	Render(ctx context.Context, w io.Writer) error
}
```

### `html/template` engine (default)

- `vukem.WithViews(fsys)` enables the `view` engine. The starter passes `resources.Views()`: files on disk during development, `embed.FS` in the binary. Views reload on every request outside production; syntax errors fail at boot. `vukem.WithViewFuncs(template.FuncMap{...})` adds custom template functions (accumulating; a duplicate name, a nil function, a built-in's name or a missing `WithViews` fails boot).
- Directory layout: `layouts/`, `partials/` and `components/` are shared; every other file is a page named by its path without extension (`posts/index`).
- Layouts: a page defines blocks (`{{define "content"}}…{{end}}`) and renders inside `layouts/app.html`. Its first line can pick another layout, `{{/* layout: admin */}}`, or none, `{{/* layout: none */}}`. Each page gets its own template set, so block names never collide.
- **Fragments:** `c.Render("posts/index", data, web.Block("post-list"))` renders the whole page for normal requests and only the `post-list` block for htmx partial requests; `c.Fragment(name, block, data)` always renders the block.
- **Several blocks:** `engine.RenderBlocks(ctx, w, "posts/index", data, "post-list", "post-count")` writes the blocks one after the other (for example the main slice plus `hx-swap-oob` slices) with the same data, cloning the template once instead of once per `RenderBlock`; a block the page lacks fails before any output. It is a `*view.Engine` method, not part of `web.Renderer`.
- Funcs: `route`, `asset`, `csrfField`, `csrfToken`, `cspNonce`, `old`, `error`, `errors`, `flash`, `json` (safe in `<script>`), `dict` (data for partials), `htmxScript`, `can` (authorization), `vite`, `viteReactRefresh` (see [Vite](#vite)), `analytics` (Umami, GA4 and Search Console head tags from `UMAMI_*`, `GA_*` and `GOOGLE_SITE_VERIFICATION*`, nonce'd; empty when unset), `t` and `locale` (see [i18n](subsystems.md#i18n)). Request-scoped funcs read the session, CSP nonce and locale from the request context.

### Typed views and `view:check`

The HTMX starter of `vukem new` already ships typed views (`app/views/views.go` and `vukem.WithViewPages` in `bootstrap/app.go`) and `view:check` passes on a new project; `--minimal` keeps the home page only, and the `--api`, `--templ` and `--inertia` starters have no `html/template` pages and no `app/views`.

`c.Render(name, data any)` takes any value, so a misspelt field (`{{.Titel}}`), a renamed route (`{{route "posts.sho"}}`) or an `hx-target="#post-lst"` with no such element only fails at runtime. `view.Of[T]` declares the data type of a view, and `view:check` compares the template with it before the server starts and in CI:

```go
// app/views/views.go
type PostsIndexData struct {
	Posts  []models.Post
	Search string
}

var PostsIndex = view.Of[PostsIndexData]("posts/index", "post-list") // name, fragment blocks

func All() []view.Decl { return []view.Decl{PostsIndex.Decl() /* , ... */} }
```

```go
return views.PostsIndex.Render(c, views.PostsIndexData{Posts: posts, Search: c.Query("q")}, web.Block("post-list"))
```

Register the declarations with `vukem.WithViewPages(views.All()...)` (it needs `WithViews`). Rendering is unchanged: `Page.Render` and `Page.Fragment` call `c.Render` and `c.Fragment`, and an undeclared block passed to `Fragment` is an error. The templates do not change, and untyped `c.Render` calls keep working (use `struct{}` for a view without data).

`./app view:check [-strict] [-json]` (also `vukem view:check`) runs in warmup mode, without a database, and prints `file:line:col: code: message`. It exits 1 on problems; warnings never change the exit code. It reads the parsed templates, so run it in a process of its own that renders nothing (the command does). The blocks listed in `view.Of` are checked with the page data too, because a fragment is rendered on its own. `vukem serve` runs it after every rebuild and only warns. A layout and the partials a page includes are checked with the type of that page, so a problem there names the page (`... (rendering posts/index)`).

| Code | Meaning |
| --- | --- |
| `V001` | a declared view does not exist |
| `V002` | field or method not found in the data type |
| `V003` | `{{route "name"}}` names a route that is not registered |
| `V004` | wrong or missing route parameter |
| `V005` | `hx-target`, `hx-select`, `hx-indicator` or `hx-include` points to a `#id` that no element of the view has: a warning by default (the id may come from script, from `template.HTML` or from a partial reused elsewhere), an error with `-strict` |
| `V006` | a block declared in `view.Of` is not defined |
| `V007` | `-strict` only, a warning: a view has no typed declaration |
| `V008` | `-strict` only, a warning: an expression whose type is not known statically |
| `V009` | `{{template "x"}}` names a template that is not defined |

The check never runs a template or calls a method, and when in doubt it says nothing. It does **not** check:

- untyped `c.Render` calls and their `web.Block` options;
- `any` and `map[string]any` data, and values of `dict`, `flash`, `json`, `old` and `errors` used as structures;
- functions from `WithViewFuncs` that return an interface, and `call`, `and`, `or`, `slice`, or `range` over a function or an integer;
- ids and attributes built by an action (`id="row-{{.ID}}"`); when a page has one, a missing `#id` stays a warning even with `-strict`;
- selectors other than a plain `#id` (`closest li`, `this`, classes);
- route names or parameter names passed in a variable, and `{{template "x"}}` without data;
- templ views.

### templ (optional)

```go
return c.View(components.PostList(posts)) // templ.Component satisfies view.View
```

No templ import in the core; templ users add the dependency and `go tool templ generate`.

Context helpers for components (they only get the request `ctx`), all in the core and templ-free:

| Helper | Meaning |
| --- | --- |
| `c.View(page, web.Partial(fragment))` | `web.Block` for components: render `fragment` for htmx partial requests, `page` otherwise; sets `Vary: HX-Request` |
| `web.FlashFrom(ctx, key)`, `web.OldInput(ctx, field)`, `web.ErrorsFrom(ctx)` | `c.FlashValue`, `c.Old`, `c.Errors` from the context |
| `csrf.Token(ctx)`, `csrf.FieldName`, `middleware.CSPNonce(ctx)` | CSRF field and CSP nonce |
| `web.ServicesFrom(ctx).URLs.URL(name, params...)` | Named route URLs |
| `vite.FromContext(ctx).Tags(nonce, entries...)` | Vite tags; `r.Use(app.Vite.Middleware())` puts `app.Vite` in the context |

### templ starter

`vukem new app --templ` is the HTMX starter with the same pages and tests (layout, home, posts CRUD with the htmx search fragment, flash messages, validation errors and old input, CSRF field, CSP nonces, Vite tags) written as templ components in `resources/views` (package `views`) instead of `html/template` views:

- templ is pinned as a Go 1.24+ tool (`go get -tool github.com/a-h/templ/cmd/templ@v0.3.1070`, a `tool` line in `go.mod`); run it with `go tool templ generate`. The version lives in `internal/cli/templ.go`.
- The generated `*_templ.go` files are committed, so `go build` and `go test` work without running templ; regenerating an untouched project produces no diff (the e2e test checks it).
- `vukem serve` runs `go tool templ generate` before every build when the project has `.templ` files, and watches them; `vukem build` generates before `vite build`.
- `resources/views/helpers.go` wraps the context helpers above (`route`, `asset`, `viteTags`, `script`, `flash`, `old`, `fieldError`, `csrfField`). Scripts go through `script`/`viteTags`, which add the nonce, so the components contain no `<script>` tags; `TestSecurity_A02_StarterViewsRespectCSP` checks `.templ` files like `.html` views.
- `bootstrap/app.go` has no `vukem.WithViews`; `install:auth` still writes `html/template` pages and refuses templ projects for now.

## HTMX

The starter vendors **htmx 4.0.2** at `resources/public/js/htmx.min.js`, served by the static middleware, so no Node or CDN is needed. Its SHA-256 is pinned in `internal/cli/new.go` and checked by a test: upgrading means replacing the file and the hash together. The layout loads it with the request's CSP nonce:

```html
{{htmxScript (asset "js/htmx.min.js")}}
{{vite "resources/css/app.css" "resources/js/app.ts"}}
<!-- <script src="/js/htmx.min.js" defer nonce="…"></script> -->
```

Keep `htmxScript` before `vite`: the htmx tag is `defer` and the Vite entry is a module script, and both run in document order, so this order makes `window.htmx` defined when `resources/js/app.ts` runs. The starter checks it in `tests/home_test.go` (`TestLayoutLoadsHTMXBeforeVite`).

Starter views use no inline scripts, `hx-on`, event-handler or `style` attributes, so they run under the default CSP (`TestSecurity_A02_StarterViewsRespectCSP`). CSRF needs nothing extra for htmx: `CrossOriginProtection` checks `Sec-Fetch-Site`, and plain forms include `{{csrfField}}`.

### Request helpers

| Helper | Meaning |
| --- | --- |
| `c.IsHTMX()`, `htmx.Is(r)` | `HX-Request: true` |
| `c.IsPartial()`, `htmx.IsPartial(r)` | htmx request that is not `HX-Request-Type: full`; render a fragment |
| `htmx.IsBoosted(r)` | `HX-Boosted` |
| `htmx.IsHistoryRestore(r)` | `HX-History-Restore-Request`; must render the full page |
| `htmx.CurrentURL(r)`, `htmx.Source(r)`, `htmx.Target(r)` | parsed `tag#id` values |

### Rendering

```go
func (p *PostController) Index(c *web.Ctx) error {
	posts, err := orm.QueryOf[models.Post](p.db).Latest().Get(c.Context())
	if err != nil {
		return err
	}

	return c.Render("posts/index", map[string]any{"Posts": posts}, web.Block("post-list"))
}
```

`web.Block` makes the render return only that block for partial htmx requests and the full page otherwise. `Vary: HX-Request` is always set.

### Response helpers

```go
c.HTMX().Trigger("post-created", map[string]any{"id": p.ID}).
	PushURL("/posts/" + id).
	Retarget("#flash").Reswap("innerHTML")
```

Covers `HX-Trigger`, `HX-Location` (string or object), `HX-Redirect`, `HX-Refresh`, `HX-Push-Url`, `HX-Replace-Url`, `HX-Retarget`, `HX-Reswap`, `HX-Reselect`. `c.Redirect` automatically uses `HX-Location` for htmx requests and `303` otherwise.

### Multiple targets

`htmx.Partial(target, swap, view)` renders `<hx-partial hx-target="…" hx-swap="…">…</hx-partial>`; helpers for `hx-swap-oob` as well.

### Validation flow

Invalid input from a classic form post → the validation hook flashes the errors and old input and redirects back (`303`); the form reads them with `{{error "title"}}` and `{{old "title"}}`. htmx requests get a **422** HTML fragment listing the errors, which htmx 4 swaps into the target. JSON requests get a `422` problem+json.

### SSE

`c.SSE(func(s *sse.Stream) error { return s.Send("message", html) })` (or `sse.Serve(w, r, fn)` in plain handlers) streams `text/event-stream`: every event is flushed through `http.ResponseController`, the server's `WriteTimeout` is lifted for the stream, a `: ping` comment goes out every 15s (`sse.Heartbeat(d)`; a browser `EventSource` never sees a comment, so `sse.HeartbeatEvent("ping")` sends a real empty `ping` event to listen for instead), `sse.WriteTimeout(d)` bounds every write so a client that stopped reading ends the stream (off by default), and `Stream.Context()` ends on client disconnect, when `fn` returns, or when the app shuts down (the HTTP server signals open streams so shutdown never waits on them). `s.SendJSON`, `s.SendEvent(sse.Event{ID, Event, Data, Retry})` and `s.LastEventID()` cover reconnects; field values lose CR/LF so input cannot forge fields.

`sse.NewHub(broker)` fans events out by topic (a subscriber may lag 64 events behind before the hub drops it; `sse.NewHub(broker, sse.Buffer(256))` raises that, at 256 events of memory per subscriber): `hub.Publish(ctx, "posts", ev)` and `hub.Stream(s, "posts")`. With a nil broker it works within one process; pass a broker to reach every instance — the `drivers/redis` client (pub/sub) or `postgres.NewBroker(db)` from `drivers/postgres` (`LISTEN`/`NOTIFY`), which is what an app on PostgreSQL with no Redis uses to stream a `queue:work` job's progress to a browser connected to the web service. A topic holds one broker subscription while it has local subscribers and releases it when the last one leaves (a custom `Broker` must end the subscription when the `Subscribe` ctx is done). `Subscribe` waits for that broker subscription (at most 10s); on failure or timeout the subscriber's channel is closed and the next subscriber retries. When the broker ends a topic's subscription (a lost connection), the hub closes that topic's streams so the browsers reconnect and the next `Subscribe` opens a new one. Slow subscribers that fall 64 events behind are dropped (the browser reconnects). `hub.StreamFunc(s, keep, topics...)` and `hub.SubscribeFunc(ctx, keep, topics...)` deliver only the events `keep(ev)` accepts, run on the subscription's goroutine outside the hub's lock, so one shared topic serves subscribers that each see a different part of it. Pairs with htmx `hx-sse`.

The PostgreSQL broker (`drivers/postgres`) costs what `LISTEN`/`NOTIFY` costs, and all of it is deliberate:

- **Payload limit.** PostgreSQL refuses a `NOTIFY` payload of 8000 bytes or more, so `Publish` refuses one over `postgres.MaxNotifyPayload` (7999) with `postgres.ErrPayloadTooLarge` instead of truncating it: a truncated event reaches the browser as valid-looking, unparseable data. SSE events are tens of bytes; send an id and let the client fetch the rest.
- **One connection per subscription.** `LISTEN` holds a connection for the life of the subscription, so each one is taken out of the pool. The hub keeps one per topic that has local subscribers and releases it when the last one leaves, so the count follows watched topics, not watching browsers: size `DB_MAX_OPEN` (`database.Config.MaxOpen`, 10 by default) for the topics one instance watches at once plus the connections its requests need. The connection goes back clean (`UNLISTEN *`, or it is discarded), so no borrower inherits a subscription.
- **No replay.** A notification is not persisted: a subscriber that is not connected when the event is published never sees it, and a notification the subscriber has no room for is dropped rather than blocking the connection that serves every other subscriber of that topic. The stream is the fast path; durable progress belongs in a table the client can read on reconnect.
- **Fails closed.** `postgres.NewBroker` returns `postgres.ErrNotPostgres` when the database is not PostgreSQL (and `Subscribe` does when it is not reached through pgx) rather than accept every publish and deliver nothing. Pass `postgres.WithBrokerLogger(app.Log)` to get a subscription that ends unexpectedly in the app's log.

### WebSockets

`go get github.com/AlexGalhardo/vukem/drivers/websocket` (on `github.com/coder/websocket` v1.8). Core cannot import a driver, so the planned `c.WebSocket(fn)` is a function taking the context:

```go
r.Get("/chat", func(c *web.Ctx) error {
	return websocket.Handle(c, func(conn *websocket.Conn) error {
		for {
			var msg Message
			if err := conn.ReadJSON(conn.Context(), &msg); err != nil {
				return nil // client left or the app is shutting down
			}
			if err := conn.WriteJSON(conn.Context(), reply(msg)); err != nil {
				return err
			}
		}
	})
})
r.Get("/feed", websocket.Handler(feed, websocket.AllowedOrigins("app.example.com")))
```

- `websocket.Handle(c, fn, opts...)`, `websocket.Handler(fn, opts...)` (a `web.HandlerFunc`) and `websocket.Serve(w, r, fn, opts...)` for plain handlers. A refused upgrade returns an HTTP error whose status was already sent; when `Serve` returns, the request has always been answered (refusal, 500 for an invalid option, or hijacked), so callers never write to `w` again.
- `Conn`: `ReadText`, `ReadJSON`, `WriteText`, `WriteJSON` (each takes a context), `Close(code, reason)`, `CloseRead(ctx)` for write-only handlers, `Subprotocol()`, `Unwrap()` for binary or streaming I/O. `Conn.Context()` ends when the client goes away, the peer stops answering pings, `fn` returns or the app shuts down. One reader and one writer may run at the same time.
- Origin: same-origin only by default; `AllowedOrigins(patterns...)` (`path.Match` on the host, or on `scheme://host` when the pattern has `://`) opens specific origins. `"*"` or a malformed pattern refuses every upgrade; `InsecureSkipOriginCheck()` is the only way to accept any origin. Requests without an `Origin` header (non-browser clients) are accepted.
- Limits: `ReadLimit(n)` (default 32 KiB; larger messages close with 1009), `WriteTimeout(d)` per message (default 10s), `PingInterval(d)` / `PingTimeout(d)` (30s / 10s; zero interval disables). Pongs only arrive while something reads, so handlers that only write call `conn.CloseRead(ctx)`.
- Closing: `fn` returning nil closes with 1000, an error with 1011. When the app shuts down, the same signal that ends SSE streams (`sse.ShutdownSignal`) closes every socket with 1001 "going away", so shutdown never waits on open sockets. The server's read/write timeouts are lifted for the socket, which enforces its own.
- `Subprotocols(...)` negotiates subprotocols. For channels with authorization and fan-out across instances, use `websocket.Broadcast` (below).

### Broadcasting

Package `broadcast` (core, stdlib only) pushes server events to browsers over named channels, like Laravel Broadcasting. Channels are public (`posts`), private (`private-user.42`) or presence (`presence-room.7`), chosen by the name prefix. Every channel kind needs a rule; decisions **fail closed**: no matching rule, a rule error, a missing `Config.User` or no user all deny.

```go
b := broadcast.New(broadcast.Config{
	Broker:     redisClient, // sse.Broker: drivers/redis, or postgres.NewBroker(db); nil = this process only
	User:       func(ctx context.Context) (any, error) { return auth.UserFrom[models.User](ctx, "web") },
	Authorizer: gate, // for PrivateGate (web.Authorizer, e.g. *authz.Gate)
})
defer b.Close()

err := b.Public("posts")                     // undeclared public channels are denied
err = b.Private("user.{id}", func(ctx context.Context, u any, p map[string]string) (bool, error) {
	return u.(models.User).AuthID() == p["id"], nil
})
err = b.PrivateGate("post.{id}", "view", func(ctx context.Context, p map[string]string) (any, error) {
	return models.Posts.Find(ctx, db, p["id"]) // c.Authorize("view", post) semantics
})
err = b.Presence("room.{id}", func(ctx context.Context, u any, p map[string]string) (broadcast.Member, bool, error) {
	user := u.(models.User)
	return broadcast.Member{ID: strconv.FormatInt(user.ID, 10), Info: map[string]string{"name": user.Name}}, true, nil
})
```

- Patterns omit the prefix and split on `.`; `{param}` matches one segment. Invalid patterns are a boot error (the registration returns it). Names are 1–128 characters of `A-Z a-z 0-9 _ - = @ . :`; anything else is a 400, so commas, spaces, quotes and CR/LF never reach a list, a topic or a frame.
- Events implement `Channels() []string`, optionally `BroadcastAs() string` (default: the Go type name) and `BroadcastWith() any` (default: the event as JSON). `b.Broadcast(ctx, event)` publishes on each channel through the hub (memory or `Broker`), so every instance delivers it; `b.Publish(ctx, channel, name, data)` skips the type. Event names starting with `presence:` are reserved.
- From the events bus: `bus.Register(broadcast.Listener[PostPublished](b))` (sync; `ListenerAsync` in the background) or `broadcast.Queued[PostPublished](b, "broadcast.post_published")` to broadcast from a queue job with retries (register `bus.Jobs()` on the queue; the event must round-trip through JSON). Any job can call `b.Broadcast(ctx, ev)` directly.
- `b.Subscribe(ctx, channels...)` authorizes every channel (all or nothing, at most `MaxChannels`, default 32) and returns a `*Subscription` (`Messages()`, `Members(channel)`, `Close()`); transports are built on it.

Transports:

- **SSE (core):** `r.Get("/broadcast/sse", b.SSE)` (or `b.SSEHandler()` for a plain mux) serves `GET /broadcast/sse?channels=posts,private-user.42`. Every channel is authorized before streaming; a refusal answers 400/403 and no stream starts. Each event is an SSE event named after the broadcast event whose data is `{"channel","event","data"}`; presence channels first get `presence:here` with the member list, then `presence:joining` / `presence:leaving`.
- **WebSocket (`drivers/websocket`):** `r.Get("/broadcast/ws", websocket.Broadcast(b, opts...))`, same origin checks as `websocket.Handler`. Each subscribe is authorized in the context of the upgrade request, so mount both transports behind the auth middleware.
- **Pusher protocol v7 (`drivers/websocket`):** `p, err := websocket.NewPusher(b, websocket.PusherConfig{Key, Secret, ...}, opts...)` serves Laravel Echo and `pusher-js` on the same `broadcast.Server`, without changing the default protocol. Mount `r.Get("/app/{key}", p.Handle)` (or `p.Handler()`) and `r.Post("/broadcasting/auth", p.Auth)` (or `p.AuthHandler()`, behind the auth middleware). `Secret` must be at least 32 bytes (`MinPusherSecretLength`); private and presence subscriptions require a constant-time HMAC-SHA256 signature bound to the connection's `socket_id`, `channel` (and `channel_data` for presence), and still authorize through `broadcast.Server`. Supports `pusher:connection_established`, `pusher:ping`/`pusher:pong`, `pusher:subscribe`/`pusher:unsubscribe`, `pusher_internal:subscription_succeeded`, `member_added`/`member_removed`, and opt-in `client-*` events (`ClientEvents: true`, private/presence subscribed channels only, no echo to sender). Enforces Origin check, `ReadLimit`, `MaxChannels`, and per-connection rate limit (`MaxMessagesPerSecond`, default 20; `MaxBurst`, default 40).

WebSocket protocol (JSON text messages):

| Direction | Message |
| --- | --- |
| client → server | `{"type":"subscribe","channel":"private-user.42"}`, `{"type":"unsubscribe","channel":"…"}` |
| server → client | `{"type":"subscribed","channel":"…"}`, `{"type":"unsubscribed","channel":"…"}` |
| server → client | `{"type":"event","channel":"…","event":"PostPublished","data":{…}}` |
| server → client | `{"type":"here","channel":"presence-…","data":[{"id":"1","info":{…}}]}`, `{"type":"joining","channel":"…","data":{"id":"2"}}`, `{"type":"leaving",…}` |
| server → client | `{"type":"error","channel":"…","status":403,"message":"This channel is unauthorized."}` (400 for invalid names, unknown types, too many channels; an invalid name is not echoed) |

A subscription the server drops (64 events behind, or `b.Close()`) ends the SSE stream or closes the socket with 1001; the client reconnects and subscribes again.

```js
const ws = new WebSocket(`wss://${location.host}/broadcast/ws`)
ws.onopen = () => ws.send(JSON.stringify({ type: 'subscribe', channel: 'private-user.42' }))
ws.onmessage = (e) => { const m = JSON.parse(e.data); if (m.type === 'event') console.log(m.event, m.data) }
// SSE: new EventSource('/broadcast/sse?channels=posts').addEventListener('PostPublished', (e) => JSON.parse(e.data))
```

GraphQL subscriptions can be fed by broadcast channels (`graphql.FromBroadcast`, same authorization rules) and served over the `graphql-transport-ws` protocol or SSE: see [GraphQL subscriptions](graphql.md#subscriptions).

Presence lives in the process unless `broadcast.Config.Presence` is set: a user's several connections count as one member, and `joining`/`leaving` reach every instance through the broker, but `here` lists only the members connected to the instance serving the client. A shared `broadcast.PresenceStore` makes `here`, `joining` and `leaving` global: each connection joins by id, so one user with tabs on two instances is announced once, and a store that expires connections (refreshed every `Config.PresenceHeartbeat`, 20 s by default) drops the members of an instance that died. A store failure on entry refuses the subscription (fail closed). `leaving` is announced only when the store confirms the last connection left: nothing is announced when `Leave` fails or when a connection expires by TTL, and the next `here` corrects the list. `Subscription.Here(ctx, channel)` lists the members; `Subscription.Members` is deprecated. The Redis store is `rdb.PresenceStore(prefix, ttl)` from `drivers/redis` (see [Redis](subsystems.md#redis)); a store you write passes `broadcast/presencetest`, and a broker passes `sse/ssetest`. `Member.Info` is JSON: with a remote store decode it, do not type-assert it.

## Vite

Every starter ships Vite 8 + Tailwind CSS v4 (`@tailwindcss/vite`) preconfigured (decision F2): `package.json`, `vite.config.ts`, `resources/css/app.css` (`@import "tailwindcss"` plus the starter styles in `@layer base`), `resources/js/app.ts` and the hot-file plugin `resources/vite/vukem.js`, which builds into `resources/public/build` (embedded with `//go:embed all:public`). `vukem new` runs `npm install` when npm is available (`--no-install` skips it); `vukem build` refuses to run without `node_modules`. Outside production the CSP allows the running dev server (`SecureHeadersConfig.DevServer`), and the layout carries `<meta property="csp-nonce">` so Vite's injected styles get the nonce. Without a dev server or a build, `{{vite}}` renders an HTML comment in development (tests need no Node) and fails in production.

- `vukem.WithVite(os.DirFS("public"))` (or an `embed.FS`) enables the `vite` package (`vite.New(vite.Config{FS, Dev})`) behind the view funcs. `Dev` is on outside production.
- A tiny Vite plugin shipped with the starter (`resources/vite/vukem.js`) writes `public/hot` with the dev server URL on start and deletes it on exit. It builds into `resources/public/build` unless `build.outDir` (or `vite build --outDir <dir>`) says otherwise, so a test can build the front elsewhere without touching the embedded folder; the Go side then reads the manifest from the folder you chose.
- `{{ vite "resources/css/app.css" "resources/js/app.ts" }}`:
  - `public/hot` present and `Dev` on → `<script type="module" src="{hot}/@vite/client">` + each entry (CSS entries as `<link rel="stylesheet">`); `{{ viteReactRefresh }}` emits the React Refresh preamble (empty otherwise). The hot file must hold an `http(s)` URL; it is ignored in production.
  - otherwise → reads `public/build/.vite/manifest.json` (cached in production, re-read in development) and emits `<link rel="modulepreload">` for recursive static imports, `<link rel="stylesheet">` for entry and import CSS, then `<script type="module">`, each file once across entries.
- `{{ asset "resources/img/logo.png" }}` resolves through the dev server or the manifest when Vite knows the file, else falls back to the public path. Files that exist in the public directory (a vendored `js/htmx.min.js`) always use the public path, also while the dev server runs, because the app serves them and the dev server does not.
- Every tag carries the request's CSP nonce; manifest `integrity` values (e.g. from `vite-plugin-manifest-sri`) become SRI attributes.
- `/build/*` served with immutable cache headers.
- `vukem serve` starts the Go app with reload and, if `vite.config.*` exists, `npm run dev` alongside.

### Single-page app fallback (outside Inertia)

A client-routed SPA (for example an editor under `/editor`) needs every sub-route to answer with the Vite build's `index.html`, while real files keep their own cache headers. Vukem has no dedicated helper: `middleware.StaticFS` already serves the build files and passes everything else on, so the fallback is one `net/http` handler on a catch-all pattern.

```go
dist, err := fs.Sub(distFS, "dist") // embed.FS holding the `vite build` output
if err != nil {
	return err
}

index, err := fs.ReadFile(dist, "index.html")
if err != nil {
	return err
}

r.UseServer(middleware.StaticFS(dist, middleware.StaticConfig{
	ImmutablePrefixes: []string{"/assets/"}, // Vite's hashed output
}))

r.Handle("GET /editor/{path...}", http.HandlerFunc(
	func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(index)
	}))
```

- Real files win: `StaticFS` runs first, so `/assets/index-BkS3pZ8_.js` is served with a one-year immutable cache and never reaches the fallback. A missing asset under `/assets/` should answer 404, not HTML: keep the catch-all on the app prefix (`/editor/`), not `/{path...}`.
- `index.html` must not be cached for long (`no-cache`): it names the hashed assets of the current build.
- The default CSP (`script-src 'self' 'nonce-…'`) allows the build's external module scripts without a nonce. An inline script or style in `index.html` needs the request nonce: write a placeholder in the file and replace it per request with `middleware.CSPNonce(r.Context())`.
- Authentication belongs to the API the SPA calls, not to the HTML shell: the shell holds no data.

## Inertia v3 (BETA)

Own adapter in `inertia/` with React, Vue and Svelte starters (B.3.6).

```go
in, err := inertia.New(inertia.Config{Version: viteInstance.Version}) // RootView "app", RootID "app"
r.Use(in.Middleware) // Vary, version check, 302→303, fragment redirects

// Root view (resources/views/app.html): {{.Head}} in <head>, {{.Inertia}} in <body>.
```

`Config.ClientShell func(*Page) Shell` gives client-rendered pages (DisableSSR, Except, SSR fallback) a `<title>`/head (`Shell.Head`, into `RootData.Head`) and a placeholder inside the mount element (`Shell.Body`); server-rendered pages ignore it. `Config.ViewData func(*http.Request) map[string]any` adds request-bound root-view data as `RootData.Data` (full page visits only, not in the page object), for values a context-free `WithViewFuncs` function cannot read, such as a theme cookie. The page object's `url` and the version-conflict `X-Inertia-Location` put back the locale prefix `i18n.StripPathPrefix` removed (`i18n.LocalizePath`), so `/pt-br/games` stays in client history.

`inertia.Share(c.Context(), key, value)` adds per-request shared props (`Config.Shared` holds global ones); `inertia.Location(c, url)` forces a full visit; `inertia.PreserveFragment(c)` before a redirect keeps the URL fragment; `inertia.RenderStatus(c, status, component, props)` renders a page with a 2xx/4xx/5xx status (error pages; 204, 205, 304, 1xx, 3xx and 409 are refused). `inertia.RenderInvalid(c, component, props, err)` answers a refused form without a session store: for a validation error it renders the page with status 422 and the first message per field in the `errors` prop (inside the `X-Inertia-Error-Bag` name when sent), any other error is returned unchanged. Prop values of type `func(context.Context) (any, error)` resolve lazily.

### Typed pages

`inertia.Define[P](component)` declares a page whose props are the struct `P` (`struct{}` for none) and returns a `Component[P]` with `Render(c, props)` and `RenderStatus(c, status, props)`; the map form (`inertia.Render(c, name, inertia.Props{...})`) keeps working. Keys follow `encoding/json` (`json` tag, `-`, `omitempty`, `omitzero`, embedded structs). The `inertia` tag gives a prop its behavior: `optional`, `always`, `defer` or `defer=<group>`, `merge`, `deepmerge`, `once`, with `defer,merge`, `defer,once` and `merge,once` combined; a field may be `func(context.Context) (T, error)`, resolved only when the prop is sent. `Define` panics on a non-struct `P`, an unknown option or a duplicate key, so a mistake shows at boot. List the pages in `inertia.Config.Pages` (`Component.Info()`) and describe the shared props with `Config.SharedType`, a struct: `vukem codegen:pages` then writes `resources/js/page-props.ts` with a type per page, `PageProps`, `SharedProps` and `Page<N>` (a page's props plus the shared ones), so `tsc` flags a page that disagrees with its controller. `optional` and `defer` props are optional in TypeScript; a page without props is `Record<string, never>`. `-check` fails when the file is stale and `vukem codegen` (and `vukem serve`) keep it current. With `SharedType` set the adapter fails closed: `New` rejects a `Config.Shared` key the struct does not declare, and a page that would send a key added with `inertia.Share` that it does not declare answers `500` instead of sending an untyped prop. The `errors` prop is always allowed. Rules: `omitempty` or `omitzero` together with an `inertia` tag, an `inertia` tag on an embedded struct, the key `errors` (the server always sets it) and two fields with one key at the same depth panic in `Define`; the shallower field wins over an embedded one, as in `encoding/json`. A nil slice or map is sent empty (`[]`, `{}`) so the TypeScript `T[]` holds; a pointer, a nil embedded pointer's props and a nil `func` prop are optional (`key?:`). Values nested inside a struct are not normalized. `SharedProps.errors` is `Record<string, string | Record<string, string>>` because `X-Inertia-Error-Bag` nests the messages under the bag name. A dotted key shared with `inertia.Share` (`auth.user`) is checked by its first segment. `examples/saas` uses it, and so do the `vukem new --inertia` starters (`app/pages/pages.go`, with the generated `resources/js/page-props.ts` committed). The pages that `install:auth`, `install:billing` and `install:admin` add are declared in `app/pages` by the installer, which also regenerates `page-props.ts`. `openapi.TypeScriptTypes(roots)` is the generator behind it and works for any Go type: one exported type per named struct, one alias per root, `omitempty` and `omitzero` fields optional.

Errors on Inertia requests (`X-Inertia: true`) render `Config.ErrorComponent` (default `"Error"`) with the props `status`, `title` and `message` and the request's shared props, so the client shows an error page instead of the raw HTML response in its modal: `web.DefaultErrorHandler` calls `web.Services.ErrorPage` with a `web.ErrorPage` (`Status`, `Title`, `Detail`, `Errors`), which `vukem.WithInertia` sets to `app.Inertia.ErrorPage` when no hook is set yet, before the routes run (it also covers unmatched routes, which run no route middleware). A 4xx validation error that is not redirected back (a `GET`) also fills the `errors` prop, first message per field. `message` is the error's own message for 4xx (`errs.New(404, "Record not found")`) and only the status text for 5xx (CWE-209). Full page loads keep the HTML status page, JSON clients problem+json, form posts with validation errors the redirect back, and in development a 5xx still shows the debug report. If the shared props fail to resolve, the HTML page is sent. The starters ship `resources/js/pages/Error.{tsx,vue,svelte}`; an app without that page adds one, sets `Config.ErrorComponent` to an existing page, or sets `app.Router.Services().ErrorPage = nil` in its routes to keep the HTML page. Outside production a web app with `resources/js/pages` (in the `WithEnv` file system, else the working directory) but no page for the component logs one warning at boot. The response carries `Vary: X-Inertia` and `Cache-Control: no-store`.

```go
return inertia.Render(c, "Posts/Index", inertia.Props{
	"posts":   posts,
	"filters": inertia.Optional(func(ctx context.Context) (any, error) { return loadFilters(ctx) }),
	"stats":   inertia.Defer(statsFn).Group("sidebar"),
})
```

| Area | Support |
| --- | --- |
| Initial page | `<script data-page="<RootID>" type="application/json">` with `/` escaped, then `<div id="<RootID>">` (`RootID` default `app`, must match `createInertiaApp({ id })`) |
| Requests | `X-Inertia`, version check (409 + `X-Inertia-Location` on GET mismatch), partial reloads (`Partial-Component/Data/Except`), `X-Inertia-Reset`, error bags, once-props exclusion, `Purpose: prefetch`, Precognition |
| Props | `Optional(v)`, `Always(v)`, `Defer(v).Group(g).Rescue()`, `Merge(v)` with `.Append(paths...)`/`.Prepend(paths...)`/`.MatchOn(fields...)`, `DeepMerge(v)`, `Once(v).As(key).Fresh().Until(t)`, `Scroll(v, meta)` / `ScrollPage(orm.Page)` / `ScrollCursor(orm.CursorPage, name)`, `Live(v, channel, events...)` with `.Live(channel, events...)` / `.Throttle(d)`; modifiers chain (`Defer(v).Merge()`, `Defer(v).Live(...)`, `Merge(v).Once()`). Values may be `func(ctx) (any, error)`; nested `map[string]any`/`Props` resolve recursively, top-level `"a.b"` keys unpack, and partial reloads filter by dotted path (`only`, `except`, `reset`, except-once) |
| Page object | `component`, `props` (+`errors`), `url`, `version`, `encryptHistory`, `clearHistory`, `preserveFragment`, `mergeProps`, `prependProps`, `deepMergeProps`, `matchPropsOn`, `scrollProps`, `deferredProps`, `rescuedProps`, `sharedProps`, `onceProps`, `liveProps`, `flash` |
| Redirects | 302 → 303 for PUT/PATCH/DELETE; `inertia.Location(url)` (409 external); fragment redirects via `X-Inertia-Redirect`; `Back` |
| History & flash | `Config.EncryptHistory` (opt-in, needs a secure context) or `inertia.EncryptHistory(ctx, bool)` per page; `inertia.ClearHistory(c)` on logout; `inertia.Flash(c, key, value)` fills `page.flash` once (survives redirects; prefetch requests do not consume it) |
| Precognition | `r.Post("/users", inertia.Precognitive(schema, h))`: `Precognition: true` requests only validate (204 + `Precognition-Success`, or 422 `{message, errors, issues}` filtered by `Precognition-Validate-Only`; `issues` carries each problem's path, code, key, params and `on`, and is additive: the Inertia client reads `message` and `errors`), `Vary: Precognition` always |
| Shared data | `inertia.Share(key, fn)` globally or per request (middleware); auth user + flash by default |
| Validation | errors flashed + `303` back; surfaced as `props.errors` |
| Version | hash of the Vite manifest |
| SSR | `Config.SSR = &inertia.SSRConfig{HotURL: vite.HotURL, Bundle: "bootstrap/ssr/ssr.js"}`: POST to the Node SSR server (`/render`, default `127.0.0.1:13714`, 3s timeout); **falls back to client-side rendering** on any failure (reported to `OnFailure`, default a warning log), unless the page is strict: `Strict: true` (every page, plus the `inertia-ssr` readiness check) or `inertia.RequireSSR(ctx)` (one request) answer `503` with `Retry-After: 5` instead, a missing `Bundle` included; dev uses the Vite plugin endpoint (`{hot}/__inertia_ssr`); `Except` path prefixes and `inertia.DisableSSR(ctx)` per request; starters ship `resources/js/ssr.ts(x)` (top-level `createInertiaApp(...)`, not exported, rewritten by `@inertiajs/vite`) and a `build:ssr` script; the starter Vite plugin sends `vite build --ssr` to `bootstrap/ssr` (self-contained, `ssr.noExternal`) without touching the client build; `vukem ssr:start` runs `node bootstrap/ssr/ssr.js`, restarts it when it crashes and fails when it exits cleanly within 2s (no server started), `vukem ssr:check` probes `/health`; `Cache` (any `cache.Store`), `CacheTTL` (default 1m) and `CacheWhen` keep successful renders keyed by a SHA-256 of the page object (never failures, never the dev server; nonce-safe since the root view adds the nonce) |
| Testing | `app.Client(t).Inertia("").Get("/posts").AssertInertia("Posts/Index").HasProp("posts", 3).MissingProp("stats").PropEquals("filters.q", "go")` — works on first visits (HTML) and Inertia visits (JSON); `Inertia(version)` also sends the Inertia `Accept` header so `PostJSON` behaves like a form submission |

`inertia.Live(value, channel, events...)` (and `Prop.Live` / `Prop.Throttle`) emits Inertia v3's `liveProps: {prop: {listeners: [{channel: {name, type}, events: [...]}], throttle?}}` (`@inertiajs/core` 3.11+), mapping `broadcast` prefixes (`private-`, `presence-`, or plain public) to `{name, type}` without the prefix, including listeners of `Optional`, `Defer` and already-loaded `Once` props without evaluating their closures. Broadcast events carry no prop payload (no `__inertia.props`); channel authorization stays in `broadcast.Server` and the client refreshes the prop through a normal partial reload (`pusher({client})` / `echo()` against `websocket.NewPusher`). For simple periodic refreshes, pair Inertia's client-side `usePoll(ms, { only: [...] })` with lazy prop closures (no server API needed).

### Starters

`vukem new app --inertia react|vue|svelte` (or the stack prompt) and `vukem install:inertia --force [--react|--vue|--svelte]` on an HTMX starter build an Inertia app: `vukem.WithInertia(inertia.Config{})` in `bootstrap/app.go`, `r.Use(app.Inertia.Middleware, shareProps(app))` in `routes/web.go`, controllers that call `inertia.Render`, tests with `AssertInertia`, the root view `resources/views/app.html` (CSP nonce meta, `{{vite}}`, `{{.Head}}`, `{{.Inertia}}`), and TypeScript pages in `resources/js/pages` with a default layout in `resources/js/layouts`, on Vite + Tailwind. `npm run typecheck` type-checks them. `vukem install:auth` on an Inertia app adds `Auth/*` and `Dashboard` pages instead of HTMX views, shares `auth.user`, clears history on logout and throttles logins by the email of JSON submissions. `npm run typecheck` runs `tsc` (React, TypeScript 7), `vue-tsc` or `svelte-check` (Vue and Svelte stay on TypeScript 6.0 until their checkers support 7). SSR is off by default; enable it with `inertia.Config{SSR: &inertia.SSRConfig{Bundle: "bootstrap/ssr/ssr.js"}}`.

Typed routes for the frontend (Wayfinder/Tuyau-style; `vukem codegen` refreshes `routes.ts` and the API client together, and `vukem serve` runs it after each build, `-no-codegen` to skip): `vukem codegen:routes` builds the app in warmup mode and writes `resources/js/routes.ts` (`-o file` elsewhere, `-o -` to stdout). Warmup (`vukem.KindWarmup`) loads config and runs providers' `Register` and the route definitions, but never `Boot` or `Shutdown`, so no database or other connection is opened; register routes in `Register`/`WithRoutes`, not in `Boot`, and do not filter out `KindWarmup` in a provider that registers routes. The file holds only named routes, sorted by name:

```ts
import { route, routes, type RouteName } from "./routes";

route("posts.show", { id: 7 });                     // "/posts/7"
route("files.show", { path: "a b/c" }, { page: 2 }); // "/files/a%20b/c?page=2"
route("home");                                      // routes without params take no object
routes["posts.store"].method;                       // "POST"
```

Params are required and typed per route (`string | number`), encoded with `encodeURIComponent` (each segment of a `{name...}` wildcard, keeping `/`); the optional second object becomes the query string (`null`/`undefined` values skipped). Regenerate after changing routes and commit the file.

### The demo resource's links

The starter ships an example Posts CRUD. Its links live with it: `resources/js/demo.ts` globs
`resources/js/pages/Posts/*`, and the layout's navigation entry and the home page call to action
render only while those pages exist. Deleting `resources/js/pages/Posts/`, `components/PostForm.*`
and the demo's Go route therefore removes the links too, with no file left pointing at a route that
is gone and nothing to edit by hand.

### Password fields in the auth pages

`vukem install:auth` on an Inertia + React app generates `resources/js/components/PasswordField.tsx`
and `resources/js/lib/password-policy.ts`. Every password input is a `PasswordField`: a show/hide
toggle sits inside the field, and the register and reset pages also check the server's rules as the
user types, so the first feedback is not a round trip.

`lib/password-policy.ts` mirrors `app/requests/auth.go`, where `RegisterSchema` and
`ResetPasswordSchema` validate the password with `z.String().Min(12).Max(256)` and compare it with
`password_confirmation` in their `Refine`. Nothing in the toolchain ties the two files together, so
**change the policy in both in the same commit**. Two rules keep the mirror honest:

- `checkPassword` holds the server's rules and nothing else. A rule the server does not enforce does
  not belong there: a form that refuses a password the API would have taken is worse than no hint.
- Everything else is advice. `passwordAdvice` rates length and character variety and is rendered
  apart from the checklist, labelled as advice, and never gates the form.
- Lengths are counted in Unicode code points (`Array.from(value).length`), because
  `z.String().Min`/`.Max` count runes. JavaScript's `String.length` counts UTF-16 code units and
  would call a six-character astral-plane password twelve characters long — accepted in the browser,
  rejected by the server. The inputs carry no `minLength` attribute for the same reason.

The toggle is a real `<button type="button">` with an `aria-label` that follows its state and
`aria-pressed` carrying it, so it is reachable by keyboard. The label is bound with `htmlFor`
instead of wrapping the input: a `<label>` that encloses both the input and the button folds the
button's text into the field's accessible name, and the field announces as "Password Show password".
Visibility lives in component state only, so a revealed password is hidden again on the next mount.

The login page gets the toggle but no checklist: signing in must not advertise the policy, and an
existing password may predate it.

### Email templates (and React Email)

Emails are rendered by the Go process, not by Node. A `mail.Mailable` returns
`mail.View("mail/verify_email", m)`, and the `Mailer` renders `resources/views/mail/*.html` with the
app's `html/template` engine at send time — including inside `queue:work`, since `SendLater` renders
before queueing. Subjects come from the locale catalog through `a.T(ctx, "auth.mail.verify_subject")`.

**[React Email](https://react.email/) is not offered as a scaffold option, by decision.** It renders
JSX in Node, and wiring it in costs more than it returns:

- Rendering at send time puts a Node runtime wherever mail is sent — `vukem serve`, `vukem queue:work`,
  the Docker image and CI — in an app whose server is one Go binary and whose SSR is off by default.
  `mail.Preview`, the `log` transport and the `Array` test transport would all need it too.
- Rendering at build time to static HTML only works for templates with no dynamic structure. The
  generated templates interpolate (`.Link`, `.User.Name`), so a build step would have to emit Go
  template actions out of JSX — `{"{{.Link}}"}` in the source, no type safety for the one thing that
  matters, and silent breakage the first time anyone writes a loop or a conditional.
- It has no access to the request locale, so localized subjects and bodies would need a second path.

Use it as a design-time tool instead, which costs nothing: compose the email in React Email, export
the HTML once, paste it into `resources/views/mail/<name>.html` and replace the sample values with
the template's actions. If a team really does want JSX rendered per send, the seam already exists —
a `Mailable` may return `mail.HTML(htmlBody, text)`, so it can call a rendering service of its own
without the framework taking on Node.
