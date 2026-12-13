//go:build integration

// Integration tests for the engine against the alert_events ledger:
// what it writes, what it reloads on a new leadership term, and how it
// answers operator acks and closes made through the store (the api's
// path). Run with:
//
//	go test -race -tags=integration ./internal/alerteng/...
package alerteng

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// ledgerRow is one alert_events row a test seeds.
type ledgerRow struct {
	ts                               time.Time
	ruleID, instanceID, state, actor string
	scope, groupKey, title           string
}

func insertLedger(ctx context.Context, t *testing.T, conn driver.Conn, rows ...ledgerRow) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, insertAlertEvents)
	if err != nil {
		t.Fatalf("prepare alert_events: %v", err)
	}
	for _, r := range rows {
		if err := batch.Append(
			r.ts, r.ruleID, r.instanceID, SeverityCritical, r.state, r.scope, r.groupKey,
			r.title, "", "", r.actor, map[string]string{"exporter": r.scope},
		); err != nil {
			t.Fatalf("append alert_events: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send alert_events: %v", err)
	}
}

// countLedger counts alert_events rows in state.
func countLedger(ctx context.Context, t *testing.T, conn driver.Conn, state string) uint64 {
	t.Helper()
	var n uint64
	if err := conn.QueryRow(ctx, "SELECT count() FROM alert_events WHERE state = ?", state).Scan(&n); err != nil {
		t.Fatalf("count %s rows: %v", state, err)
	}
	return n
}

// onlyAlert returns the single alert the store lists for filter.
func onlyAlert(ctx context.Context, t *testing.T, conn driver.Conn, filter string) store.Alert {
	t.Helper()
	alerts, err := store.QueryAlerts(ctx, conn, filter)
	if err != nil {
		t.Fatalf("QueryAlerts(%q): %v", filter, err)
	}
	if len(alerts) != 1 {
		t.Fatalf("QueryAlerts(%q) = %d alerts, want 1: %+v", filter, len(alerts), alerts)
	}
	return alerts[0]
}

func silentRule() *stubRule {
	return &stubRule{id: "exporter_silent", viol: []Violation{{
		Scope: "10.110.0.91", GroupKey: "10.110.0.91", Title: "exporter 10.110.0.91 silent",
		Labels: map[string]string{"exporter": "10.110.0.91"},
	}}}
}

// An ack sticks while the condition keeps holding (heartbeats don't
// overwrite it) and across a leader restart, which reloads the alert as
// open without writing anything for it.
func TestEngineLedger_AckSurvivesViolationAndRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Millisecond)}
	rule := silentRule()
	e := withClock(New(h.Conn, []Rule{rule}, 10*time.Second), clock)
	e.startTerm(ctx)
	e.evaluate(ctx)

	a := onlyAlert(ctx, t, h.Conn, "open")
	if a.State != StateOpened || a.InstanceID != "seed_exporter_silent" || a.RuleID != "exporter_silent" {
		t.Fatalf("new alert: state %q, instance %q, rule %q", a.State, a.InstanceID, a.RuleID)
	}
	if err := store.AckAlert(ctx, h.Conn, a.ID, "alice"); err != nil {
		t.Fatalf("AckAlert: %v", err)
	}

	checkAcked := func(stage string) {
		t.Helper()
		got := onlyAlert(ctx, t, h.Conn, "acknowledged")
		if got.ID != a.ID || got.State != StateAcknowledged || got.Actor != "alice" {
			t.Fatalf("%s: alert %s state %q by %q, want %s acknowledged by alice", stage, got.ID, got.State, got.Actor, a.ID)
		}
		if open, err := store.QueryAlerts(ctx, h.Conn, "open"); err != nil || len(open) != 0 {
			t.Fatalf("%s: open alerts = %d (err %v), want 0", stage, len(open), err)
		}
	}
	checkAcked("after the ack")

	// An hour of ticks with the condition still holding.
	for i := 1; i <= 360; i++ {
		clock.advance(10 * time.Second)
		e.evaluate(ctx)
		if i%60 == 0 {
			checkAcked("while violating")
		}
	}
	if got := countLedger(ctx, t, h.Conn, StateHeartbeat); got != 12 {
		t.Fatalf("heartbeat rows over an hour = %d, want 12 (one per 5 minutes)", got)
	}

	// A new leadership term on a fresh engine.
	e2 := withClock(New(h.Conn, []Rule{rule}, 10*time.Second), clock)
	e2.startTerm(ctx)
	if _, ok := e2.open[alertKey("seed_exporter_silent", "10.110.0.91", "10.110.0.91")]; !ok || len(e2.open) != 1 {
		t.Fatalf("bootstrap open set = %v, want the acknowledged alert", e2.open)
	}
	for i := 0; i < 6; i++ {
		clock.advance(10 * time.Second)
		e2.evaluate(ctx)
	}
	checkAcked("after the restart")
	if got := countLedger(ctx, t, h.Conn, StateOpened); got != 1 {
		t.Fatalf("opened rows = %d, want 1", got)
	}
	if got := countLedger(ctx, t, h.Conn, StateHeartbeat); got != 12 {
		t.Fatalf("heartbeat rows after the restart = %d, want 12 (next one due 5 minutes after the last)", got)
	}
}

