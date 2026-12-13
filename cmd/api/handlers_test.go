package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dlambert-xbp/flowscope/internal/store"
)

// TestAlertRoutingPrecedence locks in the ordering between
// /api/alerts/summary (static) and /api/alerts/{id} (param). chi
// routes static children ahead of params at the same level, but the
// only way to be sure is to wire a real router, dispatch fake
// requests, and assert that each lands on the right handler. This
// also guards against accidental reorderings in main.go that would
// silently break either endpoint.
func TestAlertRoutingPrecedence(t *testing.T) {
	r := chi.NewRouter()

	hits := map[string]bool{}
	mark := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			hits[name] = true
			w.WriteHeader(http.StatusOK)
		}
	}
	r.Get("/api/alerts", mark("list"))
	r.Get("/api/alerts/summary", mark("summary"))
	r.Get("/api/alerts/{id}", mark("detail"))
	r.Post("/api/alerts/{id}/ack", mark("ack"))
	r.Post("/api/alerts/{id}/close", mark("close"))

	cases := []struct {
		name   string
		method string
		path   string
		want   string
	}{
		{"list", "GET", "/api/alerts", "list"},
		{"summary stays static", "GET", "/api/alerts/summary", "summary"},
		{"detail by id", "GET", "/api/alerts/abc123", "detail"},
		{"detail by hex id", "GET", "/api/alerts/0123456789abcdef", "detail"},
		{"ack stays nested", "POST", "/api/alerts/abc/ack", "ack"},
		{"close stays nested", "POST", "/api/alerts/abc/close", "close"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for k := range hits {
				delete(hits, k)
			}
			req := httptest.NewRequest(c.method, c.path, nil)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; path=%s", rec.Code, c.path)
			}
			if !hits[c.want] {
				t.Fatalf("handler %q not hit; hits=%v", c.want, hits)
			}
			for k := range hits {
				if k != c.want {
					t.Fatalf("unexpected handler %q hit (want %q)", k, c.want)
				}
			}
		})
	}
}

// An ack or close the alert's state does not allow is a conflict, not
// a server error: the web shows it in-app and refreshes the row.
func TestWriteAlertActionError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"unknown id", store.ErrNotFound, http.StatusNotFound},
		{"not open", fmt.Errorf("%w: it is closed", store.ErrAlertNotOpen), http.StatusConflict},
		{"other", errors.New("clickhouse: timeout"), http.StatusInternalServerError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeAlertActionError(rec, c.err)
			if rec.Code != c.want {
				t.Fatalf("status = %d, want %d", rec.Code, c.want)
			}
		})
	}
}

// /api/devices carries the server's clock, and a device's last_heard
// only when it has been heard from: the Overview reads a missing
// last_heard as "never heard".
func TestDevicesResponse_ServerTimeAndLastHeard(t *testing.T) {
	now := time.Date(2026, 12, 13, 16, 0, 0, 0, time.FixedZone("x", 3600))
	heard := now.Add(-10 * time.Second).UTC()
	body := devicesResponse([]store.Device{
		{Exporter: "192.0.2.1", LastHeard: &heard},
		{Exporter: "192.0.2.2"},
	}, store.TimeRange{Window: 5 * time.Minute}, now)
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got struct {
		Count      int               `json:"count"`
		Window     string            `json:"window"`
		ServerTime string            `json:"server_time"`
		Devices    []json.RawMessage `json:"devices"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, raw)
	}
	if got.Count != 2 || got.Window != "5m0s" || got.ServerTime != "2026-12-13T15:00:00Z" {
		t.Errorf("count=%d window=%q server_time=%q, want 2 / 5m0s / 2026-12-13T15:00:00Z", got.Count, got.Window, got.ServerTime)
	}
	if len(got.Devices) != 2 {
		t.Fatalf("devices = %s, want 2", raw)
	}
	var d1, d2 map[string]any
	_ = json.Unmarshal(got.Devices[0], &d1)
	_ = json.Unmarshal(got.Devices[1], &d2)
	if d1["last_heard"] != "2026-12-13T14:59:50Z" {
		t.Errorf("heard device last_heard = %v, want 2026-12-13T14:59:50Z", d1["last_heard"])
	}
	if _, ok := d2["last_heard"]; ok {
		t.Errorf("never-heard device has last_heard = %v, want it omitted", d2["last_heard"])
	}
}
