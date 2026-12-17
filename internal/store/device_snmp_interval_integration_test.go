//go:build integration

package store_test

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// TestDevices_SNMPInterval: a device row carries the walk interval of
// the credential bound to it, the newest when the binding was saved
// twice, and 0 when none is bound. The list and the detail agree.
func TestDevices_SNMPInterval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	now := time.Now().UTC().Truncate(time.Second)
	for _, ip := range []string{"192.0.2.1", "192.0.2.2"} {
		insertInventoryT(ctx, t, conn, ip, "sw-"+ip, "Example OS")
	}
	bind := func(ip string, interval uint32, at time.Time) {
		t.Helper()
		if err := conn.Exec(ctx, `INSERT INTO snmp_credentials (exporter, version, port, interval_sec, updated_at)
			VALUES (?, 'v2c', 161, ?, ?)`, toIPv6BytesT(ip), interval, at); err != nil {
			t.Fatalf("insert snmp_credentials: %v", err)
		}
	}
	// Saved at 15 minutes, then again at one: two rows until they merge.
	bind("192.0.2.1", 900, now.Add(-time.Hour))
	bind("192.0.2.1", 60, now)

	tr := store.TimeRange{Window: 5 * time.Minute}
	devs, err := store.QueryDevices(ctx, conn, tr)
	if err != nil {
		t.Fatalf("QueryDevices: %v", err)
	}
	got := map[string]uint32{}
	for _, d := range devs {
		got[d.Exporter] = d.SNMPIntervalSec
	}
	if len(devs) != 2 || got["192.0.2.1"] != 60 || got["192.0.2.2"] != 0 {
		t.Errorf("QueryDevices intervals = %v (%d devices); want 192.0.2.1=60 and 192.0.2.2=0", got, len(devs))
	}
	for ip, want := range map[string]uint32{"192.0.2.1": 60, "192.0.2.2": 0} {
		d, err := store.QueryDevice(ctx, conn, netip.MustParseAddr(ip), tr)
		if err != nil {
			t.Fatalf("QueryDevice(%s): %v", ip, err)
		}
		if d.SNMPIntervalSec != want {
			t.Errorf("QueryDevice(%s).SNMPIntervalSec = %d, want %d", ip, d.SNMPIntervalSec, want)
		}
	}
}