// The box's case: an ack written by the pre-fix api (empty instance_id)
// followed by the engine closing the seed instance's alert. The two
// merge by time, so the alert reads closed and a restart reloads
// nothing and writes nothing (no second RESOLVED).
func TestEngineLedger_RestartAfterLegacyAckAndAutoCloseWritesNothing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	t0 := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
	const ip = "10.110.0.91"
	insertLedger(ctx, t, h.Conn,
		ledgerRow{ts: t0, ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: StateOpened, actor: "engine", scope: ip, groupKey: ip, title: "silent"},
		ledgerRow{ts: t0.Add(time.Minute), ruleID: "exporter_silent", instanceID: "", state: StateAcknowledged, actor: "alice", scope: ip, groupKey: ip, title: "silent"},
		ledgerRow{ts: t0.Add(2 * time.Minute), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: StateHeartbeat, actor: "engine", scope: ip, groupKey: ip, title: "silent"},
		ledgerRow{ts: t0.Add(3 * time.Minute), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: StateClosed, actor: "engine", scope: ip, groupKey: ip, title: "auto-closed: condition cleared"},
	)
	before := countLedger(ctx, t, h.Conn, StateClosed)

	clock := &fakeClock{t: time.Now().UTC()}
	rule := &stubRule{id: "exporter_silent"} // not violating
	e := withClock(New(h.Conn, []Rule{rule}, 10*time.Second), clock)
	e.startTerm(ctx)
	if len(e.open) != 0 || len(e.suppressed) != 0 {
		t.Fatalf("bootstrap loaded open %v, suppressed %v; want nothing", e.open, e.suppressed)
	}
	for i := 0; i < 12; i++ { // two minutes, past the stability window
		clock.advance(10 * time.Second)
		e.evaluate(ctx)
	}
	if got := countLedger(ctx, t, h.Conn, StateClosed); got != before {
		t.Fatalf("closed rows = %d, want %d: the restart re-closed the alert", got, before)
	}
	var total uint64
	if err := h.Conn.QueryRow(ctx, "SELECT count() FROM alert_events").Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 4 {
		t.Fatalf("alert_events rows = %d, want the 4 seeded", total)
	}
	a := onlyAlert(ctx, t, h.Conn, "closed")
	if a.InstanceID != "seed_exporter_silent" || a.Title != "silent" {
		t.Fatalf("closed alert: instance %q, title %q; want seed_exporter_silent, silent", a.InstanceID, a.Title)
	}
}

