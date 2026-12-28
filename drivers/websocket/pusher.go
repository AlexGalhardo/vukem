package websocket

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AlexGalhardo/vukem/broadcast"
	"github.com/AlexGalhardo/vukem/errs"
	"github.com/AlexGalhardo/vukem/web"
)

// Pusher Channels protocol v7 event names.
const (
	PusherEventConnectionEstablished = "pusher:connection_established"
	PusherEventError                 = "pusher:error"
	PusherEventPing                  = "pusher:ping"
	PusherEventPong                  = "pusher:pong"
	PusherEventSubscribe             = "pusher:subscribe"
	PusherEventUnsubscribe           = "pusher:unsubscribe"
	PusherEventSubscriptionSucceeded = "pusher_internal:subscription_succeeded"
	PusherEventMemberAdded           = "pusher_internal:member_added"
	PusherEventMemberRemoved         = "pusher_internal:member_removed"
)

// Default Pusher server timings and limits.
const (
	DefaultPusherActivityTimeout = 120 * time.Second
	DefaultPusherRateLimit       = 20
	MinPusherSecretLength        = 32
)

// Pusher protocol error codes.
const (
	pusherErrGeneric      = 4000
	pusherErrBadProtocol  = 4007
	pusherErrUnauthorized = 4009
	pusherErrReconnect    = 4200
	pusherErrRateLimit    = 4301
)

const (
	maxPusherAuthBody   = 4 << 10
	pusherGrantTTL      = time.Minute
	maxPusherGrants     = 4096
	pusherEchoTTL       = 10 * time.Second
	maxPusherEchoes     = 256
	maxRateViolations   = 10
	pusherClientPrefix  = "client-"
	pusherMaxSocketPart = 20
)

// PusherConfig configures a Pusher Channels protocol v7 server.
type PusherConfig struct {
	// Key is the application key clients connect with and that prefixes
	// auth signatures. Required; must be 1 to 128 printable ASCII
	// characters without spaces or colons.
	Key string
	// Secret signs and verifies private and presence channel auth tokens
	// with HMAC-SHA256. Required; must be at least MinPusherSecretLength
	// (32) bytes.
	Secret []byte
	// ActivityTimeout is the inactivity period advertised in
	// pusher:connection_established (default DefaultPusherActivityTimeout).
	ActivityTimeout time.Duration
	// ClientEvents allows subscribed members of private and presence
	// channels to relay client-* events to other subscribers (off by
	// default).
	ClientEvents bool
	// MaxMessagesPerSecond caps incoming frames per connection (default
	// DefaultPusherRateLimit).
	MaxMessagesPerSecond int
	// MaxBurst overrides the per-connection token-bucket burst size
	// (default 2 * MaxMessagesPerSecond).
	MaxBurst int
}

