package alerteng

import (
	"context"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/alertclass"
	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/settings"
)

// fakeClock drives an Engine's now() from a test.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)}
}

func withClock(e *Engine, c *fakeClock) *Engine {
	e.now = c.now
	return e
}

// stubTemplate is a Template returning a fixed violation set, so a test
// can drive an InstanceRule without ClickHouse.
type stubTemplate struct {
	id   string
	viol []Violation
}

func (t *stubTemplate) ID() string                    { return t.id }
func (t *stubTemplate) DefaultParams() map[string]any { return map[string]any{} }
func (t *stubTemplate) DefaultSeverity() string       { return SeverityWarning }
func (t *stubTemplate) DefaultClass() string          { return alertclass.Default(t.id) }
func (t *stubTemplate) Runbook() string               { return "" }
func (t *stubTemplate) EvaluateScoped(context.Context, driver.Conn, ScopeSelector, map[string]any) ([]Violation, error) {
	return t.viol, nil
}

// An alert that stays open gets a heartbeat row at most every
// heartbeatEvery, not one per tick; the in-memory lastActive still
// moves every tick.
func TestEvaluate_HeartbeatAtMostEveryFiveMinutes(t *testing.T) {
	conn := &recConn{}
	clock := newFakeClock()
	rule := &stubRule{id: "heavy_talker", viol: []Violation{{Scope: "s", GroupKey: "g"}}}
	e := withClock(New(conn, []Rule{rule}, 10*time.Second), clock)
	ctx := context.Background()

	e.evaluate(ctx) // opens
	tick := func(n int) {
		for i := 0; i < n; i++ {
			clock.advance(10 * time.Second)
			e.evaluate(ctx)
		}
	}
	tick(29) // 4m50s after the open
	if got := conn.count(StateHeartbeat); got != 0 {
		t.Fatalf("heartbeat rows within 5 minutes of the open = %d, want 0", got)
	}
	if got := e.open[alertKey("seed_heavy_talker", "s", "g")].lastActive; !got.Equal(clock.t) {
		t.Fatalf("lastActive = %s, want the last tick %s", got, clock.t)
	}
	tick(1) // 5m
	if got := conn.count(StateHeartbeat); got != 1 {
		t.Fatalf("heartbeat rows at 5 minutes = %d, want 1", got)
	}
	tick(29)
	if got := conn.count(StateHeartbeat); got != 1 {
		t.Fatalf("heartbeat rows within 5 minutes of the last one = %d, want 1", got)
	}
	tick(1) // 10m
	if got := conn.count(StateHeartbeat); got != 2 {
		t.Fatalf("heartbeat rows at 10 minutes = %d, want 2", got)
	}
	if got := conn.count(StateOpened); got != 1 {
		t.Fatalf("opened rows = %d, want 1", got)
	}
}

// A batch that fails to write is counted, and nothing it carried
// happens in memory: the next tick writes the same open (and later the
// same close) again.
func TestEvaluate_FailedWriteIsCountedAndRetried(t *testing.T) {
	conn := &recConn{failSends: 1}
	clock := newFakeClock()
	rule := &stubRule{id: "heavy_talker", viol: []Violation{{Scope: "s", GroupKey: "g"}}}
	e := withClock(New(conn, []Rule{rule}, 10*time.Second).WithStabilityWindow(0), clock)
	ctx := context.Background()
	failures := func() float64 { return testutil.ToFloat64(obs.AlertWriteFailuresTotal) }

	before := failures()
	e.evaluate(ctx)
	if got := failures() - before; got != 1 {
		t.Fatalf("write failures counted = %v, want 1", got)
	}
	if got := conn.count(StateOpened); got != 0 || len(e.open) != 0 {
		t.Fatalf("after a failed open: opened rows = %d, open alerts = %d; want 0, 0", got, len(e.open))
	}

	clock.advance(10 * time.Second)
	e.evaluate(ctx)
	if got := conn.count(StateOpened); got != 1 || len(e.open) != 1 {
		t.Fatalf("after the retry: opened rows = %d, open alerts = %d; want 1, 1", got, len(e.open))
	}
	if got := e.open[alertKey("seed_heavy_talker", "s", "g")].openedAt; !got.Equal(clock.t) {
		t.Fatalf("openedAt = %s, want the tick whose write landed (%s)", got, clock.t)
	}

	// The condition clears, and the close fails once too.
	rule.viol = nil
	conn.failSends = 1
	before = failures()
	clock.advance(10 * time.Second)
	e.evaluate(ctx)
	if got := failures() - before; got != 1 {
		t.Fatalf("write failures counted for the close = %v, want 1", got)
	}
	if got := conn.count(StateClosed); got != 0 || len(e.open) != 1 {
		t.Fatalf("after a failed close: closed rows = %d, open alerts = %d; want 0, 1", got, len(e.open))
	}
	clock.advance(10 * time.Second)
	e.evaluate(ctx)
	if got := conn.count(StateClosed); got != 1 || len(e.open) != 0 {
		t.Fatalf("after the retry: closed rows = %d, open alerts = %d; want 1, 0", got, len(e.open))
	}
}

