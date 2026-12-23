package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/record"
	"github.com/dlambert-xbp/flowscope/internal/ringtail"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// With the rings configured, /api/flows/recent (and so the "flows"
// stream, which calls it) answers from them, says so, and still
// answers a bad address with the store's 400.
func TestRecentFlows_FromRing(t *testing.T) {
	ring := record.NewRing(16)
	ring.Push(record.Flow{Observed: time.Now(), Exporter: netip.MustParseAddr("10.0.0.1"), DstPort: 443, Proto: 6})
	srv := httptest.NewServer(ringtail.NewHandler(ring))
	defer srv.Close()
	targets, err := ringtail.ParseTargets(srv.URL + ringtail.Path)
	if err != nil {
		t.Fatal(err)
	}
	h := &handlers{ringTail: ringtail.New(ringtail.Config{
		Targets: targets,
		Query: func(context.Context, int, store.FlowFilter) ([]store.RecentFlow, error) {
			return nil, nil
		},
		Directory: func(context.Context) (store.LiveTailDirectory, error) {
			return store.LiveTailDirectory{Names: map[string]string{"10.0.0.1": "leaf1"}}, nil
		},
	})}

	rec := httptest.NewRecorder()
	h.recentFlows(rec, httptest.NewRequest(http.MethodGet, "/api/flows/recent?limit=5&dst_port=443", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Count  int                `json:"count"`
		Flows  []store.RecentFlow `json:"flows"`
		Source string             `json:"source"`
		Window int                `json:"window_seconds"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Source != "ring" || body.Count != 1 || body.Flows[0].ExporterName != "leaf1" || body.Window != store.RecentFlowsWindowSeconds {
		t.Fatalf("body: %+v", body)
	}

	rec = httptest.NewRecorder()
	h.recentFlows(rec, httptest.NewRequest(http.MethodGet, "/api/flows/recent?exporter=192.0.2.", nil))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "filter.exporter") {
		t.Fatalf("bad address: %d %s", rec.Code, rec.Body.String())
	}
}
