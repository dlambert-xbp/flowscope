//go:build integration

// Integration test that pins every value of the interface list
// (QueryInterfaces, behind GET /api/interfaces): rates from counter
// samples and from flow records, the order, the total, and the SNMP
// names, which are now read from device_snmp_interfaces_latest rather
// than from every stored walk. The names are also compared with what
// the query over device_snmp_interfaces answered before.
package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

type counterSample struct {
	at      time.Time
	ifindex uint32
	in, out uint64
}

func insertCounterValuesT(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, samples ...counterSample) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO iface_counter_samples (ts, exporter, ifindex, in_octets, out_octets)`)
	if err != nil {
		t.Fatalf("prepare iface_counter_samples batch: %v", err)
	}
	for _, s := range samples {
		if err := batch.Append(s.at, toIPv6BytesT(exporter), s.ifindex, s.in, s.out); err != nil {
			t.Fatalf("append counter sample: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send counter samples: %v", err)
	}
}

// insertNamedIfaceT writes one interface row of one SNMP walk, as its
// own batch (its own part in both interface tables).
func insertNamedIfaceT(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, at time.Time, ifindex uint32, descr, alias string) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO device_snmp_interfaces (
        polled_at, exporter, ifindex, if_descr, if_alias, if_type, if_speed_bps, if_mtu,
        if_admin_status, if_oper_status, if_in_errors, if_out_errors, if_in_discards, if_out_discards)`)
	if err != nil {
		t.Fatalf("prepare device_snmp_interfaces batch: %v", err)
	}
	if err := batch.Append(at, toIPv6BytesT(exporter), ifindex, descr, alias, uint32(6),
		uint64(1_000_000_000), uint32(1500), "up", "up", uint64(0), uint64(0), uint64(0), uint64(0)); err != nil {
		t.Fatalf("append interface row: %v", err)
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send interface row: %v", err)
	}
}

type ifaceKey struct {
	exporter string
	ifindex  uint32
}

