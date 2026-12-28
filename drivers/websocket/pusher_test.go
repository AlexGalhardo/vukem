package websocket_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	cws "github.com/coder/websocket"
	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/broadcast"
	"github.com/AlexGalhardo/vukem/drivers/websocket"
	"github.com/AlexGalhardo/vukem/router"
)

const testPusherKey = "vukem-app-key"

var testPusherSecret = []byte("0123456789abcdef0123456789abcdef")

var socketIDPattern = regexp.MustCompile(`^\d+\.\d+$`)

type pusherHarness struct {
	b       *broadcast.Server
	p       *websocket.Pusher
	srv     *httptest.Server
	wsURL   string
	authURL string
}

func newPusherHarness(
	t *testing.T,
	bCfg broadcast.Config,
	pCfg websocket.PusherConfig,
	opts ...websocket.Option,
) *pusherHarness {
	t.Helper()

	if bCfg.User == nil {
		bCfg.User = bcCurrentUser
	}

	b := broadcast.New(bCfg)
	t.Cleanup(b.Close)

	for _, err := range []error{
		b.Public("posts"),
		b.Public("posts.{id}"),
		b.Private("user.{id}", func(_ context.Context, u any, p map[string]string) (bool, error) {
			return u.(*bcUser).ID == p["id"], nil
		}),
		b.Private("team.{id}", func(_ context.Context, _ any, _ map[string]string) (bool, error) {
			return true, nil
		}),
		b.Presence("room.{id}", func(_ context.Context, u any, _ map[string]string) (broadcast.Member, bool, error) {
			id := u.(*bcUser).ID
			return broadcast.Member{ID: id, Info: map[string]string{"name": "user-" + id}}, true, nil
		}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}

	if pCfg.Key == "" {
		pCfg.Key = testPusherKey
	}

	if pCfg.Secret == nil {
		pCfg.Secret = testPusherSecret
	}

	p, err := websocket.NewPusher(b, pCfg, opts...)
	if err != nil {
		t.Fatalf("NewPusher() = %v", err)
	}

	r := router.New(nil)
	r.Get("/app/{key}", p.Handle)
	r.Post("/broadcasting/auth", p.Auth)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if id := req.Header.Get("X-User"); id != "" {
			req = req.WithContext(context.WithValue(req.Context(), bcUserKey{}, &bcUser{ID: id}))
		}

		r.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)

	return &pusherHarness{
		b:       b,
		p:       p,
		srv:     srv,
		wsURL:   wsURL(srv.URL) + "/app/" + pCfg.Key + "?protocol=7&client=js&version=8.4.0",
		authURL: srv.URL + "/broadcasting/auth",
	}
}

func (h *pusherHarness) dial(t *testing.T, userID string) (*cws.Conn, string) {
	t.Helper()

	c := dialAs(t, h.wsURL, userID)
	f := readPusherFrame(t, c)

	if f.Event != websocket.PusherEventConnectionEstablished {
		t.Fatalf("first event = %q, want %q", f.Event, websocket.PusherEventConnectionEstablished)
	}

	var est struct {
		SocketID        string `json:"socket_id"`
		ActivityTimeout int    `json:"activity_timeout"`
	}
	decodePusherStringData(t, f.Data, &est)

	if !socketIDPattern.MatchString(est.SocketID) {
		t.Fatalf("socket_id = %q, want digits.digits", est.SocketID)
	}

	return c, est.SocketID
}

