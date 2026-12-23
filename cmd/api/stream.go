package main

import (
	"net/http"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/authz"
	"github.com/dlambert-xbp/flowscope/internal/stream"
)

// streamSources are the streams WS /api/stream offers: for each, the
// REST endpoint it is the push form of and how often its query runs.
// The hub calls the endpoint's own handler, so a pushed payload is the
// body a GET of that path (with the subscription's query string) would
// return. The intervals are the ones the SPA polls at.
func streamSources(h *handlers) map[string]stream.Source {
	src := func(path string, fn http.HandlerFunc, every time.Duration) stream.Source {
		return stream.Source{Path: path, Handler: fn, Interval: every}
	}
	return map[string]stream.Source{
		// Overview.
		"summary":       src("/api/summary", h.summary, 2*time.Second),
		"streams":       src("/api/health/streams", h.healthStreams, 5*time.Second),
		"devices":       src("/api/devices", h.devices, 5*time.Second),
		"alert_summary": src("/api/alerts/summary", h.alertSummary, 5*time.Second),
		"alerts":        src("/api/alerts", h.alerts, 5*time.Second),
		"storage":       src("/api/health/storage", h.healthStorage, 5*time.Second),
		"exporters":     src("/api/health/exporters", h.healthExporters, 10*time.Second),
		"ingest":        src("/api/health/ingest", h.healthIngest, 5*time.Second),
		// Live flow tail, from the ingest replicas' hot rings when
		// they answer (internal/ringtail): one fetch per filter per
		// second, whatever the number of subscribers.
		"flows": src("/api/flows/recent", h.recentFlows, time.Second),
	}
}

// newStreamHub builds the hub behind WS /api/stream. Its gate is the
// same RequireRead the REST reads are mounted with.
func newStreamHub(authCfg authz.Config, h *handlers) *stream.Hub {
	return stream.New(stream.Config{
		Sources: streamSources(h),
		Gate:    authCfg.RequireRead(),
	})
}

// stream serves WS /api/stream (internal/stream describes the
// protocol). The route is mounted outside the RequireRead group
// because a browser cannot put a token on a WebSocket handshake: the
// hub runs that same middleware itself, on the connection's first
// frame, and sends nothing before it passes.
//
//	GET /api/stream   (Upgrade: websocket)
func (h *handlers) stream(w http.ResponseWriter, r *http.Request) {
	if h.streamHub == nil {
		writeError(w, http.StatusServiceUnavailable, "live stream not available")
		return
	}
	h.streamHub.ServeHTTP(w, r)
}

// defaultIngestRingURLs is FLOWSCOPE_INGEST_RING_URLS when unset: the
// compose stack's ingest container on its ring port (cmd/ingest's
// FLOWSCOPE_RING_ADDR default).
const defaultIngestRingURLs = "http://flowscope-ingest:9110/ring/flows"
