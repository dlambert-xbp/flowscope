//go:build integration

// Integration test for GET /api/devices/{exporter}/logs against real
// ClickHouse: the response shape the web client reads, paging through
// the handler, the empty list, and the 404 for a hidden sender.
//
// Run with:
//
//	go test -tags=integration ./cmd/api/...
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/internal/syslogx"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

func TestDeviceLogsEndpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ch := integration.StartClickHouse(t, ctx)
	t.Cleanup(ch.Cleanup)
	ch.Truncate(ctx, t)
	conn := ch.Conn

	const dev, ignored = "192.0.2.10", "192.0.2.20"
	base := time.Now().UTC().Truncate(time.Millisecond).Add(-5 * time.Minute)
	deviceTime := base.Add(-2 * time.Second)
	batcher := store.NewLogBatcher(conn, store.LogBatcherOptions{})
	for i, m := range []syslogx.Message{
		{Severity: 6, App: "Ebra", Text: "oldest, info"},
		{Severity: 5, App: "Ebra", Text: "%LINEPROTO-5-UPDOWN: Line protocol on Interface Ethernet1, changed state to down", DeviceTime: deviceTime},
		{Severity: 3, App: "Bgp", Text: "newest, error", Truncated: true},
	} {
		m.ReceivedAt = base.Add(time.Duration(i) * time.Second)
		m.Exporter = netip.MustParseAddr(dev)
		m.Seq = uint64(1797500000000000000 + i)
		m.Facility, m.Hostname, m.Format = 23, "sw1.example.com", syslogx.FormatRFC3164
		if err := batcher.Consume(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := batcher.Consume(ctx, syslogx.Message{
		ReceivedAt: base, Exporter: netip.MustParseAddr(ignored), Seq: 1, Severity: 5, Text: "from the ignored sender", Format: syslogx.FormatRaw,
	}); err != nil {
		t.Fatal(err)
	}
	if err := batcher.Close(ctx); err != nil {
		t.Fatalf("close log batcher: %v", err)
	}
	if err := store.RecordDeviceDecisions(ctx, conn, []netip.Addr{netip.MustParseAddr(ignored)}, store.DecisionIgnored, time.Now().UTC(), "tester"); err != nil {
		t.Fatalf("ignore %s: %v", ignored, err)
	}

	h := &handlers{conn: conn}
	srv := chi.NewRouter()
	srv.Get("/api/devices/{exporter}/logs", h.deviceLogs)
	get := func(target string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		return rec
	}

	type logRow struct {
		ID         string     `json:"id"`
		ReceivedAt time.Time  `json:"received_at"`
		DeviceTime *time.Time `json:"device_time"`
		Facility   int        `json:"facility"`
		Severity   int        `json:"severity"`
		Hostname   string     `json:"hostname"`
		App        string     `json:"app"`
		Message    string     `json:"message"`
		Truncated  bool       `json:"truncated"`
		Format     string     `json:"format"`
	}
	type body struct {
		Exporter   string    `json:"exporter"`
		Window     string    `json:"window"`
		ServerTime time.Time `json:"server_time"`
		Count      int       `json:"count"`
		HasMore    bool      `json:"has_more"`
		NextBefore string    `json:"next_before"`
		Logs       []logRow  `json:"logs"`
	}
	read := func(target string) (body, map[string]json.RawMessage) {
		t.Helper()
		rec := get(target)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", target, rec.Code, rec.Body.String())
		}
		var b body
		if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
			t.Fatalf("decode: %v\n%s", err, rec.Body.String())
		}
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &keys); err != nil {
			t.Fatalf("decode keys: %v", err)
		}
		return b, keys
	}

	// The whole response, with every key the spec requires.
	b, keys := read("/api/devices/" + dev + "/logs")
	for _, k := range []string{"exporter", "window", "server_time", "count", "has_more", "next_before", "logs"} {
		if _, ok := keys[k]; !ok {
			t.Errorf("response lacks %q", k)
		}
	}
	if b.Exporter != dev || b.Window != "1h0m0s" || b.Count != 3 || len(b.Logs) != 3 || b.HasMore || b.NextBefore != "" {
		t.Fatalf("response = %+v", b)
	}
	if time.Since(b.ServerTime).Abs() > 5*time.Minute {
		t.Errorf("server_time = %v, want about now", b.ServerTime)
	}
	newest, middle := b.Logs[0], b.Logs[1]
	if newest.Message != "newest, error" || newest.Severity != 3 || !newest.Truncated || newest.App != "Bgp" ||
		newest.Facility != 23 || newest.Hostname != "sw1.example.com" || newest.Format != "rfc3164" {
		t.Errorf("newest row = %+v", newest)
	}
	if !newest.ReceivedAt.Equal(base.Add(2*time.Second)) || newest.DeviceTime != nil {
		t.Errorf("newest received_at = %v (want %v), device_time = %v (want null)", newest.ReceivedAt, base.Add(2*time.Second), newest.DeviceTime)
	}
	if middle.DeviceTime == nil || !middle.DeviceTime.Equal(deviceTime) {
		t.Errorf("device_time = %v, want %v", middle.DeviceTime, deviceTime)
	}
	if want := (store.DeviceLogCursor{ReceivedMs: base.Add(2 * time.Second).UnixMilli(), Seq: 1797500000000000002}).String(); newest.ID != want {
		t.Errorf("id = %q, want %q", newest.ID, want)
	}

	// Filters reach the query.
	if b, _ := read("/api/devices/" + dev + "/logs?severity=3"); b.Count != 1 || b.Logs[0].Severity != 3 {
		t.Errorf("severity=3: %+v", b.Logs)
	}
	if b, _ := read("/api/devices/" + dev + "/logs?q=lineproto"); b.Count != 1 || b.Logs[0].App != "Ebra" {
		t.Errorf("q=lineproto: %+v", b.Logs)
	}

	// Paging with the cursor the previous page handed back.
	first, _ := read("/api/devices/" + dev + "/logs?limit=2")
	if first.Count != 2 || !first.HasMore || first.NextBefore != first.Logs[1].ID {
		t.Fatalf("first page = %+v", first)
	}
	second, _ := read("/api/devices/" + dev + "/logs?limit=2&before=" + first.NextBefore)
	if second.Count != 1 || second.HasMore || second.NextBefore != "" || second.Logs[0].Message != "oldest, info" {
		t.Fatalf("second page = %+v", second)
	}

	// A device with no messages: an empty array, not null.
	none, keys := read("/api/devices/192.0.2.99/logs")
	if none.Count != 0 || string(keys["logs"]) != "[]" {
		t.Errorf("no messages: count %d, logs %s; want 0 and []", none.Count, keys["logs"])
	}

	// A hidden sender answers 404 although its messages are stored.
	if rec := get("/api/devices/" + ignored + "/logs"); rec.Code != http.StatusNotFound {
		t.Errorf("GET an ignored sender's logs = %d, want 404: %s", rec.Code, rec.Body.String())
	}
}
