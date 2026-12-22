package stream

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/authz"
	"github.com/dlambert-xbp/flowscope/internal/obs"
)

// frame is any frame the hub sends.
type frame struct {
	Type   string          `json:"type"`
	ID     string          `json:"id"`
	TS     string          `json:"ts"`
	Status int             `json:"status"`
	Data   json.RawMessage `json:"data"`
	Error  string          `json:"error"`
}

// passGate lets every request through: the tests that are not about
// authentication.
func passGate(next http.Handler) http.Handler { return next }

// counter is a source whose n-th answer is {"n": n}. It writes down
// the query string of every request.
type counter struct {
	calls   atomic.Int64
	mu      sync.Mutex // guards queries
	queries map[string]int
}

func (c *counter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := c.calls.Add(1)
	c.mu.Lock()
	if c.queries == nil {
		c.queries = map[string]int{}
	}
	c.queries[r.URL.Path+"?"+r.URL.RawQuery]++
	c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	// Indented, as the api's writeJSON does: the hub compacts it.
	_, _ = fmt.Fprintf(w, "{\n  \"n\": %d\n}\n", n)
}

func (c *counter) seen() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for q := range c.queries {
		out = append(out, q)
	}
	return out
}

// start serves a hub over HTTP and returns it with the ws:// address.
func start(t *testing.T, cfg Config) (*Hub, string) {
	t.Helper()
	if cfg.Gate == nil {
		cfg.Gate = passGate
	}
	h := New(cfg)
	srv := httptest.NewServer(h)
	t.Cleanup(func() {
		h.Close()
		srv.Close()
		// Topics stopped and every connection's bookkeeping (gauges
		// included) done, so the next test starts from a quiet hub.
		h.wg.Wait()
		h.serving.Wait()
	})
	return h, "ws" + strings.TrimPrefix(srv.URL, "http")
}

func dial(t *testing.T, url string, header http.Header) *websocket.Conn {
	t.Helper()
	conn, resp, err := websocket.DefaultDialer.Dial(url, header)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial %s: %v (status %d)", url, err, status)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func send(t *testing.T, conn *websocket.Conn, v any) {
	t.Helper()
	if err := conn.WriteJSON(v); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// next reads frames until one of the given type arrives.
func next(t *testing.T, conn *websocket.Conn, typ string) frame {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("waiting for a %q frame: %v", typ, err)
		}
		var f frame
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatalf("frame is not JSON: %v: %s", err, raw)
		}
		if f.Type == typ {
			return f
		}
	}
}

// connect dials, authenticates with token and waits for ready.
func connect(t *testing.T, url, token string) *websocket.Conn {
	t.Helper()
	conn := dial(t, url, nil)
	send(t, conn, map[string]string{"type": "auth", "token": token})
	next(t, conn, "ready")
	return conn
}

func subscribe(t *testing.T, conn *websocket.Conn, id, stream, query string) {
	t.Helper()
	send(t, conn, map[string]string{"type": "subscribe", "id": id, "stream": stream, "query": query})
}

// wantClose reads until the connection ends and checks the close code.
// It returns the close reason.
func wantClose(t *testing.T, conn *websocket.Conn, code int) string {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		_, _, err := conn.ReadMessage()
		if err == nil {
			continue
		}
		var ce *websocket.CloseError
		if !errors.As(err, &ce) {
			t.Fatalf("connection ended with %v, want close code %d", err, code)
		}
		if ce.Code != code {
			t.Fatalf("close code = %d (%q), want %d", ce.Code, ce.Text, code)
		}
		return ce.Text
	}
}

// eventually polls cond for up to 20 s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *Hub) topicCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.topics)
}

func dataN(t *testing.T, f frame) int64 {
	t.Helper()
	var d struct {
		N int64 `json:"n"`
	}
	if err := json.Unmarshal(f.Data, &d); err != nil {
		t.Fatalf("data: %v: %s", err, f.Data)
	}
	return d.N
}

