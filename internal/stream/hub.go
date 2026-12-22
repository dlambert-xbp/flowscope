// Package stream is the api's live push channel: WS /api/stream.
//
// A client subscribes to named streams (summary, flows, ...), each the
// push form of one polled REST endpoint. The hub runs the endpoint's
// own handler on a server-side tick and sends the answer to every
// subscriber, so a pushed payload is the body the REST endpoint would
// have returned and there is no second copy of any query.
//
// One query per topic, not per client. A topic is a (stream, query
// string) pair. It has one goroutine that queries on the stream's
// interval while it has subscribers and keeps the latest answer; a
// client that subscribes later gets that answer at once. Fifty clients
// on the Overview cost what one does.
//
// # Protocol (JSON text frames)
//
// Client to server:
//
//	{"type":"auth","token":"..."}                 first frame, always; token may be ""
//	{"type":"subscribe","id":"a","stream":"summary","query":"window=1h"}
//	{"type":"unsubscribe","id":"a"}
//
// Server to client:
//
//	{"type":"ready","heartbeat_ms":15000}         the credential was accepted
//	{"type":"<stream>","id":"a","ts":"...","status":200,"data":{...}}
//	{"type":"rejected","id":"a","error":"..."}    a subscribe the server refused
//	{"type":"hb"}                                 every heartbeat_ms
//
// A data frame's type is the stream's name; status and data are the
// HTTP status and JSON body the stream's REST endpoint answered on that
// tick (an error is {"error":"..."} with its status, as over REST).
//
// # Authentication
//
// A browser cannot set X-Auth-Token on a WebSocket handshake, and a
// token must not go in a URL. So the handshake is upgraded without a
// credential check (the Origin is checked), and the first frame carries
// the token. The hub then runs the api's own read-tier middleware
// (Config.Gate) over the handshake request with that token as
// X-Auth-Token: the session cookie, the shared token, API tokens,
// scopes and FLOWSCOPE_AUTH_MODE=open all behave as they do for a REST
// read, because it is the same code. A refusal closes the socket with
// 4401 (the REST 401; reason "session expired" for an expired OIDC
// session) or 4403. The check is repeated every Config.ReauthInterval,
// so a revoked token or an expired session ends the connection within
// that time, not at once as over REST.
//
// # Limits
//
// Every client has a bounded send buffer; one that is full when a frame
// is due is disconnected and counted (a slow client never delays the
// others). Inbound frames are size-limited, a silent peer is detected
// by ping/pong, and the numbers of clients, unauthenticated
// connections, subscriptions per client and topics are capped.
package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

// Close codes the hub uses beyond the standard ones. 4401 and 4403 are
// the WebSocket form of the REST gate's 401 and 403.
const (
	CloseUnauthorized = 4401
	CloseForbidden    = 4403
	// ReasonSessionExpired is the close reason sent with
	// CloseUnauthorized when the gate named an expired OIDC session
	// (401 + WWW-Authenticate: oidc over REST).
	ReasonSessionExpired = "session expired"
)

// Source is one stream: the handler of the REST endpoint it mirrors,
// and how often to ask it.
type Source struct {
	// Path is the endpoint's path ("/api/summary"). The handler sees
	// a GET for Path?query.
	Path string
	// Handler is the endpoint's handler, without the auth middleware:
	// subscribers were authenticated when they connected.
	Handler http.Handler
	// Interval is the time between two queries of one topic.
	Interval time.Duration
}

