//go:build integration

// Integration test for migration 000031: alert state is read from
// alert_state_agg, which a materialized view keeps from alert_events
// and the migration backfills from the ledger that already exists.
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

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

const alertStateAggMigration = "000031_alert_state_agg.sql"

// alertFacts is what a test compares of an alert between two reads.
type alertFacts struct {
	State, Severity, Title, Actor, RuleID string
	OpenedAt, FirstOpenedAt, LastActiveAt time.Time
}

func alertFactsByScope(ctx context.Context, t *testing.T, h *integration.ClickHouseHandle) map[string]alertFacts {
	t.Helper()
	out := map[string]alertFacts{}
	for _, filter := range []string{"open", "acknowledged", "closed"} {
		for _, a := range listAlerts(ctx, t, h.Conn, filter) {
			out[a.Scope+"/"+a.InstanceID] = alertFacts{
				State: a.State, Severity: a.Severity, Title: a.Title, Actor: a.Actor, RuleID: a.RuleID,
				OpenedAt: a.OpenedAt.UTC(), FirstOpenedAt: a.FirstOpenedAt.UTC(), LastActiveAt: a.LastActiveAt.UTC(),
			}
		}
	}
	return out
}

// A ledger that was written before the migration reads the same after
// it; applying the migration twice changes nothing; and rows written
// afterwards reach the state through the view.
func TestMigration000031_AlertStateFromBackfillAndView(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC().Truncate(time.Millisecond)
	at := func(minutesAgo int) time.Time { return now.Add(-time.Duration(minutesAgo) * time.Minute) }
	insertAlertRows(ctx, t, h.Conn,
		// Open, with heartbeats that carry a newer title.
		alertRow{ts: at(60), ruleID: "exporter_silent", state: "opened", scope: "192.0.2.1", groupKey: "g", title: "silent"},
		alertRow{ts: at(30), ruleID: "exporter_silent", state: "heartbeat", scope: "192.0.2.1", groupKey: "g", title: "silent, still"},
		// Acknowledged by an operator.
		alertRow{ts: at(50), ruleID: "exporter_silent", state: "opened", scope: "192.0.2.2", groupKey: "g", title: "silent"},
		alertRow{ts: at(40), ruleID: "exporter_silent", state: "acknowledged", actor: "alice", scope: "192.0.2.2", groupKey: "g", title: "silent"},
		// Opened twice with no close between, then closed by the engine.
		alertRow{ts: at(55), ruleID: "device_cpu_high", instanceID: "inst_a", state: "opened", severity: "warning", scope: "192.0.2.3 · CPU", groupKey: "cpu_192.0.2.3_CPU", title: "cpu"},
		alertRow{ts: at(45), ruleID: "device_cpu_high", instanceID: "inst_a", state: "opened", severity: "warning", scope: "192.0.2.3 · CPU", groupKey: "cpu_192.0.2.3_CPU", title: "cpu"},
		alertRow{ts: at(20), ruleID: "device_cpu_high", instanceID: "inst_a", state: "closed", severity: "warning", scope: "192.0.2.3 · CPU", groupKey: "cpu_192.0.2.3_CPU", title: "cleared"},
		// Operator rows only: never an alert.
		alertRow{ts: at(10), ruleID: "exporter_silent", state: "closed", actor: "bob", scope: "192.0.2.9", groupKey: "g", title: "phantom"},
	)

	// The view has already seen these rows. Empty the state table so the
	// ledger looks the way it does on an install that predates 000031.
	integration.MustExec(ctx, t, h.Conn, "TRUNCATE TABLE alert_state_agg")
	if got := alertFactsByScope(ctx, t, h); len(got) != 0 {
		t.Fatalf("state table emptied but alerts still read: %+v", got)
	}

	rerunMigration(ctx, t, h.Conn, alertStateAggMigration)
	want := map[string]alertFacts{
		"192.0.2.1/seed_exporter_silent": {State: "opened", Severity: "critical", Title: "silent, still", Actor: "engine", RuleID: "exporter_silent", OpenedAt: at(60), FirstOpenedAt: at(60), LastActiveAt: at(30)},
		"192.0.2.2/seed_exporter_silent": {State: "acknowledged", Severity: "critical", Title: "silent", Actor: "alice", RuleID: "exporter_silent", OpenedAt: at(50), FirstOpenedAt: at(50), LastActiveAt: at(40)},
		"192.0.2.3 · CPU/inst_a":         {State: "closed", Severity: "warning", Title: "cpu", Actor: "engine", RuleID: "device_cpu_high", OpenedAt: at(45), FirstOpenedAt: at(45), LastActiveAt: at(20)},
	}
	backfilled := alertFactsByScope(ctx, t, h)
	if !reflect.DeepEqual(backfilled, want) {
		t.Fatalf("after backfill:\n got %+v\nwant %+v", backfilled, want)
	}

	// Applied a second time, every ledger row is counted twice. The
	// state read from it must not move.
	rerunMigration(ctx, t, h.Conn, alertStateAggMigration)
	if again := alertFactsByScope(ctx, t, h); !reflect.DeepEqual(again, want) {
		t.Fatalf("after a second apply:\n got %+v\nwant %+v", again, want)
	}

	// Rows written from now on arrive through the view: the open alert
	// closes, and a new one opens.
	insertAlertRows(ctx, t, h.Conn,
		alertRow{ts: now, ruleID: "exporter_silent", state: "closed", scope: "192.0.2.1", groupKey: "g", title: "cleared"},
		alertRow{ts: now, ruleID: "exporter_silent", state: "opened", scope: "192.0.2.4", groupKey: "g", title: "silent"},
	)
	want["192.0.2.1/seed_exporter_silent"] = alertFacts{State: "closed", Severity: "critical", Title: "silent, still", Actor: "engine", RuleID: "exporter_silent", OpenedAt: at(60), FirstOpenedAt: at(60), LastActiveAt: now}
	want["192.0.2.4/seed_exporter_silent"] = alertFacts{State: "opened", Severity: "critical", Title: "silent", Actor: "engine", RuleID: "exporter_silent", OpenedAt: now, FirstOpenedAt: now, LastActiveAt: now}
	if live := alertFactsByScope(ctx, t, h); !reflect.DeepEqual(live, want) {
		t.Fatalf("after rows through the view:\n got %+v\nwant %+v", live, want)
	}

	// Merging the parts of the state table changes nothing either.
	integration.MustExec(ctx, t, h.Conn, "OPTIMIZE TABLE alert_state_agg FINAL")
	if merged := alertFactsByScope(ctx, t, h); !reflect.DeepEqual(merged, want) {
		t.Fatalf("after merging parts:\n got %+v\nwant %+v", merged, want)
	}

	// The summary reads the same state.
	sum, err := store.QueryAlertSummary(ctx, h.Conn)
	if err != nil {
		t.Fatalf("QueryAlertSummary: %v", err)
	}
	if sum.OpenCritical != 1 || sum.Acknowledged != 1 || sum.ClosedLast24h != 2 {
		t.Errorf("summary = %+v; want 1 open critical, 1 acknowledged, 2 closed", sum)
	}
}