// Two clients on the same stream and query share one topic: the source
// is asked once per tick, and both get every answer.
func TestBroadcastOneQueryPerTopic(t *testing.T) {
	src := &counter{}
	h, url := start(t, Config{Sources: map[string]Source{
		"summary": {Path: "/api/summary", Handler: src, Interval: 20 * time.Millisecond},
	}})

	a := connect(t, url, "")
	subscribe(t, a, "a", "summary", "window=1h&x=1")
	first := next(t, a, "summary")
	if first.ID != "a" || first.Status != 200 || first.TS == "" {
		t.Fatalf("first frame = %+v, want id a, status 200 and a ts", first)
	}
	if string(first.Data) != `{"n":1}` {
		t.Fatalf("data = %s, want the handler's body, compacted: {\"n\":1}", first.Data)
	}

	// The same query spelled in another order.
	b := connect(t, url, "")
	subscribe(t, b, "b1", "summary", "x=1&window=1h")
	fb := next(t, b, "summary")
	if fb.ID != "b1" {
		t.Fatalf("b's frame has id %q, want b1", fb.ID)
	}
	if n := h.topicCount(); n != 1 {
		t.Fatalf("%d topics, want 1 shared by both clients", n)
	}

	// Every answer reaches each client, in order: had each client its
	// own query loop, the numbers a client sees would skip.
	for name, c := range map[string]struct {
		conn *websocket.Conn
		last int64
	}{"a": {a, dataN(t, first)}, "b": {b, dataN(t, fb)}} {
		last := c.last
		for i := 0; i < 5; i++ {
			n := dataN(t, next(t, c.conn, "summary"))
			if n != last+1 {
				t.Fatalf("client %s got answer %d after %d: an answer was skipped", name, n, last)
			}
			last = n
		}
	}
	if seen := src.seen(); len(seen) != 1 || seen[0] != "/api/summary?window=1h&x=1" {
		t.Fatalf("source was asked %v, want only /api/summary?window=1h&x=1", seen)
	}
}

// A late subscriber gets the topic's latest answer without waiting for
// the next tick.
func TestLateSubscriberGetsLatest(t *testing.T) {
	src := &counter{}
	_, url := start(t, Config{Sources: map[string]Source{
		"summary": {Path: "/api/summary", Handler: src, Interval: time.Hour},
	}})
	a := connect(t, url, "")
	subscribe(t, a, "a", "summary", "")
	next(t, a, "summary")

	b := connect(t, url, "")
	subscribe(t, b, "b", "summary", "")
	if n := dataN(t, next(t, b, "summary")); n != 1 {
		t.Fatalf("late subscriber got answer %d, want the cached answer 1", n)
	}
	if got := src.calls.Load(); got != 1 {
		t.Fatalf("source asked %d times, want 1", got)
	}
}

// What the REST endpoint would answer with an error status is pushed
// with that status, and counted.
func TestSourceErrorIsPushedWithItsStatus(t *testing.T) {
	before := testutil.ToFloat64(obs.StreamSourceErrors.WithLabelValues("ingest"))
	_, url := start(t, Config{Sources: map[string]Source{
		"ingest": {Path: "/api/health/ingest", Interval: time.Hour, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error": "not configured"}`))
		})},
		"html": {Path: "/x", Interval: time.Hour, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html>bad gateway</html>"))
		})},
		"panics": {Path: "/y", Interval: time.Hour, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic("boom")
		})},
	}})
	c := connect(t, url, "")

	subscribe(t, c, "i", "ingest", "")
	f := next(t, c, "ingest")
	if f.Status != 503 || string(f.Data) != `{"error":"not configured"}` {
		t.Fatalf("frame = %d %s, want 503 and the error body", f.Status, f.Data)
	}
	if got := testutil.ToFloat64(obs.StreamSourceErrors.WithLabelValues("ingest")); got != before+1 {
		t.Fatalf("source errors counter = %v, want %v", got, before+1)
	}

	// A body that is not JSON still makes a valid frame.
	subscribe(t, c, "h", "html", "")
	f = next(t, c, "html")
	// Decoded, so the check does not depend on how the string is escaped.
	var body string
	if err := json.Unmarshal(f.Data, &body); err != nil {
		t.Fatalf("data = %s, want a JSON string: %v", f.Data, err)
	}
	if f.Status != 502 || body != "<html>bad gateway</html>" {
		t.Fatalf("frame = %d %q, want 502 and the body as a JSON string", f.Status, body)
	}

	// A handler that panics is a 500, not a dead api.
	subscribe(t, c, "p", "panics", "")
	if f = next(t, c, "panics"); f.Status != 500 {
		t.Fatalf("status = %d, want 500", f.Status)
	}
}