// Config is what a Hub is built from. Sources and Gate are required;
// every other field has a default when zero.
type Config struct {
	// Sources maps a stream name to its source. A name is a data
	// frame's "type", so it must not be ready, rejected or hb.
	Sources map[string]Source
	// Gate is the read-tier auth middleware (authz.Config.RequireRead).
	Gate func(http.Handler) http.Handler

	// AuthTimeout is how long a new connection has to send its auth
	// frame. Default 10 s.
	AuthTimeout time.Duration
	// PingInterval is the time between pings (and heartbeat frames).
	// A peer that answers none for two intervals plus WriteTimeout is
	// dropped. Default 15 s.
	PingInterval time.Duration
	// WriteTimeout bounds one frame write. Default 10 s.
	WriteTimeout time.Duration
	// ReauthInterval is how often an established connection's
	// credential is checked again. Default 60 s.
	ReauthInterval time.Duration
	// QueryTimeout bounds one source query. Default 30 s.
	QueryTimeout time.Duration
	// SendBuffer is the per-client queue of frames waiting to be
	// written. Default 64.
	SendBuffer int
	// ReadLimit is the largest inbound frame, in bytes. Default 16 KiB.
	ReadLimit int64
	// MaxSubscriptions caps one client's subscriptions. Default 32.
	MaxSubscriptions int
	// MaxTopics caps the topics of the whole hub. Default 256.
	MaxTopics int
	// MaxClients caps connections, authenticated or not. Default 1024.
	MaxClients int
	// MaxPending caps connections that have not authenticated yet.
	// Default 128.
	MaxPending int

	// beforeWrite, when set, is called by a connection's write loop
	// before each queued frame is written, with the connection's
	// handshake request and a channel closed when the connection is
	// torn down. Tests use it to hold one client's writer, which is
	// what a client that does not read looks like to the hub.
	beforeWrite func(handshake *http.Request, done <-chan struct{})
}

func (c Config) withDefaults() Config {
	if c.AuthTimeout <= 0 {
		c.AuthTimeout = 10 * time.Second
	}
	if c.PingInterval <= 0 {
		c.PingInterval = 15 * time.Second
	}
	if c.WriteTimeout <= 0 {
		c.WriteTimeout = 10 * time.Second
	}
	if c.ReauthInterval <= 0 {
		c.ReauthInterval = 60 * time.Second
	}
	if c.QueryTimeout <= 0 {
		c.QueryTimeout = 30 * time.Second
	}
	if c.SendBuffer <= 0 {
		c.SendBuffer = 64
	}
	if c.ReadLimit <= 0 {
		c.ReadLimit = 16 << 10
	}
	if c.MaxSubscriptions <= 0 {
		c.MaxSubscriptions = 32
	}
	if c.MaxTopics <= 0 {
		c.MaxTopics = 256
	}
	if c.MaxClients <= 0 {
		c.MaxClients = 1024
	}
	if c.MaxPending <= 0 {
		c.MaxPending = 128
	}
	return c
}

// maxQueryLen bounds a subscription's query string.
const maxQueryLen = 2048

// nameRE is what a stream name and a subscription id may be. Both are
// written into frames without escaping, so the set is closed.
var nameRE = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)

var reservedNames = map[string]bool{"ready": true, "rejected": true, "hb": true, "auth": true, "subscribe": true, "unsubscribe": true}

var rejectReasons = []string{
	"origin", "capacity", "handshake", "auth_timeout", "bad_auth",
	"unauthorized", "forbidden", "auth_error", "session_ended",
}

var subscribeRejectReasons = []string{
	"bad_message", "unknown_stream", "bad_query", "too_many_subscriptions", "too_many_topics",
}

// Hub serves /api/stream. Build it with New, mount it as an
// http.Handler, and Close it when the api shuts down.
type Hub struct {
	cfg      Config
	upgrader websocket.Upgrader
	hb       []byte
	ready    []byte

	// ctx is cancelled by Close; every topic's context derives from it.
	ctx    context.Context
	cancel context.CancelFunc
	// wg counts the topic goroutines.
	wg sync.WaitGroup
	// serving counts the ServeHTTP calls in flight, for tests that need
	// to know a connection's bookkeeping has finished.
	serving sync.WaitGroup

	// mu guards everything below, and every topic's and client's
	// fields marked as such.
	mu      sync.Mutex
	closed  bool
	pending int // upgraded or upgrading, not yet authenticated
	clients map[*client]struct{}
	topics  map[string]*topic
}