// PusherFrame is a server-to-client message of the Pusher Channels
// protocol v7. Data is a JSON-encoded string for connection, subscription,
// presence and broadcast events, or a JSON object for pusher:error.
type PusherFrame struct {
	Event   string          `json:"event"`
	Channel string          `json:"channel,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Pusher serves broadcast.Server over the Pusher Channels protocol v7
// (compatible with Laravel Echo and pusher-js) alongside its HTTP channel
// authorization endpoint.
type Pusher struct {
	srv             *broadcast.Server
	key             string
	secret          []byte
	activityTimeout time.Duration
	clientEvents    bool
	rateLimit       int
	burst           int
	opts            []Option

	grantsMu sync.Mutex
	grants   map[grantKey]authGrant
}

type grantKey struct {
	socketID string
	channel  string
}

type authGrant struct {
	value   func(any) any
	expires time.Time
}

// NewPusher builds a Pusher Channels protocol v7 server backed by srv.
// Misconfiguration (nil srv, invalid key, short secret, negative limits or
// invalid WebSocket options) fails closed with an error.
func NewPusher(srv *broadcast.Server, cfg PusherConfig, opts ...Option) (*Pusher, error) {
	if srv == nil {
		return nil, errors.New("websocket: nil broadcast server")
	}

	if !validPusherKey(cfg.Key) {
		return nil, errors.New("websocket: invalid Pusher app key")
	}

	if len(cfg.Secret) < MinPusherSecretLength {
		return nil, fmt.Errorf("websocket: Pusher secret must be at least %d bytes", MinPusherSecretLength)
	}

	if cfg.ActivityTimeout < 0 || (cfg.ActivityTimeout > 0 && cfg.ActivityTimeout < time.Second) {
		return nil, errors.New("websocket: Pusher ActivityTimeout must be 0 or at least 1s")
	}

	if cfg.MaxMessagesPerSecond < 0 || cfg.MaxBurst < 0 {
		return nil, errors.New("websocket: Pusher rate limits must not be negative")
	}

	if _, err := newOptions(opts); err != nil {
		return nil, err
	}

	activity := cfg.ActivityTimeout
	if activity == 0 {
		activity = DefaultPusherActivityTimeout
	}

	rate := cfg.MaxMessagesPerSecond
	if rate == 0 {
		rate = DefaultPusherRateLimit
	}

	burst := cfg.MaxBurst
	if burst == 0 {
		burst = rate * 2
	}

	return &Pusher{
		srv:             srv,
		key:             cfg.Key,
		secret:          slices.Clone(cfg.Secret),
		activityTimeout: activity,
		clientEvents:    cfg.ClientEvents,
		rateLimit:       rate,
		burst:           burst,
		opts:            slices.Clone(opts),
		grants:          map[grantKey]authGrant{},
	}, nil
}

// Handle is the Vukem route handler for the Pusher WebSocket endpoint.
// Mount it at /app/{key} (or any path); when the route defines a {key}
// parameter, requests with another key answer 404 before upgrading.
//
//	r.Get("/app/{key}", pusher.Handle)
func (p *Pusher) Handle(c *web.Ctx) error {
	r := c.Request()
	if !p.matchPathKey(r) {
		return errs.New(http.StatusNotFound, "Application does not exist.")
	}

	return Handle(c, func(conn *Conn) error { return p.serveConn(conn, r) }, p.opts...)
}

// Handler returns a plain net/http handler for the Pusher WebSocket
// endpoint.
func (p *Pusher) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !p.matchPathKey(r) {
			http.Error(w, "Application does not exist.", http.StatusNotFound)
			return
		}

		_ = Serve(w, r, func(conn *Conn) error { return p.serveConn(conn, r) }, p.opts...)
	})
}

func (p *Pusher) matchPathKey(r *http.Request) bool {
	key := r.PathValue("key")
	if key == "" {
		return true
	}

	return subtle.ConstantTimeCompare([]byte(key), []byte(p.key)) == 1
}

// Auth is the Vukem route handler for the Pusher HTTP channel
// authorization endpoint (typically POST /broadcasting/auth). Mount it
// behind the auth middleware that identifies the user.
//
//	r.Post("/broadcasting/auth", pusher.Auth)
func (p *Pusher) Auth(c *web.Ctx) error {
	return p.serveAuth(c.Writer(), c.Request())
}

// AuthHandler returns a plain net/http handler for the Pusher HTTP channel
// authorization endpoint.
func (p *Pusher) AuthHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := p.serveAuth(w, r); err != nil {
			status := errs.Status(err)
			msg := http.StatusText(status)

			if he, ok := errors.AsType[*errs.HTTPError](err); ok {
				for k, vals := range he.Headers {
					for _, v := range vals {
						w.Header().Add(k, v)
					}
				}

				msg = he.Text()
			}

			http.Error(w, msg, status)
		}
	})
}

// Sign computes the Pusher auth token "<key>:<hmac-sha256-hex>" for
// socketID and channel, including channelData for presence channels.
func (p *Pusher) Sign(socketID, channel, channelData string) string {
	mac := p.computeMAC(socketID, channel, channelData)
	return p.key + ":" + hex.EncodeToString(mac)
}

// Verify checks auth against the expected Pusher HMAC-SHA256 signature for
// socketID, channel and channelData in constant time.
func (p *Pusher) Verify(socketID, channel, channelData, auth string) bool {
	key, sigHex, ok := strings.Cut(auth, ":")
	if !ok {
		return false
	}

	if subtle.ConstantTimeCompare([]byte(key), []byte(p.key)) != 1 {
		return false
	}

	sig, err := hex.DecodeString(sigHex)
	if err != nil || len(sig) != sha256.Size {
		return false
	}

	expected := p.computeMAC(socketID, channel, channelData)

	return hmac.Equal(sig, expected)
}

func (p *Pusher) computeMAC(socketID, channel, channelData string) []byte {
	h := hmac.New(sha256.New, p.secret)
	_, _ = io.WriteString(h, socketID)
	_, _ = io.WriteString(h, ":")
	_, _ = io.WriteString(h, channel)

	if channelData != "" {
		_, _ = io.WriteString(h, ":")
		_, _ = io.WriteString(h, channelData)
	}

	return h.Sum(nil)
}

type pusherAuthRequest struct {
	SocketID    string `json:"socket_id"`
	ChannelName string `json:"channel_name"`
}

type pusherAuthResponse struct {
	Auth        string `json:"auth"`
	ChannelData string `json:"channel_data,omitempty"`
}

type pusherChannelData struct {
	UserID   string `json:"user_id"`
	UserInfo any    `json:"user_info,omitempty"`
}

func (p *Pusher) serveAuth(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return &errs.HTTPError{Status: http.StatusMethodNotAllowed, Headers: http.Header{"Allow": {http.MethodPost}}}
	}

	req, err := parsePusherAuthRequest(r)
	if err != nil {
		return err
	}

	if !validSocketID(req.SocketID) {
		return errs.New(http.StatusBadRequest, "Invalid socket ID.")
	}

	if !validPusherChannel(req.ChannelName) || !isProtectedChannel(req.ChannelName) {
		return broadcast.ErrInvalidChannel
	}

	member, err := p.srv.Authorize(r.Context(), req.ChannelName)
	if err != nil {
		if errs.Status(err) == http.StatusForbidden {
			web.SecurityEvent(r, "broadcast.denied", "transport", "pusher-auth", "status", http.StatusForbidden)
		}

		return err
	}

	p.storeGrant(req.SocketID, req.ChannelName, context.WithoutCancel(r.Context()).Value)

	var channelData string
	if strings.HasPrefix(req.ChannelName, broadcast.PresencePrefix) {
		b, err := json.Marshal(pusherChannelData{UserID: member.ID, UserInfo: member.Info})
		if err != nil {
			return fmt.Errorf("websocket: encode presence channel data: %w", err)
		}

		channelData = string(b)
	}

	resp := pusherAuthResponse{
		Auth:        p.Sign(req.SocketID, req.ChannelName, channelData),
		ChannelData: channelData,
	}

	out, err := json.Marshal(resp)
	if err != nil {
		return fmt.Errorf("websocket: encode auth response: %w", err)
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)

	return nil
}

func parsePusherAuthRequest(r *http.Request) (pusherAuthRequest, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPusherAuthBody+1))
	if err != nil {
		return pusherAuthRequest{}, errs.New(http.StatusBadRequest, "Invalid request body.")
	}

	if len(body) > maxPusherAuthBody {
		return pusherAuthRequest{}, errs.New(http.StatusRequestEntityTooLarge, "Request body too large.")
	}

	ct := r.Header.Get("Content-Type")
	mediaType, _, _ := mime.ParseMediaType(ct)

	if mediaType == "application/json" {
		var req pusherAuthRequest
		if json.Unmarshal(body, &req) != nil {
			return pusherAuthRequest{}, errs.New(http.StatusBadRequest, "Invalid JSON body.")
		}

		return req, nil
	}

	vals, err := url.ParseQuery(string(body))
	if err != nil {
		return pusherAuthRequest{}, errs.New(http.StatusBadRequest, "Invalid form body.")
	}

	return pusherAuthRequest{
		SocketID:    vals.Get("socket_id"),
		ChannelName: vals.Get("channel_name"),
	}, nil
}

func (p *Pusher) storeGrant(socketID, channel string, val func(any) any) {
	now := time.Now()

	p.grantsMu.Lock()
	defer p.grantsMu.Unlock()

	if len(p.grants) >= maxPusherGrants {
		for k, g := range p.grants {
			if now.After(g.expires) {
				delete(p.grants, k)
			}
		}

		if len(p.grants) >= maxPusherGrants {
			return
		}
	}

	p.grants[grantKey{socketID: socketID, channel: channel}] = authGrant{
		value:   val,
		expires: now.Add(pusherGrantTTL),
	}
}

func (p *Pusher) takeGrant(socketID, channel string) func(any) any {
	key := grantKey{socketID: socketID, channel: channel}

	p.grantsMu.Lock()
	defer p.grantsMu.Unlock()

	g, ok := p.grants[key]
	if !ok {
		return nil
	}

	delete(p.grants, key)

	if time.Now().After(g.expires) {
		return nil
	}

	return g.value
}

type pusherIncoming struct {
	Event   string          `json:"event"`
	Channel string          `json:"channel,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type pusherSubscribeData struct {
	Channel     string `json:"channel"`
	Auth        string `json:"auth,omitempty"`
	ChannelData string `json:"channel_data,omitempty"`
}

