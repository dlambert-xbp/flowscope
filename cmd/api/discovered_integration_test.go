//go:build integration

// Integration test for the Discovered inbox endpoints, the "new
// devices" setting and "forget and ignore", against real ClickHouse.
//
// Run with:
//
//	go test -tags=integration ./cmd/api/...
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

func discoveredRouter(h *handlers) http.Handler {
	r := chi.NewRouter()
	r.Get("/api/devices", h.devices)
	r.Get("/api/devices/discovered", h.discovered)
	r.Get("/api/devices/{exporter}", h.device)
	r.Delete("/api/devices/{exporter}", h.forgetDevice)
	r.Post("/api/devices/discovered/add", h.addDiscovered)
	r.Post("/api/devices/discovered/ignore", h.ignoreDiscovered)
	r.Post("/api/devices/discovered/clear", h.clearDiscovered)
	r.Put("/api/settings/general/{name}", h.putGeneralSetting)
	r.Get("/api/config/effective", h.effectiveConfig)
	return r
}

type discoveredBody struct {
	Mode         string    `json:"mode"`
	State        string    `json:"state"`
	Total        uint64    `json:"total"`
	PendingTotal uint64    `json:"pending_total"`
	IgnoredTotal uint64    `json:"ignored_total"`
	Limit        int       `json:"limit"`
	ServerTime   time.Time `json:"server_time"`
	Rows         []struct {
		Exporter  string     `json:"exporter"`
		State     string     `json:"state"`
		Sources   []string   `json:"sources"`
		LastHeard *time.Time `json:"last_heard"`
		Flows5m   uint64     `json:"flows_5m"`
		DecidedBy string     `json:"decided_by"`
		DecidedAt *time.Time `json:"decided_at"`
	} `json:"rows"`
}

type decisionBody struct {
	Decision string `json:"decision"`
	OK       int    `json:"ok"`
	Failed   int    `json:"failed"`
	Results  []struct {
		Exporter string `json:"exporter"`
		OK       bool   `json:"ok"`
		Error    string `json:"error"`
	} `json:"results"`
}