// topic is one (stream, query) pair with at least one subscriber.
type topic struct {
	key    string
	stream string
	query  string // canonical: url.Values.Encode()
	src    Source
	ctx    context.Context
	cancel context.CancelFunc

	// Guarded by Hub.mu.
	subs   map[subscription]struct{}
	latest []byte // the newest frame, less its type and id; nil before the first answer
}

type subscription struct {
	c  *client
	id string
}

// client is one authenticated connection.
type client struct {
	hub  *Hub
	conn *websocket.Conn
	// req is the handshake request: the cookies and headers the
	// credential is re-checked with. Read-only once the client exists.
	req *http.Request
	// send is the bounded queue the write loop drains. Never closed.
	send chan []byte
	// done is closed, once, when the connection is being torn down.
	done chan struct{}
	once sync.Once

	// Guarded by Hub.mu. nil once the client has been removed.
	subs map[string]*topic
}

// New builds a Hub. It panics on a Config a program could not have
// meant: no Gate, or a stream whose name cannot be a frame type.
func New(cfg Config) *Hub {
	cfg = cfg.withDefaults()
	if cfg.Gate == nil {
		panic("stream: Config.Gate is required")
	}
	for name, src := range cfg.Sources {
		if !nameRE.MatchString(name) || reservedNames[name] {
			panic(fmt.Sprintf("stream: %q cannot be a stream name", name))
		}
		if src.Handler == nil || src.Interval <= 0 || src.Path == "" {
			panic(fmt.Sprintf("stream: source %q needs a path, a handler and an interval", name))
		}
		obs.StreamSourceErrors.WithLabelValues(name).Add(0)
	}
	for _, r := range rejectReasons {
		obs.StreamRejected.WithLabelValues(r).Add(0)
	}
	for _, r := range subscribeRejectReasons {
		obs.StreamSubscribeRejected.WithLabelValues(r).Add(0)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Hub{
		cfg: cfg,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 4096,
			// ServeHTTP checks the Origin itself, before this runs, so
			// the refusal is counted.
			CheckOrigin: func(*http.Request) bool { return true },
		},
		hb:      []byte(`{"type":"hb"}`),
		ready:   []byte(`{"type":"ready","heartbeat_ms":` + strconv.FormatInt(cfg.PingInterval.Milliseconds(), 10) + `}`),
		ctx:     ctx,
		cancel:  cancel,
		clients: map[*client]struct{}{},
		topics:  map[string]*topic{},
	}
}

// Close stops every topic and disconnects every client (close code
// 1001, going away). New connections are refused from then on. It
// returns once every client has been sent its close frame (a second at
// most); it does not wait for the connections' goroutines to finish.
func (h *Hub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	clients := make([]*client, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()
	h.cancel()
	// In parallel: a client that is not reading holds its close frame
	// for up to a second.
	var wg sync.WaitGroup
	for _, c := range clients {
		wg.Add(1)
		go func(c *client) {
			defer wg.Done()
			c.shutdown(websocket.CloseGoingAway, "server shutting down")
		}(c)
	}
	wg.Wait()
}

// SameOrigin reports whether a handshake may be upgraded. A browser
// always sends Origin on a WebSocket handshake and attaches the
// session cookie whatever page opened the socket, so a page on another
// site could otherwise read the stream as the signed-in operator. The
// Origin's host must be the Host the request was sent to. A request
// with no Origin is not from a browser and carries no ambient
// credential; it is let through to the auth frame.
//
// Behind a reverse proxy this needs the proxy to pass the client's
// Host header on (web/nginx.conf and the Helm chart's web ConfigMap
// do, for this location).
func SameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func reject(reason string) { obs.StreamRejected.WithLabelValues(reason).Inc() }

// ServeHTTP upgrades the request and serves the connection until it
// ends. It returns when the connection is closed.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.serving.Add(1)
	defer h.serving.Done()
	if !SameOrigin(r) {
		reject("origin")
		slog.Warn("stream: handshake from another origin refused; if this is the web UI, the proxy in front of the api is not passing the Host header",
			"origin", r.Header.Get("Origin"), "host", r.Host)
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	if !h.admit() {
		reject("capacity")
		http.Error(w, "stream at capacity", http.StatusServiceUnavailable)
		return
	}
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		// Upgrade has already answered (400: not a WebSocket handshake).
		h.unadmit()
		reject("handshake")
		return
	}
	c := &client{
		hub:  h,
		conn: conn,
		req:  r,
		send: make(chan []byte, h.cfg.SendBuffer),
		done: make(chan struct{}),
		subs: map[string]*topic{},
	}
	conn.SetReadLimit(h.cfg.ReadLimit)

	token, ok := h.authenticate(c)
	if !ok {
		h.unadmit()
		return
	}
	if !h.register(c) {
		c.shutdown(websocket.CloseGoingAway, "server shutting down")
		return
	}
	obs.StreamClients.Inc()
	defer func() {
		h.remove(c)
		c.shutdown(0, "")
		obs.StreamClients.Dec()
	}()

	c.trySend(h.ready)
	go c.writeLoop()
	go c.reauthLoop(token)
	c.readLoop()
}

