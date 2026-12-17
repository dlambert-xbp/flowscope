package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dlambert-xbp/flowscope/internal/store"
)

// TestTopologyRouting locks in the topology route surface.
// /api/topology, /api/topology/trace and
// /api/devices/{exporter}/neighbors must resolve to their handlers and not collide with the existing device
// detail / inventory / resources routes.
func TestTopologyRouting(t *testing.T) {
	r := chi.NewRouter()

	hits := map[string]bool{}
	mark := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			hits[name] = true
			w.WriteHeader(http.StatusOK)
		}
	}
	r.Get("/api/devices/{exporter}", mark("device"))
	r.Get("/api/devices/{exporter}/inventory", mark("inventory"))
	r.Get("/api/devices/{exporter}/resources", mark("resources"))
	r.Get("/api/devices/{exporter}/neighbors", mark("neighbors"))
	r.Get("/api/topology", mark("topology"))
	r.Get("/api/topology/trace", mark("trace"))

	cases := []struct {
		name, method, path, want string
	}{
		{"topology root", "GET", "/api/topology", "topology"},
		{"topology trace", "GET", "/api/topology/trace", "trace"},
		{"device detail", "GET", "/api/devices/10.0.0.1", "device"},
		{"device inventory", "GET", "/api/devices/10.0.0.1/inventory", "inventory"},
		{"device resources", "GET", "/api/devices/10.0.0.1/resources", "resources"},
		{"device neighbors", "GET", "/api/devices/10.0.0.1/neighbors", "neighbors"},
		{"ipv6 device neighbors", "GET", "/api/devices/2001:db8::1/neighbors", "neighbors"},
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
		})
	}
}

// TestDeviceNeighborsBadExporter verifies the handler validates the
// exporter path param before reaching the store layer. A bad IP must
// return 400, not bubble up a SQL parse error.
func TestDeviceNeighborsBadExporter(t *testing.T) {
	h := &handlers{}
	r := chi.NewRouter()
	r.Get("/api/devices/{exporter}/neighbors", h.deviceNeighbors)

	req := httptest.NewRequest("GET", "/api/devices/not-an-ip/neighbors", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

// TestTopologyTraceRejectsBadParameters: a trace reads raw flows, so a
// parameter it cannot read is refused instead of dropped. Every case
// must answer 400 before the handler touches ClickHouse (h.conn is nil
// here, so reaching it would panic).
func TestTopologyTraceRejectsBadParameters(t *testing.T) {
	h := &handlers{}
	const pair = "src_addr=198.51.100.10&dst_addr=203.0.113.20"
	cases := []struct {
		name, query, wantInError string
	}{
		{"no parameters", "", "src_addr is required"},
		{"missing src_addr", "dst_addr=203.0.113.20", "src_addr is required"},
		{"missing dst_addr", "src_addr=198.51.100.10", "dst_addr is required"},
		{"bad src_addr", "src_addr=example.com&dst_addr=203.0.113.20", "src_addr is not an IP address"},
		{"bad dst_addr", "src_addr=198.51.100.10&dst_addr=203.0.113", "dst_addr is not an IP address"},
		{"zoned address", "src_addr=fe80::1%25eth0&dst_addr=203.0.113.20", "src_addr is not an IP address"},
		{"proto not a number", pair + "&proto=tcp", "proto must be a number from 1 to 255"},
		{"proto zero", pair + "&proto=0", "proto must be"},
		{"proto too large", pair + "&proto=256", "proto must be"},
		{"src_port too large", pair + "&src_port=65536", "src_port must be a number from 1 to 65535"},
		{"dst_port negative", pair + "&dst_port=-1", "dst_port must be"},
		{"dst_port not a number", pair + "&dst_port=https", "dst_port must be"},
		{"from unparseable", pair + "&from=yesterday&to=2026-01-02T00:00:00Z", "from is not an RFC 3339 time"},
		{"to unparseable", pair + "&from=2026-01-01T00:00:00Z&to=now", "to is not an RFC 3339 time"},
		{"from without to", pair + "&from=2026-01-01T00:00:00Z", "from and to must be given together"},
		{"to before from", pair + "&from=2026-01-02T00:00:00Z&to=2026-01-01T00:00:00Z", "to must be after from"},
		{"window unparseable", pair + "&window=7d", "window must be a duration"},
		{"window zero", pair + "&window=0s", "window must be a duration"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/api/topology/trace?"+c.query, nil)
			rec := httptest.NewRecorder()
			h.topologyTrace(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), c.wantInError) {
				t.Errorf("body = %s, want it to say %q", rec.Body.String(), c.wantInError)
			}
		})
	}
}

// TestParseTraceQuery covers what a good request parses to: optional
// fields unset as 0, mapped IPv4 unmapped, and each form of time range.
func TestParseTraceQuery(t *testing.T) {
	parse := func(query string) (store.TraceQuery, store.TimeRange) {
		t.Helper()
		q, tr, msg := parseTraceQuery(httptest.NewRequest("GET", "/api/topology/trace?"+query, nil))
		if msg != "" {
			t.Fatalf("%s: refused: %s", query, msg)
		}
		return q, tr
	}

	q, tr := parse("src_addr=198.51.100.10&dst_addr=::ffff:203.0.113.20")
	if q.Src.String() != "198.51.100.10" || q.Dst.String() != "203.0.113.20" || q.Proto != 0 || q.SrcPort != 0 || q.DstPort != 0 {
		t.Errorf("query = %+v", q)
	}
	if tr.IsAbsolute() || tr.Window != store.TraceDefaultWindow {
		t.Errorf("range = %+v, want the default trailing hour", tr)
	}

	// Empty optional values are the same as leaving them out: a form
	// submits its blank fields.
	q, tr = parse("src_addr=2001:db8::1&dst_addr=2001:db8::2&proto=6&src_port=51000&dst_port=443&window=24h&from=&to=")
	if q.Proto != 6 || q.SrcPort != 51000 || q.DstPort != 443 {
		t.Errorf("query = %+v", q)
	}
	if tr.Window != 24*time.Hour {
		t.Errorf("window = %s, want 24h (clamping is ClampTraceRange's job)", tr.Window)
	}

	// The SPA sends absolute ranges with milliseconds; from and to win
	// over window.
	_, tr = parse("src_addr=198.51.100.10&dst_addr=203.0.113.20&proto=&window=15m&from=2026-01-01T00:00:00.000Z&to=2026-01-01T02:30:00.000Z")
	if !tr.IsAbsolute() || tr.To.Sub(tr.From) != 150*time.Minute {
		t.Errorf("range = %+v, want the absolute 2h30m", tr)
	}
}