type pusherErrorData struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type pusherEstablishedData struct {
	SocketID        string `json:"socket_id"`
	ActivityTimeout int64  `json:"activity_timeout"`
}

type pusherPresencePayload struct {
	Presence pusherPresenceInfo `json:"presence"`
}

type pusherPresenceInfo struct {
	IDs   []string       `json:"ids"`
	Hash  map[string]any `json:"hash"`
	Count int            `json:"count"`
}

type pusherMemberRemoved struct {
	UserID string `json:"user_id"`
}

type pusherSession struct {
	p        *Pusher
	conn     *Conn
	req      *http.Request
	socketID string
	ctx      context.Context //nolint:containedctx // session lifetime, scoped to serveConn
	cancel   context.CancelFunc

	writeMu sync.Mutex
	wg      sync.WaitGroup
	subs    map[string]*channelSub // owned by the read loop

	limiter        tokenBucket
	rateViolations int

	echoMu sync.Mutex
	echoes map[[sha256.Size]byte]*echoEntry
}

type echoEntry struct {
	count   int
	expires time.Time
}

func (p *Pusher) serveConn(conn *Conn, r *http.Request) error {
	ctx, cancel := context.WithCancel(conn.Context())
	s := &pusherSession{
		p:        p,
		conn:     conn,
		req:      r,
		socketID: newSocketID(),
		ctx:      ctx,
		cancel:   cancel,
		subs:     map[string]*channelSub{},
		limiter:  newTokenBucket(p.rateLimit, p.burst),
		echoes:   map[[sha256.Size]byte]*echoEntry{},
	}

	defer s.wg.Wait()
	defer s.closeAll()
	defer cancel()

	if proto := r.URL.Query().Get("protocol"); proto != "" && proto != "7" {
		s.sendError(pusherErrBadProtocol, "Unsupported protocol version.")
		_ = conn.Close(StatusCode(pusherErrBadProtocol), "unsupported protocol version")

		return nil
	}

	s.sendJSONString(PusherEventConnectionEstablished, "", pusherEstablishedData{
		SocketID:        s.socketID,
		ActivityTimeout: int64(p.activityTimeout / time.Second),
	})

	for {
		text, err := conn.ReadText(ctx)
		if errors.Is(err, ErrNotText) {
			_ = conn.Close(StatusPolicyViolation, "text frames only")
			return nil
		}

		if err != nil {
			return nil
		}

		if !s.limiter.allow(time.Now()) {
			s.rateViolations++
			s.sendError(pusherErrRateLimit, "Rate limit exceeded.")

			if s.rateViolations >= maxRateViolations {
				_ = conn.Close(StatusPolicyViolation, "rate limit exceeded")
				return nil
			}

			continue
		}

		s.rateViolations = 0
		s.handleMessage([]byte(text))
	}
}

