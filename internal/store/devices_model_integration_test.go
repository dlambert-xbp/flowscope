//go:build integration

// Integration tests for the sys_object_id and sys_descr of /api/devices
// rows: the latest walked values from device_inventory, which the
// device list names the vendor and model from, and empty strings for a
// device SNMP has not walked.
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

// walkedAs writes one device_inventory row with the sysObjectID and
// sysDescr a walk at `at` read.
func walkedAs(ctx context.Context, t *testing.T, conn driver.Conn, exporter, sysName, objectID, descr string, at time.Time) {
	t.Helper()
	forgetBatch(ctx, t, conn, `INSERT INTO device_inventory
        (polled_at, exporter, sys_descr, sys_object_id, sys_uptime_ms,
         sys_name, sys_location, sys_contact, iface_count, poll_duration_ms, poll_status)`,
		at, toIPv6BytesT(exporter), descr, objectID, uint64(0), sysName, "", "", uint32(0), uint32(0), "ok")
}

func TestQueryDevices_SysObjectIDAndDescr(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC().Truncate(time.Millisecond)

	const (
		aristaOID   = ".1.3.6.1.4.1.30065.1.3011.7050.3741.48.2878.8"
		aristaDescr = "Arista Networks EOS version 4.31.2F running on an Arista Networks DCS-7050SX3-48YC8"
		oldDescr    = "Arista Networks EOS version 4.28.0F running on an Arista Networks DCS-7050SX3-48YC8"
		ciscoOID    = ".1.3.6.1.4.1.9.1.2557"
		ciscoDescr  = "Cisco IOS Software [Cupertino], Catalyst L3 Switch Software"
	)
	// .1 is walked and sends flows; an older walk read another sysDescr.
	insertFlowsFrom(ctx, t, conn, "192.0.2.1", now.Add(-10*time.Second))
	walkedAs(ctx, t, conn, "192.0.2.1", "leaf-1", aristaOID, oldDescr, now.Add(-time.Hour))
	walkedAs(ctx, t, conn, "192.0.2.1", "leaf-1", aristaOID, aristaDescr, now.Add(-time.Minute))
	// .2 is known from SNMP only.
	walkedAs(ctx, t, conn, "192.0.2.2", "core-1", ciscoOID, ciscoDescr, now.Add(-time.Minute))
	// .3 only sends flows: SNMP has not walked it.
	insertFlowsFrom(ctx, t, conn, "192.0.2.3", now.Add(-10*time.Second))

	tr := store.TimeRange{Window: 5 * time.Minute}
	devs, err := store.QueryDevices(ctx, conn, tr)
	if err != nil {
		t.Fatalf("query devices: %v", err)
	}
	got := map[string]store.Device{}
	for _, d := range devs {
		got[d.Exporter] = d
	}
	if len(devs) != 3 || len(got) != 3 {
		t.Fatalf("%d rows / %d exporters, want 3 / 3: %+v", len(devs), len(got), devs)
	}
	want := map[string][2]string{
		"192.0.2.1": {aristaOID, aristaDescr},
		"192.0.2.2": {ciscoOID, ciscoDescr},
		"192.0.2.3": {"", ""},
	}
	for exp, w := range want {
		d := got[exp]
		if d.SysObjectID != w[0] || d.SysDescr != w[1] {
			t.Errorf("QueryDevices %s: sys_object_id=%q sys_descr=%q, want %q and %q",
				exp, d.SysObjectID, d.SysDescr, w[0], w[1])
		}
		one, err := store.QueryDevice(ctx, conn, netip.MustParseAddr(exp), tr)
		if err != nil {
			t.Fatalf("QueryDevice(%s): %v", exp, err)
		}
		if one.SysObjectID != w[0] || one.SysDescr != w[1] {
			t.Errorf("QueryDevice %s: sys_object_id=%q sys_descr=%q, want %q and %q",
				exp, one.SysObjectID, one.SysDescr, w[0], w[1])
		}
	}
	// The other inventory columns still land where they did.
	if d := got["192.0.2.1"]; d.SysName != "leaf-1" || d.Flows != 1 || d.LastWalked.Unix() <= 0 {
		t.Errorf(".1 name=%q flows=%d last_walked=%v, want leaf-1, 1 flow and a walk time", d.SysName, d.Flows, d.LastWalked)
	}
	if d := got["192.0.2.3"]; d.SysName != "" || d.LastWalked.Unix() > 0 {
		t.Errorf(".3 name=%q last_walked=%v, want no name and the epoch (never walked)", d.SysName, d.LastWalked)
	}
}
