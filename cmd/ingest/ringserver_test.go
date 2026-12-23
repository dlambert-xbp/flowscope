package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/record"
	"github.com/dlambert-xbp/flowscope/internal/ringtail"
)

// The ring listener serves the ring at /ring/flows, read-only, and
// nothing else: not /metrics, not /health/ingest.
func TestRingMux(t *testing.T) {
	ring := record.NewRing(8)
	ring.Push(record.Flow{
		Observed: time.Now(),
		Exporter: netip.MustParseAddr("10.0.0.1"),
		DstPort:  443,
	})
	mux := newRingMux(ring)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ringtail.Path+"?exporter=10.0.0.1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", ringtail.Path, rec.Code, rec.Body.String())
	}
	var p ringtail.Page
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Flows) != 1 || p.Flows[0].DstPort != 443 || p.Next != 1 || p.Epoch == "" {
		t.Fatalf("page: %+v", p)
	}

	for _, path := range []string{"/metrics", "/health/ingest", "/"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", path, rec.Code)
		}
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, ringtail.Path, nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("DELETE: %d, want 405", rec.Code)
	}
}