func (s *pusherSession) handleMessage(raw []byte) {
	var msg pusherIncoming
	if json.Unmarshal(raw, &msg) != nil || msg.Event == "" {
		s.sendError(pusherErrGeneric, "Invalid message.")
		return
	}

	switch {
	case msg.Event == PusherEventPing:
		s.sendRawString(PusherEventPong, "", "{}")
	case msg.Event == PusherEventSubscribe:
		s.handleSubscribe(msg.Data)
	case msg.Event == PusherEventUnsubscribe:
		s.handleUnsubscribe(msg.Data)
	case strings.HasPrefix(msg.Event, pusherClientPrefix):
		s.handleClientEvent(msg)
	default:
		s.sendError(pusherErrGeneric, "Unknown event.")
	}
}

func (s *pusherSession) handleSubscribe(raw json.RawMessage) {
	var data pusherSubscribeData
	if !decodePusherData(raw, &data) {
		s.sendError(pusherErrGeneric, "Invalid subscribe payload.")
		return
	}

	channel := data.Channel
	if !validPusherChannel(channel) {
		s.sendError(pusherErrGeneric, "Invalid channel name.")
		return
	}

	if cs, ok := s.subs[channel]; ok {
		s.sendSubscriptionSucceeded(channel, cs.sub)
		return
	}

	if len(s.subs) >= s.p.srv.MaxChannels() {
		s.sendError(pusherErrGeneric, "Too many channels.")
		return
	}

	subCtx, ok := s.authorizeSubscribe(channel, data)
	if !ok {
		return
	}

	sub, err := s.p.srv.Subscribe(subCtx, channel)
	if err != nil {
		s.failSubscribe(err)
		return
	}

	var presenceData *pusherPresencePayload
	if strings.HasPrefix(channel, broadcast.PresencePrefix) {
		members, err := sub.Here(s.ctx, channel)
		if err != nil {
			sub.Close()
			s.sendError(pusherErrReconnect, http.StatusText(http.StatusServiceUnavailable))

			return
		}

		payload := buildPresencePayload(members)
		presenceData = &payload
	}

	cs := &channelSub{sub: sub}
	s.subs[channel] = cs

	if presenceData != nil {
		s.sendJSONString(PusherEventSubscriptionSucceeded, channel, presenceData)
	} else {
		s.sendRawString(PusherEventSubscriptionSucceeded, channel, "{}")
	}

	s.wg.Go(func() { s.forward(cs) })
}