// admit reserves a place for a connection that has not authenticated.
func (h *Hub) admit() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.pending >= h.cfg.MaxPending || len(h.clients)+h.pending >= h.cfg.MaxClients {
		return false
	}
	h.pending++
	return true
}

func (h *Hub) unadmit() {
	h.mu.Lock()
	h.pending--
	h.mu.Unlock()
}

// register turns a pending connection into a client. false: the hub
// was closed in the meantime.
func (h *Hub) register(c *client) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pending--
	if h.closed {
		return false
	}
	h.clients[c] = struct{}{}
	return true
}

// remove forgets a client and its subscriptions, and stops the topics
// it was the last subscriber of.
func (h *Hub) remove(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, t := range c.subs {
		h.unsubscribeLocked(c, id, t)
	}
	c.subs = nil
	delete(h.clients, c)
}

// inbound is any frame a client sends.
type inbound struct {
	Type   string `json:"type"`
	Token  string `json:"token"`
	ID     string `json:"id"`
	Stream string `json:"stream"`
	Query  string `json:"query"`
}

// authenticate reads the auth frame and asks the gate. On a refusal it
// counts the reason, closes the connection with the matching code and
// returns false.
func (h *Hub) authenticate(c *client) (token string, ok bool) {
	_ = c.conn.SetReadDeadline(time.Now().Add(h.cfg.AuthTimeout))
	_, raw, err := c.conn.ReadMessage()
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			reject("auth_timeout")
			c.shutdown(websocket.ClosePolicyViolation, "no auth frame")
		} else {
			// The peer went away, or sent a frame over the read limit.
			reject("bad_auth")
			c.shutdown(0, "")
		}
		return "", false
	}
	var m inbound
	if err := json.Unmarshal(raw, &m); err != nil || m.Type != "auth" {
		reject("bad_auth")
		c.shutdown(websocket.ClosePolicyViolation, "first frame must be auth")
		return "", false
	}
	status, expired := h.authorize(c.req, m.Token)
	if code, reason, metric := refusal(status, expired); code != 0 {
		reject(metric)
		c.shutdown(code, reason)
		return "", false
	}
	return m.Token, true
}

// refusal maps the gate's status to a close code, a close reason and a
// StreamRejected reason. code 0: the gate let the request through.
func refusal(status int, expired bool) (code int, reason, metric string) {
	switch status {
	case http.StatusOK:
		return 0, "", ""
	case http.StatusUnauthorized:
		if expired {
			return CloseUnauthorized, ReasonSessionExpired, "unauthorized"
		}
		return CloseUnauthorized, "unauthorized", "unauthorized"
	case http.StatusForbidden:
		return CloseForbidden, "forbidden", "forbidden"
	}
	return websocket.CloseInternalServerErr, "auth error", "auth_error"
}

