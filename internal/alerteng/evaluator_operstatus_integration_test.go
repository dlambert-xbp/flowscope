//go:build integration

// Integration tests for InterfaceOperStatusChange: an interface that
// was up and is down now stays in violation until a walk sees it up
// again. Fixtures go through insertIfaces (evaluator_extra_integration_test.go),
// which writes device_snmp_interfaces; its materialized views fill
// device_snmp_interfaces_latest, where the rule reads the current state,
// and iface_last_up (000036), where it reads when each was last up.
//
//	go test -race -tags=integration -run OperStatus ./internal/alerteng/
package alerteng

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/test/integration"
)

// operWalk is one interface's status in one walk.
type operWalk struct {
	at     time.Time
	oper   string
	admin  string // "" = up
	absent bool   // the walk did not report the interface
}

// insertOperHistory writes one walk row per entry of walks for
// (exporter, ifindex), named "Et<ifindex>".
func insertOperHistory(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, ifindex uint32, walks []operWalk) {
	t.Helper()
	rows := make([]fixtureIface, 0, len(walks))
	for _, w := range walks {
		if w.absent {
			continue
		}
		rows = append(rows, fixtureIface{
			PolledAt: w.at, Exporter: exporter, IfIndex: ifindex,
			IfDescr: "Et" + strconv.FormatUint(uint64(ifindex), 10), IfSpeedBps: 1_000_000_000,
			IfOperStatus: w.oper, IfAdminStatus: w.admin,
		})
	}
	insertIfaces(ctx, t, conn, rows)
}