// A client whose frames are not being written is disconnected and
// counted once its queue is full; a client that keeps up is not
// affected. The slow client's writer is held by the beforeWrite hook,
// so nothing here depends on how much the kernel buffers.
func TestSlowClientIsDropped(t *testing.T) {
	_, url := start(t, Config{
		SendBuffer: 4,
		Sources: map[string]Source{
			"tick": {Path: "/tick", Interval: 5 * time.Millisecond, Handler: &counter{}},
		},
		// Holds the writer of the connection that asked to be slow
		// until that connection is torn down.
		beforeWrite: func(handshake *http.Request, done <-chan struct{}) {
			if handshake.Header.Get("X-Slow") != "" {
				<-done
			}
		},
	})
	before := testutil.ToFloat64(obs.StreamSlowClientsDropped)

	fast := connect(t, url, "")
	subscribe(t, fast, "f", "tick", "")
	// connect left a read deadline on it; this reader runs for as long
	// as the test does.
	_ = fast.SetReadDeadline(time.Time{})
	var got atomic.Int64
	fastErr := make(chan error, 1)
	go func() {
		for {
			if _, _, err := fast.ReadMessage(); err != nil {
				fastErr <- err
				return
			}
			got.Add(1)
		}
	}()

	// Its "ready" is never written either, so it is not waited for.
	slow := dial(t, url, http.Header{"X-Slow": {"1"}})
	send(t, slow, map[string]string{"type": "auth"})
	subscribe(t, slow, "s", "tick", "")

	eventually(t, "the slow client to be dropped", func() bool {
		return testutil.ToFloat64(obs.StreamSlowClientsDropped) >= before+1
	})
	// The server closed its socket: the read ends, and not by timing out.
	_ = slow.SetReadDeadline(time.Now().Add(20 * time.Second))
	for {
		if _, _, err := slow.ReadMessage(); err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				t.Fatalf("the slow client's connection was left open")
			}
			break
		}
	}

	// The fast client is still being served, and was not dropped.
	mark := got.Load()
	eventually(t, "the fast client to keep receiving", func() bool { return got.Load() >= mark+5 })
	select {
	case err := <-fastErr:
		t.Fatalf("the fast client was disconnected: %v", err)
	default:
	}
	if dropped := testutil.ToFloat64(obs.StreamSlowClientsDropped); dropped != before+1 {
		t.Fatalf("dropped %v clients, want exactly the slow one", dropped-before)
	}
}

// expiredSessions is a session source whose cookie has always expired.
type expiredSessions struct{}

func (expiredSessions) Verify(*http.Request) (authz.Subject, error) {
	return authz.Subject{}, authz.ErrSessionExpired
}

// scopeSessions is a session source that finds a session of one scope
// on every request.
type scopeSessions string

func (s scopeSessions) Verify(*http.Request) (authz.Subject, error) {
	return authz.Subject{Source: "session", Actor: "someone", Scope: string(s)}, nil
}