func TestDiscoveredInbox(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ch := integration.StartClickHouse(t, ctx)
	t.Cleanup(ch.Cleanup)
	ch.Truncate(ctx, t)
	conn := ch.Conn

	h := &handlers{conn: conn}
	h.settings.store = settings.New(conn, nil)
	srv := discoveredRouter(h)

	do := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("X-Operator", "alice")
		srv.ServeHTTP(rec, req)
		return rec
	}
	list := func(query string) discoveredBody {
		t.Helper()
		rec := do(http.MethodGet, "/api/devices/discovered"+query, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET discovered%s = %d: %s", query, rec.Code, rec.Body.String())
		}
		var b discoveredBody
		if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
			t.Fatalf("decode discovered: %v", err)
		}
		return b
	}
	decideCall := func(action, body string, wantStatus int) decisionBody {
		t.Helper()
		rec := do(http.MethodPost, "/api/devices/discovered/"+action, body)
		if rec.Code != wantStatus {
			t.Fatalf("POST discovered/%s %s = %d: %s", action, body, rec.Code, rec.Body.String())
		}
		var b decisionBody
		if wantStatus == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
				t.Fatalf("decode %s result: %v", action, err)
			}
		}
		return b
	}
	setMode := func(mode string, wantStatus int) string {
		t.Helper()
		rec := do(http.MethodPut, "/api/settings/general/new_devices", `{"value":`+mode+`}`)
		if rec.Code != wantStatus {
			t.Fatalf("PUT new_devices %s = %d: %s", mode, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	devices := func() []string {
		t.Helper()
		got := listedDevices(t, srv)
		slices.Sort(got)
		return got
	}
	heard := func(exporter, source string) {
		t.Helper()
		batch, err := conn.PrepareBatch(ctx, `INSERT INTO exporter_last_seen (exporter, source, last_seen)`)
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		if err := batch.Append(ipv6Bytes(exporter), source, time.Now().UTC()); err != nil {
			t.Fatalf("append: %v", err)
		}
		if err := batch.Send(); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	effectiveMode := func() string {
		t.Helper()
		rec := do(http.MethodGet, "/api/config/effective", "")
		var b map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
			t.Fatalf("decode effective config: %v", err)
		}
		s, _ := b["new_devices"].(string)
		return s
	}

	// Auto mode, the default: both senders are devices, nothing waits.
	heard("192.0.2.1", "flows")
	heard("192.0.2.2", "counters")
	if got := effectiveMode(); got != "auto" {
		t.Fatalf("effective new_devices by default = %q, want auto", got)
	}
	if b := list(""); b.Mode != "auto" || b.State != "pending" || b.PendingTotal != 0 || len(b.Rows) != 0 || b.Limit != discoveredDefaultLimit || b.ServerTime.IsZero() {
		t.Fatalf("auto mode: discovered = %+v, want nothing pending", b)
	}

	// The setting takes only its two values.
	setMode(`"sometimes"`, http.StatusBadRequest)
	setMode(`true`, http.StatusBadRequest)

	// Switching to approval adds what is listed, in the same request.
	if body := setMode(`"approval"`, http.StatusOK); !strings.Contains(strings.Join(strings.Fields(body), ""), `"added":2`) {
		t.Fatalf("switch to approval = %s, want 2 added", body)
	}
	if got := effectiveMode(); got != "approval" {
		t.Fatalf("effective new_devices = %q, want approval", got)
	}
	if got, want := devices(), []string{"192.0.2.1", "192.0.2.2"}; !slices.Equal(got, want) {
		t.Fatalf("after switching to approval: devices = %v, want %v", got, want)
	}

	// Three new senders, one of them IPv6 and one sending NetFlow v9
	// templates as well as flows: pending, not listed.
	heard("192.0.2.10", "flows")
	heard("192.0.2.10", "netflow_v9")
	heard("192.0.2.11", "counters")
	heard("2001:db8::12", "flows")
	b := list("?state=pending")
	if b.Mode != "approval" || b.Total != 3 || b.PendingTotal != 3 || b.IgnoredTotal != 0 || len(b.Rows) != 3 {
		t.Fatalf("pending = %+v, want the 3 new senders", b)
	}
	for _, r := range b.Rows {
		if r.State != "pending" || r.LastHeard == nil || r.DecidedAt != nil {
			t.Fatalf("pending row = %+v", r)
		}
		if r.Exporter == "192.0.2.10" && !slices.Equal(r.Sources, []string{"flows", "health"}) {
			t.Fatalf(".10 sources = %v, want [flows health]", r.Sources)
		}
	}
	if got, want := devices(), []string{"192.0.2.1", "192.0.2.2"}; !slices.Equal(got, want) {
		t.Fatalf("with senders pending: devices = %v, want %v", got, want)
	}
	if rec := do(http.MethodGet, "/api/devices/192.0.2.10", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("GET a pending sender's device detail = %d, want 404", rec.Code)
	}

	// The list is bounded and says how many there are.
	if b := list("?limit=2"); len(b.Rows) != 2 || b.Total != 3 {
		t.Fatalf("limit=2: rows=%d total=%d, want 2 of 3", len(b.Rows), b.Total)
	}
	if b := list("?limit=2&offset=2"); len(b.Rows) != 1 {
		t.Fatalf("limit=2&offset=2: rows=%d, want 1", len(b.Rows))
	}
	for _, q := range []string{"?state=listed", "?limit=0", "?limit=100000", "?offset=-1"} {
		if rec := do(http.MethodGet, "/api/devices/discovered"+q, ""); rec.Code != http.StatusBadRequest {
			t.Fatalf("GET discovered%s = %d, want 400", q, rec.Code)
		}
	}

	// Bad requests.
	decideCall("add", `{`, http.StatusBadRequest)
	decideCall("add", `{"exporters":[]}`, http.StatusBadRequest)

	// Add one; a bad address in the same call fails by itself.
	res := decideCall("add", `{"exporters":["192.0.2.10","not-an-ip"]}`, http.StatusOK)
	if res.Decision != "added" || res.OK != 1 || res.Failed != 1 || len(res.Results) != 2 ||
		!res.Results[0].OK || res.Results[1].OK || res.Results[1].Error == "" {
		t.Fatalf("add result = %+v, want .10 ok and not-an-ip refused", res)
	}
	if got, want := devices(), []string{"192.0.2.1", "192.0.2.10", "192.0.2.2"}; !slices.Equal(got, want) {
		t.Fatalf("after adding .10: devices = %v, want %v", got, want)
	}

	// A zoned address is refused by itself: senders are stored without
	// a zone, so it would not match the sender it names.
	res = decideCall("ignore", `{"exporters":["2001:db8::12%eth0"]}`, http.StatusOK)
	if res.OK != 0 || res.Failed != 1 || res.Results[0].Error == "" {
		t.Fatalf("ignore a zoned address = %+v, want it refused", res)
	}

	// Ignore many, IPv6 included.
	res = decideCall("ignore", `{"exporters":["192.0.2.11","2001:db8::12"]}`, http.StatusOK)
	if res.OK != 2 || res.Failed != 0 {
		t.Fatalf("ignore result = %+v, want both ok", res)
	}
	if b := list(""); b.PendingTotal != 0 || b.IgnoredTotal != 2 {
		t.Fatalf("after ignoring: pending=%d ignored=%d, want 0 / 2", b.PendingTotal, b.IgnoredTotal)
	}
	b = list("?state=ignored")
	if len(b.Rows) != 2 || b.Total != 2 {
		t.Fatalf("ignored = %+v, want 2 rows", b)
	}
	for _, r := range b.Rows {
		if r.State != "ignored" || r.DecidedBy != "alice" || r.DecidedAt == nil {
			t.Fatalf("ignored row = %+v, want who and when", r)
		}
	}
	ignored, err := store.IgnoredExporters(ctx, conn)
	if err != nil || len(ignored) != 2 {
		t.Fatalf("what ingest would drop = %v, %v; want the 2 ignored senders", ignored, err)
	}

	// An ignored sender cannot be added, and one that is not ignored
	// cannot be cleared.
	res = decideCall("add", `{"exporters":["192.0.2.11"]}`, http.StatusOK)
	if res.OK != 0 || res.Failed != 1 || !strings.Contains(res.Results[0].Error, "ignored") {
		t.Fatalf("add an ignored sender = %+v, want it refused", res)
	}
	res = decideCall("clear", `{"exporters":["192.0.2.11","192.0.2.1"]}`, http.StatusOK)
	if res.OK != 1 || res.Failed != 1 || !res.Results[0].OK || res.Results[1].OK {
		t.Fatalf("clear result = %+v, want .11 cleared and .1 refused", res)
	}
	// .11 has no decision again: pending in approval mode.
	if b := list(""); b.PendingTotal != 1 || b.IgnoredTotal != 1 || len(b.Rows) != 1 || b.Rows[0].Exporter != "192.0.2.11" {
		t.Fatalf("after clearing .11: discovered = %+v, want .11 pending", b)
	}

	// Forget a device that is still reporting: refused. Forget and
	// ignore: done, and it does not come back when it sends again.
	if rec := do(http.MethodDelete, "/api/devices/192.0.2.2", ""); rec.Code != http.StatusConflict {
		t.Fatalf("forget a reporting device = %d, want 409", rec.Code)
	}
	if rec := do(http.MethodDelete, "/api/devices/192.0.2.2?ignore=maybe", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("forget with ignore=maybe = %d, want 400", rec.Code)
	}
	if rec := do(http.MethodDelete, "/api/devices/192.0.2.2?ignore=1", ""); rec.Code != http.StatusOK || !strings.Contains(strings.Join(strings.Fields(rec.Body.String()), ""), `"ignored":true`) {
		t.Fatalf("forget and ignore = %d: %s", rec.Code, rec.Body.String())
	}
	heard("192.0.2.2", "counters")
	if got, want := devices(), []string{"192.0.2.1", "192.0.2.10"}; !slices.Equal(got, want) {
		t.Fatalf("after forget and ignore of .2: devices = %v, want %v", got, want)
	}
	if b := list("?state=ignored"); b.Total != 2 {
		t.Fatalf("ignored after forget and ignore = %+v, want .2 and the IPv6 sender", b)
	}

	// Back to auto: the pending sender is listed, the ignored ones are
	// still hidden, and nothing is pending.
	setMode(`"auto"`, http.StatusOK)
	if got, want := devices(), []string{"192.0.2.1", "192.0.2.10", "192.0.2.11"}; !slices.Equal(got, want) {
		t.Fatalf("back in auto mode: devices = %v, want %v", got, want)
	}
	if b := list(""); b.Mode != "auto" || b.PendingTotal != 0 || b.IgnoredTotal != 2 {
		t.Fatalf("back in auto mode: discovered = %+v, want 0 pending, 2 ignored", b)
	}
	// Stop ignoring .2 in auto mode: it is listed again.
	res = decideCall("clear", `{"exporters":["192.0.2.2"]}`, http.StatusOK)
	if res.OK != 1 {
		t.Fatalf("clear .2 = %+v", res)
	}
	if got, want := devices(), []string{"192.0.2.1", "192.0.2.10", "192.0.2.11", "192.0.2.2"}; !slices.Equal(got, want) {
		t.Fatalf("after clearing .2 in auto mode: devices = %v, want %v", got, want)
	}
}
