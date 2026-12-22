package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/dlambert-xbp/flowscope/internal/authz"
	"github.com/dlambert-xbp/flowscope/internal/stream"
)

// Every stream is the push form of a GET the router serves: a stream
// whose path is not a route would push something no REST call returns.
func TestStreamSourcesMirrorRegisteredRoutes(t *testing.T) {
	routes, _ := registeredRoutes(t)
	sources := streamSources(&handlers{})
	if len(sources) == 0 {
		t.Fatal("no stream sources")
	}
	for name, src := range sources {
		if !routes["GET "+src.Path] {
			t.Errorf("stream %q mirrors %s, which is not a GET route", name, src.Path)
		}
		if src.Interval < time.Second {
			t.Errorf("stream %q runs its query every %s; under a second is not a polling interval the SPA uses", name, src.Interval)
		}
	}
}

// The route as the api serves it, through the real router and its
// middleware (the request logger wraps the ResponseWriter, and the
// upgrade must still be able to take the connection over): the first
// frame is judged by the read gate, and a stream pushes what its REST
// endpoint answers.
func TestStreamRouteThroughRouter(t *testing.T) {
	authCfg := authz.Config{SharedToken: "the-token"}
	// No ingest health URL: /api/health/ingest answers 503 without
	// touching ClickHouse, which makes it a stream this test can read.
	h := &handlers{authz: authCfg}
	h.streamHub = newStreamHub(authCfg, h)
	defer h.streamHub.Close()
	srv := httptest.NewServer(newRouter(authCfg, h))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/stream"

	read := func(conn *websocket.Conn, typ string) map[string]any {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("waiting for a %q frame: %v", typ, err)
			}
			var f map[string]any
			if err := json.Unmarshal(raw, &f); err != nil {
				t.Fatalf("frame is not JSON: %v: %s", err, raw)
			}
			if f["type"] == typ {
				return f
			}
		}
	}

	t.Run("wrong token is closed with 4401", func(t *testing.T) {
		conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		if err := conn.WriteJSON(map[string]string{"type": "auth", "token": "wrong"}); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		_, _, err = conn.ReadMessage()
		var ce *websocket.CloseError
		if !errors.As(err, &ce) || ce.Code != stream.CloseUnauthorized {
			t.Fatalf("got %v, want close code %d", err, stream.CloseUnauthorized)
		}
	})

	t.Run("right token gets the endpoint's answer", func(t *testing.T) {
		conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		if err := conn.WriteJSON(map[string]string{"type": "auth", "token": "the-token"}); err != nil {
			t.Fatal(err)
		}
		read(conn, "ready")
		if err := conn.WriteJSON(map[string]string{"type": "subscribe", "id": "i", "stream": "ingest"}); err != nil {
			t.Fatal(err)
		}
		f := read(conn, "ingest")
		if f["id"] != "i" || f["status"] != float64(http.StatusServiceUnavailable) {
			t.Fatalf("frame = %v, want id i and status 503", f)
		}
		data, _ := f["data"].(map[string]any)
		msg, _ := data["error"].(string)
		if !strings.Contains(msg, "FLOWSCOPE_INGEST_HEALTH_URL") {
			t.Fatalf("data = %v, want the REST endpoint's error body", f["data"])
		}
	})

	t.Run("a page on another origin is refused", func(t *testing.T) {
		_, resp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": {"https://evil.example"}})
		if err == nil {
			t.Fatal("a cross-origin handshake was upgraded")
		}
		if resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("answer = %v, want 403", resp)
		}
	})
}

// Without a hub (handlers built bare, as some tests do) the route says
// so instead of panicking.
func TestStreamRouteWithoutHub(t *testing.T) {
	rec := httptest.NewRecorder()
	newRouter(authz.Config{}, &handlers{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/stream", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}
