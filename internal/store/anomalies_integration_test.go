//go:build integration

// Integration tests for the split between alerts and anomalies
// (store.SQLAnomalyOwner): what the alert list and summary leave out,
// what the anomaly list returns, and how a rule instance's class moves
// its findings from one to the other.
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

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// instanceVersion is one alert_rule_instances row a test seeds. class
// is the operator's choice: "" leaves it to the template.
type instanceVersion struct {
	id, template, class string
	updatedAt           time.Time
	updatedBy           string
}

// insertInstanceVersion writes versions through a batch, which keeps
// updated_at's milliseconds, so a later version is the newest.
func insertInstanceVersion(ctx context.Context, t *testing.T, conn driver.Conn, versions ...instanceVersion) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO alert_rule_instances
        (instance_id, template_id, name, enabled, severity,
         scope_json, params_json, runbook, channels,
         is_seed, created_at, updated_at, updated_by, class)`)
	if err != nil {
		t.Fatalf("prepare alert_rule_instances: %v", err)
	}
	for _, v := range versions {
		by := v.updatedBy
		if by == "" {
			by = "system"
		}
		if err := batch.Append(
			v.id, v.template, v.id, uint8(1), "warning",
			`{}`, `{}`, "", `[]`,
			uint8(0), v.updatedAt, v.updatedAt, by, v.class,
		); err != nil {
			t.Fatalf("append alert_rule_instances: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send alert_rule_instances: %v", err)
	}
}

// alertScopes returns the scopes of the alerts in every state bucket
// of the alert list, in the order the list gives them.
func alertScopes(ctx context.Context, t *testing.T, conn driver.Conn) []string {
	t.Helper()
	var out []string
	for _, filter := range []string{"", "closed"} {
		for _, a := range listAlerts(ctx, t, conn, filter) {
			out = append(out, a.Scope)
		}
	}
	return out
}

// anomalyScopes returns the scopes QueryAnomalies lists, in its order,
// and its total.
func anomalyScopes(ctx context.Context, t *testing.T, conn driver.Conn, hours, limit, offset int) ([]string, uint64) {
	t.Helper()
	rows, total, err := store.QueryAnomalies(ctx, conn, hours, limit, offset)
	if err != nil {
		t.Fatalf("QueryAnomalies(%d, %d, %d): %v", hours, limit, offset, err)
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Scope)
	}
	return out, total
}

const (
	baselineRule = "top_talker_baseline_anomaly"
	heavyRule    = "heavy_talker"
)

func TestAnomalies_SplitFromAlerts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	integration.MustExec(ctx, t, h.Conn, "TRUNCATE TABLE alert_rule_instances")

	now := time.Now().UTC().Truncate(time.Millisecond)
	at := func(minutesAgo int) time.Time { return now.Add(-time.Duration(minutesAgo) * time.Minute) }
	longAgo := now.Add(-30 * 24 * time.Hour)

	insertInstanceVersion(ctx, t, h.Conn,
		// The two seeds leave the class to their template.
		instanceVersion{id: "seed_" + baselineRule, template: baselineRule, updatedAt: longAgo},
		instanceVersion{id: "seed_" + heavyRule, template: heavyRule, updatedAt: longAgo},
		// An anomaly-by-default rule an operator made an alert, and an
		// alert-by-default rule an operator made an anomaly.
		instanceVersion{id: "inst_promoted", template: baselineRule, class: "alert", updatedAt: longAgo, updatedBy: "alice"},
		instanceVersion{id: "inst_demoted", template: heavyRule, class: "anomaly", updatedAt: longAgo, updatedBy: "alice"},
		// A deleted instance: its last version is the tombstone the delete
		// wrote, and only the tombstone says anomaly. Were tombstones not
		// read, or read behind the older version, heavy_talker's default
		// would make what it fired an alert.
		instanceVersion{id: "inst_deleted", template: heavyRule, class: "", updatedAt: longAgo.Add(-time.Hour), updatedBy: "alice"},
		instanceVersion{id: "inst_deleted", template: heavyRule, class: "anomaly", updatedAt: longAgo, updatedBy: "__deleted__"},
	)
	insertAlertRows(ctx, t, h.Conn,
		// Anomalies.
		alertRow{ts: at(30), ruleID: baselineRule, instanceID: "seed_" + baselineRule, state: "opened", severity: "warning", scope: "baseline-seed", groupKey: "g", title: "baseline"},
		alertRow{ts: at(15), ruleID: heavyRule, instanceID: "inst_demoted", state: "opened", severity: "warning", scope: "heavy-demoted", groupKey: "g", title: "heavy"},
		alertRow{ts: at(17), ruleID: heavyRule, instanceID: "inst_deleted", state: "opened", severity: "warning", scope: "heavy-deleted", groupKey: "g", title: "heavy"},
		// Written before instances existed: no instance_id, so it
		// belongs to the seed of its rule.
		alertRow{ts: at(40), ruleID: baselineRule, state: "opened", severity: "warning", scope: "baseline-legacy", groupKey: "g", title: "baseline"},
		// Its instance has no row at all: the rule's template decides.
		alertRow{ts: at(20), ruleID: baselineRule, instanceID: "inst_gone", state: "opened", severity: "warning", scope: "baseline-gone", groupKey: "g", title: "baseline"},
		// Opened and closed inside the last day.
		alertRow{ts: at(120), ruleID: baselineRule, instanceID: "seed_" + baselineRule, state: "opened", severity: "warning", scope: "baseline-ended", groupKey: "g", title: "baseline"},
		alertRow{ts: at(100), ruleID: baselineRule, instanceID: "seed_" + baselineRule, state: "closed", severity: "warning", scope: "baseline-ended", groupKey: "g", title: "cleared"},
		// Opened and closed two days ago.
		alertRow{ts: at(50 * 60), ruleID: baselineRule, instanceID: "seed_" + baselineRule, state: "opened", severity: "warning", scope: "baseline-old", groupKey: "g", title: "baseline"},
		alertRow{ts: at(49 * 60), ruleID: baselineRule, instanceID: "seed_" + baselineRule, state: "closed", severity: "warning", scope: "baseline-old", groupKey: "g", title: "cleared"},
		// Opened two days ago and still open: its heartbeat is recent.
		alertRow{ts: at(48 * 60), ruleID: baselineRule, instanceID: "seed_" + baselineRule, state: "opened", severity: "warning", scope: "baseline-long", groupKey: "g", title: "baseline"},
		alertRow{ts: at(1), ruleID: baselineRule, instanceID: "seed_" + baselineRule, state: "heartbeat", severity: "warning", scope: "baseline-long", groupKey: "g", title: "baseline"},

		// Alerts.
		alertRow{ts: at(25), ruleID: heavyRule, instanceID: "seed_" + heavyRule, state: "opened", severity: "warning", scope: "heavy-seed", groupKey: "g", title: "heavy"},
		alertRow{ts: at(10), ruleID: baselineRule, instanceID: "inst_promoted", state: "opened", severity: "critical", scope: "baseline-promoted", groupKey: "g", title: "baseline"},
		alertRow{ts: at(35), ruleID: "exporter_silent", instanceID: "inst_gone_too", state: "opened", severity: "critical", scope: "192.0.2.7", groupKey: "g", title: "silent"},
		alertRow{ts: at(90), ruleID: heavyRule, instanceID: "seed_" + heavyRule, state: "opened", severity: "warning", scope: "heavy-ended", groupKey: "g", title: "heavy"},
		alertRow{ts: at(80), ruleID: heavyRule, instanceID: "seed_" + heavyRule, state: "closed", severity: "warning", scope: "heavy-ended", groupKey: "g", title: "cleared"},
	)

	// The alert list holds the alerts and none of the anomalies, in
	// any state.
	wantAlerts := []string{"baseline-promoted", "heavy-seed", "192.0.2.7", "heavy-ended"}
	if got := alertScopes(ctx, t, h.Conn); !reflect.DeepEqual(got, wantAlerts) {
		t.Fatalf("alert list = %v, want %v", got, wantAlerts)
	}
	sum, err := store.QueryAlertSummary(ctx, h.Conn)
	if err != nil {
		t.Fatalf("QueryAlertSummary: %v", err)
	}
	if want := (store.AlertSummary{OpenCritical: 2, OpenWarning: 1, ClosedLast24h: 1}); *sum != want {
		t.Errorf("summary = %+v, want %+v", *sum, want)
	}

	// The anomaly list holds the rest: newest opened first, open or
	// closed, and only what opened or was active in the window.
	wantDay := []string{"heavy-demoted", "heavy-deleted", "baseline-gone", "baseline-seed", "baseline-legacy", "baseline-ended", "baseline-long"}
	got, total := anomalyScopes(ctx, t, h.Conn, 24, 100, 0)
	if !reflect.DeepEqual(got, wantDay) || total != uint64(len(wantDay)) {
		t.Fatalf("anomalies in 24 h = %v (total %d), want %v", got, total, wantDay)
	}
	wantThreeDays := []string{"heavy-demoted", "heavy-deleted", "baseline-gone", "baseline-seed", "baseline-legacy", "baseline-ended", "baseline-long", "baseline-old"}
	if got, total := anomalyScopes(ctx, t, h.Conn, 72, 100, 0); !reflect.DeepEqual(got, wantThreeDays) || total != uint64(len(wantThreeDays)) {
		t.Fatalf("anomalies in 72 h = %v (total %d), want %v", got, total, wantThreeDays)
	}
	// The last hour: the five that opened in it, and the one that
	// opened two days ago and is still active.
	wantHour := []string{"heavy-demoted", "heavy-deleted", "baseline-gone", "baseline-seed", "baseline-legacy", "baseline-long"}
	if got, total := anomalyScopes(ctx, t, h.Conn, 1, 100, 0); !reflect.DeepEqual(got, wantHour) || total != uint64(len(wantHour)) {
		t.Fatalf("anomalies in 1 h = %v (total %d), want %v", got, total, wantHour)
	}
	// A page is a slice of the same order, and total still counts all.
	if got, total := anomalyScopes(ctx, t, h.Conn, 24, 2, 2); !reflect.DeepEqual(got, wantDay[2:4]) || total != uint64(len(wantDay)) {
		t.Fatalf("second page of two = %v (total %d), want %v (total %d)", got, total, wantDay[2:4], len(wantDay))
	}

	rows, _, err := store.QueryAnomalies(ctx, h.Conn, 24, 100, 0)
	if err != nil {
		t.Fatalf("QueryAnomalies: %v", err)
	}
	for _, r := range rows {
		switch r.Scope {
		case "baseline-ended":
			if r.Active || r.EndedAt == nil || !r.EndedAt.Equal(at(100)) {
				t.Errorf("baseline-ended: active %v, ended_at %v; want ended at %s", r.Active, r.EndedAt, at(100))
			}
			if !r.OpenedAt.Equal(at(120)) {
				t.Errorf("baseline-ended: opened_at %s, want %s", r.OpenedAt, at(120))
			}
		default:
			if !r.Active || r.EndedAt != nil {
				t.Errorf("%s: active %v, ended_at %v; want active with no end", r.Scope, r.Active, r.EndedAt)
			}
		}
	}

	// An anomaly is still an alert in the ledger: its detail reads, and
	// it can be acknowledged and closed by id.
	var seedAnomaly store.Anomaly
	for _, r := range rows {
		if r.Scope == "baseline-seed" {
			seedAnomaly = r
		}
	}
	if d, err := store.QueryAlertDetail(ctx, h.Conn, seedAnomaly.ID); err != nil || d.Alert.Scope != "baseline-seed" {
		t.Fatalf("QueryAlertDetail of an anomaly: %v (%+v)", err, d)
	}
	if err := store.AckAlert(ctx, h.Conn, seedAnomaly.ID, "alice"); err != nil {
		t.Fatalf("AckAlert of an anomaly: %v", err)
	}
	if err := store.CloseAlert(ctx, h.Conn, seedAnomaly.ID, "alice"); err != nil {
		t.Fatalf("CloseAlert of an anomaly: %v", err)
	}
	if got := alertScopes(ctx, t, h.Conn); !reflect.DeepEqual(got, wantAlerts) {
		t.Fatalf("alert list after closing an anomaly = %v, want %v", got, wantAlerts)
	}

	// Two versions written in the same second, as two quick edits in
	// Settings are (the settings store writes updated_at to the whole
	// second): the one written last is the instance's class. Here the
	// first would make heavy-demoted an alert and the second, a delete,
	// keeps it an anomaly. Two inserts, so the order is the order they
	// were written in.
	sameSecond := now.Add(-time.Minute).Truncate(time.Second)
	insertInstanceVersion(ctx, t, h.Conn,
		instanceVersion{id: "inst_demoted", template: heavyRule, class: "alert", updatedAt: sameSecond, updatedBy: "alice"},
	)
	insertInstanceVersion(ctx, t, h.Conn,
		instanceVersion{id: "inst_demoted", template: heavyRule, class: "anomaly", updatedAt: sameSecond, updatedBy: "__deleted__"},
	)
	if got := alertScopes(ctx, t, h.Conn); !reflect.DeepEqual(got, wantAlerts) {
		t.Fatalf("alert list after two versions of the demoted instance in one second = %v, want %v", got, wantAlerts)
	}
	if got, total := anomalyScopes(ctx, t, h.Conn, 24, 100, 0); !reflect.DeepEqual(got, wantDay) || total != uint64(len(wantDay)) {
		t.Fatalf("anomalies after two versions of the demoted instance in one second = %v (total %d), want %v", got, total, wantDay)
	}

	// Changing an instance's class moves what it has fired, both ways:
	// the promoted rule goes back to its template's default, and the
	// heavy-talker seed is made an anomaly.
	insertInstanceVersion(ctx, t, h.Conn,
		instanceVersion{id: "inst_promoted", template: baselineRule, class: "", updatedAt: now, updatedBy: "bob"},
		instanceVersion{id: "seed_" + heavyRule, template: heavyRule, class: "anomaly", updatedAt: now, updatedBy: "bob"},
	)
	if got, want := alertScopes(ctx, t, h.Conn), []string{"192.0.2.7"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("alert list after the class changes = %v, want %v", got, want)
	}
	wantMoved := []string{"baseline-promoted", "heavy-demoted", "heavy-deleted", "baseline-gone", "heavy-seed", "baseline-seed", "baseline-legacy", "heavy-ended", "baseline-ended", "baseline-long"}
	if got, total := anomalyScopes(ctx, t, h.Conn, 24, 100, 0); !reflect.DeepEqual(got, wantMoved) || total != uint64(len(wantMoved)) {
		t.Fatalf("anomalies after the class changes = %v (total %d), want %v", got, total, wantMoved)
	}
	sum, err = store.QueryAlertSummary(ctx, h.Conn)
	if err != nil {
		t.Fatalf("QueryAlertSummary: %v", err)
	}
	if want := (store.AlertSummary{OpenCritical: 1}); *sum != want {
		t.Errorf("summary after the class changes = %+v, want %+v", *sum, want)
	}
}