// Manually closing a violating alert writes exactly one closed row (the
// operator's), and the engine adds nothing while the condition holds.
// After the condition has stayed clear for the stability window, the
// next violation writes exactly one new opened row.
func TestEngineLedger_ManualCloseOfViolatingAlert(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Millisecond)}
	rule := silentRule()
	e := withClock(New(h.Conn, []Rule{rule}, 10*time.Second).WithStabilityWindow(time.Minute), clock)
	e.startTerm(ctx)
	e.evaluate(ctx)
	a := onlyAlert(ctx, t, h.Conn, "open")
	if err := store.CloseAlert(ctx, h.Conn, a.ID, "alice"); err != nil {
		t.Fatalf("CloseAlert: %v", err)
	}
	tick := func(n int) {
		for i := 0; i < n; i++ {
			clock.advance(10 * time.Second)
			e.evaluate(ctx)
		}
	}

	tick(40) // 6m40s still violating: past a heartbeat and the stability window
	for state, want := range map[string]uint64{StateOpened: 1, StateClosed: 1, StateHeartbeat: 0} {
		if got := countLedger(ctx, t, h.Conn, state); got != want {
			t.Errorf("while closed and violating: %s rows = %d, want %d", state, got, want)
		}
	}
	closed := onlyAlert(ctx, t, h.Conn, "closed")
	if closed.ID != a.ID || closed.Actor != "alice" {
		t.Fatalf("closed alert %s by %q, want %s by alice", closed.ID, closed.Actor, a.ID)
	}
	if err := store.CloseAlert(ctx, h.Conn, a.ID, "bob"); !errors.Is(err, store.ErrAlertNotOpen) {
		t.Fatalf("second close: err = %v, want ErrAlertNotOpen", err)
	}
	if err := store.AckAlert(ctx, h.Conn, a.ID, "bob"); !errors.Is(err, store.ErrAlertNotOpen) {
		t.Fatalf("ack of a closed alert: err = %v, want ErrAlertNotOpen", err)
	}

	rule.viol = nil
	tick(7) // clear for the stability window
	if len(e.suppressed) != 0 {
		t.Fatalf("suppressed after clearing = %v, want none", e.suppressed)
	}
	rule.viol = silentRule().viol
	tick(3)
	for state, want := range map[string]uint64{StateOpened: 2, StateClosed: 1, StateHeartbeat: 0} {
		if got := countLedger(ctx, t, h.Conn, state); got != want {
			t.Errorf("after it fired again: %s rows = %d, want %d", state, got, want)
		}
	}
	reopened := onlyAlert(ctx, t, h.Conn, "open")
	if reopened.ID != a.ID || reopened.Actor != "engine" {
		t.Fatalf("reopened alert %s by %q, want %s by engine", reopened.ID, reopened.Actor, a.ID)
	}
}

// A close row for an operator-created instance carries the template id
// as rule_id, so the notifier and the store see which rule resolved.
func TestEngineLedger_InstanceCloseRowCarriesRuleID(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	tpl := &stubTemplate{id: "heavy_talker", viol: []Violation{{Scope: "a→b", GroupKey: "g", Title: "heavy"}}}
	r := NewInstanceRule(tpl, settings.AlertRuleInstance{InstanceID: "inst_abc"})
	e := New(h.Conn, []Rule{r}, 10*time.Second).WithStabilityWindow(0)
	e.startTerm(ctx)
	e.evaluate(ctx)
	tpl.viol = nil
	e.evaluate(ctx)

	var ruleID, instanceID string
	if err := h.Conn.QueryRow(ctx,
		"SELECT rule_id, instance_id FROM alert_events WHERE state = 'closed'").Scan(&ruleID, &instanceID); err != nil {
		t.Fatalf("read close row: %v", err)
	}
	if ruleID != "heavy_talker" || instanceID != "inst_abc" {
		t.Fatalf("close row rule_id %q, instance_id %q; want heavy_talker, inst_abc", ruleID, instanceID)
	}
	a := onlyAlert(ctx, t, h.Conn, "closed")
	if a.RuleID != "heavy_talker" || a.InstanceID != "inst_abc" || a.Title != "heavy" {
		t.Fatalf("closed alert rule %q, instance %q, title %q", a.RuleID, a.InstanceID, a.Title)
	}
}

