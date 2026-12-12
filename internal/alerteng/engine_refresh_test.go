package alerteng

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/settings"
)

// stampedStub is an interval rule whose definition can change, like an
// InstanceRule the operator edits.
type stampedStub struct {
	*intervalStub
	stamp string
}

func (s stampedStub) DefinitionStamp() string { return s.stamp }

// An edit to an IntervalRule must apply on the next tick. The interval
// throttles re-running the same query, not applying a new definition.
func TestEvaluate_EditedIntervalRuleRunsAtOnce(t *testing.T) {
	conn := &recConn{}
	v1 := stampedStub{intervalStub: &intervalStub{stubRule: stubRule{id: "baseline"}, every: time.Hour}, stamp: "inst@1"}
	e := New(conn, []Rule{v1}, time.Second)
	ctx := context.Background()

	e.evaluate(ctx)
	e.evaluate(ctx)
	if v1.calls != 1 {
		t.Fatalf("v1 calls = %d, want 1 (second tick inside the interval)", v1.calls)
	}

	// Same instance (same owner), new definition — as refreshRules
	// would swap in after an operator edit.
	v2 := stampedStub{intervalStub: &intervalStub{stubRule: stubRule{id: "baseline"}, every: time.Hour}, stamp: "inst@2"}
	e.rules = []Rule{v2}
	e.evaluate(ctx)
	if v2.calls != 1 {
		t.Fatalf("edited rule calls on the next tick = %d, want 1", v2.calls)
	}
	e.evaluate(ctx)
	if v2.calls != 1 {
		t.Fatalf("edited rule calls inside its new interval = %d, want 1", v2.calls)
	}

	// An unchanged definition swapped back in (a refresh that found an
	// unrelated change) must not reset the interval.
	same := stampedStub{intervalStub: &intervalStub{stubRule: stubRule{id: "baseline"}, every: time.Hour}, stamp: "inst@2"}
	e.rules = []Rule{same}
	e.evaluate(ctx)
	if same.calls != 0 {
		t.Fatalf("unchanged definition re-evaluated inside its interval (%d calls)", same.calls)
	}
}

// Disabling or deleting an instance must reach the running engine on
// the next refresh. Before the fingerprint, the refresh compared only
// max(updated_at) over enabled rows, which a disable or delete never
// advances, so the instance kept firing until the process restarted.
func TestRefreshRules_DisableAndDeleteReachTheEngine(t *testing.T) {
	ctx := context.Background()
	registry := BuildTemplateRegistry()
	src := &stubInstanceSource{}
	rules, version, err := LoadInstanceRules(ctx, src, registry) // seeds every builtin
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) < 3 {
		t.Fatalf("seeded %d rules, want the builtin set", len(rules))
	}
	e := New(&recConn{}, rules, time.Second).WithInstanceSource(src, registry, version)
	has := func(instanceID string) bool {
		for _, r := range e.rules {
			if instanceIDOf(r) == instanceID {
				return true
			}
		}
		return false
	}

	// Nothing changed: the refresh must not swap the slice.
	before := &e.rules[0]
	e.refreshRules(ctx)
	if &e.rules[0] != before {
		t.Fatal("refresh swapped the rules although nothing changed")
	}

	// Disable one seed. Its updated_at moves forward, but the loader
	// drops disabled rows, so only the set comparison can notice.
	disabled := src.rows[0].InstanceID
	src.mu.Lock()
	src.rows[0].Enabled = false
	src.rows[0].UpdatedAt = time.Now().UTC().Add(time.Minute)
	src.mu.Unlock()
	e.refreshRules(ctx)
	if has(disabled) {
		t.Fatalf("disabled instance %s is still evaluated after refresh", disabled)
	}

	// Delete another: List no longer returns it at all (tombstone).
	deleted := src.rows[1].InstanceID
	src.mu.Lock()
	src.rows = append(src.rows[:1], src.rows[2:]...)
	src.mu.Unlock()
	e.refreshRules(ctx)
	if has(deleted) {
		t.Fatalf("deleted instance %s is still evaluated after refresh", deleted)
	}

	// Re-enable the first: it comes back.
	src.mu.Lock()
	src.rows[0].Enabled = true
	src.rows[0].UpdatedAt = time.Now().UTC().Add(2 * time.Minute)
	src.mu.Unlock()
	e.refreshRules(ctx)
	if !has(disabled) {
		t.Fatalf("re-enabled instance %s did not come back", disabled)
	}
}

func TestInstanceRule_DefinitionStampTracksEdits(t *testing.T) {
	tpl := ExporterSilent{}
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	a := NewInstanceRule(tpl, settings.AlertRuleInstance{InstanceID: "inst_a", UpdatedAt: t0})
	same := NewInstanceRule(tpl, settings.AlertRuleInstance{InstanceID: "inst_a", UpdatedAt: t0})
	edited := NewInstanceRule(tpl, settings.AlertRuleInstance{InstanceID: "inst_a", UpdatedAt: t0.Add(time.Millisecond)})
	other := NewInstanceRule(tpl, settings.AlertRuleInstance{InstanceID: "inst_b", UpdatedAt: t0})
	if a.DefinitionStamp() != same.DefinitionStamp() {
		t.Error("identical definitions got different stamps")
	}
	if a.DefinitionStamp() == edited.DefinitionStamp() {
		t.Error("an edit (newer updated_at) kept the same stamp")
	}
	if a.DefinitionStamp() == other.DefinitionStamp() {
		t.Error("two instances share a stamp")
	}
}

// ledgerlessConn is recConn whose alert_events ledger can't be read:
// Run's bootstrap fails (counted and logged; evaluation would wait for
// it, but this test never evaluates), so a test can drive the
// rest of Run without ClickHouse.
type ledgerlessConn struct{ *recConn }

func (ledgerlessConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	return nil, errors.New("ledger unavailable")
}

// A replica that wins the lease may have been a follower since before an
// operator disabled an instance. Run must evaluate the current instance
// set from the start of the term, not the set it loaded at process start
// until the first refresh tick a minute later.
func TestRun_LoadsCurrentRulesWhenTermStarts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	registry := BuildTemplateRegistry()
	src := &stubInstanceSource{}
	rules, version, err := LoadInstanceRules(ctx, src, registry)
	if err != nil {
		t.Fatal(err)
	}
	// An hour-long tick: nothing is evaluated, and only Run's own load
	// at the start of the term can apply the change below before the
	// 60s refresh tick.
	e := New(ledgerlessConn{&recConn{}}, rules, time.Hour).WithInstanceSource(src, registry, version)

	// While this replica was a follower, the operator disabled one.
	disabled := src.rows[0].InstanceID
	src.rows[0].Enabled = false
	src.rows[0].UpdatedAt = time.Now().UTC().Add(time.Minute)

	loaded := func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, r := range e.rules {
			if instanceIDOf(r) == disabled {
				return true
			}
		}
		return false
	}
	if !loaded() {
		t.Fatal("precondition: the engine should start with the stale rule set")
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = e.Run(ctx)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for loaded() {
		if time.Now().After(deadline) {
			t.Fatalf("disabled instance %s is still loaded after the term started", disabled)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
}
