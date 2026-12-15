//go:build integration

// Integration test for migration 000032: alert_rule_instances gains a
// class column, and every row that was there before reads as "the
// template's default".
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

const alertInstanceClassMigration = "000032_alert_instance_class.sql"

// instanceClasses returns the class of the newest version of every
// rule instance.
func instanceClasses(ctx context.Context, t *testing.T, conn driver.Conn) map[string]string {
	t.Helper()
	rows, err := conn.Query(ctx, `
SELECT instance_id, argMax(class, updated_at)
FROM alert_rule_instances
GROUP BY instance_id`)
	if err != nil {
		t.Fatalf("read alert_rule_instances: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var id, class string
		if err := rows.Scan(&id, &class); err != nil {
			t.Fatalf("scan alert_rule_instances: %v", err)
		}
		out[id] = class
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read alert_rule_instances: %v", err)
	}
	return out
}

// Rows written before the migration have no class and read as ” after
// it; applying it again changes nothing, including a class an operator
// has chosen since.
func TestMigration000032_InstanceClassColumn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)

	// Put the table back the way it was before the migration: no class
	// column, and two instances written the way the old code wrote them.
	syncCtx := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"mutations_sync": 2, "alter_sync": 2}))
	integration.MustExec(ctx, t, h.Conn, "TRUNCATE TABLE alert_rule_instances")
	if err := h.Conn.Exec(syncCtx, "ALTER TABLE alert_rule_instances DROP COLUMN IF EXISTS class"); err != nil {
		t.Fatalf("drop class: %v", err)
	}
	// Whatever happens below, the column is back for the next test.
	t.Cleanup(func() {
		_ = h.Conn.Exec(context.WithoutCancel(ctx),
			"ALTER TABLE alert_rule_instances ADD COLUMN IF NOT EXISTS class LowCardinality(String) DEFAULT ''")
	})
	now := time.Now().UTC().Truncate(time.Millisecond)
	batch, err := h.Conn.PrepareBatch(ctx, `INSERT INTO alert_rule_instances
        (instance_id, template_id, name, enabled, severity,
         scope_json, params_json, runbook, channels,
         is_seed, created_at, updated_at, updated_by)`)
	if err != nil {
		t.Fatalf("prepare alert_rule_instances: %v", err)
	}
	for _, r := range []struct {
		id, template string
		seed         uint8
	}{
		{"seed_top_talker_baseline_anomaly", "top_talker_baseline_anomaly", 1},
		{"inst_old", "heavy_talker", 0},
	} {
		if err := batch.Append(
			r.id, r.template, "Default · "+r.template, uint8(1), "warning",
			`{}`, `{}`, "", `[]`,
			r.seed, now.Add(-time.Hour), now.Add(-time.Hour), "system",
		); err != nil {
			t.Fatalf("append alert_rule_instances: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send alert_rule_instances: %v", err)
	}

	rerunMigration(ctx, t, h.Conn, alertInstanceClassMigration)
	for id, class := range instanceClasses(ctx, t, h.Conn) {
		if class != "" {
			t.Errorf("%s: class = %q after the migration, want empty (the template's default)", id, class)
		}
	}
	if got := len(instanceClasses(ctx, t, h.Conn)); got != 2 {
		t.Fatalf("%d instances after the migration, want 2", got)
	}

	// An operator chooses a class, and the migration is applied again.
	insertInstanceVersion(ctx, t, h.Conn, instanceVersion{
		id: "inst_old", template: "heavy_talker", class: "anomaly", updatedAt: now, updatedBy: "alice",
	})
	rerunMigration(ctx, t, h.Conn, alertInstanceClassMigration)
	got := instanceClasses(ctx, t, h.Conn)
	if got["inst_old"] != "anomaly" || got["seed_top_talker_baseline_anomaly"] != "" {
		t.Errorf("after a second apply classes = %v, want inst_old anomaly and the seed empty", got)
	}
}