// A new term keeps an operator's close: an alert whose newest
// transition is a manual close is reloaded as suppressed, so a
// condition that still holds writes nothing.
func TestEngineLedger_RestartKeepsOperatorCloseQuiet(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	t0 := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
	const ip = "10.110.0.91"
	insertLedger(ctx, t, h.Conn,
		ledgerRow{ts: t0, ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: StateOpened, actor: "engine", scope: ip, groupKey: ip, title: "silent"},
		ledgerRow{ts: t0.Add(time.Minute), ruleID: "exporter_silent", instanceID: "seed_exporter_silent", state: StateClosed, actor: "alice", scope: ip, groupKey: ip, title: "silent"},
	)

	clock := &fakeClock{t: time.Now().UTC()}
	e := withClock(New(h.Conn, []Rule{silentRule()}, 10*time.Second), clock)
	e.startTerm(ctx)
	key := alertKey("seed_exporter_silent", ip, ip)
	if _, ok := e.suppressed[key]; !ok || len(e.open) != 0 {
		t.Fatalf("bootstrap: open %v, suppressed %v; want the alert suppressed", e.open, e.suppressed)
	}
	for i := 0; i < 40; i++ {
		clock.advance(10 * time.Second)
		e.evaluate(ctx)
	}
	var total uint64
	if err := h.Conn.QueryRow(ctx, "SELECT count() FROM alert_events").Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Fatalf("alert_events rows = %d, want the 2 seeded: the engine wrote for an alert closed by hand", total)
	}
}

// Acks and closes the pre-instance api wrote for an operator-created
// instance's alert carry instance_id ” and bridge to the seed instance.
// Where the seed never fired for that scope they are no alert: a new
// term loads nothing for them, and so neither auto-closes them (a
// RESOLVED for an alert that never fired) nor suppresses the seed.
func TestEngineLedger_BootstrapIgnoresOperatorOnlyKeys(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	t0 := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
	insertLedger(ctx, t, h.Conn,
		ledgerRow{ts: t0, ruleID: "exporter_silent", instanceID: "inst_x", state: StateOpened, actor: "engine", scope: "10.0.0.1", groupKey: "10.0.0.1", title: "silent"},
		ledgerRow{ts: t0.Add(time.Minute), ruleID: "exporter_silent", instanceID: "", state: StateAcknowledged, actor: "alice", scope: "10.0.0.1", groupKey: "10.0.0.1", title: "silent"},
		ledgerRow{ts: t0.Add(2 * time.Minute), ruleID: "exporter_silent", instanceID: "", state: StateClosed, actor: "alice", scope: "10.0.0.2", groupKey: "10.0.0.2", title: "silent"},
	)

	clock := &fakeClock{t: time.Now().UTC()}
	rule := &stubRule{id: "exporter_silent", viol: []Violation{{Scope: "10.0.0.2", GroupKey: "10.0.0.2", Title: "silent"}}}
	e := withClock(New(h.Conn, []Rule{rule}, 10*time.Second), clock)
	e.startTerm(ctx)
	// inst_x fired its own alert, so it is open. The legacy ack (owner
	// seed_exporter_silent) and the lone operator close are keys with no
	// engine row: neither is loaded.
	wantKey := alertKey("inst_x", "10.0.0.1", "10.0.0.1")
	if _, ok := e.open[wantKey]; !ok || len(e.open) != 1 || len(e.suppressed) != 0 {
		t.Fatalf("bootstrap loaded open %v, suppressed %v; want only inst_x's alert", e.open, e.suppressed)
	}
	for i := 0; i < 12; i++ {
		clock.advance(10 * time.Second)
		e.evaluate(ctx)
	}
	// The seeded operator close, plus the engine closing inst_x's alert:
	// no loaded rule owns inst_x any more. Nothing closes the phantom keys.
	if got := countLedger(ctx, t, h.Conn, StateClosed); got != 2 {
		t.Fatalf("closed rows = %d, want 2 (the seeded operator close and inst_x's)", got)
	}
	if got := countLedger(ctx, t, h.Conn, StateOpened); got != 2 {
		t.Fatalf("opened rows = %d, want 2 (the seed instance's own alert for 10.0.0.2 fired)", got)
	}
}
