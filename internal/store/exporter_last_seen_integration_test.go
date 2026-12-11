//go:build integration

// Integration tests for exporter_last_seen (migration 000022): its
// materialized views record when each exporter was last heard from, per
// source, stamped with the insert time, and the migration's backfill
// takes each exporter's newest time from the last day of history.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// insertFlowsFrom writes one flow row per timestamp for exporter.
func insertFlowsFrom(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, stamps ...time.Time) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO flows (observed, exporter, src_addr, dst_addr, source)`)
	if err != nil {
		t.Fatalf("prepare flows batch: %v", err)
	}
	for _, ts := range stamps {
		if err := batch.Append(ts, toIPv6BytesT(exporter),
			toIPv6BytesT("198.51.100.1"), toIPv6BytesT("203.0.113.1"), "sflow.v5"); err != nil {
			t.Fatalf("append flow row: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send flows batch: %v", err)
	}
}

// insertCountersFrom writes one interface counter sample per timestamp
// for exporter.
func insertCountersFrom(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, stamps ...time.Time) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO iface_counter_samples (ts, exporter, ifindex)`)
	if err != nil {
		t.Fatalf("prepare iface_counter_samples batch: %v", err)
	}
	for _, ts := range stamps {
		if err := batch.Append(ts, toIPv6BytesT(exporter), uint32(1)); err != nil {
			t.Fatalf("append counter sample: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send counter samples: %v", err)
	}
}

// insertHealthFrom writes one exporter_health row for (exporter,
// source). A batch, unlike a bound Exec, keeps the milliseconds.
func insertHealthFrom(ctx context.Context, t *testing.T, conn driver.Conn, exporter, source string, ts time.Time) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO exporter_health (ts, exporter, source, datagrams, seq_gaps, last_seq)`)
	if err != nil {
		t.Fatalf("prepare exporter_health batch: %v", err)
	}
	if err := batch.Append(ts, toIPv6BytesT(exporter), source, uint64(10), uint64(0), uint32(0)); err != nil {
		t.Fatalf("append exporter_health row: %v", err)
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send exporter_health row: %v", err)
	}
}

// readLastSeen returns the newest last_seen per "exporter/source", the
// exporter as IPv6NumToString prints it.
func readLastSeen(ctx context.Context, t *testing.T, conn driver.Conn) map[string]time.Time {
	t.Helper()
	rows, err := conn.Query(ctx, `
