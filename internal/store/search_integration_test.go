//go:build integration

// Integration tests for the header search (SearchDevices and
// SearchInterfaces): what matches, in what order, that hidden senders
// are left out, and that the search text is a plain substring, not a
// LIKE pattern.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

type searchIface struct {
	exporter string
	ifindex  uint32
	descr    string
	alias    string
}

// insertSearchIfaces writes one walk's interface rows into
// device_snmp_interfaces; the materialized view copies them into
// device_snmp_interfaces_latest, which the search reads.
func insertSearchIfaces(ctx context.Context, t *testing.T, conn driver.Conn, at time.Time, ifaces ...searchIface) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO device_snmp_interfaces (
        polled_at, exporter, ifindex, if_descr, if_alias, if_type, if_speed_bps, if_mtu,
        if_admin_status, if_oper_status, if_in_errors, if_out_errors, if_in_discards, if_out_discards)`)
	if err != nil {
		t.Fatalf("prepare device_snmp_interfaces batch: %v", err)
	}
	for _, i := range ifaces {
		if err := batch.Append(at, toIPv6BytesT(i.exporter), i.ifindex, i.descr, i.alias, uint32(6),
			uint64(1_000_000_000), uint32(1500), "up", "up", uint64(0), uint64(0), uint64(0), uint64(0)); err != nil {
			t.Fatalf("append interface: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send interfaces: %v", err)
	}
}

func searchDevices(ctx context.Context, t *testing.T, conn driver.Conn, q string, limit int) ([]string, bool) {
	t.Helper()
	rows, truncated, err := store.SearchDevices(ctx, conn, q, limit)
	if err != nil {
		t.Fatalf("SearchDevices(%q): %v", q, err)
	}
	out := make([]string, 0, len(rows))
	for _, d := range rows {
		out = append(out, d.Exporter+" "+d.SysName)
	}
	return out, truncated
}

func searchIfaces(ctx context.Context, t *testing.T, conn driver.Conn, q string, limit int) ([]string, bool) {
	t.Helper()
	rows, truncated, err := store.SearchInterfaces(ctx, conn, q, limit)
	if err != nil {
		t.Fatalf("SearchInterfaces(%q): %v", q, err)
	}
	out := make([]string, 0, len(rows))
	for _, i := range rows {
		out = append(out, fmt.Sprintf("%s %s %d %s|%s", i.Exporter, i.SysName, i.IfIndex, i.IfDescr, i.IfAlias))
	}
	return out, truncated
}

func wantRows(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s = %q, want %q", what, got, want)
		return
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s = %q, want %q", what, got, want)
			return
		}
	}
}

func TestSearch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC().Truncate(time.Millisecond)
	walked := now.Add(-time.Minute)
	heard := now.Add(-10 * time.Second)

	// .1 core-01: walked and reporting.
	walkedAt(ctx, t, conn, "192.0.2.1", "core-01", walked)
	heardAt(ctx, t, conn, "192.0.2.1", "flows", heard)
	// .2: heard from, never walked, so it has no name.
	heardAt(ctx, t, conn, "192.0.2.2", "counters", heard)
	// .3 edge-02: known from SNMP only.
	walkedAt(ctx, t, conn, "192.0.2.3", "edge-02", walked)
	// .4 core-ignored and .5 core-forgotten are hidden senders.
	walkedAt(ctx, t, conn, "192.0.2.4", "core-ignored", walked)
	heardAt(ctx, t, conn, "192.0.2.4", "flows", heard)
	walkedAt(ctx, t, conn, "192.0.2.5", "core-forgotten", walked)
	// An IPv6 device.
	walkedAt(ctx, t, conn, "2001:db8::1", "v6-router", walked)

	insertSearchIfaces(ctx, t, conn, walked,
		searchIface{"192.0.2.1", 1, "Ethernet1", "uplink to edge-02"},
		searchIface{"192.0.2.1", 2, "Ethernet2", "100%_load test"},
		searchIface{"192.0.2.1", 10, "Port-Channel10", "100 percent"},
		searchIface{"192.0.2.3", 1, "Ethernet1", ""},
		searchIface{"192.0.2.4", 1, "Ethernet1", "uplink on an ignored sender"},
		searchIface{"192.0.2.5", 1, "Ethernet1", "uplink on a forgotten device"},
	)
	decide(ctx, t, conn, store.DecisionIgnored, now, "192.0.2.4")
	forget(ctx, t, conn, "192.0.2.5", now)
	if hidden := hiddenNow(ctx, t, conn); len(hidden) != 2 {
		t.Fatalf("hidden = %v, want 192.0.2.4 and 192.0.2.5", hidden)
	}

	t.Run("devices by name, ignoring case, without hidden senders", func(t *testing.T) {
		got, truncated := searchDevices(ctx, t, conn, "CORE", 8)
		wantRows(t, "CORE", got, "192.0.2.1 core-01")
		if truncated {
			t.Errorf("CORE: truncated, want not")
		}
		got, _ = searchDevices(ctx, t, conn, "e-0", 8)
		wantRows(t, "e-0 (substring)", got, "192.0.2.1 core-01", "192.0.2.3 edge-02")
		// A name that starts with the text comes before one that only
		// contains it.
		got, _ = searchDevices(ctx, t, conn, "e", 8)
		wantRows(t, "e", got, "192.0.2.3 edge-02", "192.0.2.1 core-01", "2001:db8::1 v6-router")
	})

	t.Run("devices by address", func(t *testing.T) {
		// Named devices first, then the one without a name.
		got, truncated := searchDevices(ctx, t, conn, "192.0.2.", 8)
		wantRows(t, "192.0.2.", got, "192.0.2.1 core-01", "192.0.2.3 edge-02", "192.0.2.2 ")
		if truncated {
			t.Errorf("192.0.2.: truncated, want not")
		}
		got, _ = searchDevices(ctx, t, conn, ".2.3", 8)
		wantRows(t, ".2.3", got, "192.0.2.3 edge-02")
		got, _ = searchDevices(ctx, t, conn, "2001:DB8", 8)
		wantRows(t, "2001:DB8", got, "2001:db8::1 v6-router")
		// An IPv4 device is not found by the ::ffff: prefix it is
		// stored under.
		got, _ = searchDevices(ctx, t, conn, "ffff", 8)
		wantRows(t, "ffff", got)
	})

	t.Run("last heard", func(t *testing.T) {
		rows, _, err := store.SearchDevices(ctx, conn, "core-01", 8)
		if err != nil || len(rows) != 1 || rows[0].LastHeard == nil || !rows[0].LastHeard.Equal(heard) {
			t.Errorf("core-01 = %+v, %v; want last heard %v", rows, err, heard)
		}
		rows, _, err = store.SearchDevices(ctx, conn, "edge-02", 8)
		if err != nil || len(rows) != 1 || rows[0].LastHeard != nil {
			t.Errorf("edge-02 = %+v, %v; want never heard", rows, err)
		}
	})

	t.Run("limit and truncated", func(t *testing.T) {
		got, truncated := searchDevices(ctx, t, conn, "192.0.2.", 2)
		wantRows(t, "192.0.2. limit 2", got, "192.0.2.1 core-01", "192.0.2.3 edge-02")
		if !truncated {
			t.Errorf("192.0.2. limit 2: not truncated, want truncated")
		}
		got, truncated = searchDevices(ctx, t, conn, "192.0.2.", 3)
		if len(got) != 3 || truncated {
			t.Errorf("192.0.2. limit 3 = %q truncated=%v, want 3 rows, not truncated", got, truncated)
		}
		ifs, truncated := searchIfaces(ctx, t, conn, "ethernet", 1)
		wantRows(t, "ethernet limit 1", ifs, "192.0.2.1 core-01 1 Ethernet1|uplink to edge-02")
		if !truncated {
			t.Errorf("ethernet limit 1: not truncated, want truncated")
		}
	})

	t.Run("interfaces by name and description, without hidden senders", func(t *testing.T) {
		got, truncated := searchIfaces(ctx, t, conn, "ethernet1", 8)
		wantRows(t, "ethernet1", got,
			"192.0.2.1 core-01 1 Ethernet1|uplink to edge-02",
			"192.0.2.3 edge-02 1 Ethernet1|")
		if truncated {
			t.Errorf("ethernet1: truncated, want not")
		}
		got, _ = searchIfaces(ctx, t, conn, "UPLINK", 8)
		wantRows(t, "UPLINK", got, "192.0.2.1 core-01 1 Ethernet1|uplink to edge-02")
		got, _ = searchIfaces(ctx, t, conn, "po", 8)
		wantRows(t, "po", got, "192.0.2.1 core-01 10 Port-Channel10|100 percent")
		// Names that start with the text come before one that only
		// contains it.
		got, _ = searchIfaces(ctx, t, conn, "e", 8)
		wantRows(t, "e", got,
			"192.0.2.1 core-01 1 Ethernet1|uplink to edge-02",
			"192.0.2.1 core-01 2 Ethernet2|100%_load test",
			"192.0.2.3 edge-02 1 Ethernet1|",
			"192.0.2.1 core-01 10 Port-Channel10|100 percent")
		got, _ = searchIfaces(ctx, t, conn, "10", 8)
		wantRows(t, "10", got,
			"192.0.2.1 core-01 2 Ethernet2|100%_load test",
			"192.0.2.1 core-01 10 Port-Channel10|100 percent")
	})

	t.Run("the text is literal", func(t *testing.T) {
		// As a LIKE pattern "100%" would also match "100 percent", and
		// "%" and "_" would match everything.
		for _, q := range []string{"100%", "%_", "0%_l", "%_load"} {
			got, _ := searchIfaces(ctx, t, conn, q, 8)
			wantRows(t, q, got, "192.0.2.1 core-01 2 Ethernet2|100%_load test")
		}
		for _, q := range []string{"%%", "__", "Ethernet_", "E%1", `\%`, `100\`, `'`, `' OR 1=1 --`, "??", "$1", "@q"} {
			got, _ := searchIfaces(ctx, t, conn, q, 8)
			wantRows(t, "interfaces "+q, got)
			devs, _ := searchDevices(ctx, t, conn, q, 8)
			wantRows(t, "devices "+q, devs)
		}
		for _, q := range []string{"core_01", "c%1", "192_0", "%%", "__"} {
			devs, _ := searchDevices(ctx, t, conn, q, 8)
			wantRows(t, "devices "+q, devs)
		}
	})
}

// With a fleet, the text an operator types in full is also the start
// of other devices' addresses and other interfaces' names. The one
// that is the text must come first, or the limit cuts it and there is
// nothing more specific left to type.
func TestSearchExactMatchFirst(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	walked := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Minute)

	// 192.0.2.1 sorts last by name; .10 to .19 start with its address.
	walkedAt(ctx, t, conn, "192.0.2.1", "zz-edge-1", walked)
	ifaces := []searchIface{{"192.0.2.1", 1, "Ethernet1", ""}}
	for i := 10; i < 20; i++ {
		addr := fmt.Sprintf("192.0.2.%d", i)
		walkedAt(ctx, t, conn, addr, fmt.Sprintf("access-%d", i), walked)
		ifaces = append(ifaces, searchIface{addr, uint32(i), fmt.Sprintf("Ethernet%d", i), ""})
	}
	// Names that start with zz-edge-1 and sort before it.
	walkedAt(ctx, t, conn, "198.51.100.1", "ZZ-EDGE-10", walked)
	walkedAt(ctx, t, conn, "198.51.100.2", "ZZ-EDGE-11", walked)
	walkedAt(ctx, t, conn, "2001:db8::1", "v6-a", walked)
	walkedAt(ctx, t, conn, "2001:db8::10", "v6-0", walked)
	insertSearchIfaces(ctx, t, conn, walked, ifaces...)

	got, truncated := searchDevices(ctx, t, conn, "192.0.2.1", 2)
	wantRows(t, "192.0.2.1 limit 2", got, "192.0.2.1 zz-edge-1", "192.0.2.10 access-10")
	if !truncated {
		t.Errorf("192.0.2.1 limit 2: not truncated, want truncated")
	}
	got, _ = searchDevices(ctx, t, conn, "ZZ-Edge-1", 1)
	wantRows(t, "ZZ-Edge-1 limit 1", got, "192.0.2.1 zz-edge-1")
	got, _ = searchDevices(ctx, t, conn, "2001:DB8::1", 1)
	wantRows(t, "2001:DB8::1 limit 1", got, "2001:db8::1 v6-a")

	ifs, truncated := searchIfaces(ctx, t, conn, "ethernet1", 2)
	wantRows(t, "ethernet1 limit 2", ifs,
		"192.0.2.1 zz-edge-1 1 Ethernet1|",
		"192.0.2.10 access-10 10 Ethernet10|")
	if !truncated {
		t.Errorf("ethernet1 limit 2: not truncated, want truncated")
	}
}
