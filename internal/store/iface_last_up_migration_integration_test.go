//go:build integration

// Integration test for migration 000036: iface_last_up holds each
// interface's newest walk with if_oper_status 'up', kept by a
// materialized view on device_snmp_interfaces and backfilled from the
// walk history that predates the migration.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/test/integration"
)

const ifaceLastUpMigration = "000036_iface_last_up.sql"

// readLastUp reads iface_last_up the way interface_oper_status_change
// does: max(last_up) per interface over whatever rows the table holds.
func readLastUp(ctx context.Context, t *testing.T, conn driver.Conn) map[uint32]time.Time {
	t.Helper()
	rows, err := conn.Query(ctx, `SELECT ifindex, max(last_up) FROM iface_last_up GROUP BY exporter, ifindex`)
	if err != nil {
		t.Fatalf("read iface_last_up: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[uint32]time.Time{}
	for rows.Next() {
		var (
			ifindex uint32
			at      time.Time
		)
		if err := rows.Scan(&ifindex, &at); err != nil {
			t.Fatalf("scan iface_last_up: %v", err)
		}
		out[ifindex] = at.UTC()
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

// The view records each up walk as it is written, in any order; the
// backfill rebuilds the same from history, across day partitions up to
// the raw table's 90-day retention; applying the migration again
// changes nothing.
func TestMigration000036_IfaceLastUpFromViewAndBackfill(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC().Truncate(time.Millisecond)
	day := 24 * time.Hour
	snap := func(ago time.Duration, ifindex uint32, oper string) ifaceSnap {
		return ifaceSnap{at: now.Add(-ago), ifindex: ifindex, descr: "Et", speed: 1_000_000_000, oper: oper}
	}
	// 1: up three days ago, down since. 2: never up. 3: up in the
	// newest walk, whose part arrives before an older up walk's.
	// 4: up 80 days ago only. 5: lowerLayerDown then down, never up.
	insertIfaceSnaps(ctx, t, h.Conn, snap(3*day, 1, "up"), snap(3*day, 2, "down"), snap(80*day, 4, "up"))
	insertIfaceSnaps(ctx, t, h.Conn, snap(day, 1, "down"), snap(day, 2, "down"), snap(time.Hour, 3, "up"), snap(day, 5, "lowerLayerDown"))
	insertIfaceSnaps(ctx, t, h.Conn, snap(2*time.Hour, 3, "up"), snap(time.Minute, 1, "down"), snap(time.Minute, 5, "down"))

	want := map[uint32]time.Time{
		1: now.Add(-3 * day),
		3: now.Add(-time.Hour),
		4: now.Add(-80 * day),
	}
	if got := readLastUp(ctx, t, h.Conn); !reflect.DeepEqual(got, want) {
		t.Fatalf("through the view: %v\nwant %v", got, want)
	}

	// History that predates the migration: the view never saw it.
	integration.MustExec(ctx, t, h.Conn, "TRUNCATE TABLE iface_last_up")
	rerunMigration(ctx, t, h.Conn, ifaceLastUpMigration)
	if got := readLastUp(ctx, t, h.Conn); !reflect.DeepEqual(got, want) {
		t.Fatalf("after the backfill: %v\nwant %v", got, want)
	}

	// Again: the backfill counts every row twice, which max() ignores.
	rerunMigration(ctx, t, h.Conn, ifaceLastUpMigration)
	integration.MustExec(ctx, t, h.Conn, "OPTIMIZE TABLE iface_last_up FINAL")
	if got := readLastUp(ctx, t, h.Conn); !reflect.DeepEqual(got, want) {
		t.Fatalf("after applying twice: %v\nwant %v", got, want)
	}
	var n uint64
	if err := h.Conn.QueryRow(ctx, "SELECT count() FROM iface_last_up").Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != uint64(len(want)) {
		t.Errorf("after merge iface_last_up holds %d rows, want %d", n, len(want))
	}
}