// An operator's close of a violating alert silences it: no heartbeat,
// no auto-close while it keeps violating. Once it has stayed clear for
// the stability window it is forgotten, and the next violation opens a
// new episode. The old close, still in the ledger, does not touch it.
func TestEvaluate_OperatorCloseQuietsUntilClearedThenReopens(t *testing.T) {
	conn := &recConn{}
	clock := newFakeClock()
	rule := &stubRule{id: "exporter_silent", viol: []Violation{{Scope: "10.0.0.1", GroupKey: "10.0.0.1"}}}
	e := withClock(New(conn, []Rule{rule}, 10*time.Second).WithStabilityWindow(time.Minute), clock)
	ctx := context.Background()
	key := alertKey("seed_exporter_silent", "10.0.0.1", "10.0.0.1")
	tick := func(n int) {
		for i := 0; i < n; i++ {
			clock.advance(10 * time.Second)
			e.evaluate(ctx)
		}
	}

	e.evaluate(ctx) // opens
	conn.mu.Lock()
	conn.closes = []fakeClose{{owner: "seed_exporter_silent", scope: "10.0.0.1", groupKey: "10.0.0.1", ts: clock.t.Add(5 * time.Second)}}
	conn.mu.Unlock()

	tick(40) // keeps violating for 6m40s, past a heartbeat
	if len(conn.rows) != 1 {
		t.Fatalf("rows written while closed by an operator and violating = %d, want only the opened row", len(conn.rows))
	}
	if _, ok := e.open[key]; ok {
		t.Fatal("alert is still open after the operator closed it")
	}
	if _, ok := e.suppressed[key]; !ok {
		t.Fatal("alert closed by an operator is not suppressed")
	}

	rule.viol = nil
	tick(5) // clear for 40s: inside the stability window
	if _, ok := e.suppressed[key]; !ok {
		t.Fatal("suppression ended inside the stability window")
	}
	tick(2) // clear for 60s
	if _, ok := e.suppressed[key]; ok {
		t.Fatal("suppression outlived the stability window")
	}
	if len(conn.rows) != 1 {
		t.Fatalf("rows written when the suppression ended = %d, want none", len(conn.rows)-1)
	}

	rule.viol = []Violation{{Scope: "10.0.0.1", GroupKey: "10.0.0.1"}}
	tick(3)
	if got := conn.count(StateOpened); got != 2 {
		t.Fatalf("opened rows after it fired again = %d, want 2 (a new episode)", got)
	}
	if _, ok := e.open[key]; !ok {
		t.Fatal("the new episode is not open: the old operator close was applied to it")
	}
	if got := conn.count(StateClosed); got != 0 {
		t.Fatalf("engine closed rows = %d, want 0", got)
	}
}

// Close rows for an operator-created instance carry its template id as
// rule_id, like its other rows.
func TestEvaluate_InstanceCloseRowCarriesRuleID(t *testing.T) {
	conn := &recConn{}
	tpl := &stubTemplate{id: "heavy_talker", viol: []Violation{{Scope: "a→b", GroupKey: "g"}}}
	r := NewInstanceRule(tpl, settings.AlertRuleInstance{InstanceID: "inst_abc"})
	e := New(conn, []Rule{r}, 10*time.Second).WithStabilityWindow(0)
	ctx := context.Background()

	e.evaluate(ctx)
	tpl.viol = nil
	e.evaluate(ctx)

	if len(conn.rows) != 2 {
		t.Fatalf("rows = %d, want opened + closed", len(conn.rows))
	}
	for _, row := range conn.rows {
		if row.ruleID != "heavy_talker" || row.instanceID != "inst_abc" {
			t.Errorf("%s row: rule_id %q, instance_id %q; want heavy_talker, inst_abc", row.state, row.ruleID, row.instanceID)
		}
	}
}

