//go:build integration

package store_test

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// insertCounterSamplesT writes one counter sample at `at` for each of
// the given interfaces of exporter.
func insertCounterSamplesT(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, at time.Time, ifindexes ...uint32) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO iface_counter_samples (ts, exporter, ifindex, in_octets, out_octets)`)
	if err != nil {
		t.Fatalf("prepare iface_counter_samples batch: %v", err)
	}
	for _, ifindex := range ifindexes {
		if err := batch.Append(at, toIPv6BytesT(exporter), ifindex, uint64(1000), uint64(2000)); err != nil {
			t.Fatalf("append counter sample: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send counter samples: %v", err)
	}
}

// insertWalkedIfacesT writes one SNMP walk of exporter, polled at `at`,
// that found the given interfaces. It goes into device_snmp_interfaces;
// the materialized view copies it to device_snmp_interfaces_latest.
func insertWalkedIfacesT(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, at time.Time, ifindexes ...uint32) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO device_snmp_interfaces (
        polled_at, exporter, ifindex, if_descr, if_alias, if_type, if_speed_bps, if_mtu,
        if_admin_status, if_oper_status, if_in_errors, if_out_errors, if_in_discards, if_out_discards)`)
	if err != nil {
		t.Fatalf("prepare device_snmp_interfaces batch: %v", err)
	}
	for _, ifindex := range ifindexes {
		if err := batch.Append(at, toIPv6BytesT(exporter), ifindex, "eth", "", uint32(6),
			uint64(1_000_000_000), uint32(1500), "up", "up", uint64(0), uint64(0), uint64(0), uint64(0)); err != nil {
			t.Fatalf("append walked interface: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send walked interfaces: %v", err)
	}
}

// TestDevices_IfaceCountFromCountersAndSNMP: a device's iface_count is
// the number of distinct interfaces known from counter samples in the
// range or from the SNMP interface table, an interface in both counted
// once. A device that sends no counter samples (IPFIX, walked by SNMP)
// used to show 0. The list and the detail agree.
func TestDevices_IfaceCountFromCountersAndSNMP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	now := time.Now().UTC().Truncate(time.Second)
	const (
		countersOnly = "192.0.2.41"
		snmpOnly     = "192.0.2.42"
		both         = "192.0.2.43"
		staleWalk    = "192.0.2.44"
		neither      = "192.0.2.45"
	)

	// Counter samples only: three interfaces, each sampled twice.
	insertCounterSamplesT(ctx, t, conn, countersOnly, now.Add(-20*time.Second), 1, 2, 3)
	insertCounterSamplesT(ctx, t, conn, countersOnly, now.Add(-10*time.Second), 1, 2, 3)

	// SNMP only: four interfaces, walked twice, so the latest table
	// holds two rows for each until its parts merge.
	insertInventoryT(ctx, t, conn, snmpOnly, "fw-snmp-only", "Example OS")
	insertWalkedIfacesT(ctx, t, conn, snmpOnly, now.Add(-30*time.Minute), 1, 2, 3, 4)
	insertWalkedIfacesT(ctx, t, conn, snmpOnly, now.Add(-15*time.Minute), 1, 2, 3, 4)

	// Both: counters on 1..3 and a walk that found 2..6. Six distinct
	// interfaces, not eight. Interface 99 was last sampled an hour ago,
	// outside the range, and SNMP does not know it.
	insertInventoryT(ctx, t, conn, both, "sw-both", "Example OS")
	insertCounterSamplesT(ctx, t, conn, both, now.Add(-10*time.Second), 1, 2, 3)
	insertCounterSamplesT(ctx, t, conn, both, now.Add(-time.Hour), 99)
	insertWalkedIfacesT(ctx, t, conn, both, now.Add(-15*time.Minute), 2, 3, 4, 5, 6)

	// Walked 8 days ago and not since: outside the 7 days the SNMP
	// interface table is read over.
	insertInventoryT(ctx, t, conn, staleWalk, "sw-stale", "Example OS")
	insertWalkedIfacesT(ctx, t, conn, staleWalk, now.Add(-8*24*time.Hour), 1, 2)

	// Listed, with no interface known from either source.
	insertInventoryT(ctx, t, conn, neither, "sw-neither", "Example OS")

	want := map[string]uint64{
		countersOnly: 3,
		snmpOnly:     4,
		both:         6,
		staleWalk:    0,
		neither:      0,
	}
	tr := store.TimeRange{Window: 5 * time.Minute}

	check := func(step string) {
		t.Helper()
		devs, err := store.QueryDevices(ctx, conn, tr)
		if err != nil {
			t.Fatalf("%s: QueryDevices: %v", step, err)
		}
		got := map[string]uint64{}
		for _, d := range devs {
			if _, dup := got[d.Exporter]; dup {
				t.Errorf("%s: QueryDevices lists %s twice", step, d.Exporter)
			}
			got[d.Exporter] = d.IfaceCount
		}
		if len(got) != len(want) {
			t.Errorf("%s: QueryDevices lists %d devices, want %d: %v", step, len(got), len(want), got)
		}
		for ip, w := range want {
			g, ok := got[ip]
			if !ok {
				t.Errorf("%s: QueryDevices does not list %s", step, ip)
				continue
			}
			if g != w {
				t.Errorf("%s: QueryDevices iface_count of %s = %d, want %d", step, ip, g, w)
			}
			d, err := store.QueryDevice(ctx, conn, netip.MustParseAddr(ip), tr)
			if err != nil {
				t.Fatalf("%s: QueryDevice(%s): %v", step, ip, err)
			}
			if d.IfaceCount != w {
				t.Errorf("%s: QueryDevice(%s).IfaceCount = %d, want %d", step, ip, d.IfaceCount, w)
			}
		}
	}
	check("before merge")

	// Once the latest table's parts merge, one row per interface is
	// left. The counts do not move.
	if err := conn.Exec(ctx, "OPTIMIZE TABLE device_snmp_interfaces_latest FINAL"); err != nil {
		t.Fatalf("optimize: %v", err)
	}
	check("after merge")

	// A range that reaches the hour-old sample counts interface 99 too.
	d, err := store.QueryDevice(ctx, conn, netip.MustParseAddr(both), store.TimeRange{Window: 2 * time.Hour})
	if err != nil {
		t.Fatalf("QueryDevice(%s) over 2 h: %v", both, err)
	}
	if d.IfaceCount != 7 {
		t.Errorf("QueryDevice(%s) over 2 h: IfaceCount = %d, want 7", both, d.IfaceCount)
	}
}
