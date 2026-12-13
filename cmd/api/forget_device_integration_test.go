//go:build integration

// Integration test for DELETE /api/devices/{exporter} ("forget
// device") against real ClickHouse.
//
// Run with:
//
//	go test -tags=integration ./cmd/api/...
package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dlambert-xbp/flowscope/internal/snmpx"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// forgetCreds is a CredentialStore that only answers Delete, recording
// the exporters it was asked to unbind. Any other method panics via
// the nil embedded interface.
type forgetCreds struct {
	snmpx.CredentialStore
	deleted []string
	err     error
}

func (c *forgetCreds) Delete(_ context.Context, exporter string) error {
	if c.err != nil {
		return c.err
	}
	c.deleted = append(c.deleted, exporter)
	return nil
}

func forgetRouter(h *handlers) http.Handler {
	r := chi.NewRouter()
	r.Delete("/api/devices/{exporter}", h.forgetDevice)
	r.Get("/api/devices", h.devices)
	return r
}

func doForget(t *testing.T, srv http.Handler, exporter string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/devices/"+exporter, nil))
	return rec
}

func listedDevices(t *testing.T, srv http.Handler) []string {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/devices?window=3600s", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/devices = %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Devices []struct {
			Exporter string `json:"exporter"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode devices: %v", err)
	}
	out := make([]string, 0, len(body.Devices))
	for _, d := range body.Devices {
		out = append(out, d.Exporter)
	}
	return out
}

func TestForgetDevice(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ch := integration.StartClickHouse(t, ctx)
	t.Cleanup(ch.Cleanup)
	ch.Truncate(ctx, t)
	conn := ch.Conn
	now := time.Now().UTC()

	put := func(insert string, values ...any) {
		t.Helper()
		batch, err := conn.PrepareBatch(ctx, insert)
		if err != nil {
			t.Fatalf("prepare %q: %v", insert, err)
		}
		if err := batch.Append(values...); err != nil {
			t.Fatalf("append %q: %v", insert, err)
		}
		if err := batch.Send(); err != nil {
			t.Fatalf("send %q: %v", insert, err)
		}
	}
	walked := func(exporter string) {
		put(`INSERT INTO device_inventory
        (polled_at, exporter, sys_descr, sys_object_id, sys_uptime_ms,
         sys_name, sys_location, sys_contact, iface_count, poll_duration_ms, poll_status)`,
			now.Add(-10*time.Minute), ipv6Bytes(exporter), "", "", uint64(0), "sw-"+exporter, "", "", uint32(0), uint32(0), "ok")
	}
	heard := func(exporter string, at time.Time) {
		put(`INSERT INTO exporter_last_seen (exporter, source, last_seen)`, ipv6Bytes(exporter), "counters", at)
	}
	// .1 went quiet an hour ago; .2 is still sending; .3 is SNMP-only.
	walked("192.0.2.1")
	heard("192.0.2.1", now.Add(-time.Hour))
	walked("192.0.2.2")
	heard("192.0.2.2", now.Add(-10*time.Second))
	walked("192.0.2.3")

	creds := &forgetCreds{}
	h := &handlers{conn: conn, creds: creds}
	srv := forgetRouter(h)

	if rec := doForget(t, srv, "not-an-ip"); rec.Code != http.StatusBadRequest {
		t.Fatalf("forget not-an-ip = %d, want 400", rec.Code)
	}

	// Still reporting: refused, nothing unbound, still listed.
	rec := doForget(t, srv, "192.0.2.2")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "still reporting") {
		t.Fatalf("forget a reporting device = %d %s, want 409 still reporting", rec.Code, rec.Body.String())
	}
	if len(creds.deleted) != 0 {
		t.Fatalf("a refused forget unbound %v", creds.deleted)
	}

	// A failed credential delete forgets nothing.
	creds.err = errors.New("clickhouse down")
	if rec := doForget(t, srv, "192.0.2.1"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("forget with failing credential delete = %d, want 500", rec.Code)
	}
	creds.err = nil
	if got := listedDevices(t, srv); len(got) != 3 {
		t.Fatalf("after refused and failed forgets: devices = %v, want all 3", got)
	}

	// Quiet device and SNMP-only device: forgotten, unbound, unlisted.
	for _, ip := range []string{"192.0.2.1", "192.0.2.3"} {
		rec := doForget(t, srv, ip)
		if rec.Code != http.StatusOK {
			t.Fatalf("forget %s = %d: %s", ip, rec.Code, rec.Body.String())
		}
	}
	if len(creds.deleted) != 2 || creds.deleted[0] != "192.0.2.1" || creds.deleted[1] != "192.0.2.3" {
		t.Fatalf("unbound %v, want [192.0.2.1 192.0.2.3]", creds.deleted)
	}
	if got := listedDevices(t, srv); len(got) != 1 || got[0] != "192.0.2.2" {
		t.Fatalf("after forgetting .1 and .3: devices = %v, want [192.0.2.2]", got)
	}

	// Forgetting again is fine, and so is credential management being off.
	h.creds = nil
	if rec := doForget(t, srv, "192.0.2.1"); rec.Code != http.StatusOK {
		t.Fatalf("forget again without a credential store = %d: %s", rec.Code, rec.Body.String())
	}

	// An IPv6 address arrives percent-encoded, as the web client sends it.
	if rec := doForget(t, srv, "2001%3Adb8%3A%3A1"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"2001:db8::1"`) {
		t.Fatalf("forget an encoded IPv6 address = %d: %s", rec.Code, rec.Body.String())
	}

	// .1 sends again: it is listed again.
	heard("192.0.2.1", time.Now().UTC().Add(5*time.Second))
	if got := listedDevices(t, srv); len(got) != 2 {
		t.Fatalf("after .1 is heard from again: devices = %v, want 2", got)
	}
}