// authorize runs the read gate over the handshake request, with token
// (when not empty) as its X-Auth-Token, and returns the status the
// gate would have answered a REST read with: 200 when it let the
// request through. expired: the gate named an expired OIDC session.
func (h *Hub) authorize(handshake *http.Request, token string) (status int, expired bool) {
	ctx, cancel := context.WithTimeout(h.ctx, h.cfg.QueryTimeout)
	defer cancel()
	req := handshake.Clone(ctx)
	if token != "" {
		req.Header.Set("X-Auth-Token", token)
	}
	passed := false
	rec := &memWriter{}
	h.cfg.Gate(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		passed = true
	})).ServeHTTP(rec, req)
	if passed {
		return http.StatusOK, false
	}
	status = rec.status
	if status == 0 || status == http.StatusOK {
		// The gate neither passed the request on nor refused it.
		status = http.StatusInternalServerError
	}
	expired = status == http.StatusUnauthorized &&
		strings.Contains(strings.ToLower(rec.Header().Get("WWW-Authenticate")), "oidc")
	return status, expired
}

// shutdown tears the connection down, once: it stops the client's
// loops, sends a close frame (when code is not 0) and closes the
// socket. It reports whether this call was the one that did it.
func (c *client) shutdown(code int, reason string) bool {
	first := false
	c.once.Do(func() {
		first = true
		close(c.done)
		if code != 0 {
			_ = c.conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
		}
		_ = c.conn.Close()
	})
	return first
}

// trySend queues a frame without blocking. false: the queue is full,
// and the caller must drop the client (Hub.dropSlow) once it holds no
// lock. A client already shutting down swallows the frame.
func (c *client) trySend(frame []byte) bool {
	select {
	case <-c.done:
		return true
	default:
	}
	select {
	case c.send <- frame:
		return true
	default:
		return false
	}
}

// dropSlow disconnects a client whose send queue was full. No close
// frame: the peer is not reading, and waiting to write one would hold
// up the topic that found it slow. The client sees the connection
// drop and reconnects.
func (h *Hub) dropSlow(c *client) {
	if c.shutdown(0, "") {
		obs.StreamSlowClientsDropped.Inc()
		slog.Warn("stream: client dropped, not reading fast enough", "remote", c.req.RemoteAddr)
	}
}

// writeLoop is the connection's only writer of data frames. It also
// pings the peer and sends the heartbeat frame a browser can see (it
// cannot see pings).
func (c *client) writeLoop() {
	h := c.hub
	ping := time.NewTicker(h.cfg.PingInterval)
	defer ping.Stop()
	write := func(kind int, p []byte) bool {
		_ = c.conn.SetWriteDeadline(time.Now().Add(h.cfg.WriteTimeout))
		if err := c.conn.WriteMessage(kind, p); err != nil {
			c.shutdown(0, "")
			return false
		}
		return true
	}
	for {
		select {
		case <-c.done:
			return
		case frame := <-c.send:
			if h.cfg.beforeWrite != nil {
				h.cfg.beforeWrite(c.req, c.done)
			}
			if !write(websocket.TextMessage, frame) {
				return
			}
			obs.StreamMessagesSent.Inc()
		case <-ping.C:
			if err := c.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(h.cfg.WriteTimeout)); err != nil {
				c.shutdown(0, "")
				return
			}
			if !write(websocket.TextMessage, h.hb) {
				return
			}
			obs.StreamMessagesSent.Inc()
		}
	}
}

// reauthLoop asks the gate again on every ReauthInterval and ends the
// connection when it no longer lets the credential through. A gate
// that cannot decide (its store is down) ends it too, as a REST read
// would fail: the client reconnects and is asked again.
func (c *client) reauthLoop(token string) {
	h := c.hub
	t := time.NewTicker(h.cfg.ReauthInterval)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
		}
		status, expired := h.authorize(c.req, token)
		code, reason, metric := refusal(status, expired)
		if code == 0 {
			continue
		}
		if metric != "auth_error" {
			metric = "session_ended"
		}
		if c.shutdown(code, reason) {
			reject(metric)
		}
		return
	}
}

