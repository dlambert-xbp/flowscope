//go:build integration

// Integration tests for device_snmp_interfaces_latest (migration
// 000021): the materialized view keeps each interface's newest
// snapshot whatever order walks arrive in, and the migration's backfill
// takes each interface's newest snapshot from the last 7 days.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/test/integration"
)

type ifaceSnap struct {
	at      time.Time
	ifindex uint32
	descr   string
	speed   uint64
	oper    string
}

// insertIfaceSnaps writes one batch (one part) of walk snapshots for
// exporter 192.0.2.1 into device_snmp_interfaces.
func insertIfaceSnaps(ctx context.Context, t *testing.T, conn driver.Conn, snaps ...ifaceSnap) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO device_snmp_interfaces (
        polled_at, exporter, ifindex, if_descr, if_alias, if_type, if_speed_bps, if_mtu,
        if_admin_status, if_oper_status, if_in_errors, if_out_errors, if_in_discards, if_out_discards)`)
	if err != nil {
		t.Fatalf("prepare device_snmp_interfaces batch: %v", err)
	}
	for _, s := range snaps {
		if err := batch.Append(s.at, toIPv6BytesT("192.0.2.1"), s.ifindex, s.descr, "", uint32(6),
			s.speed, uint32(1500), "up", s.oper, uint64(0), uint64(0), uint64(0), uint64(0)); err != nil {
			t.Fatalf("append snapshot: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send snapshots: %v", err)
	}
}

// readLatest reads device_snmp_interfaces_latest the way the alert
// rules do: argMax per interface over whatever rows the table holds.
func readLatest(ctx context.Context, t *testing.T, conn driver.Conn) map[uint32]ifaceSnap {
	t.Helper()
	rows, err := conn.Query(ctx, `
SELECT ifindex, max(polled_at), argMax(if_descr, polled_at), argMax(if_speed_bps, polled_at), argMax(if_oper_status, polled_at)
FROM device_snmp_interfaces_latest
GROUP BY exporter, ifindex`)
	if err != nil {
		t.Fatalf("read latest: %v", err)
	}
	defer rows.Close()
	out := map[uint32]ifaceSnap{}
	for rows.Next() {
		var s ifaceSnap
		if err := rows.Scan(&s.ifindex, &s.at, &s.descr, &s.speed, &s.oper); err != nil {
			t.Fatalf("scan latest: %v", err)
		}
		s.at = s.at.UTC()
		out[s.ifindex] = s
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

func wantLatest(t *testing.T, got map[uint32]ifaceSnap, want ...ifaceSnap) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("latest holds %d interfaces, want %d: %+v", len(got), len(want), got)
	}
	for _, w := range want {
		g, ok := got[w.ifindex]
		if !ok {
			t.Fatalf("ifindex %d missing from latest: %+v", w.ifindex, got)
		}
		if !g.at.Equal(w.at) || g.descr != w.descr || g.speed != w.speed || g.oper != w.oper {
			t.Errorf("ifindex %d = %+v, want %+v", w.ifindex, g, w)
		}
	}
}

func TestIfaceLatest_KeepsNewestSnapshotPerInterface(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	t0 := time.Now().UTC().Truncate(time.Millisecond)
	newest := ifaceSnap{at: t0, ifindex: 1, descr: "Ethernet1-renamed", speed: 25_000_000_000, oper: "down"}
	other := ifaceSnap{at: t0.Add(-2 * time.Minute), ifindex: 2, descr: "Ethernet2", speed: 10_000_000_000, oper: "up"}
	// Three walks, each its own part. The newest snapshot of ifindex 1
	// arrives before an older one does.
	insertIfaceSnaps(ctx, t, h.Conn, ifaceSnap{at: t0.Add(-2 * time.Minute), ifindex: 1, descr: "Ethernet1", speed: 1_000_000_000, oper: "up"}, other)
	insertIfaceSnaps(ctx, t, h.Conn, newest)
	insertIfaceSnaps(ctx, t, h.Conn, ifaceSnap{at: t0.Add(-1 * time.Minute), ifindex: 1, descr: "Ethernet1-late", speed: 1_000_000_000, oper: "up"})

	wantLatest(t, readLatest(ctx, t, h.Conn), newest, other)

	// Once parts merge, one row per interface remains: the newest.
	if err := h.Conn.Exec(ctx, "OPTIMIZE TABLE device_snmp_interfaces_latest FINAL"); err != nil {
		t.Fatalf("optimize: %v", err)
	}
	var n uint64
	if err := h.Conn.QueryRow(ctx, "SELECT count() FROM device_snmp_interfaces_latest").Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Errorf("after merge the latest table holds %d rows, want 2", n)
	}
	wantLatest(t, readLatest(ctx, t, h.Conn), newest, other)
}

func TestIfaceLatest_BackfillTakesNewestFromLastSevenDays(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC().Truncate(time.Millisecond)
	day := 24 * time.Hour
	renamed := ifaceSnap{at: now.Add(-1 * day), ifindex: 1, descr: "new-name", speed: 10_000_000_000, oper: "up"}
	sixDays := ifaceSnap{at: now.Add(-6 * day), ifindex: 3, descr: "six-days", speed: 1_000_000_000, oper: "down"}
	insertIfaceSnaps(ctx, t, h.Conn,
		ifaceSnap{at: now.Add(-3 * day), ifindex: 1, descr: "old-name", speed: 1_000_000_000, oper: "up"},
		renamed,
		ifaceSnap{at: now.Add(-10 * day), ifindex: 2, descr: "stale", speed: 1_000_000_000, oper: "up"},
		sixDays,
	)
	// History that predates the migration: the view never saw it.
	if err := h.Conn.Exec(ctx, "TRUNCATE TABLE device_snmp_interfaces_latest"); err != nil {
		t.Fatalf("truncate latest: %v", err)
	}

	if err := h.Conn.Exec(ctx, backfillStatement(t)); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	// ifindex 2 was last walked 10 days ago, outside the window.
	wantLatest(t, readLatest(ctx, t, h.Conn), renamed, sixDays)
}

// backfillStatement returns the migration's INSERT … SELECT exactly as
// shipped, so the test exercises the SQL the migration runs.
func backfillStatement(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("migrations/000021_device_snmp_interfaces_latest.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	s := string(b)
	i := strings.Index(s, "INSERT INTO device_snmp_interfaces_latest")
	if i < 0 {
		t.Fatal("migration has no backfill INSERT")
	}
	j := strings.Index(s[i:], ";")
	if j < 0 {
		t.Fatal("backfill INSERT is not terminated")
	}
	return s[i : i+j]
}
