//go:build integration

// Integration test for migration 000023: exporter_allowlist's
// enabled_changed_at reads as updated_at for rows written before the
// column existed and for rows an older api writes without it.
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

	"github.com/dlambert-xbp/flowscope/test/integration"
)

// insertAllowlistRow writes one enabled exporter_allowlist row stamped
// updated_at. A non-zero changed is written to enabled_changed_at; a
// zero one leaves the column out, as an api older than the migration
// does. A batch, unlike a bound Exec, keeps the milliseconds.
func insertAllowlistRow(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, updated, changed time.Time) {
	t.Helper()
	q := `INSERT INTO exporter_allowlist (exporter, label, enabled, notes, updated_at, updated_by)`
	args := []any{toIPv6BytesT(exporter), "", uint8(1), "", updated, "test"}
	if !changed.IsZero() {
		q = `INSERT INTO exporter_allowlist (exporter, label, enabled, notes, updated_at, updated_by, enabled_changed_at)`
		args = append(args, changed)
	}
	batch, err := conn.PrepareBatch(ctx, q)
	if err != nil {
		t.Fatalf("prepare exporter_allowlist batch: %v", err)
	}
	if err := batch.Append(args...); err != nil {
		t.Fatalf("append exporter_allowlist row: %v", err)
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send exporter_allowlist row: %v", err)
	}
}

// TestMigration000023_EnabledChangedAtDefaultsToUpdatedAt drops the
// column to stand in for a table written before the migration, applies
// the shipped file through the migrator, and checks every row: older
// rows and an older api's insert read as updated_at, a row that names
// the column keeps it, and neither a merge nor applying the migration
// again changes any of them.
func TestMigration000023_EnabledChangedAtDefaultsToUpdatedAt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	const migration = "000023_exporter_allowlist_enabled_changed_at.sql"
	syncCtx := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"mutations_sync": 2}))
	if err := h.Conn.Exec(syncCtx, "ALTER TABLE exporter_allowlist DROP COLUMN enabled_changed_at"); err != nil {
		t.Fatalf("drop enabled_changed_at: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	// exporter → updated_at, and the enabled_changed_at it must read.
	want := map[string][2]time.Time{
		"192.0.2.1": {now.Add(-48 * time.Hour), now.Add(-48 * time.Hour)},
		"192.0.2.2": {now.Add(-time.Minute), now.Add(-time.Minute)},
		"192.0.2.3": {now.Add(-10 * time.Second), now.Add(-10 * time.Second)},
		"192.0.2.4": {now, now.Add(-3 * time.Hour)},
	}
	// Rows from before the migration.
	insertAllowlistRow(ctx, t, h.Conn, "192.0.2.1", want["192.0.2.1"][0], time.Time{})
	insertAllowlistRow(ctx, t, h.Conn, "192.0.2.2", want["192.0.2.2"][0], time.Time{})

	rerunMigration(ctx, t, h.Conn, migration)

	// An older api's insert, then the store's.
	insertAllowlistRow(ctx, t, h.Conn, "192.0.2.3", want["192.0.2.3"][0], time.Time{})
	insertAllowlistRow(ctx, t, h.Conn, "192.0.2.4", want["192.0.2.4"][0], want["192.0.2.4"][1])

	check := func(stage string) {
		t.Helper()
		rows, err := h.Conn.Query(ctx, `
SELECT IPv6NumToString(exporter), updated_at, enabled_changed_at
FROM exporter_allowlist FINAL`)
		if err != nil {
			t.Fatalf("%s: read exporter_allowlist: %v", stage, err)
		}
		defer func() { _ = rows.Close() }()
		seen := 0
		for rows.Next() {
			var (
				exporter         string
				updated, changed time.Time
			)
			if err := rows.Scan(&exporter, &updated, &changed); err != nil {
				t.Fatalf("%s: scan exporter_allowlist: %v", stage, err)
			}
			exporter = exporter[len("::ffff:"):]
			w, ok := want[exporter]
			if !ok {
				t.Fatalf("%s: unexpected exporter %s", stage, exporter)
			}
			seen++
			if !updated.Equal(w[0]) || !changed.Equal(w[1]) {
				t.Errorf("%s: %s updated_at = %s, enabled_changed_at = %s; want %s, %s",
					stage, exporter, updated.UTC(), changed.UTC(), w[0], w[1])
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: rows: %v", stage, err)
		}
		if seen != len(want) {
			t.Fatalf("%s: read %d rows, want %d", stage, seen, len(want))
		}
	}
	check("after the migration")

	// A merge writes the column into the parts that predate it.
	if err := h.Conn.Exec(ctx, "OPTIMIZE TABLE exporter_allowlist FINAL"); err != nil {
		t.Fatalf("optimize exporter_allowlist: %v", err)
	}
	check("after a merge")

	rerunMigration(ctx, t, h.Conn, migration)
	check("after applying the migration again")
}