// namesFromEveryWalk answers what the interface list used for names
// before it read device_snmp_interfaces_latest: the newest name and
// alias per interface over 7 days of device_snmp_interfaces.
func namesFromEveryWalk(ctx context.Context, t *testing.T, conn driver.Conn) map[ifaceKey][2]string {
	t.Helper()
	rows, err := conn.Query(ctx, `
SELECT IPv6NumToString(exporter), ifindex,
       argMax(if_descr, polled_at) AS a_descr,
       argMax(if_alias, polled_at) AS a_alias
FROM device_snmp_interfaces
WHERE polled_at >= now() - INTERVAL 7 DAY
GROUP BY exporter, ifindex`)
	if err != nil {
		t.Fatalf("names from every walk: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[ifaceKey][2]string{}
	for rows.Next() {
		var (
			exporter     string
			ifindex      uint32
			descr, alias string
		)
		if err := rows.Scan(&exporter, &ifindex, &descr, &alias); err != nil {
			t.Fatalf("scan names: %v", err)
		}
		out[ifaceKey{toIPv4StringT(t, exporter), ifindex}] = [2]string{descr, alias}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("names rows: %v", err)
	}
	return out
}

// toIPv4StringT turns ClickHouse's text of a mapped address
// (::ffff:192.0.2.1) into the form the store returns (192.0.2.1).
func toIPv4StringT(t *testing.T, s string) string {
	t.Helper()
	const mapped = "::ffff:"
	if len(s) > len(mapped) && s[:len(mapped)] == mapped {
		return s[len(mapped):]
	}
	return s
}

func TestInterfaces_ValuesAndNames(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	now := time.Now().UTC().Truncate(time.Second)
	// A fixed five-minute range that ended a quarter of an hour ago, so
	// every flow bucket in it is whole.
	t0 := now.Add(-20 * time.Minute).Truncate(time.Minute)
	tr := store.TimeRange{From: t0, To: t0.Add(5 * time.Minute)}
	const sw, fw = "192.0.2.50", "192.0.2.51"

	// The switch sends counter samples.
	insertCounterValuesT(ctx, t, conn, sw,
		// Interface 1: 125 kB in and 250 kB out over 10 s (100 and
		// 200 kbit/s), then 12.5 kB in and nothing out (10 and 0). All
		// three samples are in one minute, and a counter rate is an
		// average over the minute rollup's span (counter_rollup.go):
		// 137.5 kB in and 250 kB out over the 20 s from the first sample
		// to the last, 55 and 100 kbit/s, both latest and peak.
		counterSample{t0.Add(60 * time.Second), 1, 1_000, 1_000},
		counterSample{t0.Add(70 * time.Second), 1, 126_000, 251_000},
		counterSample{t0.Add(80 * time.Second), 1, 138_500, 251_000},
		// Interface 2: the in counter went back (a reset), which reads
		// as no traffic; 25 kB out over 10 s (20 kbit/s).
		counterSample{t0.Add(120 * time.Second), 2, 5_000, 5_000},
		counterSample{t0.Add(130 * time.Second), 2, 100, 30_000},
		// Interface 3: one sample only. Listed, with no rate.
		counterSample{t0.Add(180 * time.Second), 3, 1_000, 1_000},
		// Interface 4: sampled only outside the range.
		counterSample{t0.Add(-60 * time.Second), 4, 1_000, 1_000},
		counterSample{t0.Add(-50 * time.Second), 4, 900_000, 900_000},
	)
	// The firewall sends flow records only: 60 kB in through 7 and out
	// through 9 within one minute, 8 kbit/s over that minute.
	insertIfFlows(ctx, t, conn, fw,
		ifFlow{t0.Add(70 * time.Second), 7, 9, 20_000},
		ifFlow{t0.Add(110 * time.Second), 7, 9, 40_000},
	)

	insertInventoryT(ctx, t, conn, sw, "sw-a", "Example OS")
	insertInventoryT(ctx, t, conn, fw, "fw-b", "Example OS")
	// Interface 1 of the switch was renamed between two walks, and the
	// newer walk is stored before the older one.
	insertNamedIfaceT(ctx, t, conn, sw, now.Add(-1*time.Hour), 1, "Ethernet1", "uplink-new")
	insertNamedIfaceT(ctx, t, conn, sw, now.Add(-2*time.Hour), 1, "Ethernet1-old", "uplink-old")
	// Interface 2 was last walked 8 days ago: too old to name it.
	insertNamedIfaceT(ctx, t, conn, sw, now.Add(-8*24*time.Hour), 2, "Ethernet2", "gone")
	// Interface 3 was never walked. Interface 50 was walked and carried
	// nothing: a name alone does not list an interface.
	insertNamedIfaceT(ctx, t, conn, sw, now.Add(-1*time.Hour), 50, "Ethernet50", "idle")
	// Interface 7 of the firewall: an 8-day-old walk and a recent one.
	insertNamedIfaceT(ctx, t, conn, fw, now.Add(-8*24*time.Hour), 7, "eth7-old", "old")
	insertNamedIfaceT(ctx, t, conn, fw, now.Add(-3*time.Hour), 7, "eth7", "wan")
	// Interface 9 of the firewall was never walked.

	want := map[ifaceKey]store.InterfaceRow{
		{sw, 1}: {Exporter: sw, SysName: "sw-a", IfIndex: 1, IfDescr: "Ethernet1", IfAlias: "uplink-new",
			LastSeen: t0.Add(80 * time.Second), InBpsLatest: 55_000, OutBpsLatest: 100_000, InBpsPeak: 55_000, OutBpsPeak: 100_000, Source: "counters"},
		{sw, 2}: {Exporter: sw, SysName: "sw-a", IfIndex: 2,
			LastSeen: t0.Add(130 * time.Second), InBpsLatest: 0, OutBpsLatest: 20_000, InBpsPeak: 0, OutBpsPeak: 20_000, Source: "counters"},
		{sw, 3}: {Exporter: sw, SysName: "sw-a", IfIndex: 3,
			LastSeen: t0.Add(180 * time.Second), Source: "counters"},
		{fw, 7}: {Exporter: fw, SysName: "fw-b", IfIndex: 7, IfDescr: "eth7", IfAlias: "wan",
			LastSeen: t0.Add(110 * time.Second), InBpsLatest: 8_000, InBpsPeak: 8_000, Source: "flows"},
		{fw, 9}: {Exporter: fw, SysName: "fw-b", IfIndex: 9,
			LastSeen: t0.Add(110 * time.Second), OutBpsLatest: 8_000, OutBpsPeak: 8_000, Source: "flows"},
	}

	same := func(got, w store.InterfaceRow) bool {
		return got.Exporter == w.Exporter && got.SysName == w.SysName && got.IfIndex == w.IfIndex &&
			got.IfDescr == w.IfDescr && got.IfAlias == w.IfAlias && got.LastSeen.Equal(w.LastSeen) &&
			got.InBpsLatest == w.InBpsLatest && got.OutBpsLatest == w.OutBpsLatest &&
			got.InBpsPeak == w.InBpsPeak && got.OutBpsPeak == w.OutBpsPeak && got.Source == w.Source
	}
	checkRows := func(step string, rows []store.InterfaceRow, keys ...ifaceKey) {
		t.Helper()
		if len(rows) != len(keys) {
			t.Fatalf("%s: %d rows, want %d: %+v", step, len(rows), len(keys), rows)
		}
		got := map[ifaceKey]store.InterfaceRow{}
		for _, r := range rows {
			got[ifaceKey{r.Exporter, r.IfIndex}] = r
		}
		for _, k := range keys {
			g, ok := got[k]
			if !ok {
				t.Errorf("%s: %v not listed", step, k)
				continue
			}
			if !same(g, want[k]) {
				t.Errorf("%s: %v =\n  %+v, want\n  %+v", step, k, g, want[k])
			}
		}
	}

	check := func(step string) {
		t.Helper()
		rows, total, err := store.QueryInterfaces(ctx, conn, tr, "")
		if err != nil {
			t.Fatalf("%s: QueryInterfaces: %v", step, err)
		}
		if total != 5 {
			t.Errorf("%s: total = %d, want 5", step, total)
		}
		checkRows(step, rows, ifaceKey{sw, 1}, ifaceKey{sw, 2}, ifaceKey{sw, 3}, ifaceKey{fw, 7}, ifaceKey{fw, 9})
		// Busiest first by peak in + out: 155k, 20k, the two firewall
		// interfaces at 8k each, then the one with no rate.
		order := [3]uint32{rows[0].IfIndex, rows[1].IfIndex, rows[4].IfIndex}
		if order != [3]uint32{1, 2, 3} || rows[0].Exporter != sw || rows[1].Exporter != sw || rows[4].Exporter != sw {
			t.Errorf("%s: rows 1, 2 and 5 are interfaces %v, want 1, 2 and 3 of %s", step, order, sw)
		}
		if rows[2].Exporter != fw || rows[3].Exporter != fw {
			t.Errorf("%s: rows 3 and 4 are from %s and %s, want both from %s", step, rows[2].Exporter, rows[3].Exporter, fw)
		}

		// The names are those the query over every stored walk gave.
		old := namesFromEveryWalk(ctx, t, conn)
		for _, r := range rows {
			o := old[ifaceKey{r.Exporter, r.IfIndex}]
			if r.IfDescr != o[0] || r.IfAlias != o[1] {
				t.Errorf("%s: %s/%d named %q / %q, every-walk query says %q / %q",
					step, r.Exporter, r.IfIndex, r.IfDescr, r.IfAlias, o[0], o[1])
			}
		}

		// One exporter at a time: the same rows.
		rows, total, err = store.QueryInterfaces(ctx, conn, tr, sw)
		if err != nil || total != 3 {
			t.Fatalf("%s: QueryInterfaces(%s): total=%d err=%v, want 3 and nil", step, sw, total, err)
		}
		checkRows(step+", switch", rows, ifaceKey{sw, 1}, ifaceKey{sw, 2}, ifaceKey{sw, 3})
		rows, total, err = store.QueryInterfaces(ctx, conn, tr, fw)
		if err != nil || total != 2 {
			t.Fatalf("%s: QueryInterfaces(%s): total=%d err=%v, want 2 and nil", step, fw, total, err)
		}
		checkRows(step+", firewall", rows, ifaceKey{fw, 7}, ifaceKey{fw, 9})
	}
	check("before merge")

	// Once the latest table's parts merge it holds one row per
	// interface. Nothing in the list moves.
	if err := conn.Exec(ctx, "OPTIMIZE TABLE device_snmp_interfaces_latest FINAL"); err != nil {
		t.Fatalf("optimize: %v", err)
	}
	check("after merge")
}
