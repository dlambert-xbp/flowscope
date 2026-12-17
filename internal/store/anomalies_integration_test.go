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
	"net/netip"
	"reflect"
	"sort"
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
	rows, total, err := store.QueryAnomalies(ctx, conn, store.AnomalyQuery{Hours: hours, Limit: limit, Offset: offset})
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

	rows, _, err := store.QueryAnomalies(ctx, h.Conn, store.AnomalyQuery{Hours: 24, Limit: 100})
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

// The anomaly list narrowed to a device, to an address, and to a
// window of its own.
func TestAnomalies_Filters(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	integration.MustExec(ctx, t, h.Conn, "TRUNCATE TABLE alert_rule_instances")

	now := time.Now().UTC().Truncate(time.Millisecond)
	at := func(minutesAgo int) time.Time { return now.Add(-time.Duration(minutesAgo) * time.Minute) }
	insertInstanceVersion(ctx, t, h.Conn,
		instanceVersion{id: "seed_" + baselineRule, template: baselineRule, updatedAt: now.Add(-30 * 24 * time.Hour)},
	)
	pair := func(exporter, src, dst string) map[string]string {
		labels := map[string]string{"src_addr": src, "dst_addr": dst}
		if exporter != "" {
			labels["exporter"] = exporter
		}
		return labels
	}
	row := func(minutesAgo int, state, scope string, labels map[string]string) alertRow {
		return alertRow{ts: at(minutesAgo), ruleID: baselineRule, instanceID: "seed_" + baselineRule, state: state, severity: "warning", scope: scope, groupKey: "g", title: scope, labels: labels}
	}
	const (
		deviceA = "192.0.2.1"
		deviceB = "192.0.2.2"
		host    = "198.51.100.7"
	)
	insertAlertRows(ctx, t, h.Conn,
		row(30, "opened", "p1", pair(deviceA, host, "203.0.113.9")),
		// The same device, written the way ClickHouse prints it, and the
		// host as the destination this time.
		row(20, "opened", "p2", pair("::ffff:"+deviceA, "198.51.100.8", host)),
		row(10, "opened", "p3", pair(deviceB, "198.51.100.9", "203.0.113.9")),
		// Recorded before the rule named a device.
		row(5, "opened", "p4", pair("", host, "203.0.113.10")),
		// Labels that are not addresses must neither match nor fail.
		row(4, "opened", "p5", pair("edge-01", "n/a", "")),
		// Opened five hours ago, ended four hours ago.
		row(300, "opened", "old", pair(deviceA, "198.51.100.20", "203.0.113.20")),
		row(240, "closed", "old", pair(deviceA, "198.51.100.20", "203.0.113.20")),
		// Opened ten hours ago and still active.
		row(600, "opened", "long", pair(deviceA, "198.51.100.21", "203.0.113.21")),
		row(1, "heartbeat", "long", pair(deviceA, "198.51.100.21", "203.0.113.21")),
	)

	addr := netip.MustParseAddr
	cases := []struct {
		name string
		q    store.AnomalyQuery
		want []string
	}{
		{name: "no filter", q: store.AnomalyQuery{Hours: 24}, want: []string{"p5", "p4", "p3", "p2", "p1", "old", "long"}},
		{name: "a device, in either written form", q: store.AnomalyQuery{Hours: 24, Exporter: addr(deviceA)}, want: []string{"p2", "p1", "old", "long"}},
		{name: "the other device", q: store.AnomalyQuery{Hours: 24, Exporter: addr(deviceB)}, want: []string{"p3"}},
		{name: "a device with none", q: store.AnomalyQuery{Hours: 24, Exporter: addr("192.0.2.9")}, want: []string{}},
		// A label that is absent or not an address parses to '::'; a
		// filter of '::' must not find it.
		{name: "the unspecified address", q: store.AnomalyQuery{Hours: 24, Exporter: addr("::")}, want: []string{}},
		{name: "an address, as source or destination", q: store.AnomalyQuery{Hours: 24, Addr: addr(host)}, want: []string{"p4", "p2", "p1"}},
		{name: "a device and an address", q: store.AnomalyQuery{Hours: 24, Exporter: addr(deviceA), Addr: addr(host)}, want: []string{"p2", "p1"}},
		{name: "a device in the last hour: opened in it, or still active", q: store.AnomalyQuery{Hours: 1, Exporter: addr(deviceA)}, want: []string{"p2", "p1", "long"}},

		// Explicit windows: whatever was active at some point inside.
		{name: "a window inside the ended one", q: store.AnomalyQuery{From: at(280), To: at(260)}, want: []string{"old", "long"}},
		{name: "a window that starts as it ends", q: store.AnomalyQuery{From: at(250), To: at(200)}, want: []string{"old", "long"}},
		{name: "a window after it ended", q: store.AnomalyQuery{From: at(230), To: at(100)}, want: []string{"long"}},
		{name: "a window that ends as it opens", q: store.AnomalyQuery{From: at(400), To: at(300)}, want: []string{"old", "long"}},
		{name: "a window before it opened", q: store.AnomalyQuery{From: at(400), To: at(310)}, want: []string{"long"}},
		{name: "a window before everything", q: store.AnomalyQuery{From: at(700), To: at(650)}, want: []string{}},
		{name: "a window with a device", q: store.AnomalyQuery{From: at(60), To: now, Exporter: addr(deviceB)}, want: []string{"p3"}},
		// Hours is not read next to a window.
		{name: "a window wins over hours", q: store.AnomalyQuery{Hours: 1, From: at(280), To: at(260)}, want: []string{"old", "long"}},
		{name: "a window ending in the future", q: store.AnomalyQuery{From: at(8), To: now.Add(time.Hour), Addr: addr(host)}, want: []string{"p4"}},
	}
	for _, c := range cases {
		c.q.Limit = 100
		rows, total, err := store.QueryAnomalies(ctx, h.Conn, c.q)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got := make([]string, 0, len(rows))
		for _, r := range rows {
			got = append(got, r.Scope)
		}
		if !reflect.DeepEqual(got, c.want) || total != uint64(len(c.want)) {
			t.Errorf("%s: %v (total %d), want %v", c.name, got, total, c.want)
		}
	}

	// The device comes back in the one form the web compares, whichever
	// way the rule wrote the label.
	rows, _, err := store.QueryAnomalies(ctx, h.Conn, store.AnomalyQuery{Hours: 24, Exporter: addr(deviceA), Limit: 100})
	if err != nil {
		t.Fatalf("QueryAnomalies: %v", err)
	}
	for _, r := range rows {
		if r.Exporter != deviceA {
			t.Errorf("%s: exporter %q, want %q", r.Scope, r.Exporter, deviceA)
		}
	}
	// A page of a filtered list still counts the whole filtered list.
	page, total, err := store.QueryAnomalies(ctx, h.Conn, store.AnomalyQuery{Hours: 24, Exporter: addr(deviceA), Limit: 1, Offset: 1})
	if err != nil {
		t.Fatalf("QueryAnomalies page: %v", err)
	}
	if len(page) != 1 || page[0].Scope != "p1" || total != 4 {
		t.Errorf("second row of the device's list = %+v (total %d), want p1 of 4", page, total)
	}
}