// Until the term's state has been rebuilt from the ledger, the engine
// evaluates nothing: evaluating would re-open every alert that is
// already open. A failed rebuild is counted and retried on the next
// tick.
func TestEvaluate_WaitsForBootstrap(t *testing.T) {
	conn := &recConn{failBootstraps: 2}
	clock := newFakeClock()
	rule := &stubRule{id: "heavy_talker", viol: []Violation{{Scope: "s", GroupKey: "g"}}}
	e := withClock(New(conn, []Rule{rule}, 10*time.Second), clock)
	ctx := context.Background()
	failures := func() float64 { return testutil.ToFloat64(obs.AlertBootstrapFailuresTotal) }

	before := failures()
	e.startTerm(ctx) // fails
	clock.advance(10 * time.Second)
	e.evaluate(ctx) // retries, fails again
	if got := failures() - before; got != 2 {
		t.Fatalf("bootstrap failures counted = %v, want 2", got)
	}
	if len(conn.rows) != 0 {
		t.Fatalf("rows written before the bootstrap succeeded = %d, want 0", len(conn.rows))
	}
	clock.advance(10 * time.Second)
	e.evaluate(ctx) // bootstraps, then evaluates
	if conn.bootstraps != 3 || conn.count(StateOpened) != 1 {
		t.Fatalf("bootstrap reads = %d, opened rows = %d; want 3, 1", conn.bootstraps, conn.count(StateOpened))
	}
	clock.advance(10 * time.Second)
	e.evaluate(ctx)
	if conn.bootstraps != 3 {
		t.Fatalf("bootstrap reads after it succeeded = %d, want 3", conn.bootstraps)
	}
}

// Operator closes are read from the oldest open episode on, not from a
// cursor over the closes already read: a close stamped ahead of the
// engine's clock must not hide a later one stamped behind it.
func TestEvaluate_OperatorClosesNeedNoCursor(t *testing.T) {
	conn := &recConn{}
	clock := newFakeClock()
	rule := &stubRule{id: "heavy_talker", viol: []Violation{{Scope: "a", GroupKey: "g"}, {Scope: "b", GroupKey: "g"}}}
	e := withClock(New(conn, []Rule{rule}, 10*time.Second), clock)
	ctx := context.Background()
	keyA := alertKey("seed_heavy_talker", "a", "g")
	keyB := alertKey("seed_heavy_talker", "b", "g")

	e.evaluate(ctx) // opens a and b
	opened := clock.t
	clock.advance(10 * time.Second)
	conn.mu.Lock()
	conn.closes = []fakeClose{{owner: "seed_heavy_talker", scope: "a", groupKey: "g", ts: clock.t.Add(time.Minute)}}
	conn.mu.Unlock()
	e.evaluate(ctx)
	if _, ok := e.suppressed[keyA]; !ok {
		t.Fatal("close of a not applied")
	}
	clock.advance(10 * time.Second)
	conn.mu.Lock()
	conn.closes = append(conn.closes, fakeClose{owner: "seed_heavy_talker", scope: "b", groupKey: "g", ts: opened.Add(time.Second)})
	conn.mu.Unlock()
	e.evaluate(ctx)
	if _, ok := e.suppressed[keyB]; !ok {
		t.Fatal("close of b, stamped behind the close of a, was missed")
	}
	if len(e.open) != 0 {
		t.Fatalf("open alerts = %d, want 0", len(e.open))
	}
}

// A suppression bootstrap reloaded may have ended in an earlier term,
// so it ends on the first evaluation that finds the condition clear
// (no stability window), and a violation after that opens a new
// episode. Seen violating first, it holds like any other.
func TestEvaluate_ReloadedSuppressionEndsOnFirstClearTick(t *testing.T) {
	conn := &recConn{}
	clock := newFakeClock()
	rule := &stubRule{id: "exporter_silent"}
	e := withClock(New(conn, []Rule{rule}, 10*time.Second).WithStabilityWindow(time.Minute), clock)
	ctx := context.Background()
	key := alertKey("seed_exporter_silent", "10.0.0.1", "10.0.0.1")
	e.bootstrapped = true // as if bootstrap had reloaded the manual close
	e.suppressed[key] = suppression{ruleID: "exporter_silent", provisional: true}

	e.evaluate(ctx) // clear
	if _, ok := e.suppressed[key]; ok {
		t.Fatal("reloaded suppression outlived a clear evaluation")
	}
	clock.advance(10 * time.Second)
	rule.viol = []Violation{{Scope: "10.0.0.1", GroupKey: "10.0.0.1"}}
	e.evaluate(ctx)
	if got := conn.count(StateOpened); got != 1 {
		t.Fatalf("opened rows for a new incident after the reload = %d, want 1", got)
	}

	// Reloaded while still violating: it is the live suppression, and a
	// clear tick inside the stability window does not end it.
	key2 := alertKey("seed_exporter_silent", "10.0.0.2", "10.0.0.2")
	e.suppressed[key2] = suppression{ruleID: "exporter_silent", provisional: true}
	rule.viol = append(rule.viol, Violation{Scope: "10.0.0.2", GroupKey: "10.0.0.2"})
	clock.advance(10 * time.Second)
	e.evaluate(ctx)
	rule.viol = rule.viol[:1]
	clock.advance(10 * time.Second)
	e.evaluate(ctx)
	if s, ok := e.suppressed[key2]; !ok || s.provisional {
		t.Fatalf("suppression seen violating: present %v, provisional %v; want present, not provisional", ok, s.provisional)
	}
	if got := conn.count(StateOpened); got != 1 {
		t.Fatalf("opened rows = %d, want 1 (nothing for the suppressed key)", got)
	}
}
