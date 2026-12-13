package alerteng

import (
	"context"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/settings"
)

// intervalStub is a stubRule that declares a MinInterval and counts
// how many times the engine actually evaluated it.
type intervalStub struct {
	stubRule
	every time.Duration
	calls int
}

func (r *intervalStub) MinInterval() time.Duration { return r.every }
func (r *intervalStub) Evaluate(ctx context.Context, c driver.Conn) ([]Violation, error) {
	r.calls++
	return r.stubRule.Evaluate(ctx, c)
}

// An IntervalRule is evaluated at most once per MinInterval. On the
// ticks in between, its open alerts are held: no heartbeat rows and no
// auto-close, even though the rule's (unseen) result would have cleared.
func TestEvaluate_IntervalRuleSkipsAndHolds(t *testing.T) {
	conn := &recConn{}
	clock := newFakeClock()
	rule := &intervalStub{
		stubRule: stubRule{id: "baseline", viol: []Violation{{Scope: "a→b", GroupKey: "g"}}},
		every:    time.Hour,
	}
	e := withClock(New(conn, []Rule{rule}, time.Second).WithStabilityWindow(0), clock)
	ctx := context.Background()

	e.evaluate(ctx) // first tick always evaluates
	if rule.calls != 1 || conn.count(StateOpened) != 1 {
		t.Fatalf("after first tick: calls=%d opened=%d, want 1/1", rule.calls, conn.count(StateOpened))
	}

	rule.viol = nil // would clear, but the engine must not look yet
	// 10 minutes of skipped ticks: past heartbeatEvery, so a heartbeat
	// for the held alert would show, and inside the 1h interval.
	for i := 0; i < 5; i++ {
		clock.advance(2 * time.Minute)
		e.evaluate(ctx)
	}
	if rule.calls != 1 {
		t.Fatalf("rule evaluated %d times within its interval, want 1", rule.calls)
	}
	if got := conn.count(StateHeartbeat); got != 0 {
		t.Fatalf("heartbeat rows for a skipped rule = %d, want 0", got)
	}
	if got := conn.count(StateClosed); got != 0 {
		t.Fatalf("closed rows while rule skipped = %d, want 0", got)
	}
	if len(e.open) != 1 {
		t.Fatalf("open alerts while rule skipped = %d, want 1", len(e.open))
	}

	// Interval elapses: the rule runs again and the alert closes.
	e.lastEval[keyOwner(rule)] = evalMark{at: clock.t.Add(-2 * time.Hour)}
	e.evaluate(ctx)
	if rule.calls != 2 {
		t.Fatalf("rule calls after interval elapsed = %d, want 2", rule.calls)
	}
	if got := conn.count(StateClosed); got != 1 {
		t.Fatalf("closed rows after re-evaluation = %d, want 1", got)
	}
}

// Skipping one IntervalRule must not affect rules without an interval.
func TestEvaluate_IntervalRuleDoesNotThrottleOthers(t *testing.T) {
	conn := &recConn{}
	slow := &intervalStub{stubRule: stubRule{id: "slow"}, every: time.Hour}
	fast := &intervalStub{stubRule: stubRule{id: "fast"}} // every == 0: each tick
	e := New(conn, []Rule{slow, fast}, time.Second)
	ctx := context.Background()

	for i := 0; i < 4; i++ {
		e.evaluate(ctx)
	}
	if slow.calls != 1 || fast.calls != 4 {
		t.Fatalf("calls slow=%d fast=%d, want 1/4", slow.calls, fast.calls)
	}
}

// Wrapping a template in an InstanceRule must keep its interval; the
// engine only sees InstanceRules in production.
func TestInstanceRule_ForwardsMinInterval(t *testing.T) {
	var tpl Template = TopTalkerBaselineAnomaly{Multiplier: 3, MinBaselineBytes: 1}
	r := NewInstanceRule(tpl, settings.AlertRuleInstance{InstanceID: "inst_x"})
	if got := minIntervalOf(r); got != 10*time.Minute {
		t.Fatalf("InstanceRule(baseline) MinInterval = %v, want 10m", got)
	}
	var plain Template = ExporterSilent{}
	if got := minIntervalOf(NewInstanceRule(plain, settings.AlertRuleInstance{InstanceID: "inst_y"})); got != 0 {
		t.Fatalf("InstanceRule(no interval) MinInterval = %v, want 0", got)
	}
}
