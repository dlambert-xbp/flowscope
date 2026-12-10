package alerteng

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// recConn is a driver.Conn stub that records AsyncInsert calls. Only
// AsyncInsert is implemented; any other method panics via the nil
// embedded interface, which flags an unexpected DB call in evaluate.
type recConn struct {
	driver.Conn
	mu     sync.Mutex
	states []string // alert_events.state of each inserted row
}

func (c *recConn) AsyncInsert(_ context.Context, _ string, _ bool, args ...any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	// args order matches Engine.write: ts, rule_id, instance_id,
	// severity, state, ...
	c.states = append(c.states, args[4].(string))
	return nil
}

func (c *recConn) count(state string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, s := range c.states {
		if s == state {
			n++
		}
	}
	return n
}

// stubRule returns either a fixed violation set or an error.
type stubRule struct {
	id   string
	viol []Violation
	err  error
}

func (r *stubRule) ID() string       { return r.id }
func (r *stubRule) Severity() string { return SeverityWarning }
func (r *stubRule) Runbook() string  { return "" }
func (r *stubRule) Evaluate(context.Context, driver.Conn) ([]Violation, error) {
	return r.viol, r.err
}

// A rule that errors must not auto-close its open alerts, even after
// the stability window elapses: an evaluation failure is "unknown",
// not "cleared". Once the rule evaluates cleanly with no violation,
// the normal close path applies.
func TestEvaluate_FailingRuleHoldsOpenAlerts(t *testing.T) {
	conn := &recConn{}
	rule := &stubRule{id: "heavy_talker", viol: []Violation{{Scope: "10.0.0.1", GroupKey: "g", Title: "t"}}}
	e := New(conn, []Rule{rule}, time.Second).WithStabilityWindow(0)
	ctx := context.Background()

	e.evaluate(ctx) // opens
	if got := conn.count(StateOpened); got != 1 {
		t.Fatalf("opened rows = %d, want 1", got)
	}

	rule.viol, rule.err = nil, errors.New("clickhouse: timeout")
	for i := 0; i < 3; i++ {
		e.evaluate(ctx)
	}
	if got := conn.count(StateClosed); got != 0 {
		t.Fatalf("closed rows while rule failing = %d, want 0", got)
	}
	if len(e.open) != 1 {
		t.Fatalf("open alerts while rule failing = %d, want 1", len(e.open))
	}

	rule.err = nil // recovers, condition genuinely cleared
	e.evaluate(ctx)
	if got := conn.count(StateClosed); got != 1 {
		t.Fatalf("closed rows after recovery = %d, want 1", got)
	}
	if len(e.open) != 0 {
		t.Fatalf("open alerts after recovery = %d, want 0", len(e.open))
	}
}

// A failure in one rule must not hold another rule's alerts open.
func TestEvaluate_FailingRuleDoesNotHoldOtherRules(t *testing.T) {
	conn := &recConn{}
	bad := &stubRule{id: "rule_a", viol: []Violation{{Scope: "s", GroupKey: "g"}}}
	good := &stubRule{id: "rule_b", viol: []Violation{{Scope: "s", GroupKey: "g"}}}
	e := New(conn, []Rule{bad, good}, time.Second).WithStabilityWindow(0)
	ctx := context.Background()

	e.evaluate(ctx)
	bad.viol, bad.err = nil, errors.New("boom")
	good.viol = nil // rule_b cleared
	e.evaluate(ctx)

	if got := conn.count(StateClosed); got != 1 {
		t.Fatalf("closed rows = %d, want 1 (rule_b only)", got)
	}
	if _, ok := e.open[alertKey("rule_a", "s", "g")]; !ok {
		t.Fatalf("rule_a alert was closed despite its evaluation failing")
	}
}
