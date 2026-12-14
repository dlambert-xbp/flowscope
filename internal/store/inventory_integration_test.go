//go:build integration

// Integration test for QueryDeviceInventory: the inventory row is the
// newest walk's, the interfaces are the newest complete walk's.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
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

// insertInventory writes one device_inventory row for exporter
// 192.0.2.1, as the snmp scheduler's persist does.
func insertInventory(ctx context.Context, t *testing.T, conn driver.Conn, at time.Time, status string, ifaces uint32) {
	t.Helper()
	if err := conn.Exec(ctx, `INSERT INTO device_inventory
        (polled_at, exporter, sys_descr, sys_object_id, sys_uptime_ms, sys_name, sys_location, sys_contact,
         iface_count, poll_duration_ms, poll_status, snmp_version)
        VALUES (?, ?, 'Arista Networks EOS', '.1.3.6.1.4.1.30065', 1000, ?, '', '', ?, 100, ?, 'v2c')`,
		at, toIPv6BytesT("192.0.2.1"), "sw-"+status, ifaces, status); err != nil {
		t.Fatalf("insert device_inventory: %v", err)
	}
}

func TestQueryDeviceInventory_InterfacesFromNewestCompleteWalk(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	exporter := netip.MustParseAddr("192.0.2.1")

	// Walk times carry milliseconds, which device_inventory drops.
	t0 := time.Now().UTC().Truncate(time.Second).Add(469 * time.Millisecond)
	// A complete walk with three interfaces, after an earlier walk in the
	// same second whose row for Ethernet2 it replaces.
	okAt := t0.Add(-2 * time.Minute)
	earlierAt := okAt.Add(-400 * time.Millisecond)
	insertInventory(ctx, t, h.Conn, earlierAt, "ok", 1)
	insertIfaceSnaps(ctx, t, h.Conn,
		ifaceSnap{at: earlierAt, ifindex: 2, descr: "Ethernet2-earlier", speed: 1_000_000_000, oper: "up"},
	)
	insertInventory(ctx, t, h.Conn, okAt, "ok", 3)
	insertIfaceSnaps(ctx, t, h.Conn,
		ifaceSnap{at: okAt, ifindex: 1, descr: "Ethernet1", speed: 10_000_000_000, oper: "up"},
		ifaceSnap{at: okAt, ifindex: 2, descr: "Ethernet2", speed: 10_000_000_000, oper: "up"},
		ifaceSnap{at: okAt, ifindex: 3, descr: "Ethernet3", speed: 10_000_000_000, oper: "down"},
	)
	// A partial walk from before the fix: it wrote incomplete rows.
	oldPartialAt := t0.Add(-1 * time.Minute)
	insertInventory(ctx, t, h.Conn, oldPartialAt, "partial", 2)
	insertIfaceSnaps(ctx, t, h.Conn,
		ifaceSnap{at: oldPartialAt, ifindex: 1, descr: "Ethernet1"},
		ifaceSnap{at: oldPartialAt, ifindex: 2, descr: "Ethernet2"},
	)
	// A partial walk now: an inventory row and no interface rows.
	insertInventory(ctx, t, h.Conn, t0, "partial", 0)

	inv, err := store.QueryDeviceInventory(ctx, h.Conn, exporter)
	if err != nil {
		t.Fatalf("QueryDeviceInventory: %v", err)
	}
	if want := t0.Truncate(time.Second); !inv.PolledAt.Equal(want) || inv.PollStatus != "partial" || inv.SysName != "sw-partial" {
		t.Errorf("inventory = polled %v, status %q, name %q; want the newest walk (%v, partial)",
			inv.PolledAt, inv.PollStatus, inv.SysName, want)
	}
	if len(inv.Interfaces) != 3 || inv.IfaceCount != 3 {
		t.Fatalf("got %d interfaces (iface_count %d), want the complete walk's 3: %+v",
			len(inv.Interfaces), inv.IfaceCount, inv.Interfaces)
	}
	for i, want := range []string{"Ethernet1", "Ethernet2", "Ethernet3"} {
		got := inv.Interfaces[i]
		if got.IfDescr != want || got.IfSpeedBps != 10_000_000_000 {
			t.Errorf("interface %d = %+v; want %s at 10G from the complete walk", i, got, want)
		}
	}
	if inv.Interfaces[2].OperStatus != "down" {
		t.Errorf("Ethernet3 oper status = %q, want down", inv.Interfaces[2].OperStatus)
	}

	// The next complete walk replaces them.
	nextAt := t0.Add(time.Minute)
	insertInventory(ctx, t, h.Conn, nextAt, "ok", 1)
	insertIfaceSnaps(ctx, t, h.Conn, ifaceSnap{at: nextAt, ifindex: 7, descr: "Ethernet7", speed: 1_000_000_000, oper: "up"})
	inv, err = store.QueryDeviceInventory(ctx, h.Conn, exporter)
	if err != nil {
		t.Fatalf("QueryDeviceInventory: %v", err)
	}
	if inv.PollStatus != "ok" || len(inv.Interfaces) != 1 || inv.IfaceCount != 1 || inv.Interfaces[0].IfIndex != 7 {
		t.Errorf("after a newer complete walk: status %q, interfaces %+v (count %d); want ok and Ethernet7",
			inv.PollStatus, inv.Interfaces, inv.IfaceCount)
	}
}

func TestQueryDeviceInventory_NoCompleteWalkYet(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	at := time.Now().UTC().Truncate(time.Millisecond)
	insertInventory(ctx, t, h.Conn, at, "partial", 0)
	inv, err := store.QueryDeviceInventory(ctx, h.Conn, netip.MustParseAddr("192.0.2.1"))
	if err != nil {
		t.Fatalf("QueryDeviceInventory: %v", err)
	}
	if inv.PollStatus != "partial" || len(inv.Interfaces) != 0 || inv.IfaceCount != 0 {
		t.Errorf("status %q, %d interfaces (count %d); want partial and none", inv.PollStatus, len(inv.Interfaces), inv.IfaceCount)
	}
}