// A window in the past finds what was anomalous then, also when the
// same anomaly has come back since: a baseline anomaly keeps one
// identity per address pair, and alert_state holds only its newest
// occurrence. The row describes the occurrence in the window.
func TestAnomalies_PastOccurrence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	integration.MustExec(ctx, t, h.Conn, "TRUNCATE TABLE alert_rule_instances")

	now := time.Now().UTC().Truncate(time.Millisecond)
	at := func(minutesAgo int) time.Time { return now.Add(-time.Duration(minutesAgo) * time.Minute) }
	insertInstanceVersion(ctx, t, h.Conn,
		instanceVersion{id: "seed_" + baselineRule, template: baselineRule, updatedAt: now.Add(-30 * 24 * time.Hour)},
	)
	const (
		deviceA = "192.0.2.1"
		deviceB = "192.0.2.2"
	)
	on := func(exporter string) map[string]string {
		return map[string]string{"exporter": exporter, "src_addr": "198.51.100.7", "dst_addr": "203.0.113.9"}
	}
	row := func(minutesAgo int, state, scope, title string, labels map[string]string) alertRow {
		return alertRow{ts: at(minutesAgo), ruleID: baselineRule, instanceID: "seed_" + baselineRule, state: state, severity: "warning", scope: scope, groupKey: "g", title: title, labels: labels}
	}
	insertAlertRows(ctx, t, h.Conn,
		// One pair, anomalous twice: this morning on device B, ended;
		// and again now, on device A.
		row(500, "opened", "pair", "first", on(deviceB)),
		row(480, "heartbeat", "pair", "first, later", on(deviceB)),
		row(460, "closed", "pair", "first, closed", on(deviceB)),
		row(50, "opened", "pair", "second", on(deviceA)),
		row(5, "heartbeat", "pair", "second, later", on(deviceA)),
		// Opened twice with no close between, then closed.
		row(400, "opened", "twice", "twice", on(deviceA)),
		row(380, "opened", "twice", "twice, again", on(deviceA)),
		row(300, "closed", "twice", "twice, closed", on(deviceA)),
		// An alert in the same ledger is not an anomaly in any window.
		alertRow{ts: at(480), ruleID: heavyRule, instanceID: "seed_" + heavyRule, state: "opened", severity: "warning", scope: "heavy", groupKey: "g", title: "heavy", labels: on(deviceB)},
	)

	addr := netip.MustParseAddr
	query := func(what string, q store.AnomalyQuery) map[string]store.Anomaly {
		t.Helper()
		q.Limit = 100
		rows, total, err := store.QueryAnomalies(ctx, h.Conn, q)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		out := make(map[string]store.Anomaly, len(rows))
		for _, r := range rows {
			out[r.Scope] = r
		}
		if len(out) != len(rows) || total != uint64(len(rows)) {
			t.Fatalf("%s: %d rows for %d anomalies, total %d; want each once", what, len(rows), len(out), total)
		}
		return out
	}
	scopes := func(m map[string]store.Anomaly) []string {
		out := make([]string, 0, len(m))
		for s := range m {
			out = append(out, s)
		}
		sort.Strings(out)
		return out
	}
	wantScopes := func(what string, got map[string]store.Anomaly, want ...string) {
		t.Helper()
		if g := scopes(got); !reflect.DeepEqual(g, append([]string{}, want...)) {
			t.Fatalf("%s: %v, want %v", what, g, want)
		}
	}

	// Inside the first occurrence: found, and described as it was.
	morning := query("the morning", store.AnomalyQuery{From: at(490), To: at(470)})
	wantScopes("the morning", morning, "pair")
	first := morning["pair"]
	if !first.OpenedAt.Equal(at(500)) || !first.FirstOpenedAt.Equal(at(500)) || first.Active ||
		first.EndedAt == nil || !first.EndedAt.Equal(at(460)) || !first.LastActiveAt.Equal(at(460)) ||
		first.State != "closed" {
		t.Errorf("the first occurrence: opened %s (first %s), active %v, ended %v, last active %s, state %q; want %s, ended %s, closed",
			first.OpenedAt, first.FirstOpenedAt, first.Active, first.EndedAt, first.LastActiveAt, first.State, at(500), at(460))
	}
	// What the engine last said while it held, up to the window's end,
	// and the device it was on then.
	if first.Title != "first, later" || first.Exporter != deviceB {
		t.Errorf("the first occurrence reads %q on %q, want %q on %q", first.Title, first.Exporter, "first, later", deviceB)
	}
	// The same anomaly under the same id as the list gives it now.
	today := query("the last day", store.AnomalyQuery{Hours: 24})
	wantScopes("the last day", today, "pair", "twice")
	if cur := today["pair"]; cur.ID != first.ID || !cur.OpenedAt.Equal(at(50)) || !cur.Active || cur.Exporter != deviceA {
		t.Errorf("now: id %s opened %s active %v on %q; want id %s, %s, active, %q", cur.ID, cur.OpenedAt, cur.Active, cur.Exporter, first.ID, at(50), deviceA)
	}

	// The device filter is on the occurrence's device, not today's.
	wantScopes("the morning on device B", query("the morning on device B", store.AnomalyQuery{From: at(490), To: at(470), Exporter: addr(deviceB)}), "pair")
	wantScopes("the morning on device A", query("the morning on device A", store.AnomalyQuery{From: at(490), To: at(470), Exporter: addr(deviceA)}))

	// Between the two occurrences the pair was quiet.
	wantScopes("between the two", query("between the two", store.AnomalyQuery{From: at(455), To: at(60)}), "twice")
	// A window that ends as the first one opens, and one that starts
	// as it closes, both touch it.
	wantScopes("ends as it opens", query("ends as it opens", store.AnomalyQuery{From: at(600), To: at(500)}), "pair")
	wantScopes("starts as it closes", query("starts as it closes", store.AnomalyQuery{From: at(460), To: at(450)}), "pair")
	wantScopes("before either", query("before either", store.AnomalyQuery{From: at(600), To: at(501)}))

	// The second occurrence, still going.
	lately := query("lately", store.AnomalyQuery{From: at(40), To: now})
	wantScopes("lately", lately, "pair")
	if second := lately["pair"]; !second.OpenedAt.Equal(at(50)) || !second.Active || second.EndedAt != nil ||
		second.Title != "second, later" || second.Exporter != deviceA || second.State != "opened" {
		t.Errorf("the second occurrence: opened %s, active %v, ended %v, %q on %q, state %q", second.OpenedAt, second.Active, second.EndedAt, second.Title, second.Exporter, second.State)
	}
	// A window over both lists the anomaly once, as its newest
	// occurrence inside.
	both := query("over both", store.AnomalyQuery{From: at(490), To: at(40)})
	wantScopes("over both", both, "pair", "twice")
	if got := both["pair"]; !got.OpenedAt.Equal(at(50)) || got.Title != "second" {
		t.Errorf("over both: opened %s reading %q; want %s reading %q", got.OpenedAt, got.Title, at(50), "second")
	}

	// Opened twice with no close between: one occurrence from its
	// first open, found by a window between the two opens too.
	early := query("between its opens", store.AnomalyQuery{From: at(395), To: at(385)})
	wantScopes("between its opens", early, "twice")
	if got := early["twice"]; !got.OpenedAt.Equal(at(400)) || !got.FirstOpenedAt.Equal(at(400)) ||
		got.EndedAt == nil || !got.EndedAt.Equal(at(300)) || got.Title != "twice" {
		t.Errorf("between its opens: opened %s (first %s), ended %v, %q", got.OpenedAt, got.FirstOpenedAt, got.EndedAt, got.Title)
	}
	late := query("after its second open", store.AnomalyQuery{From: at(370), To: at(360)})
	wantScopes("after its second open", late, "twice")
	if got := late["twice"]; !got.OpenedAt.Equal(at(380)) || !got.FirstOpenedAt.Equal(at(400)) || got.Title != "twice, again" {
		t.Errorf("after its second open: opened %s (first %s), %q", got.OpenedAt, got.FirstOpenedAt, got.Title)
	}
}