// readLoop handles the client's frames until the connection ends.
func (c *client) readLoop() {
	h := c.hub
	// Two missed pings, plus the time a ping may take to be written.
	wait := 2*h.cfg.PingInterval + h.cfg.WriteTimeout
	_ = c.conn.SetReadDeadline(time.Now().Add(wait))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(wait))
	})
	for {
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(wait))
		var m inbound
		if err := json.Unmarshal(raw, &m); err != nil {
			h.refuse(c, "", "bad_message", "not a JSON object")
			continue
		}
		switch m.Type {
		case "subscribe":
			h.subscribe(c, m)
		case "unsubscribe":
			h.mu.Lock()
			if t := c.subs[m.ID]; t != nil {
				h.unsubscribeLocked(c, m.ID, t)
			}
			h.mu.Unlock()
		default:
			h.refuse(c, m.ID, "bad_message", "unknown frame type")
		}
	}
}

// refuse counts a client frame the hub will not act on and tells the
// client, which then keeps polling for that data.
func (h *Hub) refuse(c *client, id, metric, msg string) {
	obs.StreamSubscribeRejected.WithLabelValues(metric).Inc()
	if !nameRE.MatchString(id) {
		id = ""
	}
	frame, _ := json.Marshal(map[string]string{"type": "rejected", "id": id, "error": msg})
	if !c.trySend(frame) {
		h.dropSlow(c)
	}
}

// subscribe adds one subscription. An id the client already uses is
// moved to the new stream and query.
func (h *Hub) subscribe(c *client, m inbound) {
	if !nameRE.MatchString(m.ID) {
		h.refuse(c, "", "bad_message", "id must be 1-64 of A-Z a-z 0-9 _ . : -")
		return
	}
	src, ok := h.cfg.Sources[m.Stream]
	if !ok {
		h.refuse(c, m.ID, "unknown_stream", "unknown stream")
		return
	}
	if len(m.Query) > maxQueryLen {
		h.refuse(c, m.ID, "bad_query", "query too long")
		return
	}
	vals, err := url.ParseQuery(m.Query)
	if err != nil {
		h.refuse(c, m.ID, "bad_query", "query does not parse")
		return
	}
	// Encode sorts by key, so two spellings of one query share a topic.
	query := vals.Encode()
	key := m.Stream + "?" + query

	refused, msg, slow := "", "", false
	h.mu.Lock()
	switch {
	case h.closed || c.subs == nil:
		// Shutting down, or the client is gone: nothing to do.
	default:
		if old := c.subs[m.ID]; old != nil {
			if old.key == key {
				break // already subscribed
			}
			h.unsubscribeLocked(c, m.ID, old)
		}
		if len(c.subs) >= h.cfg.MaxSubscriptions {
			refused, msg = "too_many_subscriptions", "too many subscriptions"
			break
		}
		t := h.topics[key]
		if t == nil {
			if len(h.topics) >= h.cfg.MaxTopics {
				refused, msg = "too_many_topics", "server has too many live topics"
				break
			}
			ctx, cancel := context.WithCancel(h.ctx)
			t = &topic{
				key: key, stream: m.Stream, query: query, src: src,
				ctx: ctx, cancel: cancel,
				subs: map[subscription]struct{}{},
			}
			h.topics[key] = t
			obs.StreamTopics.Inc()
			h.wg.Add(1)
			go h.runTopic(t)
		}
		t.subs[subscription{c, m.ID}] = struct{}{}
		c.subs[m.ID] = t
		if t.latest != nil {
			slow = !c.trySend(dataFrame(t.stream, m.ID, t.latest))
		}
	}
	h.mu.Unlock()
	if refused != "" {
		h.refuse(c, m.ID, refused, msg)
	}
	if slow {
		h.dropSlow(c)
	}
}

// unsubscribeLocked removes one subscription and stops its topic when
// that was the last one. Hub.mu must be held.
func (h *Hub) unsubscribeLocked(c *client, id string, t *topic) {
	delete(t.subs, subscription{c, id})
	delete(c.subs, id)
	if len(t.subs) == 0 && h.topics[t.key] == t {
		delete(h.topics, t.key)
		obs.StreamTopics.Dec()
		t.cancel()
	}
}