func (s *pusherSession) authorizeSubscribe(channel string, data pusherSubscribeData) (context.Context, bool) {
	if !isProtectedChannel(channel) {
		return s.ctx, true
	}

	channelData := ""
	if strings.HasPrefix(channel, broadcast.PresencePrefix) {
		channelData = data.ChannelData
		if !validPresenceChannelData(channelData) {
			s.denySubscribe()
			return nil, false
		}
	}

	if !s.p.Verify(s.socketID, channel, channelData, data.Auth) {
		s.denySubscribe()
		return nil, false
	}

	if grant := s.p.takeGrant(s.socketID, channel); grant != nil {
		return grantContext{Context: s.ctx, lookup: grant}, true
	}

	return s.ctx, true
}

func (s *pusherSession) denySubscribe() {
	web.SecurityEvent(s.req, "broadcast.denied", "transport", "pusher", "status", http.StatusForbidden)
	s.sendError(pusherErrUnauthorized, "Connection is unauthorized.")
}

func (s *pusherSession) failSubscribe(err error) {
	status := errs.Status(err)
	code := pusherErrGeneric
	msg := http.StatusText(status)

	if he, ok := errors.AsType[*errs.HTTPError](err); ok {
		msg = he.Text()
	}

	switch {
	case status == http.StatusForbidden:
		code = pusherErrUnauthorized
		web.SecurityEvent(s.req, "broadcast.denied", "transport", "pusher", "status", status)
	case status >= http.StatusInternalServerError:
		code = pusherErrReconnect
	}

	s.sendError(code, msg)
}

func (s *pusherSession) sendSubscriptionSucceeded(channel string, sub *broadcast.Subscription) {
	if strings.HasPrefix(channel, broadcast.PresencePrefix) {
		members, err := sub.Here(s.ctx, channel)
		if err != nil {
			s.sendError(pusherErrReconnect, http.StatusText(http.StatusServiceUnavailable))
			return
		}

		s.sendJSONString(PusherEventSubscriptionSucceeded, channel, buildPresencePayload(members))

		return
	}

	s.sendRawString(PusherEventSubscriptionSucceeded, channel, "{}")
}

func (s *pusherSession) handleUnsubscribe(raw json.RawMessage) {
	var data pusherSubscribeData
	if !decodePusherData(raw, &data) {
		s.sendError(pusherErrGeneric, "Invalid unsubscribe payload.")
		return
	}

	if cs, ok := s.subs[data.Channel]; ok {
		cs.stopped.Store(true)
		cs.sub.Close()
		delete(s.subs, data.Channel)
	}
}