// The first frame is judged by the api's real read gate, and nothing
// is sent before it passes.
func TestAuthFrameGoesThroughTheReadGate(t *testing.T) {
	src := &counter{}
	sources := map[string]Source{"summary": {Path: "/api/summary", Handler: src, Interval: time.Hour}}

	cases := []struct {
		name   string
		gate   authz.Config
		token  string
		header http.Header
		// code 0: the connection is accepted.
		code   int
		reason string
		metric string
	}{
		{name: "right shared token", gate: authz.Config{SharedToken: "good"}, token: "good"},
		{name: "wrong token", gate: authz.Config{SharedToken: "good"}, token: "bad",
			code: CloseUnauthorized, reason: "unauthorized", metric: "unauthorized"},
		{name: "no token", gate: authz.Config{SharedToken: "good"},
			code: CloseUnauthorized, reason: "unauthorized", metric: "unauthorized"},
		{name: "token on the handshake, as a non-browser client may send it",
			gate: authz.Config{SharedToken: "good"}, header: http.Header{"X-Auth-Token": {"good"}}},
		{name: "open mode with no credential configured", gate: authz.Config{Mode: authz.ModeOpen}},
		{name: "required mode with no credential configured", gate: authz.Config{},
			code: CloseUnauthorized, reason: "unauthorized", metric: "unauthorized"},
		{name: "expired session", gate: authz.Config{Sessions: expiredSessions{}},
			code: CloseUnauthorized, reason: ReasonSessionExpired, metric: "unauthorized"},
		{name: "session with read scope", gate: authz.Config{Sessions: scopeSessions("read")}},
		{name: "session with no usable scope", gate: authz.Config{Sessions: scopeSessions("none")},
			code: CloseForbidden, reason: "forbidden", metric: "forbidden"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, url := start(t, Config{Sources: sources, Gate: tc.gate.RequireRead()})
			var before float64
			if tc.metric != "" {
				before = testutil.ToFloat64(obs.StreamRejected.WithLabelValues(tc.metric))
			}
			conn := dial(t, url, tc.header)
			send(t, conn, map[string]string{"type": "auth", "token": tc.token})
			if tc.code == 0 {
				next(t, conn, "ready")
				subscribe(t, conn, "s", "summary", "")
				next(t, conn, "summary")
				return
			}
			if reason := wantClose(t, conn, tc.code); reason != tc.reason {
				t.Fatalf("close reason = %q, want %q", reason, tc.reason)
			}
			if got := testutil.ToFloat64(obs.StreamRejected.WithLabelValues(tc.metric)); got != before+1 {
				t.Fatalf("rejected{%s} = %v, want %v", tc.metric, got, before+1)
			}
		})
	}
	if n := src.calls.Load(); n != 4 {
		t.Fatalf("the source was asked %d times, want 4: once per accepted connection", n)
	}
}

// A connection must authenticate first, and soon.
func TestAuthFrameIsRequired(t *testing.T) {
	src := &counter{}
	_, url := start(t, Config{
		AuthTimeout: 100 * time.Millisecond,
		Sources:     map[string]Source{"summary": {Path: "/api/summary", Handler: src, Interval: time.Hour}},
	})

	t.Run("another frame first", func(t *testing.T) {
		before := testutil.ToFloat64(obs.StreamRejected.WithLabelValues("bad_auth"))
		conn := dial(t, url, nil)
		subscribe(t, conn, "s", "summary", "")
		wantClose(t, conn, websocket.ClosePolicyViolation)
		if got := testutil.ToFloat64(obs.StreamRejected.WithLabelValues("bad_auth")); got != before+1 {
			t.Fatalf("rejected{bad_auth} = %v, want %v", got, before+1)
		}
	})
	t.Run("no frame", func(t *testing.T) {
		before := testutil.ToFloat64(obs.StreamRejected.WithLabelValues("auth_timeout"))
		conn := dial(t, url, nil)
		wantClose(t, conn, websocket.ClosePolicyViolation)
		if got := testutil.ToFloat64(obs.StreamRejected.WithLabelValues("auth_timeout")); got != before+1 {
			t.Fatalf("rejected{auth_timeout} = %v, want %v", got, before+1)
		}
	})
	if n := src.calls.Load(); n != 0 {
		t.Fatalf("the source was asked %d times by unauthenticated connections", n)
	}
}

