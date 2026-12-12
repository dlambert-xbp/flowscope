package alerteng

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// recRow is one alert_events row recConn received.
type recRow struct {
	ts                                      time.Time
	ruleID, instanceID, state, scope, actor string
}

// fakeClose is an operator close recConn serves to the engine's
// per-tick read.
type fakeClose struct {
	owner, scope, groupKey string
	ts                     time.Time
}

// recConn is a driver.Conn stub that records the alert_events rows the
// engine sends in batches and serves the operator-close read from
// closes (the bootstrap read gets no rows). Any other method panics
// via the nil embedded interface, which flags an unexpected DB call in
// evaluate.
type recConn struct {
	driver.Conn
	mu             sync.Mutex
	rows           []recRow    // rows of every batch that was sent
	failSends      int         // the next failSends batches fail on Send
	failBootstraps int         // the next failBootstraps bootstrap reads fail
	bootstraps     int         // bootstrap reads made
	closes         []fakeClose // operator closes, served from the query's lower bound (epoch ms) on
}

func (c *recConn) PrepareBatch(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
	return &recBatch{conn: c}, nil
}

func (c *recConn) Query(_ context.Context, q string, args ...any) (driver.Rows, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if strings.Contains(q, "alert_state") {
		c.bootstraps++
		if c.failBootstraps > 0 {
			c.failBootstraps--
			return nil, errors.New("clickhouse: connection refused")
		}
		return &closeRows{}, nil // bootstrap: an empty ledger
	}
	var out []fakeClose
	for _, cl := range c.closes {
		if len(args) > 0 && cl.ts.UnixMilli() < args[0].(int64) {
			continue
		}
		out = append(out, cl)
	}
	return &closeRows{rows: out}, nil
}

func (c *recConn) count(state string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, r := range c.rows {
		if r.state == state {
			n++
		}
	}
	return n
}

// recBatch collects appended rows and hands them to its recConn on
// Send.
type recBatch struct {
	driver.Batch
	conn *recConn
	rows []recRow
}

func (b *recBatch) Append(v ...any) error {
	// Order matches insertAlertEvents: ts, rule_id, instance_id,
	// severity, state, scope, group_key, title, body, runbook, actor,
	// labels.
	b.rows = append(b.rows, recRow{
		ts: v[0].(time.Time), ruleID: v[1].(string), instanceID: v[2].(string),
		state: v[4].(string), scope: v[5].(string), actor: v[10].(string),
	})
	return nil
}

func (b *recBatch) Abort() error { return nil }

func (b *recBatch) Send() error {
	b.conn.mu.Lock()
	defer b.conn.mu.Unlock()
	if b.conn.failSends > 0 {
		b.conn.failSends--
		return errors.New("clickhouse: connection reset")
	}
	b.conn.rows = append(b.conn.rows, b.rows...)
	return nil
}

// closeRows serves fakeClose rows as (owner, scope, group_key, ts).
type closeRows struct {
	driver.Rows
	rows []fakeClose
	next int
}

func (r *closeRows) Next() bool {
	r.next++
	return r.next <= len(r.rows)
}

func (r *closeRows) Scan(dest ...any) error {
	c := r.rows[r.next-1]
	*dest[0].(*string) = c.owner
	*dest[1].(*string) = c.scope
	*dest[2].(*string) = c.groupKey
	*dest[3].(*time.Time) = c.ts
	return nil
}

func (r *closeRows) Err() error   { return nil }
func (r *closeRows) Close() error { return nil }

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
	if _, ok := e.open[alertKey("seed_rule_a", "s", "g")]; !ok {
		t.Fatalf("rule_a alert was closed despite its evaluation failing")
	}
}
