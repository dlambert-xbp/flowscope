//go:build integration

// Integration test for migration 000024: the untouched default
// exporter_silent instance moves to active_seconds 604800; anything an
// operator has touched stays as it is.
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

const seedSilentMigration = "000024_exporter_silent_seed_active_7d.sql"

// seedVersion is one alert_rule_instances row for seed_exporter_silent.
type seedVersion struct {
	params    string
	updatedAt time.Time
	updatedBy string
}

// insertSeedVersions writes rows for seed_exporter_silent through a
// batch, which keeps updated_at's milliseconds.
func insertSeedVersions(ctx context.Context, t *testing.T, conn driver.Conn, created time.Time, versions ...seedVersion) {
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
			"seed_exporter_silent", "exporter_silent", "Default · exporter_silent", uint8(1), "critical",
			`{}`, v.params, "see the runbook", `["ops"]`,
			uint8(1), created, v.updatedAt, v.updatedBy,
		); err != nil {
			t.Fatalf("append alert_rule_instances row: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send alert_rule_instances rows: %v", err)
	}
}

// latestSeed is the newest version of seed_exporter_silent and how
// many versions the table holds.
type latestSeed struct {
	params, name, severity, scope, runbook, channels, updatedBy string
	enabled, isSeed                                             uint8
	createdAt, updatedAt                                        time.Time
	versions                                                    uint64
}

func readLatestSeed(ctx context.Context, t *testing.T, conn driver.Conn) latestSeed {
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
WHERE instance_id = 'seed_exporter_silent'`).Scan(
		&s.params, &s.name, &s.severity, &s.scope, &s.runbook, &s.channels, &s.updatedBy,
		&s.enabled, &s.isSeed, &s.createdAt, &s.updatedAt, &s.versions,
	); err != nil {
		t.Fatalf("read seed_exporter_silent: %v", err)
	}
	// Same instant, same representation, so latestSeed values compare
	// with ==.
	s.createdAt, s.updatedAt = s.createdAt.UTC(), s.updatedAt.UTC()
	return s
}

func TestMigration000024_UntouchedSeedMovesToSevenDays(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)

	now := time.Now().UTC().Truncate(time.Millisecond)
	created := now.Add(-30 * 24 * time.Hour)
	const untouched = `{"active_seconds":600,"silent_seconds":60}`

	cases := []struct {
		name     string
		versions []seedVersion
		moves    bool
	}{
		{
			name:     "untouched seed",
			versions: []seedVersion{{untouched, now.Add(-time.Hour), "system"}},
			moves:    true,
		},
		{
			name:     "untouched seed, keys in another order",
			versions: []seedVersion{{`{"silent_seconds": 60, "active_seconds": 600}`, now.Add(-time.Hour), "system"}},
			moves:    true,
		},
		{
			name:     "operator saved the same values",
			versions: []seedVersion{{untouched, now.Add(-time.Hour), "alice"}},
		},
		{
			name:     "system seed with other params",
			versions: []seedVersion{{`{"active_seconds":600,"silent_seconds":120}`, now.Add(-time.Hour), "system"}},
		},
		{
			name:     "system seed with an extra param",
			versions: []seedVersion{{`{"active_seconds":600,"silent_seconds":60,"x":1}`, now.Add(-time.Hour), "system"}},
		},
		{
			name: "operator edit after the system seed",
			versions: []seedVersion{
				{untouched, now.Add(-2 * time.Hour), "system"},
				{`{"active_seconds":3600,"silent_seconds":60}`, now.Add(-time.Hour), "alice"},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			integration.MustExec(ctx, t, h.Conn, "TRUNCATE TABLE alert_rule_instances")
			insertSeedVersions(ctx, t, h.Conn, created, c.versions...)
			before := readLatestSeed(ctx, t, h.Conn)

			rerunMigration(ctx, t, h.Conn, seedSilentMigration)
			after := readLatestSeed(ctx, t, h.Conn)

			if !c.moves {
				if after != before {
					t.Fatalf("migration changed a touched seed:\nbefore %+v\nafter  %+v", before, after)
				}
				return
			}
			if after.versions != before.versions+1 {
				t.Fatalf("versions = %d, want %d", after.versions, before.versions+1)
			}
			if after.params != `{"active_seconds":604800,"silent_seconds":60}` {
				t.Errorf("params = %s, want active_seconds 604800, silent_seconds 60", after.params)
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
			rerunMigration(ctx, t, h.Conn, seedSilentMigration)
			if again := readLatestSeed(ctx, t, h.Conn); again != after {
				t.Fatalf("rerun changed the seed:\nfirst %+v\nagain %+v", after, again)
			}
		})
	}
}
