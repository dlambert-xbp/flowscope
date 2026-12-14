//go:build integration

// Integration test for GET /api/search against real ClickHouse: a
// seeded device and interface are found, a hidden sender is not, and
// % and _ in the search text mean themselves.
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
	"net/url"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

type searchResponse struct {
	Query   string `json:"query"`
	Limit   int    `json:"limit"`
	Devices []struct {
		Exporter  string     `json:"exporter"`
		SysName   string     `json:"sys_name"`
		LastHeard *time.Time `json:"last_heard"`
	} `json:"devices"`
	Interfaces []struct {
		Exporter string `json:"exporter"`
		SysName  string `json:"sys_name"`
		IfIndex  uint32 `json:"ifindex"`
		IfDescr  string `json:"if_descr"`
		IfAlias  string `json:"if_alias"`
	} `json:"interfaces"`
	Truncated struct {
		Devices    bool `json:"devices"`
		Interfaces bool `json:"interfaces"`
	} `json:"truncated"`
}

func TestSearchEndpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ch := integration.StartClickHouse(t, ctx)
	t.Cleanup(ch.Cleanup)
	ch.Truncate(ctx, t)
	conn := ch.Conn
	now := time.Now().UTC().Truncate(time.Millisecond)

	put := func(insert string, rows ...[]any) {
		t.Helper()
		batch, err := conn.PrepareBatch(ctx, insert)
		if err != nil {
			t.Fatalf("prepare %q: %v", insert, err)
		}
		for _, row := range rows {
			if err := batch.Append(row...); err != nil {
				t.Fatalf("append %q: %v", insert, err)
			}
		}
		if err := batch.Send(); err != nil {
			t.Fatalf("send %q: %v", insert, err)
		}
	}
	walked := func(exporter, name string) {
		put(`INSERT INTO device_inventory
        (polled_at, exporter, sys_descr, sys_object_id, sys_uptime_ms,
         sys_name, sys_location, sys_contact, iface_count, poll_duration_ms, poll_status)`,
			[]any{now.Add(-time.Minute), ipv6Bytes(exporter), "", "", uint64(0), name, "", "", uint32(0), uint32(0), "ok"})
	}
	iface := func(exporter string, ifindex uint32, descr, alias string) []any {
		return []any{now.Add(-time.Minute), ipv6Bytes(exporter), ifindex, descr, alias, uint32(6),
			uint64(1_000_000_000), uint32(1500), "up", "up", uint64(0), uint64(0), uint64(0), uint64(0)}
	}
	heardAt := now.Add(-5 * time.Second)

	walked("192.0.2.1", "core-01")
	walked("192.0.2.2", "core-02")
	walked("198.51.100.9", "core-hidden")
	put(`INSERT INTO exporter_last_seen (exporter, source, last_seen)`,
		[]any{ipv6Bytes("192.0.2.1"), "flows", heardAt},
		[]any{ipv6Bytes("198.51.100.9"), "flows", heardAt})
	put(`INSERT INTO device_snmp_interfaces (
        polled_at, exporter, ifindex, if_descr, if_alias, if_type, if_speed_bps, if_mtu,
        if_admin_status, if_oper_status, if_in_errors, if_out_errors, if_in_discards, if_out_discards)`,
		iface("192.0.2.1", 7, "Ethernet7", "transit 50%_committed"),
		iface("192.0.2.1", 8, "Ethernet8", "transit 50 percent"),
		iface("192.0.2.2", 7, "Ethernet7", ""),
		iface("198.51.100.9", 7, "Ethernet7", "transit on a hidden sender"))
	if err := store.RecordDeviceDecisions(ctx, conn, []netip.Addr{netip.MustParseAddr("198.51.100.9")},
		store.DecisionIgnored, now, "tester"); err != nil {
		t.Fatalf("ignore 198.51.100.9: %v", err)
	}

	h := &handlers{conn: conn}
	r := chi.NewRouter()
	r.Get("/api/search", h.search)
	search := func(q, limit string) searchResponse {
		t.Helper()
		params := url.Values{"q": {q}}
		if limit != "" {
			params.Set("limit", limit)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/search?"+params.Encode(), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/search q=%q = %d: %s", q, rec.Code, rec.Body.String())
		}
		var body searchResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode q=%q: %v", q, err)
		}
		return body
	}

	// Devices by name: the hidden sender is left out.
	b := search(" Core ", "")
	if b.Query != "Core" || b.Limit != store.SearchDefaultLimit {
		t.Errorf("query = %q limit = %d, want Core and %d", b.Query, b.Limit, store.SearchDefaultLimit)
	}
	if len(b.Devices) != 2 || b.Devices[0].Exporter != "192.0.2.1" || b.Devices[0].SysName != "core-01" ||
		b.Devices[1].Exporter != "192.0.2.2" || b.Devices[1].SysName != "core-02" {
		t.Fatalf("devices for Core = %+v, want core-01 and core-02", b.Devices)
	}
	if b.Devices[0].LastHeard == nil || !b.Devices[0].LastHeard.Equal(heardAt) {
		t.Errorf("core-01 last_heard = %v, want %v", b.Devices[0].LastHeard, heardAt)
	}
	if b.Devices[1].LastHeard != nil {
		t.Errorf("core-02 last_heard = %v, want absent (SNMP only)", b.Devices[1].LastHeard)
	}
	if len(b.Interfaces) != 0 || b.Truncated.Devices || b.Truncated.Interfaces {
		t.Errorf("Core: interfaces = %+v truncated = %+v, want none and not truncated", b.Interfaces, b.Truncated)
	}

	// Devices by address, and the hidden sender's address finds nothing.
	if b = search("192.0.2.2", ""); len(b.Devices) != 1 || b.Devices[0].SysName != "core-02" {
		t.Errorf("devices for 192.0.2.2 = %+v, want core-02", b.Devices)
	}
	if b = search("198.51.100", ""); len(b.Devices) != 0 || len(b.Interfaces) != 0 {
		t.Errorf("198.51.100 = %+v / %+v, want nothing (hidden)", b.Devices, b.Interfaces)
	}

	// Interfaces by name and by description; the hidden sender's are
	// left out.
	b = search("ethernet7", "")
	if len(b.Interfaces) != 2 || b.Interfaces[0].Exporter != "192.0.2.1" || b.Interfaces[0].SysName != "core-01" ||
		b.Interfaces[0].IfIndex != 7 || b.Interfaces[0].IfDescr != "Ethernet7" ||
		b.Interfaces[0].IfAlias != "transit 50%_committed" || b.Interfaces[1].Exporter != "192.0.2.2" {
		t.Errorf("interfaces for ethernet7 = %+v, want core-01 and core-02 Ethernet7", b.Interfaces)
	}
	if b = search("TRANSIT", ""); len(b.Interfaces) != 2 || b.Interfaces[0].IfIndex != 7 || b.Interfaces[1].IfIndex != 8 {
		t.Errorf("interfaces for TRANSIT = %+v, want core-01 Ethernet7 and Ethernet8", b.Interfaces)
	}

	// The limit is per group, and truncated names the group cut short.
	b = search("ethernet", "1")
	if len(b.Interfaces) != 1 || !b.Truncated.Interfaces || b.Truncated.Devices || b.Limit != 1 {
		t.Errorf("ethernet limit 1: %d interfaces, truncated = %+v, limit = %d", len(b.Interfaces), b.Truncated, b.Limit)
	}

	// % and _ are literal: as a LIKE pattern "50%" would match
	// "50 percent" too, and "%%" or "__" would match everything.
	for _, q := range []string{"50%", "%_", "0%_c"} {
		if b = search(q, ""); len(b.Interfaces) != 1 || b.Interfaces[0].IfIndex != 7 || len(b.Devices) != 0 {
			t.Errorf("q=%q: interfaces = %+v devices = %+v, want only core-01 Ethernet7", q, b.Interfaces, b.Devices)
		}
	}
	for _, q := range []string{"%%", "__", "core_01", "Ethernet_", `\%`, `'; --`} {
		if b = search(q, ""); len(b.Interfaces) != 0 || len(b.Devices) != 0 {
			t.Errorf("q=%q: interfaces = %+v devices = %+v, want nothing", q, b.Interfaces, b.Devices)
		}
	}
}
