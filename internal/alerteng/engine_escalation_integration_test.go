//go:build integration

package alerteng

import (
	"context"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// groupSevRule reports one violation per group key in sev, at its
// severity; a key absent from sev is clear.
type groupSevRule struct{ sev map[string]string }

func (r *groupSevRule) ID() string       { return "device_cpu_high" }
func (r *groupSevRule) Severity() string { return SeverityWarning }
func (r *groupSevRule) Runbook() string  { return "" }
func (r *groupSevRule) Evaluate(context.Context, driver.Conn) ([]Violation, error) {
	var out []Violation
	for _, g := range []string{"A", "B"} {
		if s, ok := r.sev[g]; ok {
			out = append(out, Violation{Scope: "10.0.0.1", GroupKey: g, Title: "cpu " + g, Severity: s})
		}
	}
	return out, nil
}

// Escalation through the ledger: one escalated row per episode, kept
// across leader changes by the episode read, which looks only at the
// current episode (an escalation in an earlier one does not count), and
// a close that carries the peak and the notified severities. The Alerts
// tab shows the new severity, and the state stays opened.
func TestEngineLedger_EscalationAcrossRestarts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	clock := &fakeClock{t: time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)}
	rule := &groupSevRule{sev: map[string]string{"A": SeverityWarning, "B": SeverityWarning}}
	newEngine := func() *Engine {
		e := withClock(New(h.Conn, []Rule{rule}, 10*time.Second), clock).WithStabilityWindow(0)
		e.startTerm(ctx)
		if !e.bootstrapped {
			t.Fatalf("bootstrap failed")
		}
		return e
	}
	e := newEngine()
	tick := func() {
		clock.advance(10 * time.Second)
		e.evaluate(ctx)
	}

	e.evaluate(ctx) // A and B open at warning; B's open bounds the episode read
	rule.sev["A"] = SeverityCritical
	tick() // A escalates (its first episode)
	delete(rule.sev, "A")
	tick() // A closes
	rule.sev["A"] = SeverityWarning
	tick() // A opens its second episode
	if got := countLedger(ctx, t, h.Conn, StateEscalated); got != 1 {
		t.Fatalf("escalated rows = %d, want 1", got)
	}

	e = newEngine()
	keyA := alertKey("seed_device_cpu_high", "10.0.0.1", "A")
	if oa := e.open[keyA]; oa.openSeverity != SeverityWarning || oa.escalated != "" || oa.peak != SeverityWarning {
		t.Fatalf("A after restart: open %q escalated %q peak %q; want warning, none, warning (the escalation was in its first episode)",
			oa.openSeverity, oa.escalated, oa.peak)
	}
	rule.sev["A"], rule.sev["B"] = SeverityCritical, SeverityCritical
	tick() // both escalate
	if got := countLedger(ctx, t, h.Conn, StateEscalated); got != 3 {
		t.Fatalf("escalated rows = %d, want 3", got)
	}
	open, err := store.QueryAlerts(ctx, h.Conn, "open")
	if err != nil || len(open) != 2 {
		t.Fatalf("open alerts = %d (err %v), want 2", len(open), err)
	}
	for _, a := range open {
		if a.State != StateOpened || a.Severity != SeverityCritical {
			t.Fatalf("alert %s: state %q severity %q, want opened critical", a.GroupKey, a.State, a.Severity)
		}
	}

	e = newEngine()
	if oa := e.open[keyA]; oa.openSeverity != SeverityWarning || oa.escalated != SeverityCritical || oa.peak != SeverityCritical {
		t.Fatalf("A after the second restart: open %q escalated %q peak %q; want warning, critical, critical",
			oa.openSeverity, oa.escalated, oa.peak)
	}
	rule.sev["A"] = SeverityWarning
	tick() // de-escalates: a heartbeat
	rule.sev["A"] = SeverityCritical
	tick() // back up: a heartbeat, not a second escalation
	rule.sev["A"] = SeverityWarning
	tick()
	if got := countLedger(ctx, t, h.Conn, StateEscalated); got != 3 {
		t.Fatalf("escalated rows after the flap = %d, want 3", got)
	}
	delete(rule.sev, "A")
	tick() // A closes at its peak

	var (
		sev, notified string
	)
	if err := h.Conn.QueryRow(ctx, `
SELECT toString(severity), labels[?]
FROM alert_events
WHERE state = 'closed' AND group_key = 'A'
ORDER BY ts DESC
LIMIT 1`, store.LabelNotifiedSeverities).Scan(&sev, &notified); err != nil {
		t.Fatalf("read A's close: %v", err)
	}
	if sev != SeverityCritical || notified != "warning,critical" {
		t.Fatalf("A's close: severity %q notified %q, want critical and warning,critical", sev, notified)
	}
}