func (h *pusherHarness) authChannel(
	t *testing.T,
	userID, socketID, channel string,
	asJSON bool,
) (auth, channelData string) {
	t.Helper()

	var (
		body        io.Reader
		contentType string
	)

	if asJSON {
		b, err := json.Marshal(map[string]string{"socket_id": socketID, "channel_name": channel})
		if err != nil {
			t.Fatal(err)
		}

		body = bytes.NewReader(b)
		contentType = "application/json"
	} else {
		vals := url.Values{"socket_id": {socketID}, "channel_name": {channel}}
		body = strings.NewReader(vals.Encode())
		contentType = "application/x-www-form-urlencoded"
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.authURL, body)
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Content-Type", contentType)

	if userID != "" {
		req.Header.Set("X-User", userID)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("auth POST = %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auth status = %d, want 200", resp.StatusCode)
	}

	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("auth Cache-Control = %q, want no-store", cc)
	}

	var out struct {
		Auth        string `json:"auth"`
		ChannelData string `json:"channel_data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode auth response: %v", err)
	}

	return out.Auth, out.ChannelData
}

func sendPusher(t *testing.T, c *cws.Conn, msg any) {
	t.Helper()

	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}

	if err := c.Write(t.Context(), cws.MessageText, b); err != nil {
		t.Fatalf("Write = %v", err)
	}
}

func readPusherFrame(t *testing.T, c *cws.Conn) websocket.PusherFrame {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
	defer cancel()

	_, b, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("Read = %v", err)
	}

	var f websocket.PusherFrame
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("decode PusherFrame %s: %v", b, err)
	}

	return f
}

func decodePusherStringData(t *testing.T, raw json.RawMessage, dst any) {
	t.Helper()

	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		t.Fatalf("data %s is not a JSON string: %v", raw, err)
	}

	if err := json.Unmarshal([]byte(encoded), dst); err != nil {
		t.Fatalf("decode inner JSON %q: %v", encoded, err)
	}
}

func decodePusherError(t *testing.T, f websocket.PusherFrame) (code int, msg string) {
	t.Helper()

	if f.Event != websocket.PusherEventError {
		t.Fatalf("event = %q, want %q (frame %+v)", f.Event, websocket.PusherEventError, f)
	}

	var d struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(f.Data, &d); err != nil {
		t.Fatalf("decode pusher:error data %s: %v", f.Data, err)
	}

	return d.Code, d.Message
}

func TestNewPusher_Validation(t *testing.T) {
	t.Parallel()

	b := broadcast.New(broadcast.Config{})
	t.Cleanup(b.Close)

	tests := []struct {
		name string
		srv  *broadcast.Server
		cfg  websocket.PusherConfig
		opts []websocket.Option
	}{
		{name: "nil server", srv: nil, cfg: websocket.PusherConfig{Key: "k", Secret: testPusherSecret}},
		{name: "empty key", srv: b, cfg: websocket.PusherConfig{Key: "", Secret: testPusherSecret}},
		{name: "colon in key", srv: b, cfg: websocket.PusherConfig{Key: "a:b", Secret: testPusherSecret}},
		{name: "space in key", srv: b, cfg: websocket.PusherConfig{Key: "a b", Secret: testPusherSecret}},
		{name: "short secret", srv: b, cfg: websocket.PusherConfig{Key: "k", Secret: []byte("too-short")}},
		{
			name: "sub-second activity timeout",
			srv:  b,
			cfg:  websocket.PusherConfig{Key: "k", Secret: testPusherSecret, ActivityTimeout: 500 * time.Millisecond},
		},
		{
			name: "negative rate limit",
			srv:  b,
			cfg:  websocket.PusherConfig{Key: "k", Secret: testPusherSecret, MaxMessagesPerSecond: -1},
		},
		{
			name: "invalid websocket option",
			srv:  b,
			cfg:  websocket.PusherConfig{Key: "k", Secret: testPusherSecret},
			opts: []websocket.Option{websocket.AllowedOrigins("*")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if _, err := websocket.NewPusher(tt.srv, tt.cfg, tt.opts...); err == nil {
				t.Errorf("NewPusher(%s) = nil error, want error", tt.name)
			}
		})
	}
}

func TestPusher_HandshakePingAndProtocolChecks(t *testing.T) {
	t.Parallel()

	h := newPusherHarness(t, broadcast.Config{}, websocket.PusherConfig{ActivityTimeout: 60 * time.Second})

	t.Run("handshake and ping pong", func(t *testing.T) {
		t.Parallel()

		c := dialAs(t, h.wsURL, "")
		f := readPusherFrame(t, c)

		var est struct {
			SocketID        string `json:"socket_id"`
			ActivityTimeout int    `json:"activity_timeout"`
		}
		decodePusherStringData(t, f.Data, &est)

		if est.ActivityTimeout != 60 {
			t.Errorf("activity_timeout = %d, want 60", est.ActivityTimeout)
		}

		sendPusher(t, c, map[string]any{"event": websocket.PusherEventPing, "data": map[string]any{}})
		pong := readPusherFrame(t, c)

		if pong.Event != websocket.PusherEventPong || string(pong.Data) != `"{}"` {
			t.Errorf("pong = %+v, want event=%s data=\"{}\"", pong, websocket.PusherEventPong)
		}
	})

	t.Run("unknown app key returns 404 before upgrade", func(t *testing.T) {
		t.Parallel()

		badURL := wsURL(h.srv.URL) + "/app/wrong-key?protocol=7"
		c, resp, err := cws.Dial(t.Context(), badURL, nil)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}

		if err == nil {
			_ = c.CloseNow()
			t.Fatal("Dial(wrong key) upgraded, want 404")
		}

		if resp == nil || resp.StatusCode != http.StatusNotFound {
			t.Errorf("status = %v, want 404", resp)
		}
	})

	t.Run("unsupported protocol version closes with 4007", func(t *testing.T) {
		t.Parallel()

		badURL := wsURL(h.srv.URL) + "/app/" + testPusherKey + "?protocol=6"
		c := dialAs(t, badURL, "")

		code, _ := decodePusherError(t, readPusherFrame(t, c))
		if code != 4007 {
			t.Errorf("error code = %d, want 4007", code)
		}

		ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
		defer cancel()

		if _, _, err := c.Read(ctx); websocket.CloseStatus(err) != websocket.StatusCode(4007) {
			t.Errorf("close status = %v, want 4007", err)
		}
	})
}

func TestPusher_PublicPrivateAndPresenceChannels(t *testing.T) {
	t.Parallel()

	h := newPusherHarness(t, broadcast.Config{}, websocket.PusherConfig{})

	// Connect without X-User on the WS upgrade (simulates Bearer-token SPA / pusher-js).
	alice, aliceID := h.dial(t, "")
	bob, bobID := h.dial(t, "")

	// 1. Public channel (stringified data payload also accepted).
	sendPusher(t, alice, map[string]any{
		"event": websocket.PusherEventSubscribe,
		"data":  `{"channel":"posts"}`,
	})
	subPub := readPusherFrame(t, alice)
	if subPub.Event != websocket.PusherEventSubscriptionSucceeded || subPub.Channel != "posts" ||
		string(subPub.Data) != `"{}"` {
		t.Fatalf("public subscribe = %+v", subPub)
	}

	if err := h.b.Broadcast(t.Context(), postPublished{ID: 9}); err != nil {
		t.Fatal(err)
	}

	evPub := readPusherFrame(t, alice)
	if evPub.Event != "postPublished" || evPub.Channel != "posts" {
		t.Fatalf("public event = %+v", evPub)
	}

	var postPayload struct {
		ID int `json:"id"`
	}
	decodePusherStringData(t, evPub.Data, &postPayload)

	if postPayload.ID != 9 {
		t.Errorf("postPayload.ID = %d, want 9", postPayload.ID)
	}

	// Unsubscribe from public channel; subsequent events are not delivered.
	sendPusher(t, alice, map[string]any{
		"event": websocket.PusherEventUnsubscribe,
		"data":  map[string]any{"channel": "posts"},
	})

	// 2. Private channel via POST /broadcasting/auth (form-encoded).
	privAuth, _ := h.authChannel(t, "1", aliceID, "private-user.1", false)
	sendPusher(t, alice, map[string]any{
		"event": websocket.PusherEventSubscribe,
		"data":  map[string]any{"channel": "private-user.1", "auth": privAuth},
	})
	subPriv := readPusherFrame(t, alice)
	if subPriv.Event != websocket.PusherEventSubscriptionSucceeded || subPriv.Channel != "private-user.1" {
		t.Fatalf("private subscribe = %+v", subPriv)
	}

	// Broadcast to posts (unsubscribed) then private-user.1 (subscribed).
	if err := h.b.Broadcast(t.Context(), postPublished{ID: 10}); err != nil {
		t.Fatal(err)
	}

	if err := h.b.Broadcast(t.Context(), secretChanged{Owner: "1"}); err != nil {
		t.Fatal(err)
	}

	evPriv := readPusherFrame(t, alice)
	if evPriv.Event != "secret.changed" || evPriv.Channel != "private-user.1" {
		t.Fatalf("got %+v, want secret.changed on private-user.1 without unsubscribed posts event", evPriv)
	}

	// 3. Presence channel via POST /broadcasting/auth (JSON).
	const room = "presence-room.1"

	aliceAuth, aliceData := h.authChannel(t, "a", aliceID, room, true)
	sendPusher(t, alice, map[string]any{
		"event": websocket.PusherEventSubscribe,
		"data":  map[string]any{"channel": room, "auth": aliceAuth, "channel_data": aliceData},
	})

	aliceJoined := readPusherFrame(t, alice)
	if aliceJoined.Event != websocket.PusherEventSubscriptionSucceeded || aliceJoined.Channel != room {
		t.Fatalf("alice presence subscribe = %+v", aliceJoined)
	}

	var pres1 struct {
		Presence struct {
			IDs   []string                  `json:"ids"`
			Hash  map[string]map[string]any `json:"hash"`
			Count int                       `json:"count"`
		} `json:"presence"`
	}
	decodePusherStringData(t, aliceJoined.Data, &pres1)

	if diff := cmp.Diff([]string{"a"}, pres1.Presence.IDs); diff != "" || pres1.Presence.Count != 1 {
		t.Errorf("alice presence = %+v, want ids=[a] count=1", pres1.Presence)
	}

	bobAuth, bobData := h.authChannel(t, "b", bobID, room, false)
	sendPusher(t, bob, map[string]any{
		"event": websocket.PusherEventSubscribe,
		"data":  map[string]any{"channel": room, "auth": bobAuth, "channel_data": bobData},
	})

	bobJoined := readPusherFrame(t, bob)
	var pres2 struct {
		Presence struct {
			IDs   []string `json:"ids"`
			Count int      `json:"count"`
		} `json:"presence"`
	}
	decodePusherStringData(t, bobJoined.Data, &pres2)

	if diff := cmp.Diff([]string{"a", "b"}, pres2.Presence.IDs); diff != "" || pres2.Presence.Count != 2 {
		t.Errorf("bob presence = %+v, want ids=[a b] count=2", pres2.Presence)
	}

	added := readPusherFrame(t, alice)
	if added.Event != websocket.PusherEventMemberAdded || added.Channel != room {
		t.Fatalf("alice member_added = %+v", added)
	}

	var addedData struct {
		UserID   string            `json:"user_id"`
		UserInfo map[string]string `json:"user_info"`
	}
	decodePusherStringData(t, added.Data, &addedData)

	if addedData.UserID != "b" || addedData.UserInfo["name"] != "user-b" {
		t.Errorf("member_added data = %+v", addedData)
	}

	_ = bob.Close(cws.StatusNormalClosure, "")

	removed := readPusherFrame(t, alice)
	if removed.Event != websocket.PusherEventMemberRemoved || removed.Channel != room {
		t.Fatalf("alice member_removed = %+v", removed)
	}

	var removedData struct {
		UserID string `json:"user_id"`
	}
	decodePusherStringData(t, removed.Data, &removedData)

	if removedData.UserID != "b" {
		t.Errorf("member_removed user_id = %q, want b", removedData.UserID)
	}
}

func TestPusher_CookieWSWithExternallySignedAuth(t *testing.T) {
	t.Parallel()

	// Simulates multi-instance deployment where POST /broadcasting/auth ran on
	// another node (no local grant) and the WS upgrade carries the session user.
	h := newPusherHarness(t, broadcast.Config{}, websocket.PusherConfig{})

	c, sid := h.dial(t, "42")
	sig := h.p.Sign(sid, "private-user.42", "")

	sendPusher(t, c, map[string]any{
		"event": websocket.PusherEventSubscribe,
		"data":  map[string]any{"channel": "private-user.42", "auth": sig},
	})

	f := readPusherFrame(t, c)
	if f.Event != websocket.PusherEventSubscriptionSucceeded || f.Channel != "private-user.42" {
		t.Fatalf("subscribe = %+v", f)
	}
}

func TestPusher_ClientEventsEnabled(t *testing.T) {
	t.Parallel()

	h := newPusherHarness(t, broadcast.Config{}, websocket.PusherConfig{ClientEvents: true})
	alice, aliceID := h.dial(t, "")
	bob, bobID := h.dial(t, "")

	const ch = "private-team.1"

	for _, pair := range []struct {
		c  *cws.Conn
		id string
		u  string
	}{{alice, aliceID, "a"}, {bob, bobID, "b"}} {
		auth, _ := h.authChannel(t, pair.u, pair.id, ch, false)
		sendPusher(t, pair.c, map[string]any{
			"event": websocket.PusherEventSubscribe,
			"data":  map[string]any{"channel": ch, "auth": auth},
		})
		if f := readPusherFrame(t, pair.c); f.Event != websocket.PusherEventSubscriptionSucceeded {
			t.Fatalf("subscribe = %+v", f)
		}
	}

	// Alice sends client-typing: Bob gets it, Alice does NOT receive her own echo.
	sendPusher(t, alice, map[string]any{
		"event":   "client-typing",
		"channel": ch,
		"data":    map[string]any{"typing": true},
	})

	gotBob := readPusherFrame(t, bob)
	if gotBob.Event != "client-typing" || gotBob.Channel != ch {
		t.Fatalf("bob received = %+v", gotBob)
	}

	var payload struct {
		Typing bool `json:"typing"`
	}
	decodePusherStringData(t, gotBob.Data, &payload)

	if !payload.Typing {
		t.Error("typing = false, want true")
	}

	// Bob sends the exact same payload back: Alice receives Bob's copy.
	sendPusher(t, bob, map[string]any{
		"event":   "client-typing",
		"channel": ch,
		"data":    map[string]any{"typing": true},
	})

	gotAlice := readPusherFrame(t, alice)
	if gotAlice.Event != "client-typing" || gotAlice.Channel != ch {
		t.Fatalf("alice received = %+v", gotAlice)
	}

	// Confirm Alice had no extra buffered echo by issuing a ping and getting pong immediately.
	sendPusher(t, alice, map[string]any{"event": websocket.PusherEventPing})
	if pong := readPusherFrame(t, alice); pong.Event != websocket.PusherEventPong {
		t.Errorf("after ping got %+v, want pong (unexpected echo)", pong)
	}
}

func TestPusher_AuthEndpointErrorsAndPlainMux(t *testing.T) {
	t.Parallel()

	b := broadcast.New(broadcast.Config{User: bcCurrentUser})
	t.Cleanup(b.Close)

	if err := b.Public("posts"); err != nil {
		t.Fatal(err)
	}

	if err := b.Private("user.{id}", func(_ context.Context, u any, p map[string]string) (bool, error) {
		return u.(*bcUser).ID == p["id"], nil
	}); err != nil {
		t.Fatal(err)
	}

	p, err := websocket.NewPusher(b, websocket.PusherConfig{Key: testPusherKey, Secret: testPusherSecret})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.Handle("GET /app/{key}", p.Handler())
	mux.Handle("/broadcasting/auth", p.AuthHandler())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if id := req.Header.Get("X-User"); id != "" {
			req = req.WithContext(context.WithValue(req.Context(), bcUserKey{}, &bcUser{ID: id}))
		}

		mux.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)

	tests := []struct {
		name       string
		method     string
		user       string
		body       string
		wantStatus int
	}{
		{name: "method not allowed", method: http.MethodGet, wantStatus: http.StatusMethodNotAllowed},
		{
			name:       "invalid socket_id with colon",
			method:     http.MethodPost,
			user:       "1",
			body:       "socket_id=1.2:evil&channel_name=private-user.1",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "public channel refused",
			method:     http.MethodPost,
			user:       "1",
			body:       "socket_id=1.2&channel_name=posts",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "colon in channel refused",
			method:     http.MethodPost,
			user:       "1",
			body:       "socket_id=1.2&channel_name=private-a:b",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "oversized body",
			method:     http.MethodPost,
			user:       "1",
			body:       strings.Repeat("a", 5000),
			wantStatus: http.StatusRequestEntityTooLarge,
		},
		{
			name:       "anonymous denied",
			method:     http.MethodPost,
			user:       "",
			body:       "socket_id=1.2&channel_name=private-user.1",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "wrong user denied",
			method:     http.MethodPost,
			user:       "2",
			body:       "socket_id=1.2&channel_name=private-user.1",
			wantStatus: http.StatusForbidden,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req, err := http.NewRequestWithContext(
				t.Context(),
				tt.method,
				srv.URL+"/broadcasting/auth",
				strings.NewReader(tt.body),
			)
			if err != nil {
				t.Fatal(err)
			}

			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			if tt.user != "" {
				req.Header.Set("X-User", tt.user)
			}

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != tt.wantStatus {
				t.Errorf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
		})
	}

	// Plain net/http Handler works end to end.
	c := dialAs(t, wsURL(srv.URL)+"/app/"+testPusherKey, "")
	if f := readPusherFrame(t, c); f.Event != websocket.PusherEventConnectionEstablished {
		t.Fatalf("first event = %q, want connection_established", f.Event)
	}
}

func TestPusher_PresenceStoreFailureAndServerClose(t *testing.T) {
	t.Parallel()

	t.Run("presence store failure refuses subscription", func(t *testing.T) {
		t.Parallel()

		h := newPusherHarness(t, broadcast.Config{
			Presence: brokenMembers{broadcast.NewMemoryPresence()},
		}, websocket.PusherConfig{})

		c, sid := h.dial(t, "")
		auth, data := h.authChannel(t, "a", sid, "presence-room.1", false)

		sendPusher(t, c, map[string]any{
			"event": websocket.PusherEventSubscribe,
			"data":  map[string]any{"channel": "presence-room.1", "auth": auth, "channel_data": data},
		})

		code, _ := decodePusherError(t, readPusherFrame(t, c))
		if code != 4200 {
			t.Errorf("code = %d, want 4200", code)
		}
	})

	t.Run("server close ends socket with going away", func(t *testing.T) {
		t.Parallel()

		h := newPusherHarness(t, broadcast.Config{}, websocket.PusherConfig{})
		c, _ := h.dial(t, "")

		sendPusher(t, c, map[string]any{
			"event": websocket.PusherEventSubscribe,
			"data":  map[string]any{"channel": "posts"},
		})
		_ = readPusherFrame(t, c)

		h.b.Close()

		ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
		defer cancel()

		if _, _, err := c.Read(ctx); websocket.CloseStatus(err) != websocket.StatusGoingAway {
			t.Errorf("close status after b.Close() = %v, want going away", err)
		}
	})
}

func TestSecurity_A01_PusherWrongHMACSignature(t *testing.T) {
	t.Parallel()

	h := newPusherHarness(t, broadcast.Config{}, websocket.PusherConfig{})
	c, sid := h.dial(t, "1")

	validPresAuth, _ := h.authChannel(t, "1", sid, "presence-room.1", false)

	tests := []struct {
		name        string
		channel     string
		auth        string
		channelData string
		wantCode    int
	}{
		{name: "missing auth on private", channel: "private-user.1", auth: "", wantCode: 4009},
		{
			name:     "wrong key prefix",
			channel:  "private-user.1",
			auth:     "other-key:" + strings.Repeat("a", 64),
			wantCode: 4009,
		},
		{name: "bad hex signature", channel: "private-user.1", auth: testPusherKey + ":not-hex", wantCode: 4009},
		{
			name:     "wrong hmac signature",
			channel:  "private-user.1",
			auth:     testPusherKey + ":" + strings.Repeat("0", 64),
			wantCode: 4009,
		},
		{
			name:        "presence with tampered channel_data",
			channel:     "presence-room.1",
			auth:        validPresAuth,
			channelData: `{"user_id":"admin","user_info":{"name":"evil"}}`,
			wantCode:    4009,
		},
		{
			name:        "presence with missing channel_data",
			channel:     "presence-room.1",
			auth:        validPresAuth,
			channelData: "",
			wantCode:    4009,
		},
		{
			name:        "presence auth replayed without user_id",
			channel:     "presence-room.1",
			auth:        h.p.Sign(sid, "presence-room.1", `{}`),
			channelData: `{}`,
			wantCode:    4009,
		},
		{
			name:     "undeclared public channel",
			channel:  "orders",
			wantCode: 4009,
		},
		{
			name:     "injected channel name is rejected and not echoed",
			channel:  `posts","event":"forged`,
			wantCode: 4000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sendPusher(t, c, map[string]any{
				"event": websocket.PusherEventSubscribe,
				"data": map[string]any{
					"channel":      tt.channel,
					"auth":         tt.auth,
					"channel_data": tt.channelData,
				},
			})

			code, msg := decodePusherError(t, readPusherFrame(t, c))
			if code != tt.wantCode {
				t.Errorf("code = %d, want %d", code, tt.wantCode)
			}

			if strings.Contains(msg, "forged") {
				t.Errorf("error message echoed invalid channel name: %q", msg)
			}
		})
	}

	// Publish to refused channels and verify nothing arrives before pong.
	if err := h.b.Broadcast(t.Context(), secretChanged{Owner: "1"}); err != nil {
		t.Fatal(err)
	}

	if err := h.b.Publish(t.Context(), "presence-room.1", "chat", "secret"); err != nil {
		t.Fatal(err)
	}

	sendPusher(t, c, map[string]any{"event": websocket.PusherEventPing})
	if f := readPusherFrame(t, c); f.Event != websocket.PusherEventPong {
		t.Fatalf("after refused subscribes got %+v, want pong with no leaked events", f)
	}
}

func TestSecurity_A01_PusherSignatureFromOtherSocket(t *testing.T) {
	t.Parallel()

	h := newPusherHarness(t, broadcast.Config{}, websocket.PusherConfig{})
	_, aliceID := h.dial(t, "")
	bob, _ := h.dial(t, "")

	// Mint valid signatures for Alice's socket_id.
	privAuth, _ := h.authChannel(t, "1", aliceID, "private-user.1", false)
	presAuth, presData := h.authChannel(t, "1", aliceID, "presence-room.1", false)

	// Bob attempts to replay Alice's signatures on his own socket.
	sendPusher(t, bob, map[string]any{
		"event": websocket.PusherEventSubscribe,
		"data":  map[string]any{"channel": "private-user.1", "auth": privAuth},
	})
	if code, _ := decodePusherError(t, readPusherFrame(t, bob)); code != 4009 {
		t.Errorf("private replay code = %d, want 4009", code)
	}

	sendPusher(t, bob, map[string]any{
		"event": websocket.PusherEventSubscribe,
		"data":  map[string]any{"channel": "presence-room.1", "auth": presAuth, "channel_data": presData},
	})
	if code, _ := decodePusherError(t, readPusherFrame(t, bob)); code != 4009 {
		t.Errorf("presence replay code = %d, want 4009", code)
	}

	if err := h.b.Broadcast(t.Context(), secretChanged{Owner: "1"}); err != nil {
		t.Fatal(err)
	}

	sendPusher(t, bob, map[string]any{"event": websocket.PusherEventPing})
	if f := readPusherFrame(t, bob); f.Event != websocket.PusherEventPong {
		t.Fatalf("bob received unexpected event after refused replay: %+v", f)
	}
}

func TestSecurity_A01_PusherOriginChecked(t *testing.T) {
	t.Parallel()

	h := newPusherHarness(t, broadcast.Config{}, websocket.PusherConfig{},
		websocket.AllowedOrigins("app.example.com"),
	)

	// Disallowed cross-origin is refused with 403 before upgrade.
	c, resp, err := cws.Dial(t.Context(), h.wsURL, &cws.DialOptions{
		HTTPHeader: http.Header{"Origin": {"https://evil.example"}},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if err == nil {
		_ = c.CloseNow()
		t.Fatal("Dial(evil origin) upgraded, want 403")
	}

	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %v, want 403", resp)
	}

	// Allowlisted origin upgrades and receives handshake.
	okConn, okResp, err := cws.Dial(t.Context(), h.wsURL, &cws.DialOptions{
		HTTPHeader: http.Header{"Origin": {"https://app.example.com"}},
	})
	if okResp != nil && okResp.Body != nil {
		_ = okResp.Body.Close()
	}

	if err != nil {
		t.Fatalf("Dial(allowlisted origin) = %v, want upgrade", err)
	}
	t.Cleanup(func() { _ = okConn.CloseNow() })

	if f := readPusherFrame(t, okConn); f.Event != websocket.PusherEventConnectionEstablished {
		t.Errorf("first event = %q, want connection_established", f.Event)
	}
}

func TestSecurity_A06_PusherOversizedFrame(t *testing.T) {
	t.Parallel()

	h := newPusherHarness(t, broadcast.Config{}, websocket.PusherConfig{}, websocket.ReadLimit(128))
	c, _ := h.dial(t, "")

	_ = c.Write(t.Context(), cws.MessageText, []byte(strings.Repeat("x", 200)))

	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
	defer cancel()

	if _, _, err := c.Read(ctx); websocket.CloseStatus(err) != websocket.StatusMessageTooBig {
		t.Errorf("Read after oversized frame = %v, want StatusMessageTooBig", err)
	}
}

func TestSecurity_A06_PusherChannelLimit(t *testing.T) {
	t.Parallel()

	h := newPusherHarness(t, broadcast.Config{MaxChannels: 1}, websocket.PusherConfig{})
	c, _ := h.dial(t, "")

	sendPusher(t, c, map[string]any{
		"event": websocket.PusherEventSubscribe,
		"data":  map[string]any{"channel": "posts"},
	})
	if f := readPusherFrame(t, c); f.Event != websocket.PusherEventSubscriptionSucceeded {
		t.Fatalf("first subscribe = %+v", f)
	}

	sendPusher(t, c, map[string]any{
		"event": websocket.PusherEventSubscribe,
		"data":  map[string]any{"channel": "posts.2"},
	})
	if code, msg := decodePusherError(t, readPusherFrame(t, c)); code != 4000 || msg != "Too many channels." {
		t.Errorf("second subscribe error = %d %q, want 4000 Too many channels.", code, msg)
	}
}

func TestSecurity_A06_PusherRateLimit(t *testing.T) {
	t.Parallel()

	h := newPusherHarness(t, broadcast.Config{}, websocket.PusherConfig{
		MaxMessagesPerSecond: 1,
		MaxBurst:             2,
	})
	c, _ := h.dial(t, "")

	// First 2 messages fit in burst.
	for range 2 {
		sendPusher(t, c, map[string]any{"event": websocket.PusherEventPing})
		if f := readPusherFrame(t, c); f.Event != websocket.PusherEventPong {
			t.Fatalf("burst ping got %+v, want pong", f)
		}
	}

	// Third immediate message exceeds rate limit.
	sendPusher(t, c, map[string]any{"event": websocket.PusherEventPing})
	if code, _ := decodePusherError(t, readPusherFrame(t, c)); code != 4301 {
		t.Errorf("rate-limited code = %d, want 4301", code)
	}
}

func TestSecurity_A01_PusherUnauthorizedClientEvent(t *testing.T) {
	t.Parallel()

	t.Run("disabled by default", func(t *testing.T) {
		t.Parallel()

		h := newPusherHarness(t, broadcast.Config{}, websocket.PusherConfig{})
		c, sid := h.dial(t, "")
		auth, _ := h.authChannel(t, "1", sid, "private-team.1", false)

		sendPusher(t, c, map[string]any{
			"event": websocket.PusherEventSubscribe,
			"data":  map[string]any{"channel": "private-team.1", "auth": auth},
		})
		_ = readPusherFrame(t, c)

		sendPusher(t, c, map[string]any{
			"event":   "client-typing",
			"channel": "private-team.1",
			"data":    map[string]any{"ok": true},
		})
		if code, _ := decodePusherError(t, readPusherFrame(t, c)); code != 4009 {
			t.Errorf("disabled client event code = %d, want 4009", code)
		}
	})

	t.Run("refused on public and unsubscribed private channels", func(t *testing.T) {
		t.Parallel()

		h := newPusherHarness(t, broadcast.Config{}, websocket.PusherConfig{ClientEvents: true})
		c, _ := h.dial(t, "")

		// Subscribe to public channel.
		sendPusher(t, c, map[string]any{
			"event": websocket.PusherEventSubscribe,
			"data":  map[string]any{"channel": "posts"},
		})
		_ = readPusherFrame(t, c)

		// Client event on public channel is refused.
		sendPusher(t, c, map[string]any{
			"event":   "client-ping",
			"channel": "posts",
			"data":    map[string]any{"x": 1},
		})
		if code, _ := decodePusherError(t, readPusherFrame(t, c)); code != 4009 {
			t.Errorf("public client event code = %d, want 4009", code)
		}

		// Client event on unsubscribed private channel is refused.
		sendPusher(t, c, map[string]any{
			"event":   "client-ping",
			"channel": "private-team.1",
			"data":    map[string]any{"x": 1},
		})
		if code, _ := decodePusherError(t, readPusherFrame(t, c)); code != 4009 {
			t.Errorf("unsubscribed private client event code = %d, want 4009", code)
		}
	})
}
