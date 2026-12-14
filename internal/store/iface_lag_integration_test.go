//go:build integration

// Integration tests for migration 000029 (lag_ifindex on
// device_snmp_interfaces and device_snmp_interfaces_latest) and for the
// port-channel membership QueryDeviceInventory returns.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"net/netip"
	"reflect"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

const ifaceLagMigration = "000029_snmp_interface_lag.sql"

type lagSnap struct {
	ifindex uint32
	descr   string
	ifType  uint32
	lag     uint32
}

// insertLagSnaps writes one walk of exporter 192.0.2.1 with membership,
// naming the columns as the snmp scheduler's persist does.
func insertLagSnaps(ctx context.Context, t *testing.T, conn driver.Conn, at time.Time, snaps ...lagSnap) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO device_snmp_interfaces (
        polled_at, exporter, ifindex, if_descr, if_alias, if_type, if_speed_bps, if_mtu,
        if_admin_status, if_oper_status, if_in_errors, if_out_errors, if_in_discards, if_out_discards,
        lag_ifindex)`)
	if err != nil {
		t.Fatalf("prepare device_snmp_interfaces batch: %v", err)
	}
	for _, s := range snaps {
		if err := batch.Append(at, toIPv6BytesT("192.0.2.1"), s.ifindex, s.descr, "", s.ifType,
			uint64(10_000_000_000), uint32(1500), "up", "up", uint64(0), uint64(0), uint64(0), uint64(0),
			s.lag); err != nil {
			t.Fatalf("append snapshot: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send snapshots: %v", err)
	}
}

// latestLag reads lag_ifindex per interface from the latest table the
// way its readers do: argMax per interface.
func latestLag(ctx context.Context, t *testing.T, conn driver.Conn) map[uint32]uint32 {
	t.Helper()
	rows, err := conn.Query(ctx, `
