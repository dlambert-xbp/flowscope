//go:build integration

// Integration test for migration 000027: the untouched heavy_talker
// seed moves from 1 GiB to 100 GiB; a seed anyone has edited does not.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/test/integration"
)

const seedHeavyTalkerMigration = "000027_heavy_talker_seed_100gib.sql"

func insertHeavyTalkerSeed(ctx context.Context, t *testing.T, conn driver.Conn, created time.Time, versions ...seedVersion) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO alert_rule_instances
        (instance_id, template_id, name, enabled, severity,
         scope_json, params_json, runbook, channels,
         is_seed, created_at, updated_at, updated_by)`)
	if err != nil {
		t.Fatalf("prepare alert_rule_instances batch: %v", err)
	}
	for _, v := range versions {
		if err := batch.Append(
			"seed_heavy_talker", "heavy_talker", "Default · heavy_talker", uint8(1), "warning",
			`{}`, v.params, "heavy-talker.md", `["ops"]`,
			uint8(1), created, v.updatedAt, v.updatedBy,
		); err != nil {
			t.Fatalf("append alert_rule_instances row: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send alert_rule_instances rows: %v", err)
	}
}

func readHeavyTalkerSeed(ctx context.Context, t *testing.T, conn driver.Conn) latestSeed {
	t.Helper()
	var s latestSeed
	if err := conn.QueryRow(ctx, `
SELECT
    argMax(params_json, updated_at),
    argMax(name, updated_at),
    argMax(severity, updated_at),
    argMax(scope_json, updated_at),
    argMax(runbook, updated_at),
    argMax(channels, updated_at),
    argMax(updated_by, updated_at),
    argMax(enabled, updated_at),
    argMax(is_seed, updated_at),
    argMax(created_at, updated_at),
    max(updated_at),
    count()
FROM alert_rule_instances
WHERE instance_id = 'seed_heavy_talker'`).Scan(
		&s.params, &s.name, &s.severity, &s.scope, &s.runbook, &s.channels, &s.updatedBy,
		&s.enabled, &s.isSeed, &s.createdAt, &s.updatedAt, &s.versions,
	); err != nil {
		t.Fatalf("read seed_heavy_talker: %v", err)
	}
	s.createdAt, s.updatedAt = s.createdAt.UTC(), s.updatedAt.UTC()
	return s
}

func TestMigration000027_UntouchedHeavyTalkerSeedMovesTo100GiB(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)

	now := time.Now().UTC().Truncate(time.Millisecond)
	created := now.Add(-30 * 24 * time.Hour)
	const (
		untouched = `{"bytes_threshold":1073741824,"window_seconds":300}`
		moved     = `{"bytes_threshold":107374182400,"window_seconds":300}`
	)

	cases := []struct {
		name     string
		versions []seedVersion
		moves    bool
	}{
		{"untouched seed", []seedVersion{{untouched, now.Add(-time.Hour), "system"}}, true},
		{"untouched seed, keys in another order", []seedVersion{{`{"window_seconds": 300, "bytes_threshold": 1073741824}`, now.Add(-time.Hour), "system"}}, true},
		{"operator saved the same values", []seedVersion{{untouched, now.Add(-time.Hour), "alice"}}, false},
		{"system seed with another threshold", []seedVersion{{`{"bytes_threshold":5368709120,"window_seconds":300}`, now.Add(-time.Hour), "system"}}, false},
		{"system seed with another window", []seedVersion{{`{"bytes_threshold":1073741824,"window_seconds":600}`, now.Add(-time.Hour), "system"}}, false},
		{"system seed with an extra param", []seedVersion{{`{"bytes_threshold":1073741824,"window_seconds":300,"x":1}`, now.Add(-time.Hour), "system"}}, false},
		{"operator edit after the system seed", []seedVersion{
			{untouched, now.Add(-2 * time.Hour), "system"},
			{`{"bytes_threshold":2147483648,"window_seconds":300}`, now.Add(-time.Hour), "alice"},
		}, false},
		{"already at the new default", []seedVersion{{moved, now.Add(-time.Hour), "system"}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			integration.MustExec(ctx, t, h.Conn, "TRUNCATE TABLE alert_rule_instances")
			insertHeavyTalkerSeed(ctx, t, h.Conn, created, c.versions...)
			before := readHeavyTalkerSeed(ctx, t, h.Conn)

			rerunMigration(ctx, t, h.Conn, seedHeavyTalkerMigration)
			after := readHeavyTalkerSeed(ctx, t, h.Conn)

			if !c.moves {
				if after != before {
					t.Fatalf("migration changed a seed it should leave alone:\nbefore %+v\nafter  %+v", before, after)
				}
				return
			}
			if after.versions != before.versions+1 {
				t.Fatalf("versions = %d, want %d", after.versions, before.versions+1)
			}
			if after.params != moved {
				t.Errorf("params = %s, want %s", after.params, moved)
			}
			if !after.updatedAt.After(before.updatedAt) {
				t.Errorf("updated_at = %s, not after %s", after.updatedAt, before.updatedAt)
			}
			// Every other column is carried over.
			want := before
			want.params, want.updatedAt, want.versions = after.params, after.updatedAt, after.versions
			if after != want {
				t.Errorf("new version differs beyond params and updated_at:\nbefore %+v\nafter  %+v", before, after)
			}

			// Applying it again inserts nothing.
			rerunMigration(ctx, t, h.Conn, seedHeavyTalkerMigration)
			if again := readHeavyTalkerSeed(ctx, t, h.Conn); again != after {
				t.Fatalf("rerun changed the seed:\nfirst %+v\nagain %+v", after, again)
			}
		})
	}
}