func (s *pusherSession) handleClientEvent(msg pusherIncoming) {
	if !s.p.clientEvents {
		s.sendError(pusherErrUnauthorized, "Client events are not enabled.")
		return
	}

	if !broadcast.ValidName(msg.Event) {
		s.sendError(pusherErrGeneric, "Invalid event name.")
		return
	}

	if !isProtectedChannel(msg.Channel) {
		s.sendError(pusherErrUnauthorized, "Client events require a private or presence channel.")
		return
	}

	if _, ok := s.subs[msg.Channel]; !ok {
		s.sendError(pusherErrUnauthorized, "Not subscribed to channel.")
		return
	}

	payload := normalizeClientPayload(msg.Data)
	key := s.recordOwnEcho(msg.Channel, msg.Event, payload)

	if err := s.p.srv.Publish(s.ctx, msg.Channel, msg.Event, json.RawMessage(payload)); err != nil {
		s.undoOwnEcho(key)
		s.sendError(pusherErrGeneric, "Could not publish client event.")
	}
}

func (s *pusherSession) forward(cs *channelSub) {
	for m := range cs.sub.Messages() {
		switch m.Event {
		case broadcast.EventJoining:
			s.forwardMemberAdded(m)
		case broadcast.EventLeaving:
			s.forwardMemberRemoved(m)
		default:
			if strings.HasPrefix(m.Event, pusherClientPrefix) && s.consumeOwnEcho(m.Channel, m.Event, m.Data) {
				continue
			}

			data := string(m.Data)
			if data == "" {
				data = "{}"
			}

			s.sendRawString(m.Event, m.Channel, data)
		}
	}

	if !cs.stopped.Load() {
		_ = s.conn.Close(StatusGoingAway, "subscription ended, reconnect")
	}
}

func (s *pusherSession) forwardMemberAdded(m broadcast.Message) {
	var member broadcast.Member
	if json.Unmarshal(m.Data, &member) != nil {
		return
	}

	s.sendJSONString(PusherEventMemberAdded, m.Channel, pusherChannelData{
		UserID:   member.ID,
		UserInfo: memberInfoOrEmpty(member.Info),
	})
}

func (s *pusherSession) forwardMemberRemoved(m broadcast.Message) {
	var member broadcast.Member
	if json.Unmarshal(m.Data, &member) != nil {
		return
	}

	s.sendJSONString(PusherEventMemberRemoved, m.Channel, pusherMemberRemoved{UserID: member.ID})
}

func (s *pusherSession) sendFrame(f PusherFrame) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if s.conn.WriteJSON(s.ctx, f) != nil {
		s.cancel()
	}
}

func (s *pusherSession) sendError(code int, message string) {
	b, err := json.Marshal(pusherErrorData{Code: code, Message: message})
	if err != nil {
		return
	}

	s.sendFrame(PusherFrame{Event: PusherEventError, Data: b})
}

func (s *pusherSession) sendRawString(event, channel, data string) {
	b, err := json.Marshal(data)
	if err != nil {
		return
	}

	s.sendFrame(PusherFrame{Event: event, Channel: channel, Data: b})
}

func (s *pusherSession) sendJSONString(event, channel string, v any) {
	inner, err := json.Marshal(v)
	if err != nil {
		return
	}

	s.sendRawString(event, channel, string(inner))
}

func (s *pusherSession) closeAll() {
	for _, cs := range s.subs {
		cs.stopped.Store(true)
		cs.sub.Close()
	}
}

func (s *pusherSession) recordOwnEcho(channel, event string, data []byte) [sha256.Size]byte {
	key := echoKey(channel, event, data)
	now := time.Now()

	s.echoMu.Lock()
	defer s.echoMu.Unlock()

	if len(s.echoes) >= maxPusherEchoes {
		for k, e := range s.echoes {
			if now.After(e.expires) {
				delete(s.echoes, k)
			}
		}
	}

	if e, ok := s.echoes[key]; ok {
		e.count++
		e.expires = now.Add(pusherEchoTTL)
	} else {
		s.echoes[key] = &echoEntry{count: 1, expires: now.Add(pusherEchoTTL)}
	}

	return key
}

func (s *pusherSession) undoOwnEcho(key [sha256.Size]byte) {
	s.echoMu.Lock()
	defer s.echoMu.Unlock()

	if e, ok := s.echoes[key]; ok {
		e.count--
		if e.count <= 0 {
			delete(s.echoes, key)
		}
	}
}