// runTopic queries a topic's source now and then on every interval,
// until the topic is stopped. One query at a time: a query slower than
// the interval delays the next one, it does not stack.
func (h *Hub) runTopic(t *topic) {
	defer h.wg.Done()
	tick := time.NewTicker(t.src.Interval)
	defer tick.Stop()
	for {
		status, body := h.query(t)
		if t.ctx.Err() != nil {
			return
		}
		if status != http.StatusOK {
			obs.StreamSourceErrors.WithLabelValues(t.stream).Inc()
		}
		h.publish(t, frameTail(time.Now(), status, body))
		select {
		case <-t.ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// query asks the topic's REST handler, in process, and returns the
// status and body it answered. A handler that panics is a 500: there
// is no Recoverer middleware on this path.
func (h *Hub) query(t *topic) (status int, body []byte) {
	ctx, cancel := context.WithTimeout(t.ctx, h.cfg.QueryTimeout)
	defer cancel()
	target := t.src.Path
	if t.query != "" {
		target += "?" + t.query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return http.StatusInternalServerError, []byte(`{"error":"internal error"}`)
	}
	rec := &memWriter{}
	defer func() {
		if p := recover(); p != nil {
			slog.Error("stream: source handler panicked", "stream", t.stream, "panic", p)
			status, body = http.StatusInternalServerError, []byte(`{"error":"internal error"}`)
		}
	}()
	t.src.Handler.ServeHTTP(rec, req)
	status = rec.status
	if status == 0 {
		status = http.StatusOK
	}
	return status, rec.body.Bytes()
}

// publish stores a topic's newest answer and queues it for every
// subscriber. Clients whose queue is full are dropped.
func (h *Hub) publish(t *topic, tail []byte) {
	var slow []*client
	h.mu.Lock()
	if h.topics[t.key] != t {
		h.mu.Unlock()
		return // stopped while the query ran
	}
	t.latest = tail
	for s := range t.subs {
		if !s.c.trySend(dataFrame(t.stream, s.id, tail)) {
			slow = append(slow, s.c)
		}
	}
	h.mu.Unlock()
	for _, c := range slow {
		h.dropSlow(c)
	}
}

// frameTail is a data frame from its ts on: everything that is the
// same for every subscriber of the topic. body is the handler's
// response; it is embedded as JSON, compacted, or as a JSON string
// when it is not JSON (a proxied error page).
func frameTail(ts time.Time, status int, body []byte) []byte {
	var b bytes.Buffer
	b.Grow(len(body) + 96)
	b.WriteString(`,"ts":"`)
	b.WriteString(ts.UTC().Format(time.RFC3339Nano))
	b.WriteString(`","status":`)
	b.WriteString(strconv.Itoa(status))
	b.WriteString(`,"data":`)
	mark := b.Len()
	switch {
	case len(bytes.TrimSpace(body)) == 0:
		b.WriteString("null")
	case json.Compact(&b, body) != nil:
		b.Truncate(mark)
		s, _ := json.Marshal(string(body))
		b.Write(s)
	}
	b.WriteByte('}')
	return b.Bytes()
}

// dataFrame is one subscriber's frame: the stream's name as the type,
// the subscriber's id, then the shared tail. Both names match nameRE,
// so neither needs escaping.
func dataFrame(stream, id string, tail []byte) []byte {
	b := make([]byte, 0, len(stream)+len(id)+len(tail)+20)
	b = append(b, `{"type":"`...)
	b = append(b, stream...)
	b = append(b, `","id":"`...)
	b = append(b, id...)
	b = append(b, '"')
	b = append(b, tail...)
	return b
}

// memWriter is the http.ResponseWriter a handler writes to when the
// hub calls it in process.
type memWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (m *memWriter) Header() http.Header {
	if m.header == nil {
		m.header = http.Header{}
	}
	return m.header
}

func (m *memWriter) WriteHeader(status int) {
	if m.status == 0 {
		m.status = status
	}
}

func (m *memWriter) Write(p []byte) (int, error) {
	if m.status == 0 {
		m.status = http.StatusOK
	}
	return m.body.Write(p)
}