// A credential that stops working ends an established connection.
func TestReauthEndsTheConnection(t *testing.T) {
	var allow atomic.Bool
	allow.Store(true)
	gate := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !allow.Load() {
				http.Error(w, "invalid X-Auth-Token", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	h, url := start(t, Config{
		Gate:           gate,
		ReauthInterval: 20 * time.Millisecond,
		Sources:        map[string]Source{"summary": {Path: "/api/summary", Handler: &counter{}, Interval: 10 * time.Millisecond}},
	})
	before := testutil.ToFloat64(obs.StreamRejected.WithLabelValues("session_ended"))
	conn := connect(t, url, "tok")
	subscribe(t, conn, "s", "summary", "")
	// It outlives several re-checks while the credential is good.
	for i := 0; i < 10; i++ {
		next(t, conn, "summary")
	}
	allow.Store(false)
	wantClose(t, conn, CloseUnauthorized)
	// Counted just after the close frame is written.
	eventually(t, "rejected{session_ended} to be counted", func() bool {
		return testutil.ToFloat64(obs.StreamRejected.WithLabelValues("session_ended")) == before+1
	})
	eventually(t, "the topic to stop", func() bool { return h.topicCount() == 0 })
}

func TestSameOrigin(t *testing.T) {
	for _, tc := range []struct {
		origin, host string
		want         bool
	}{
		{"", "flowscope.example", true}, // not a browser
		{"https://flowscope.example", "flowscope.example", true},
		{"http://FlowScope.example:8081", "flowscope.example:8081", true},
		{"http://10.0.0.5", "10.0.0.5", true},
		{"https://evil.example", "flowscope.example", false},
		{"https://flowscope.example.evil.example", "flowscope.example", false},
		{"http://flowscope.example:8081", "flowscope.example", false},
		{"http://flowscope.example", "api:8080", false}, // a proxy that rewrote Host
		{"null", "flowscope.example", false},
		{"://", "flowscope.example", false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/api/stream", nil)
		r.Host = tc.host
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if got := SameOrigin(r); got != tc.want {
			t.Errorf("SameOrigin(origin %q, host %q) = %v, want %v", tc.origin, tc.host, got, tc.want)
		}
	}
}

// A handshake from another site's page is refused before the upgrade,
// whatever credential it carries.
func TestCrossOriginHandshakeIsRefused(t *testing.T) {
	_, url := start(t, Config{Sources: map[string]Source{}})
	before := testutil.ToFloat64(obs.StreamRejected.WithLabelValues("origin"))

	_, resp, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {"https://evil.example"}})
	if err == nil {
		t.Fatal("a cross-origin handshake was upgraded")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("answer = %v, want 403", resp)
	}
	if got := testutil.ToFloat64(obs.StreamRejected.WithLabelValues("origin")); got != before+1 {
		t.Fatalf("rejected{origin} = %v, want %v", got, before+1)
	}

	// The page's own origin is upgraded.
	own := "http://" + strings.TrimPrefix(url, "ws://")
	conn := dial(t, url, http.Header{"Origin": {own}})
	send(t, conn, map[string]string{"type": "auth"})
	next(t, conn, "ready")
}

// A plain GET is answered as a failed handshake, not served.
func TestPlainGetIsNotUpgraded(t *testing.T) {
	_, url := start(t, Config{Sources: map[string]Source{}})
	resp, err := http.Get("http" + strings.TrimPrefix(url, "ws"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

// Subscriptions the hub refuses are answered and counted; the
// connection stays up.
func TestSubscribeRefusals(t *testing.T) {
	src := &counter{}
	_, url := start(t, Config{
		MaxSubscriptions: 2,
		MaxTopics:        3,
		Sources:          map[string]Source{"summary": {Path: "/api/summary", Handler: src, Interval: time.Hour}},
	})
	c := connect(t, url, "")
	count := func(reason string) float64 {
		return testutil.ToFloat64(obs.StreamSubscribeRejected.WithLabelValues(reason))
	}

	before := count("unknown_stream")
	subscribe(t, c, "u", "nope", "")
	if f := next(t, c, "rejected"); f.ID != "u" || f.Error == "" {
		t.Fatalf("frame = %+v, want a rejection for id u", f)
	}
	if got := count("unknown_stream"); got != before+1 {
		t.Fatalf("unknown_stream = %v, want %v", got, before+1)
	}

	before = count("bad_query")
	subscribe(t, c, "q", "summary", "window=%zz")
	if f := next(t, c, "rejected"); f.ID != "q" {
		t.Fatalf("frame = %+v, want a rejection for id q", f)
	}
	if got := count("bad_query"); got != before+1 {
		t.Fatalf("bad_query = %v, want %v", got, before+1)
	}

	before = count("bad_message")
	subscribe(t, c, `"quoted"`, "summary", "")
	if f := next(t, c, "rejected"); f.ID != "" {
		t.Fatalf("frame = %+v, want a rejection with no id", f)
	}
	send(t, c, map[string]string{"type": "dance"})
	next(t, c, "rejected")
	if got := count("bad_message"); got != before+2 {
		t.Fatalf("bad_message = %v, want %v", got, before+2)
	}

	before = count("too_many_subscriptions")
	subscribe(t, c, "s1", "summary", "window=1m")
	subscribe(t, c, "s2", "summary", "window=2m")
	subscribe(t, c, "s3", "summary", "window=3m")
	if f := next(t, c, "rejected"); f.ID != "s3" {
		t.Fatalf("frame = %+v, want a rejection for id s3", f)
	}
	if got := count("too_many_subscriptions"); got != before+1 {
		t.Fatalf("too_many_subscriptions = %v, want %v", got, before+1)
	}

	// A second client takes the third topic; a fourth is refused.
	before = count("too_many_topics")
	d := connect(t, url, "")
	subscribe(t, d, "d1", "summary", "window=3m")
	next(t, d, "summary")
	subscribe(t, d, "d2", "summary", "window=4m")
	if f := next(t, d, "rejected"); f.ID != "d2" {
		t.Fatalf("frame = %+v, want a rejection for id d2", f)
	}
	if got := count("too_many_topics"); got != before+1 {
		t.Fatalf("too_many_topics = %v, want %v", got, before+1)
	}
}

// A topic stops being queried when its last subscriber leaves, by
// unsubscribing, by re-using the id for another query, or by
// disconnecting.
func TestTopicStopsWithItsLastSubscriber(t *testing.T) {
	src := &counter{}
	h, url := start(t, Config{Sources: map[string]Source{
		"summary": {Path: "/api/summary", Handler: src, Interval: 5 * time.Millisecond},
	}})
	before := testutil.ToFloat64(obs.StreamTopics)
	a := connect(t, url, "")
	b := connect(t, url, "")
	subscribe(t, a, "x", "summary", "window=1h")
	subscribe(t, b, "x", "summary", "window=1h")
	next(t, a, "summary")
	next(t, b, "summary")

	send(t, a, map[string]string{"type": "unsubscribe", "id": "x"})
	// b still holds the topic.
	next(t, b, "summary")
	next(t, b, "summary")
	if n := h.topicCount(); n != 1 {
		t.Fatalf("%d topics while one subscriber remains, want 1", n)
	}

	// b moves its id to another query: the old topic stops, a new one starts.
	subscribe(t, b, "x", "summary", "window=5m")
	eventually(t, "the 1h topic to be replaced", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		_, old := h.topics["summary?window=1h"]
		_, cur := h.topics["summary?window=5m"]
		return !old && cur
	})

	_ = b.Close()
	eventually(t, "every topic to stop", func() bool { return h.topicCount() == 0 })
	h.wg.Wait()
	if got := testutil.ToFloat64(obs.StreamTopics); got != before {
		t.Fatalf("topics gauge = %v, want %v again", got, before)
	}
	calls := src.calls.Load()
	time.Sleep(50 * time.Millisecond)
	if after := src.calls.Load(); after != calls {
		t.Fatalf("the source was asked %d more times with no subscriber", after-calls)
	}
}

// Close disconnects the clients, stops the queries and refuses new
// connections.
func TestCloseDisconnectsEveryone(t *testing.T) {
	src := &counter{}
	h, url := start(t, Config{Sources: map[string]Source{
		"summary": {Path: "/api/summary", Handler: src, Interval: 5 * time.Millisecond},
	}})
	clients := testutil.ToFloat64(obs.StreamClients)
	c := connect(t, url, "")
	subscribe(t, c, "s", "summary", "")
	next(t, c, "summary")
	if got := testutil.ToFloat64(obs.StreamClients); got != clients+1 {
		t.Fatalf("clients gauge = %v, want %v", got, clients+1)
	}

	h.Close()
	wantClose(t, c, websocket.CloseGoingAway)
	h.wg.Wait()
	eventually(t, "the client to be forgotten", func() bool {
		return testutil.ToFloat64(obs.StreamClients) == clients
	})

	_, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err == nil {
		t.Fatal("a closed hub accepted a connection")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("answer = %v, want 503", resp)
	}
}

// Connections that have not authenticated are capped.
func TestPendingConnectionsAreCapped(t *testing.T) {
	_, url := start(t, Config{MaxPending: 1, Sources: map[string]Source{}})
	before := testutil.ToFloat64(obs.StreamRejected.WithLabelValues("capacity"))
	first := dial(t, url, nil) // says nothing yet

	_, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err == nil {
		t.Fatal("a second unauthenticated connection was accepted")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("answer = %v, want 503", resp)
	}
	if got := testutil.ToFloat64(obs.StreamRejected.WithLabelValues("capacity")); got != before+1 {
		t.Fatalf("rejected{capacity} = %v, want %v", got, before+1)
	}

	// Once the first has authenticated, there is room again.
	send(t, first, map[string]string{"type": "auth"})
	next(t, first, "ready")
	second := dial(t, url, nil)
	send(t, second, map[string]string{"type": "auth"})
	next(t, second, "ready")
}

// An inbound frame over the read limit ends the connection.
func TestReadLimit(t *testing.T) {
	_, url := start(t, Config{ReadLimit: 256, Sources: map[string]Source{}})
	c := connect(t, url, "")
	subscribe(t, c, "s", "summary", strings.Repeat("a", 1024))
	// The server stops reading at the frame's header, so the close may
	// reach the client as a reset: only that it ends is checked.
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		_, _, err := c.ReadMessage()
		if err == nil {
			continue
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("the connection was left open after an oversized frame")
		}
		return
	}
}

// The heartbeat frame arrives on the ping interval, and a peer that
// answers pings stays connected past the read deadline.
func TestHeartbeatKeepsAnIdleConnection(t *testing.T) {
	_, url := start(t, Config{
		PingInterval: 100 * time.Millisecond,
		WriteTimeout: 2 * time.Second,
		Sources:      map[string]Source{},
	})
	c := connect(t, url, "")
	// The read deadline is 2.2 s (two ping intervals plus the write
	// timeout), wide enough that a stalled test machine does not trip
	// it. 30 heartbeats is 3 s, past it: only the pongs keep the
	// connection. Reading is what answers the pings.
	for i := 0; i < 30; i++ {
		next(t, c, "hb")
	}
}