func (s *pusherSession) consumeOwnEcho(channel, event string, data []byte) bool {
	key := echoKey(channel, event, data)

	s.echoMu.Lock()
	defer s.echoMu.Unlock()

	e, ok := s.echoes[key]
	if !ok {
		return false
	}

	if time.Now().After(e.expires) {
		delete(s.echoes, key)
		return false
	}

	e.count--
	if e.count <= 0 {
		delete(s.echoes, key)
	}

	return true
}

func echoKey(channel, event string, data []byte) [sha256.Size]byte {
	h := sha256.New()
	_, _ = io.WriteString(h, channel)
	_, _ = h.Write([]byte{0})
	_, _ = io.WriteString(h, event)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(data)

	var out [sha256.Size]byte
	h.Sum(out[:0])

	return out
}

// grantContext merges request values captured during POST /broadcasting/auth
// with the live WebSocket session context.
type grantContext struct {
	context.Context

	lookup func(any) any
}

func (g grantContext) Value(key any) any {
	if v := g.lookup(key); v != nil {
		return v
	}

	return g.Context.Value(key)
}

type tokenBucket struct {
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func newTokenBucket(rate, burst int) tokenBucket {
	return tokenBucket{
		rate:   float64(rate),
		burst:  float64(burst),
		tokens: float64(burst),
		last:   time.Now(),
	}
}

func (tb *tokenBucket) allow(now time.Time) bool {
	if dt := now.Sub(tb.last).Seconds(); dt > 0 {
		tb.tokens = min(tb.burst, tb.tokens+dt*tb.rate)
		tb.last = now
	}

	if tb.tokens < 1 {
		return false
	}

	tb.tokens--

	return true
}

func buildPresencePayload(members []broadcast.Member) pusherPresencePayload {
	ids := make([]string, 0, len(members))
	hash := make(map[string]any, len(members))

	for _, m := range members {
		ids = append(ids, m.ID)
		hash[m.ID] = memberInfoOrEmpty(m.Info)
	}

	return pusherPresencePayload{
		Presence: pusherPresenceInfo{
			IDs:   ids,
			Hash:  hash,
			Count: len(ids),
		},
	}
}

func memberInfoOrEmpty(info any) any {
	if info == nil {
		return map[string]any{}
	}

	return info
}

func decodePusherData(raw json.RawMessage, dst any) bool {
	if len(raw) == 0 {
		return false
	}

	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return false
		}

		raw = []byte(s)
	}

	return json.Unmarshal(raw, dst) == nil
}

func normalizeClientPayload(raw json.RawMessage) []byte {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return []byte("{}")
	}

	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal([]byte(trimmed), &s) == nil && json.Valid([]byte(s)) {
			return compactJSON([]byte(s))
		}
	}

	return compactJSON([]byte(trimmed))
}

func compactJSON(b []byte) []byte {
	var buf bytes.Buffer
	if json.Compact(&buf, b) != nil {
		return []byte("{}")
	}

	return buf.Bytes()
}

func validPresenceChannelData(raw string) bool {
	if raw == "" {
		return false
	}

	var d struct {
		UserID string `json:"user_id"`
	}

	return json.Unmarshal([]byte(raw), &d) == nil && d.UserID != ""
}

func newSocketID() string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])

	a := binary.BigEndian.Uint32(buf[:4])
	b := binary.BigEndian.Uint32(buf[4:])

	return strconv.FormatUint(uint64(a), 10) + "." + strconv.FormatUint(uint64(b), 10)
}

func validSocketID(id string) bool {
	left, right, ok := strings.Cut(id, ".")
	if !ok || strings.Contains(right, ".") {
		return false
	}

	return isDigits(left, pusherMaxSocketPart) && isDigits(right, pusherMaxSocketPart)
}

func isDigits(s string, maxLen int) bool {
	if s == "" || len(s) > maxLen {
		return false
	}

	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}

	return true
}

func validPusherKey(key string) bool {
	if key == "" || len(key) > broadcast.MaxNameLength {
		return false
	}

	for i := range len(key) {
		c := key[i]
		if c <= 0x20 || c >= 0x7f || c == ':' {
			return false
		}
	}

	return true
}

func validPusherChannel(channel string) bool {
	return broadcast.ValidName(channel) && !strings.Contains(channel, ":")
}

func isProtectedChannel(channel string) bool {
	return strings.HasPrefix(channel, broadcast.PrivatePrefix) ||
		strings.HasPrefix(channel, broadcast.PresencePrefix)
}
