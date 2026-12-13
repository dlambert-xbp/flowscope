//go:build integration

// Integration tests for the last_heard time on /api/devices rows: it
// is the newest exporter_last_seen time over every source, and neither
// it nor the set of devices listed depends on the query's time range.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

func TestQueryDevices_LastHeard(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC().Truncate(time.Millisecond)

	// .1 sends flows now (the insert stamps exporter_last_seen).
	insertFlowsFrom(ctx, t, conn, "192.0.2.1", now.Add(-10*time.Second))
	// .2 sends only counter samples: no flow rows, no SNMP walk.
	countersAt := now.Add(-10 * time.Second)
	heardAt(ctx, t, conn, "192.0.2.2", "counters", countersAt)
	// .3 went quiet two days ago; its counters stopped a day earlier.
	// SNMP still walks it.
	quietAt := now.Add(-48 * time.Hour)
	heardAt(ctx, t, conn, "192.0.2.3", "counters", now.Add(-72*time.Hour))
	heardAt(ctx, t, conn, "192.0.2.3", "flows", quietAt)
	walkedAt(ctx, t, conn, "192.0.2.3", "quiet-switch", now.Add(-time.Minute))
	// .4 is known from SNMP only.
	walkedAt(ctx, t, conn, "192.0.2.4", "snmp-only", now.Add(-time.Minute))

	for _, window := range []time.Duration{5 * time.Minute, time.Hour, 24 * time.Hour} {
		devs, err := store.QueryDevices(ctx, conn, store.TimeRange{Window: window})
		if err != nil {
			t.Fatalf("window %v: query devices: %v", window, err)
		}
		got := map[string]store.Device{}
		for _, d := range devs {
			got[d.Exporter] = d
		}
		if len(devs) != 4 || len(got) != 4 {
			t.Fatalf("window %v: %d rows / %d exporters, want 4 / 4: %+v", window, len(devs), len(got), devs)
		}
		d1 := got["192.0.2.1"]
		if d1.Flows != 1 || d1.LastHeard == nil || d1.LastHeard.Before(now.Add(-time.Minute)) {
			t.Errorf("window %v: .1 flows=%d last_heard=%v, want 1 flow and heard just now", window, d1.Flows, d1.LastHeard)
		}
		d2 := got["192.0.2.2"]
		if d2.Flows != 0 || d2.LastHeard == nil || !d2.LastHeard.Equal(countersAt) {
			t.Errorf("window %v: .2 flows=%d last_heard=%v, want no flows and %v", window, d2.Flows, d2.LastHeard, countersAt)
		}
		if d2.LastSeen.Unix() > 0 {
			t.Errorf("window %v: .2 last_seen=%v, want the epoch (no flow rows)", window, d2.LastSeen)
		}
		d3 := got["192.0.2.3"]
		if d3.SysName != "quiet-switch" || d3.LastHeard == nil || !d3.LastHeard.Equal(quietAt) {
			t.Errorf("window %v: .3 name=%q last_heard=%v, want quiet-switch and %v (the newest source)", window, d3.SysName, d3.LastHeard, quietAt)
		}
		if d4 := got["192.0.2.4"]; d4.SysName != "snmp-only" || d4.LastHeard != nil {
			t.Errorf("window %v: .4 name=%q last_heard=%v, want snmp-only and never heard", window, d4.SysName, d4.LastHeard)
		}
	}

	tr := store.TimeRange{Window: 5 * time.Minute}
	d, err := store.QueryDevice(ctx, conn, netip.MustParseAddr("192.0.2.2"), tr)
	if err != nil || d.LastHeard == nil || !d.LastHeard.Equal(countersAt) || d.Flows != 0 {
		t.Fatalf("QueryDevice(.2) = %+v, %v; want found with last_heard %v and no flows", d, err, countersAt)
	}
	d, err = store.QueryDevice(ctx, conn, netip.MustParseAddr("192.0.2.4"), tr)
	if err != nil || d.LastHeard != nil {
		t.Fatalf("QueryDevice(.4) = %+v, %v; want found, never heard", d, err)
	}
	if _, err := store.QueryDevice(ctx, conn, netip.MustParseAddr("192.0.2.9"), tr); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("QueryDevice(.9): err = %v, want ErrNotFound", err)
	}

	// The clock those times are aged against is ClickHouse's.
	srv, err := store.ServerNow(ctx, conn)
	if err != nil {
		t.Fatalf("ServerNow: %v", err)
	}
	if d := time.Until(srv); d < -time.Minute || d > time.Minute {
		t.Errorf("ServerNow = %v, want about %v", srv, time.Now().UTC())
	}
}

// An exporter with flow records in the range but no exporter_last_seen
// row (aged out under that table's TTL while its flows are still kept)
// was last heard at its newest flow in the range: it is not "never
// heard from".
func TestQueryDevices_LastHeardFallsBackToFlows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC().Truncate(time.Millisecond)

	flowAt := now.Add(-20 * time.Minute)
	insertFlowsFrom(ctx, t, conn, "192.0.2.5", now.Add(-40*time.Minute), flowAt)
	if err := conn.Exec(ctx, "TRUNCATE TABLE exporter_last_seen"); err != nil {
		t.Fatalf("truncate exporter_last_seen: %v", err)
	}

	tr := store.TimeRange{Window: time.Hour}
	devs, err := store.QueryDevices(ctx, conn, tr)
	if err != nil {
		t.Fatalf("query devices: %v", err)
	}
	if len(devs) != 1 || devs[0].Exporter != "192.0.2.5" {
		t.Fatalf("devices = %+v, want only 192.0.2.5", devs)
	}
	if d := devs[0]; d.Flows != 2 || d.LastHeard == nil || !d.LastHeard.Equal(flowAt) {
		t.Errorf("QueryDevices: flows=%d last_heard=%v, want 2 flows and %v", d.Flows, d.LastHeard, flowAt)
	}
	d, err := store.QueryDevice(ctx, conn, netip.MustParseAddr("192.0.2.5"), tr)
	if err != nil || d.LastHeard == nil || !d.LastHeard.Equal(flowAt) {
		t.Fatalf("QueryDevice = %+v, %v; want last_heard %v", d, err, flowAt)
	}

	// With no flows in the range either, nothing is known of it.
	devs, err = store.QueryDevices(ctx, conn, store.TimeRange{Window: 5 * time.Minute})
	if err != nil {
		t.Fatalf("query devices (5m): %v", err)
	}
	if len(devs) != 0 {
		t.Errorf("devices (5m) = %+v, want none", devs)
	}
}