// operKeys renders violations as sorted "exporter/ifindex" keys.
func operKeys(vs []Violation) string {
	keys := make([]string, 0, len(vs))
	for _, v := range vs {
		keys = append(keys, v.Labels["exporter"]+"/"+v.Labels["ifindex"])
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// TestEvaluator_InterfaceOperStatus_HoldsWhileDown: one device walked
// five times. Only the interfaces that were ever up, are
// admin up and are down in the newest walk fire, and they fire however
// many walks ago they went down (the rule before this one fired only
// while the newest walk was the one that saw the change, so a link
// that stayed down closed about two minutes later).
func TestEvaluator_InterfaceOperStatus_HoldsWhileDown(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC().Truncate(time.Millisecond)
	w := []time.Time{
		now.Add(-3 * time.Hour), now.Add(-2 * time.Hour), now.Add(-1 * time.Hour),
		now.Add(-30 * time.Minute), now.Add(-1 * time.Minute),
	}
	walk := func(states ...string) []operWalk {
		out := make([]operWalk, len(states))
		for i, s := range states {
			switch s {
			case "-":
				out[i] = operWalk{at: w[i], absent: true}
			case "admin-down":
				out[i] = operWalk{at: w[i], oper: "down", admin: "down"}
			default:
				out[i] = operWalk{at: w[i], oper: s}
			}
		}
		return out
	}
	const dev = "10.0.0.1"
	// Down for the last three walks after being up: fires.
	insertOperHistory(ctx, t, h.Conn, dev, 1, walk("up", "up", "down", "down", "down"))
	// Down, then up again in the newest walk: clear.
	insertOperHistory(ctx, t, h.Conn, dev, 2, walk("up", "down", "down", "down", "up"))
	// Never up (an unused access port): never fires.
	insertOperHistory(ctx, t, h.Conn, dev, 3, walk("down", "down", "down", "down", "down"))
	// Shut down by an operator in the newest walk: clear.
	insertOperHistory(ctx, t, h.Conn, dev, 4, walk("up", "up", "down", "down", "admin-down"))
	// Always up.
	insertOperHistory(ctx, t, h.Conn, dev, 5, walk("up", "up", "up", "up", "up"))
	// lowerLayerDown counts as down.
	insertOperHistory(ctx, t, h.Conn, dev, 6, walk("up", "up", "up", "lowerLayerDown", "lowerLayerDown"))
	// No longer reported by the device: clear.
	insertOperHistory(ctx, t, h.Conn, dev, 7, walk("up", "up", "down", "down", "-"))

	violations, err := InterfaceOperStatusChange{DebounceSeconds: 60, LookbackHours: 24}.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if got, want := operKeys(violations), "10.0.0.1/1,10.0.0.1/6"; got != want {
		t.Fatalf("violations = %s, want %s: %+v", got, want, violations)
	}
	for _, v := range violations {
		if v.Severity != SeverityCritical {
			t.Errorf("%s severity = %q; want critical", v.Scope, v.Severity)
		}
		var wantUp, wantDown time.Time
		switch v.Labels["ifindex"] {
		case "1":
			wantUp, wantDown = w[1], w[2]
			if v.Labels["curr_status"] != "down" {
				t.Errorf("Et1 curr_status = %q; want down", v.Labels["curr_status"])
			}
			if v.GroupKey != "operstatus_10.0.0.1_1" {
				t.Errorf("Et1 group_key = %q; want operstatus_10.0.0.1_1", v.GroupKey)
			}
		case "6":
			wantUp, wantDown = w[2], w[3]
			if v.Labels["curr_status"] != "lowerLayerDown" {
				t.Errorf("Et6 curr_status = %q; want lowerLayerDown", v.Labels["curr_status"])
			}
		}
		if got := v.Labels["last_up"]; got != wantUp.Format(time.RFC3339) {
			t.Errorf("Et%s last_up = %s; want %s", v.Labels["ifindex"], got, wantUp.Format(time.RFC3339))
		}
		if got := v.Labels["down_since"]; got != wantDown.Format(time.RFC3339) {
			t.Errorf("Et%s down_since = %s; want %s", v.Labels["ifindex"], got, wantDown.Format(time.RFC3339))
		}
	}
}

// TestEvaluator_InterfaceOperStatus_DebounceAndLookback: debounce_seconds
// is how long the interface has been down, from the first walk after
// its last up walk; a link down for days stays in violation; and
// lookback_hours bounds only how old the device's newest walk may be.
func TestEvaluator_InterfaceOperStatus_DebounceAndLookback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC().Truncate(time.Millisecond)
	// Went down in a walk 20 seconds ago.
	insertOperHistory(ctx, t, h.Conn, "10.0.0.1", 1, []operWalk{
		{at: now.Add(-10 * time.Minute), oper: "up"},
		{at: now.Add(-20 * time.Second), oper: "down"},
	})
	// Down for two days, still walked: last up 50 hours ago, longer
	// than the 24-hour lookback.
	insertOperHistory(ctx, t, h.Conn, "10.0.0.2", 1, []operWalk{
		{at: now.Add(-50 * time.Hour), oper: "up"},
		{at: now.Add(-49 * time.Hour), oper: "down"},
		{at: now.Add(-10 * time.Hour), oper: "down"},
		{at: now.Add(-1 * time.Minute), oper: "down"},
	})
	// Down, but the device's newest walk is 30 hours old.
	insertOperHistory(ctx, t, h.Conn, "10.0.0.3", 1, []operWalk{
		{at: now.Add(-40 * time.Hour), oper: "up"},
		{at: now.Add(-30 * time.Hour), oper: "down"},
	})

	rule := InterfaceOperStatusChange{DebounceSeconds: 60, LookbackHours: 24}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	// 10.0.0.1: down 20 s < 60 s. 10.0.0.3: not walked for 30 h > 24 h.
	if got, want := operKeys(violations), "10.0.0.2/1"; got != want {
		t.Fatalf("defaults: violations = %s, want %s", got, want)
	}
	v := violations[0]
	if got, want := v.Labels["last_up"], now.Add(-50*time.Hour).Format(time.RFC3339); got != want {
		t.Errorf("last_up = %s; want %s (older than the lookback, from iface_last_up)", got, want)
	}
	// The first walk after the last up one is outside the lookback; the
	// oldest walk inside it stands in.
	if got, want := v.Labels["down_since"], now.Add(-10*time.Hour).Format(time.RFC3339); got != want {
		t.Errorf("down_since = %s; want %s", got, want)
	}

	// Params as they arrive from a stored instance: JSON numbers.
	violations, err = rule.EvaluateScoped(ctx, h.Conn, ScopeSelector{}, map[string]any{
		"debounce_seconds": float64(10),
		"lookback_hours":   float64(48),
	})
	if err != nil {
		t.Fatalf("EvaluateScoped: %v", err)
	}
	if got, want := operKeys(violations), "10.0.0.1/1,10.0.0.2/1,10.0.0.3/1"; got != want {
		t.Fatalf("debounce 10 s, lookback 48 h: violations = %s, want %s", got, want)
	}
}

// TestEvaluator_InterfaceOperStatus_ScopeAndHidden: the scope narrows
// by exporter and ifindex, and a hidden sender (here forgotten) is left
// out.
func TestEvaluator_InterfaceOperStatus_ScopeAndHidden(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	for _, dev := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
		insertOperHistory(ctx, t, h.Conn, dev, 1, []operWalk{
			{at: now.Add(-1 * time.Hour), oper: "up"},
			{at: now.Add(-30 * time.Minute), oper: "down"},
		})
	}
	insertOne(ctx, t, h.Conn, `INSERT INTO device_forgotten (exporter, forgotten_at, forgotten_by)`,
		toIPv6Bytes("10.0.0.3"), now.Add(-time.Minute), "tester")

	rule := InterfaceOperStatusChange{DebounceSeconds: 60, LookbackHours: 24}
	eval := func(scope ScopeSelector) string {
		t.Helper()
		vs, err := rule.EvaluateScoped(ctx, h.Conn, scope, rule.DefaultParams())
		if err != nil {
			t.Fatalf("EvaluateScoped(%+v): %v", scope, err)
		}
		return operKeys(vs)
	}
	if got, want := eval(ScopeSelector{}), "10.0.0.1/1,10.0.0.2/1"; got != want {
		t.Errorf("no scope: %s, want %s (10.0.0.3 is forgotten)", got, want)
	}
	if got, want := eval(ScopeSelector{Exporters: []string{"10.0.0.2"}}), "10.0.0.2/1"; got != want {
		t.Errorf("exporter scope: %s, want %s", got, want)
	}
	if got := eval(ScopeSelector{Exporters: []string{"10.0.0.2"}, IfIndex: []uint32{2}}); got != "" {
		t.Errorf("ifindex scope with no such interface: %s, want none", got)
	}
}

