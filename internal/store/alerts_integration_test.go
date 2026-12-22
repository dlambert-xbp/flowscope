//go:build integration

// Integration tests for the alert read and write paths over
// alert_events: the state AlertStateCTE derives (list, summary,
// detail) and the ack / close transitions.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// alertRow is one alert_events row a test seeds.
type alertRow struct {
	ts                               time.Time
	ruleID, instanceID, state, actor string
	severity, scope, groupKey, title string
	// labels are stored as given; nil stores none.
	labels map[string]string
}

func insertAlertRows(ctx context.Context, t *testing.T, conn driver.Conn, rows ...alertRow) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO alert_events
        (ts, rule_id, instance_id, severity, state, scope, group_key, title, body, runbook, actor, labels)`)
	if err != nil {
		t.Fatalf("prepare alert_events: %v", err)
	}
	for _, r := range rows {
		sev := r.severity
		if sev == "" {
			sev = "critical"
		}
		actor := r.actor
		if actor == "" {
			actor = "engine"
		}
		labels := r.labels
		if labels == nil {
			labels = map[string]string{}
		}
		if err := batch.Append(
			r.ts, r.ruleID, r.instanceID, sev, r.state, r.scope, r.groupKey,
			r.title, "", "", actor, labels,
		); err != nil {
			t.Fatalf("append alert_events: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send alert_events: %v", err)
	}
}

func listAlerts(ctx context.Context, t *testing.T, conn driver.Conn, filter string) []store.Alert {
	t.Helper()
	alerts, err := store.QueryAlerts(ctx, conn, filter)
	if err != nil {
		t.Fatalf("QueryAlerts(%q): %v", filter, err)
	}
	return alerts
}

// byScope indexes alerts by scope + "/" + instance_id.
func byScope(alerts []store.Alert) map[string]store.Alert {
	out := make(map[string]store.Alert, len(alerts))
	for _, a := range alerts {
		out[a.Scope+"/"+a.InstanceID] = a
	}
	return out
}

func TestAlerts_StateFromTransitions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	t0 := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Hour)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	insertAlertRows(ctx, t, h.Conn,
		// acked: a legacy ack (instance_id '') merges into the seed
		// instance's alert by time; later heartbeats don't undo it.
		alertRow{ts: at(0), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: "opened", scope: "acked", groupKey: "acked", title: "acked fired"},
		alertRow{ts: at(1), ruleID: "exporter_silent", instanceID: "", state: "acknowledged", actor: "alice", scope: "acked", groupKey: "acked", title: "acked fired"},
		alertRow{ts: at(5), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: "heartbeat", scope: "acked", groupKey: "acked", title: "acked fired"},
		// heartbeats only (the opened row aged out): open.
		alertRow{ts: at(10), ruleID: "heavy_talker", instanceID: "seed_heavy_talker", state: "heartbeat", severity: "warning", scope: "beats", groupKey: "beats", title: "beats"},
		alertRow{ts: at(15), ruleID: "heavy_talker", instanceID: "seed_heavy_talker", state: "heartbeat", severity: "warning", scope: "beats", groupKey: "beats", title: "beats"},
		// two instances of one template, same scope and group_key: two
		// alerts. inst_b's close row was written by the old engine with
		// rule_id ''.
		alertRow{ts: at(20), ruleID: "heavy_talker", instanceID: "inst_a", state: "opened", severity: "info", scope: "twin", groupKey: "g", title: "twin a"},
		alertRow{ts: at(21), ruleID: "heavy_talker", instanceID: "inst_b", state: "opened", scope: "twin", groupKey: "g", title: "twin b"},
		alertRow{ts: at(22), ruleID: "", instanceID: "inst_b", state: "closed", scope: "twin", groupKey: "g", title: "auto-closed: condition cleared"},
		// re-opened: closed, then a new episode.
		alertRow{ts: at(30), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: "opened", scope: "again", groupKey: "again", title: "again"},
		alertRow{ts: at(31), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: "closed", scope: "again", groupKey: "again", title: "auto-closed: condition cleared"},
		alertRow{ts: at(40), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: "opened", scope: "again", groupKey: "again", title: "again"},
		// manually closed while violating, then heartbeats from an old
		// engine: still closed.
		alertRow{ts: at(50), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: "opened", scope: "shut", groupKey: "shut", title: "shut"},
		alertRow{ts: at(51), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: "closed", actor: "bob", scope: "shut", groupKey: "shut", title: "shut"},
		alertRow{ts: at(52), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: "heartbeat", scope: "shut", groupKey: "shut", title: "shut"},
		// closed more than 24 hours ago: in no list.
		alertRow{ts: t0.Add(-48 * time.Hour), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: "opened", scope: "old", groupKey: "old", title: "old"},
		alertRow{ts: t0.Add(-47 * time.Hour), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: "closed", scope: "old", groupKey: "old", title: "auto-closed: condition cleared"},
	)

	all := byScope(append(listAlerts(ctx, t, h.Conn, ""), listAlerts(ctx, t, h.Conn, "closed")...))
	want := map[string]struct {
		state, actor, ruleID, title string
		openedAt                    time.Time
	}{
		"acked/seed_exporter_silent": {"acknowledged", "alice", "exporter_silent", "acked fired", at(0)},
		"beats/seed_heavy_talker":    {"opened", "engine", "heavy_talker", "beats", at(10)},
		"twin/inst_a":                {"opened", "engine", "heavy_talker", "twin a", at(20)},
		"twin/inst_b":                {"closed", "engine", "heavy_talker", "twin b", at(21)},
		"again/seed_exporter_silent": {"opened", "engine", "exporter_silent", "again", at(40)},
		"shut/seed_exporter_silent":  {"closed", "bob", "exporter_silent", "shut", at(50)},
	}
	if len(all) != len(want) {
		t.Fatalf("listed %d alerts, want %d: %+v", len(all), len(want), all)
	}
	for k, w := range want {
		a, ok := all[k]
		if !ok {
			t.Errorf("%s: not listed", k)
			continue
		}
		if a.State != w.state || a.Actor != w.actor || a.RuleID != w.ruleID || a.Title != w.title || !a.OpenedAt.Equal(w.openedAt) {
			t.Errorf("%s: state %q actor %q rule %q title %q opened %s; want %q %q %q %q %s",
				k, a.State, a.Actor, a.RuleID, a.Title, a.OpenedAt.UTC(), w.state, w.actor, w.ruleID, w.title, w.openedAt)
		}
	}
	if all["twin/inst_a"].ID == all["twin/inst_b"].ID {
		t.Error("two instances with the same scope and group_key share an alert id")
	}
	if got := all["beats/seed_heavy_talker"].LastActiveAt; !got.Equal(at(15)) {
		t.Errorf("heartbeat-only alert last_active_at = %s, want %s", got.UTC(), at(15))
	}

	// The filters and the summary count the same way.
	for filter, n := range map[string]int{"": 4, "open": 3, "acknowledged": 1, "closed": 2} {
		if got := len(listAlerts(ctx, t, h.Conn, filter)); got != n {
			t.Errorf("QueryAlerts(%q) = %d alerts, want %d", filter, got, n)
		}
	}
	for _, a := range listAlerts(ctx, t, h.Conn, "") {
		if a.State == "heartbeat" {
			t.Errorf("%s listed with state heartbeat", a.Scope)
		}
	}
	s, err := store.QueryAlertSummary(ctx, h.Conn)
	if err != nil {
		t.Fatalf("QueryAlertSummary: %v", err)
	}
	wantSummary := store.AlertSummary{OpenCritical: 1, OpenWarning: 1, OpenInfo: 1, Acknowledged: 1, ClosedLast24h: 2}
	if *s != wantSummary {
		t.Errorf("summary = %+v, want %+v", *s, wantSummary)
	}
}

func TestAlerts_AckAndCloseTransitions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	// The opened row is a few seconds in the future, as when the
	// engine's clock runs ahead of the api's: the ack must still sort
	// after it.
	opened := time.Now().UTC().Truncate(time.Millisecond).Add(5 * time.Second)
	insertAlertRows(ctx, t, h.Conn,
		alertRow{ts: opened, ruleID: "heavy_talker", instanceID: "inst_a", state: "opened", scope: "s", groupKey: "g", title: "fired"},
	)
	a := listAlerts(ctx, t, h.Conn, "open")[0]

	if err := store.AckAlert(ctx, h.Conn, "ffffffffffffffff", "alice"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ack of an unknown id: err = %v, want ErrNotFound", err)
	}
	if err := store.AckAlert(ctx, h.Conn, a.ID, "alice"); err != nil {
		t.Fatalf("ack: %v", err)
	}
	acked := listAlerts(ctx, t, h.Conn, "acknowledged")
	if len(acked) != 1 || acked[0].ID != a.ID || acked[0].Actor != "alice" {
		t.Fatalf("acknowledged list = %+v, want %s by alice", acked, a.ID)
	}
	if err := store.AckAlert(ctx, h.Conn, a.ID, "alice"); !errors.Is(err, store.ErrAlertNotOpen) {
		t.Fatalf("second ack: err = %v, want ErrAlertNotOpen", err)
	}
	if err := store.CloseAlert(ctx, h.Conn, a.ID, "bob"); err != nil {
		t.Fatalf("close of an acknowledged alert: %v", err)
	}
	if err := store.CloseAlert(ctx, h.Conn, a.ID, "bob"); !errors.Is(err, store.ErrAlertNotOpen) {
		t.Fatalf("second close: err = %v, want ErrAlertNotOpen", err)
	}
	if err := store.AckAlert(ctx, h.Conn, a.ID, "bob"); !errors.Is(err, store.ErrAlertNotOpen) {
		t.Fatalf("ack of a closed alert: err = %v, want ErrAlertNotOpen", err)
	}
	closed := listAlerts(ctx, t, h.Conn, "closed")
	if len(closed) != 1 || closed[0].ID != a.ID || closed[0].Actor != "bob" || closed[0].Title != "fired" {
		t.Fatalf("closed list = %+v, want %s closed by bob, title kept", closed, a.ID)
	}

	// The operator rows carry the alert's owner and rule, and sort after
	// what they answer.
	rows, err := h.Conn.Query(ctx, `