SELECT ifindex, argMax(lag_ifindex, polled_at) AS a_lag
FROM device_snmp_interfaces_latest
GROUP BY exporter, ifindex`)
	if err != nil {
		t.Fatalf("read latest: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[uint32]uint32{}
	for rows.Next() {
		var ifindex, lag uint32
		if err := rows.Scan(&ifindex, &lag); err != nil {
			t.Fatalf("scan latest: %v", err)
		}
		out[ifindex] = lag
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

// TestIfaceLag_Migration: both tables have the column as UInt32
// DEFAULT 0, a row written before it reads 0 in both, replaying the
// migration changes neither, and the view copies the column into the
// latest table.
//
// It does not show that an snmp binary older than the migration can
// still write: that scheduler's INSERT named no columns, and an insert
// of 14 values into 15 columns is refused by the client. See the note
// in the migration.
func TestIfaceLag_Migration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	t0 := time.Now().UTC().Truncate(time.Millisecond)
	// A row from before the migration.
	insertIfaceSnaps(ctx, t, conn, ifaceSnap{at: t0.Add(-2 * time.Minute), ifindex: 1, descr: "Ethernet1", speed: 1_000_000_000, oper: "up"})

	rerunMigration(ctx, t, conn, ifaceLagMigration)
	rerunMigration(ctx, t, conn, ifaceLagMigration)

	for _, table := range []string{"device_snmp_interfaces", "device_snmp_interfaces_latest"} {
		var colType, defaultExpr string
		if err := conn.QueryRow(ctx, `SELECT type, default_expression FROM system.columns
			WHERE database = currentDatabase() AND table = ? AND name = 'lag_ifindex'`, table).Scan(&colType, &defaultExpr); err != nil {
			t.Fatalf("read system.columns for %s: %v", table, err)
		}
		if colType != "UInt32" || defaultExpr != "0" {
			t.Errorf("%s.lag_ifindex is %s DEFAULT %q, want UInt32 DEFAULT 0", table, colType, defaultExpr)
		}
		var n uint64
		var lag uint32
		if err := conn.QueryRow(ctx, "SELECT count(), max(lag_ifindex) FROM "+table).Scan(&n, &lag); err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
		if n != 1 || lag != 0 {
			t.Errorf("%s after re-running the migration: rows=%d lag_ifindex=%d, want 1 / 0", table, n, lag)
		}
	}

	// A walk that read membership: the view carries it across, and the
	// newer snapshot of Ethernet1 replaces the one without it.
	insertLagSnaps(ctx, t, conn, t0,
		lagSnap{ifindex: 1, descr: "Ethernet1", ifType: 6, lag: 1000010},
		lagSnap{ifindex: 2, descr: "Ethernet2", ifType: 6},
		lagSnap{ifindex: 1000010, descr: "Port-Channel10", ifType: 161},
	)
	want := map[uint32]uint32{1: 1000010, 2: 0, 1000010: 0}
	if got := latestLag(ctx, t, conn); !reflect.DeepEqual(got, want) {
		t.Errorf("latest lag_ifindex = %v, want %v", got, want)
	}
	// An insert that names its columns and leaves this one out still
	// works, and the view still copies its rows.
	insertIfaceSnaps(ctx, t, conn, ifaceSnap{at: t0.Add(time.Minute), ifindex: 2, descr: "Ethernet2", speed: 1_000_000_000, oper: "up"})
	if got := latestLag(ctx, t, conn); !reflect.DeepEqual(got, want) {
		t.Errorf("latest lag_ifindex after an insert without the column = %v, want %v", got, want)
	}
}

// TestQueryDeviceInventory_PortChannelMembership: a member carries its
// port-channel's ifIndex and name, the port-channel lists its members,
// and a walk that could not read membership reports none.
func TestQueryDeviceInventory_PortChannelMembership(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	exporter := netip.MustParseAddr("192.0.2.1")

	t0 := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Minute)
	insertInventory(ctx, t, h.Conn, t0, "ok", 4)
	insertLagSnaps(ctx, t, h.Conn, t0,
		lagSnap{ifindex: 1, descr: "Ethernet1", ifType: 6, lag: 1000010},
		lagSnap{ifindex: 2, descr: "Ethernet2", ifType: 6, lag: 1000010},
		lagSnap{ifindex: 3, descr: "Ethernet3", ifType: 6},
		lagSnap{ifindex: 1000010, descr: "Port-Channel10", ifType: 161},
	)
	inv, err := store.QueryDeviceInventory(ctx, h.Conn, exporter)
	if err != nil {
		t.Fatalf("QueryDeviceInventory: %v", err)
	}
	if len(inv.Interfaces) != 4 {
		t.Fatalf("got %d interfaces, want 4: %+v", len(inv.Interfaces), inv.Interfaces)
	}
	for _, n := range []int{0, 1} {
		if got := inv.Interfaces[n]; got.LagIfIndex != 1000010 || got.LagName != "Port-Channel10" || got.LagMembers != nil {
			t.Errorf("%s = lag %d %q members %v; want 1000010 Port-Channel10 and no members",
				got.IfDescr, got.LagIfIndex, got.LagName, got.LagMembers)
		}
	}
	if got := inv.Interfaces[2]; got.LagIfIndex != 0 || got.LagName != "" {
		t.Errorf("Ethernet3 = lag %d %q; want none", got.LagIfIndex, got.LagName)
	}
	if got := inv.Interfaces[3]; got.LagIfIndex != 0 || !reflect.DeepEqual(got.LagMembers, []uint32{1, 2}) {
		t.Errorf("Port-Channel10 = lag %d members %v; want 0 and [1 2]", got.LagIfIndex, got.LagMembers)
	}

	// The next walk could not read membership (or predates it).
	t1 := t0.Add(time.Minute)
	insertInventory(ctx, t, h.Conn, t1, "ok", 2)
	insertIfaceSnaps(ctx, t, h.Conn,
		ifaceSnap{at: t1, ifindex: 1, descr: "Ethernet1", speed: 10_000_000_000, oper: "up"},
		ifaceSnap{at: t1, ifindex: 1000010, descr: "Port-Channel10", speed: 20_000_000_000, oper: "up"},
	)
	inv, err = store.QueryDeviceInventory(ctx, h.Conn, exporter)
	if err != nil {
		t.Fatalf("QueryDeviceInventory: %v", err)
	}
	for _, got := range inv.Interfaces {
		if got.LagIfIndex != 0 || got.LagName != "" || got.LagMembers != nil {
			t.Errorf("%s after a walk without membership = lag %d %q members %v; want none",
				got.IfDescr, got.LagIfIndex, got.LagName, got.LagMembers)
		}
	}
}