// TestEvaluator_InterfaceOperStatus_MaxDownDays: a link last up longer
// ago than max_down_days (default 7) is treated as retired and does not
// fire; the parameter moves the line.
func TestEvaluator_InterfaceOperStatus_MaxDownDays(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	day := 24 * time.Hour
	// Last up 3 days ago, down in every walk since.
	insertOperHistory(ctx, t, h.Conn, "10.0.0.1", 1, []operWalk{
		{at: now.Add(-3 * day), oper: "up"},
		{at: now.Add(-3*day + 15*time.Minute), oper: "down"},
		{at: now.Add(-12 * time.Hour), oper: "down"},
		{at: now.Add(-1 * time.Minute), oper: "down"},
	})
	// Last up 10 days ago.
	insertOperHistory(ctx, t, h.Conn, "10.0.0.2", 1, []operWalk{
		{at: now.Add(-10 * day), oper: "up"},
		{at: now.Add(-10*day + 15*time.Minute), oper: "down"},
		{at: now.Add(-12 * time.Hour), oper: "down"},
		{at: now.Add(-1 * time.Minute), oper: "down"},
	})

	rule := InterfaceOperStatusChange{DebounceSeconds: 60, LookbackHours: 24, MaxDownDays: 7}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if got, want := operKeys(violations), "10.0.0.1/1"; got != want {
		t.Fatalf("default 7 days: violations = %s, want %s", got, want)
	}

	// A stored instance that predates the parameter has no
	// max_down_days: the template's 7 applies.
	violations, err = rule.EvaluateScoped(ctx, h.Conn, ScopeSelector{}, map[string]any{
		"debounce_seconds": float64(60), "lookback_hours": float64(24),
	})
	if err != nil {
		t.Fatalf("EvaluateScoped: %v", err)
	}
	if got, want := operKeys(violations), "10.0.0.1/1"; got != want {
		t.Fatalf("absent max_down_days: violations = %s, want %s", got, want)
	}

	for _, c := range []struct {
		days float64
		want string
	}{
		{14, "10.0.0.1/1,10.0.0.2/1"},
		{2, ""},
		{0, "10.0.0.1/1"}, // 0 = the default
	} {
		violations, err = rule.EvaluateScoped(ctx, h.Conn, ScopeSelector{}, map[string]any{
			"debounce_seconds": float64(60), "lookback_hours": float64(24), "max_down_days": c.days,
		})
		if err != nil {
			t.Fatalf("EvaluateScoped(max_down_days %v): %v", c.days, err)
		}
		if got := operKeys(violations); got != c.want {
			t.Errorf("max_down_days %v: violations = %s, want %s", c.days, got, c.want)
		}
	}
}