SELECT ts, state, rule_id, instance_id, actor
FROM alert_events
WHERE actor != 'engine'
ORDER BY ts`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	prev := opened
	var states []string
	for rows.Next() {
		var (
			ts                               time.Time
			state, ruleID, instanceID, actor string
		)
		if err := rows.Scan(&ts, &state, &ruleID, &instanceID, &actor); err != nil {
			t.Fatal(err)
		}
		if ruleID != "heavy_talker" || instanceID != "inst_a" {
			t.Errorf("%s row by %s: rule_id %q, instance_id %q; want heavy_talker, inst_a", state, actor, ruleID, instanceID)
		}
		if !ts.After(prev) {
			t.Errorf("%s row at %s does not sort after %s", state, ts.UTC(), prev)
		}
		prev = ts
		states = append(states, state)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(states) != 2 || states[0] != "acknowledged" || states[1] != "closed" {
		t.Fatalf("operator rows = %v, want [acknowledged closed]", states)
	}
}

func TestAlerts_DetailTimelineIsTheCurrentEpisode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	t0 := time.Now().UTC().Truncate(time.Second).Add(-24 * time.Hour)
	row := func(ts time.Time, state, actor string) alertRow {
		return alertRow{ts: ts, ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: state, actor: actor, scope: "s", groupKey: "s", title: state}
	}
	// Episode 1 ends at t0+1h. Episode 2 opens 300ms later, in the same
	// second, so a timeline bound truncated to the second would pull in
	// episode 1's close.
	closedAt := t0.Add(time.Hour)
	rows := []alertRow{
		row(t0, "opened", ""),
		row(closedAt, "closed", ""),
	}
	opened := closedAt.Add(300 * time.Millisecond)
	rows = append(rows, row(opened, "opened", ""))
	for i := 1; i <= 300; i++ {
		rows = append(rows, row(opened.Add(time.Duration(i)*time.Minute), "heartbeat", ""))
	}
	rows = append(rows, row(opened.Add(90*time.Second), "acknowledged", "alice"))
	insertAlertRows(ctx, t, h.Conn, rows...)

	a := listAlerts(ctx, t, h.Conn, "acknowledged")[0]
	d, err := store.QueryAlertDetail(ctx, h.Conn, a.ID)
	if err != nil {
		t.Fatalf("QueryAlertDetail: %v", err)
	}
	if d.Alert.State != "acknowledged" || !d.Alert.OpenedAt.Equal(opened) {
		t.Fatalf("detail alert state %q opened %s, want acknowledged, %s", d.Alert.State, d.Alert.OpenedAt.UTC(), opened)
	}
	if len(d.Timeline) != 200 {
		t.Fatalf("timeline = %d rows, want the cap of 200", len(d.Timeline))
	}
	if first := d.Timeline[0]; first.State != "opened" || !first.Ts.Equal(opened) {
		t.Fatalf("timeline starts with %s at %s, want this episode's opened row at %s", first.State, first.Ts.UTC(), opened)
	}
	var acks, heartbeats int
	for i, ev := range d.Timeline {
		if i > 0 && ev.Ts.Before(d.Timeline[i-1].Ts) {
			t.Fatalf("timeline not oldest first at %d", i)
		}
		switch ev.State {
		case "acknowledged":
			acks++
		case "heartbeat":
			heartbeats++
		case "closed":
			t.Fatalf("timeline holds the previous episode's close at %s", ev.Ts.UTC())
		}
	}
	if acks != 1 || heartbeats != 198 {
		t.Fatalf("timeline: %d acks, %d heartbeats; want 1, 198 (every transition kept)", acks, heartbeats)
	}
	// The heartbeats kept are the newest.
	if last := d.Timeline[len(d.Timeline)-1]; !last.Ts.Equal(opened.Add(300 * time.Minute)) {
		t.Fatalf("timeline ends at %s, want the newest heartbeat %s", last.Ts.UTC(), opened.Add(300*time.Minute))
	}

	if _, err := store.QueryAlertDetail(ctx, h.Conn, "ffffffffffffffff"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("detail of an unknown id: err = %v, want ErrNotFound", err)
	}
}

// Keys made of operator rows only are not alerts, and an ack that lands
// after the engine closed the episode does not bring it back.
func TestAlerts_OperatorOnlyKeysAndLateAcks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	t0 := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	insertAlertRows(ctx, t, h.Conn,
		// The pre-instance api acked an inst_ alert: instance_id '' and
		// the template as rule_id, so the row bridges to
		// seed_heavy_talker, which never fired for this scope.
		alertRow{ts: at(0), ruleID: "heavy_talker", instanceID: "inst_x", state: "opened", scope: "phantom", groupKey: "g", title: "fired"},
		alertRow{ts: at(1), ruleID: "heavy_talker", instanceID: "", state: "acknowledged", actor: "alice", scope: "phantom", groupKey: "g", title: "fired"},
		alertRow{ts: at(2), ruleID: "heavy_talker", instanceID: "", state: "closed", actor: "alice", scope: "phantom2", groupKey: "g", title: "fired"},
		// ...and acked the old engine's rule_id '' close group.
		alertRow{ts: at(3), ruleID: "", instanceID: "", state: "acknowledged", actor: "alice", scope: "phantom3", groupKey: "g", title: "x"},
		// The engine closed the episode; an ack landed after it.
		alertRow{ts: at(10), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: "opened", scope: "late", groupKey: "late", title: "late"},
		alertRow{ts: at(11), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: "closed", scope: "late", groupKey: "late", title: "auto-closed: condition cleared"},
		alertRow{ts: at(11).Add(200 * time.Millisecond), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: "acknowledged", actor: "bob", scope: "late", groupKey: "late", title: "late"},
	)

	all := byScope(append(listAlerts(ctx, t, h.Conn, ""), listAlerts(ctx, t, h.Conn, "closed")...))
	if len(all) != 2 {
		t.Fatalf("listed %d alerts, want 2 (inst_x's and late): %+v", len(all), all)
	}
	if a := all["phantom/inst_x"]; a.State != "opened" {
		t.Errorf("inst_x alert state %q, want opened (the legacy ack belongs to no alert)", a.State)
	}
	late, ok := all["late/seed_exporter_silent"]
	if !ok || late.State != "closed" || late.Actor != "engine" {
		t.Fatalf("late-acked alert: listed %v, state %q by %q; want closed by engine", ok, late.State, late.Actor)
	}
	if err := store.AckAlert(ctx, h.Conn, late.ID, "carol"); !errors.Is(err, store.ErrAlertNotOpen) {
		t.Fatalf("ack of the closed alert: err = %v, want ErrAlertNotOpen", err)
	}
	s, err := store.QueryAlertSummary(ctx, h.Conn)
	if err != nil {
		t.Fatalf("QueryAlertSummary: %v", err)
	}
	if want := (store.AlertSummary{OpenCritical: 1, ClosedLast24h: 1}); *s != want {
		t.Errorf("summary = %+v, want %+v", *s, want)
	}
}

// first_opened_at is the oldest open since the alert was last closed:
// an engine close and an operator's close both restart it, opens with
// no close between them do not, and without an opened row it is
// opened_at.
func TestAlerts_FirstOpenedAt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	t0 := time.Now().UTC().Truncate(time.Millisecond).Add(-3 * time.Hour)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	const rule, inst = "exporter_silent", "seed_exporter_silent"
	insertAlertRows(ctx, t, h.Conn,
		// once: a single open.
		alertRow{ts: at(0), ruleID: rule, instanceID: inst, state: "opened", scope: "once", groupKey: "once", title: "once"},
		// twice: two opens with no close between them.
		alertRow{ts: at(2), ruleID: rule, instanceID: inst, state: "opened", scope: "twice", groupKey: "twice", title: "twice"},
		alertRow{ts: at(5), ruleID: rule, instanceID: inst, state: "opened", scope: "twice", groupKey: "twice", title: "twice"},
		// reopened: an operator closed it, the engine opened it again.
		// The open before the operator's close is an earlier episode.
		alertRow{ts: at(10), ruleID: rule, instanceID: inst, state: "opened", scope: "reopened", groupKey: "reopened", title: "reopened"},
		alertRow{ts: at(20), ruleID: rule, instanceID: inst, state: "closed", actor: "bob", scope: "reopened", groupKey: "reopened", title: "reopened"},
		alertRow{ts: at(30), ruleID: rule, instanceID: inst, state: "opened", scope: "reopened", groupKey: "reopened", title: "reopened"},
		alertRow{ts: at(31), ruleID: rule, instanceID: "", state: "acknowledged", actor: "bob", scope: "reopened", groupKey: "reopened", title: "reopened"},
		// cleared: the engine closed it, then two opens around an
		// operator's close. Only the open after the last close counts.
		alertRow{ts: at(40), ruleID: rule, instanceID: inst, state: "opened", scope: "cleared", groupKey: "cleared", title: "cleared"},
		alertRow{ts: at(41), ruleID: rule, instanceID: inst, state: "closed", scope: "cleared", groupKey: "cleared", title: "auto-closed: condition cleared"},
		alertRow{ts: at(50), ruleID: rule, instanceID: inst, state: "opened", scope: "cleared", groupKey: "cleared", title: "cleared"},
		alertRow{ts: at(51), ruleID: rule, instanceID: inst, state: "closed", actor: "bob", scope: "cleared", groupKey: "cleared", title: "cleared"},
		alertRow{ts: at(60), ruleID: rule, instanceID: inst, state: "opened", scope: "cleared", groupKey: "cleared", title: "cleared"},
		// beats: heartbeats only, the opened row aged out.
		alertRow{ts: at(70), ruleID: rule, instanceID: inst, state: "heartbeat", scope: "beats", groupKey: "beats", title: "beats"},
		alertRow{ts: at(75), ruleID: rule, instanceID: inst, state: "heartbeat", scope: "beats", groupKey: "beats", title: "beats"},
		// done: closed by the engine, no open since.
		alertRow{ts: at(80), ruleID: rule, instanceID: inst, state: "opened", scope: "done", groupKey: "done", title: "done"},
		alertRow{ts: at(81), ruleID: rule, instanceID: inst, state: "closed", scope: "done", groupKey: "done", title: "auto-closed: condition cleared"},
	)

	all := byScope(append(listAlerts(ctx, t, h.Conn, ""), listAlerts(ctx, t, h.Conn, "closed")...))
	want := map[string]struct {
		state         string
		first, opened time.Time
	}{
		"once/" + inst:     {"opened", at(0), at(0)},
		"twice/" + inst:    {"opened", at(2), at(5)},
		"reopened/" + inst: {"acknowledged", at(30), at(30)},
		"cleared/" + inst:  {"opened", at(60), at(60)},
		"beats/" + inst:    {"opened", at(70), at(70)},
		"done/" + inst:     {"closed", at(80), at(80)},
	}
	if len(all) != len(want) {
		t.Fatalf("listed %d alerts, want %d: %+v", len(all), len(want), all)
	}
	for k, w := range want {
		a, ok := all[k]
		if !ok {
			t.Errorf("%s: not listed", k)
			continue
		}
		if a.State != w.state || !a.FirstOpenedAt.Equal(w.first) || !a.OpenedAt.Equal(w.opened) {
			t.Errorf("%s: state %q first_opened_at %s opened_at %s; want %q %s %s",
				k, a.State, a.FirstOpenedAt.UTC(), a.OpenedAt.UTC(), w.state, w.first, w.opened)
		}
	}

	// The detail carries the same value as the list.
	re := all["twice/"+inst]
	d, err := store.QueryAlertDetail(ctx, h.Conn, re.ID)
	if err != nil {
		t.Fatalf("QueryAlertDetail: %v", err)
	}
	if !d.Alert.FirstOpenedAt.Equal(at(2)) || !d.Alert.OpenedAt.Equal(at(5)) {
		t.Errorf("detail first_opened_at %s opened_at %s, want %s / %s",
			d.Alert.FirstOpenedAt.UTC(), d.Alert.OpenedAt.UTC(), at(2), at(5))
	}
}

// exporter is the device an alert is about, from its "exporter" label
// in the form /api/devices writes an address, in the list and in the
// detail alike; empty for an alert that is about no one device.
func TestAlerts_ExporterField(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	t0 := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
	const rule, inst = "exporter_silent", "seed_exporter_silent"
	insertAlertRows(ctx, t, h.Conn,
		alertRow{ts: t0, ruleID: rule, instanceID: inst, state: "opened", scope: "192.0.2.10", groupKey: "silent_192.0.2.10", title: "plain",
			labels: map[string]string{"exporter": "192.0.2.10"}},
		// The scope names an interface; the label still names the device.
		alertRow{ts: t0, ruleID: "iface_oper_status", instanceID: "seed_iface_oper_status", state: "opened", scope: "192.0.2.11 · Ethernet1", groupKey: "operstatus_192.0.2.11_1", title: "mapped",
			labels: map[string]string{"exporter": "::ffff:192.0.2.11", "ifindex": "1"}},
		alertRow{ts: t0, ruleID: "heavy_talker", instanceID: "seed_heavy_talker", state: "opened", scope: "198.51.100.7→203.0.113.9", groupKey: "pair", title: "pair",
			labels: map[string]string{"src_addr": "198.51.100.7", "dst_addr": "203.0.113.9"}},
	)

	want := map[string]string{"plain": "192.0.2.10", "mapped": "192.0.2.11", "pair": ""}
	alerts := listAlerts(ctx, t, h.Conn, "")
	if len(alerts) != len(want) {
		t.Fatalf("listed %d alerts, want %d: %+v", len(alerts), len(want), alerts)
	}
	for _, a := range alerts {
		if a.Exporter != want[a.Title] {
			t.Errorf("list: alert %q exporter = %q, want %q", a.Title, a.Exporter, want[a.Title])
		}
		d, err := store.QueryAlertDetail(ctx, h.Conn, a.ID)
		if err != nil {
			t.Fatalf("QueryAlertDetail(%s): %v", a.Title, err)
		}
		if d.Alert.Exporter != want[a.Title] {
			t.Errorf("detail: alert %q exporter = %q, want %q", a.Title, d.Alert.Exporter, want[a.Title])
		}
	}
}

// QueryAlertList: a window finds closed alerts older than the last 24
// hours and every state with AlertStateAll, the exporter label narrows
// the list, and a limit says when it cut it.
func TestAlerts_ListWindowExporterLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC().Truncate(time.Millisecond)
	const rule, inst = "exporter_silent", "seed_exporter_silent"
	row := func(ts time.Time, state, scope, title, exporter string) alertRow {
		return alertRow{ts: ts, ruleID: rule, instanceID: inst, state: state, scope: scope, groupKey: "g_" + scope, title: title,
			labels: map[string]string{"exporter": exporter}}
	}
	insertAlertRows(ctx, t, h.Conn,
		// Closed two days ago, on .10 (written mapped, read plain).
		row(now.Add(-48*time.Hour), "opened", "a", "old-10", "::ffff:192.0.2.10"),
		row(now.Add(-47*time.Hour), "closed", "a", "old-10", "::ffff:192.0.2.10"),
		// Closed two days ago, on .11.
		row(now.Add(-48*time.Hour), "opened", "c", "old-11", "192.0.2.11"),
		row(now.Add(-46*time.Hour), "closed", "c", "old-11", "192.0.2.11"),
		// Open for the last hour, on .10.
		row(now.Add(-time.Hour), "opened", "b", "open-10", "192.0.2.10"),
	)
	titles := func(as []store.Alert) map[string]bool {
		out := map[string]bool{}
		for _, a := range as {
			out[a.Title] = true
		}
		return out
	}
	list := func(q store.AlertQuery) ([]store.Alert, bool) {
		t.Helper()
		as, truncated, err := store.QueryAlertList(ctx, h.Conn, q)
		if err != nil {
			t.Fatalf("QueryAlertList(%+v): %v", q, err)
		}
		return as, truncated
	}
	ten := netip.MustParseAddr("192.0.2.10")
	cases := []struct {
		name string
		q    store.AlertQuery
		want []string
	}{
		{name: "closed, last 24 hours", q: store.AlertQuery{State: "closed"}},
		{name: "default", q: store.AlertQuery{}, want: []string{"open-10"}},
		{name: "default on .10", q: store.AlertQuery{Exporter: ten}, want: []string{"open-10"}},
		{name: "default on .11", q: store.AlertQuery{Exporter: netip.MustParseAddr("192.0.2.11")}},
		{name: "closed in a window", q: store.AlertQuery{State: "closed", From: now.Add(-50 * time.Hour), To: now.Add(-45 * time.Hour)}, want: []string{"old-10", "old-11"}},
		{name: "closed in a window on .10", q: store.AlertQuery{State: "closed", From: now.Add(-50 * time.Hour), To: now.Add(-45 * time.Hour), Exporter: ten}, want: []string{"old-10"}},
		{name: "every state", q: store.AlertQuery{State: store.AlertStateAll, From: now.Add(-50 * time.Hour), To: now}, want: []string{"old-10", "old-11", "open-10"}},
		{name: "every state on .10", q: store.AlertQuery{State: store.AlertStateAll, From: now.Add(-50 * time.Hour), To: now, Exporter: ten}, want: []string{"old-10", "open-10"}},
		// Between the closes and the open: nothing was active.
		{name: "a quiet window", q: store.AlertQuery{State: store.AlertStateAll, From: now.Add(-30 * time.Hour), To: now.Add(-2 * time.Hour)}},
		{name: "unresolved in a window", q: store.AlertQuery{From: now.Add(-50 * time.Hour), To: now}, want: []string{"open-10"}},
		{name: "'::' matches nothing", q: store.AlertQuery{State: store.AlertStateAll, From: now.Add(-50 * time.Hour), To: now, Exporter: netip.IPv6Unspecified()}},
	}
	for _, c := range cases {
		as, truncated := list(c.q)
		got := titles(as)
		if len(as) != len(c.want) || truncated {
			t.Errorf("%s: %d alerts %v (truncated %v), want %v", c.name, len(as), got, truncated, c.want)
			continue
		}
		for _, w := range c.want {
			if !got[w] {
				t.Errorf("%s: %v, want %v", c.name, got, c.want)
			}
		}
	}

	// Newest opened first, and the limit says it left two out.
	as, truncated := list(store.AlertQuery{State: store.AlertStateAll, From: now.Add(-50 * time.Hour), To: now, Limit: 1})
	if len(as) != 1 || as[0].Title != "open-10" || !truncated {
		t.Errorf("limit 1: %+v (truncated %v), want open-10 and truncated", as, truncated)
	}
	if as, truncated := list(store.AlertQuery{State: store.AlertStateAll, From: now.Add(-50 * time.Hour), To: now, Limit: 3}); len(as) != 3 || truncated {
		t.Errorf("limit 3: %d alerts, truncated %v; want 3, not truncated", len(as), truncated)
	}
}