SELECT IPv6NumToString(exporter), source, max(last_seen)
FROM exporter_last_seen
GROUP BY exporter, source`)
	if err != nil {
		t.Fatalf("read exporter_last_seen: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]time.Time{}
	for rows.Next() {
		var (
			exporter, source string
			at               time.Time
		)
		if err := rows.Scan(&exporter, &source, &at); err != nil {
			t.Fatalf("scan exporter_last_seen: %v", err)
		}
		out[exporter+"/"+source] = at.UTC()
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

// wantKeys fails unless got holds exactly the given keys.
func wantKeys(t *testing.T, got map[string]time.Time, keys ...string) {
	t.Helper()
	if len(got) != len(keys) {
		t.Fatalf("exporter_last_seen holds %d keys, want %d: %v", len(got), len(keys), got)
	}
	for _, k := range keys {
		if _, ok := got[k]; !ok {
			t.Fatalf("%s missing from exporter_last_seen: %v", k, got)
		}
	}
}

// wantBetween fails unless got[key] lies in [lo, hi].
func wantBetween(t *testing.T, got map[string]time.Time, key string, lo, hi time.Time) {
	t.Helper()
	at := got[key]
	if at.Before(lo) || at.After(hi) {
		t.Errorf("%s last_seen = %s, want between %s and %s", key, at, lo, hi)
	}
}

// rerunMigration forgets that the named migration was applied and runs
// the migrator again, so a test exercises the shipped file through the
// same runner an upgrade uses.
func rerunMigration(ctx context.Context, t *testing.T, conn driver.Conn, name string) {
	t.Helper()
	syncCtx := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"mutations_sync": 2}))
	if err := conn.Exec(syncCtx, "ALTER TABLE _flowscope_migrations DELETE WHERE name = ?", name); err != nil {
		t.Fatalf("forget %s: %v", name, err)
	}
	var n uint64
	if err := conn.QueryRow(ctx, "SELECT count() FROM _flowscope_migrations WHERE name = ?", name).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", name, err)
	}
	if n != 0 {
		t.Fatalf("%s still recorded as applied", name)
	}
	if err := store.Migrate(ctx, conn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
}

// TestExporterLastSeen_ViewsStampInsertTime: a row reaching flows,
// iface_counter_samples or exporter_health (NetFlow v9 and IPFIX only)
// records its exporter as heard from at the insert time, whatever time
// the row itself carries. sFlow health rows are keyed by UDP source and
// are left out.
func TestExporterLastSeen_ViewsStampInsertTime(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	// The container shares the host's clock; the slack covers the
	// millisecond truncation of DateTime64(3).
	before := time.Now().UTC().Add(-time.Second)
	old := before.Add(-3 * time.Hour)
	insertFlowsFrom(ctx, t, h.Conn, "10.9.0.1", old, old.Add(time.Minute))
	insertCountersFrom(ctx, t, h.Conn, "10.9.0.2", old)
	insertHealthFrom(ctx, t, h.Conn, "10.9.0.3", "netflow_v9", old)
	insertHealthFrom(ctx, t, h.Conn, "10.9.0.4", "ipfix", old)
	insertHealthFrom(ctx, t, h.Conn, "10.9.0.5", "sflow", old)
	after := time.Now().UTC().Add(time.Second)

	got := readLastSeen(ctx, t, h.Conn)
	keys := []string{
		"::ffff:10.9.0.1/flows",
		"::ffff:10.9.0.2/counters",
		"::ffff:10.9.0.3/netflow_v9",
		"::ffff:10.9.0.4/ipfix",
	}
	wantKeys(t, got, keys...)
	for _, k := range keys {
		wantBetween(t, got, k, before, after)
	}
}

// TestExporterLastSeen_BackfillTakesNewestFromLastDay runs the migration
// again over history the views never saw: each exporter gets its newest
// time from the last day, a time ahead of the clock is capped at now,
// and older history and sFlow health rows are skipped.
func TestExporterLastSeen_BackfillTakesNewestFromLastDay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC().Truncate(time.Millisecond)
	hour := time.Hour
	insertFlowsFrom(ctx, t, h.Conn, "10.9.1.1", now.Add(-30*hour), now.Add(-2*hour))
	insertFlowsFrom(ctx, t, h.Conn, "10.9.1.2", now.Add(-30*hour))
	insertFlowsFrom(ctx, t, h.Conn, "10.9.1.3", now.Add(hour)) // exporter clock ahead
	insertCountersFrom(ctx, t, h.Conn, "10.9.1.4", now.Add(-5*hour), now.Add(-1*hour))
	insertCountersFrom(ctx, t, h.Conn, "10.9.1.5", now.Add(-26*hour))
	insertHealthFrom(ctx, t, h.Conn, "10.9.1.6", "netflow_v9", now.Add(-3*hour))
	insertHealthFrom(ctx, t, h.Conn, "10.9.1.7", "ipfix", now.Add(-4*hour))
	insertHealthFrom(ctx, t, h.Conn, "10.9.1.8", "sflow", now.Add(-1*hour))
	insertHealthFrom(ctx, t, h.Conn, "10.9.1.9", "netflow_v9", now.Add(-25*hour))
	// History that predates the migration: the views never saw it.
	if err := h.Conn.Exec(ctx, "TRUNCATE TABLE exporter_last_seen"); err != nil {
		t.Fatalf("truncate exporter_last_seen: %v", err)
	}

	rerunMigration(ctx, t, h.Conn, "000022_exporter_last_seen.sql")
	after := time.Now().UTC().Add(time.Second)

	got := readLastSeen(ctx, t, h.Conn)
	wantKeys(t, got,
		"::ffff:10.9.1.1/flows",
		"::ffff:10.9.1.3/flows",
		"::ffff:10.9.1.4/counters",
		"::ffff:10.9.1.6/netflow_v9",
		"::ffff:10.9.1.7/ipfix",
	)
	for k, want := range map[string]time.Time{
		"::ffff:10.9.1.1/flows":      now.Add(-2 * hour),
		"::ffff:10.9.1.4/counters":   now.Add(-1 * hour),
		"::ffff:10.9.1.6/netflow_v9": now.Add(-3 * hour),
		"::ffff:10.9.1.7/ipfix":      now.Add(-4 * hour),
	} {
		if !got[k].Equal(want) {
			t.Errorf("%s last_seen = %s, want %s", k, got[k], want)
		}
	}
	wantBetween(t, got, "::ffff:10.9.1.3/flows", now.Add(-time.Second), after)
}
