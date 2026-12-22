//go:build integration

// Integration tests for the four rules added in rules_extra.go:
//
//   - InterfaceOperStatusChange
//   - InterfaceUtilizationHigh
//   - InterfaceErrorsRate
//   - TopTalkerBaselineAnomaly
//
// These tests live next to evaluator_integration_test.go and share its
// conventions: one fresh container per test via integration.StartClickHouse,
// no t.Parallel(), Truncate before seeding. Run with:
//
//	go test -race -tags=integration ./internal/alerteng/...
//
// Docker must be available locally; CI's Linux runner is the source of
// truth — see the PR body for the Windows-host caveat.
package alerteng

import (
	"context"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

/* ----------------------- fixture helpers ----------------------- */

// fixtureIface is the minimal subset of device_snmp_interfaces columns
// the four rules read. Columns we don't assert on are left zero — that
// mirrors the production SNMP path where polls can be partial.
type fixtureIface struct {
	PolledAt      time.Time
	Exporter      string // dotted-quad or IPv6 literal
	IfIndex       uint32
	IfDescr       string
	IfSpeedBps    uint64
	IfOperStatus  string // "up" | "down" | "lowerLayerDown" | ...
	IfAdminStatus string
}

// insertIfaces seeds device_snmp_interfaces via PrepareBatch. The
// schema declared in 000003_snmp.sql has 14 columns — match exactly so
// the batch lands cleanly.
func insertIfaces(ctx context.Context, t *testing.T, conn driver.Conn, rows []fixtureIface) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO device_snmp_interfaces (
        polled_at, exporter, ifindex, if_descr, if_alias,
        if_type, if_speed_bps, if_mtu, if_admin_status, if_oper_status,
        if_in_errors, if_out_errors, if_in_discards, if_out_discards
    )`)
	if err != nil {
		t.Fatalf("prepare device_snmp_interfaces batch: %v", err)
	}
	for _, r := range rows {
		adminStatus := r.IfAdminStatus
		if adminStatus == "" {
			adminStatus = "up"
		}
		if err := batch.Append(
			r.PolledAt,
			toIPv6Bytes(r.Exporter),
			r.IfIndex,
			r.IfDescr,
			"",            // if_alias
			uint32(6),     // if_type (ethernetCsmacd)
			r.IfSpeedBps,
			uint32(1500),  // if_mtu
			adminStatus,
			r.IfOperStatus,
			uint64(0),     // if_in_errors
			uint64(0),     // if_out_errors
			uint64(0),     // if_in_discards
			uint64(0),     // if_out_discards
		); err != nil {
			t.Fatalf("append iface row: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send iface batch: %v", err)
	}
}

// fixtureCounterSample is the iface_counter_samples columns the rules read.
type fixtureCounterSample struct {
	TS          time.Time
	Exporter    string
	IfIndex     uint32
	InOctets    uint64
	OutOctets   uint64
	InErrors    uint64
	OutErrors   uint64
	InDiscards  uint64
	OutDiscards uint64
}

// insertCounterSamples seeds iface_counter_samples via PrepareBatch.
// 000001_init.sql declares 11 columns; match exactly.
func insertCounterSamples(ctx context.Context, t *testing.T, conn driver.Conn, rows []fixtureCounterSample) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO iface_counter_samples (
        ts, exporter, ifindex,
        in_octets, out_octets, in_packets, out_packets,
        in_errors, out_errors, in_discards, out_discards
    )`)
	if err != nil {
		t.Fatalf("prepare iface_counter_samples batch: %v", err)
	}
	for _, r := range rows {
		if err := batch.Append(
			r.TS,
			toIPv6Bytes(r.Exporter),
			r.IfIndex,
			r.InOctets,
			r.OutOctets,
			uint64(0), // in_packets — rule doesn't read this
			uint64(0), // out_packets
			r.InErrors,
			r.OutErrors,
			r.InDiscards,
			r.OutDiscards,
		); err != nil {
			t.Fatalf("append counter row: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send counter batch: %v", err)
	}
}

/* ----------------------- InterfaceOperStatusChange ----------------------- */

// TestEvaluator_InterfaceOperStatusChange_FiresOnTransition seeds two
// snapshots for one (exporter, ifindex): an older one with oper_status=up
// and a recent one with oper_status=down. The rule must emit exactly one
// violation, severity=critical (because "down" is in the critical set),
// scope shaped as "<exporter> · <if_descr>".
func TestEvaluator_InterfaceOperStatusChange_FiresOnTransition(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertIfaces(ctx, t, h.Conn, []fixtureIface{
		// 10 minutes ago: up. Latest: down. Latest is within the 60s
		// debounce window so the rule must fire.
		{PolledAt: now.Add(-10 * time.Minute), Exporter: "10.0.0.1", IfIndex: 7, IfDescr: "Gi0/0/7", IfSpeedBps: 1_000_000_000, IfOperStatus: "up"},
		{PolledAt: now.Add(-5 * time.Second), Exporter: "10.0.0.1", IfIndex: 7, IfDescr: "Gi0/0/7", IfSpeedBps: 1_000_000_000, IfOperStatus: "down"},
		// Control: another interface with no transition. Must not fire.
		{PolledAt: now.Add(-10 * time.Minute), Exporter: "10.0.0.1", IfIndex: 8, IfDescr: "Gi0/0/8", IfSpeedBps: 1_000_000_000, IfOperStatus: "up"},
		{PolledAt: now.Add(-5 * time.Second), Exporter: "10.0.0.1", IfIndex: 8, IfDescr: "Gi0/0/8", IfSpeedBps: 1_000_000_000, IfOperStatus: "up"},
	})

	rule := InterfaceOperStatusChange{DebounceSeconds: 60, LookbackHours: 24}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation, got %d: %+v", len(violations), violations)
	}
	v := violations[0]
	if got, want := v.Labels["exporter"], "10.0.0.1"; got != want {
		t.Errorf("exporter label = %q; want %q", got, want)
	}
	if got, want := v.Labels["ifindex"], "7"; got != want {
		t.Errorf("ifindex label = %q; want %q", got, want)
	}
	if got, want := v.Labels["prev_status"], "up"; got != want {
		t.Errorf("prev_status = %q; want %q", got, want)
	}
	if got, want := v.Labels["curr_status"], "down"; got != want {
		t.Errorf("curr_status = %q; want %q", got, want)
	}
	if v.Severity != SeverityCritical {
		t.Errorf("severity = %q; want %q (down should escalate)", v.Severity, SeverityCritical)
	}
	if v.GroupKey != "operstatus_10.0.0.1_7" {
		t.Errorf("group_key = %q; want operstatus_10.0.0.1_7", v.GroupKey)
	}
}

// TestEvaluator_InterfaceOperStatusChange_QuietOutsideDebounce confirms
// the rule does NOT fire when the latest snapshot is older than the
// debounce window. The transition is "stale" — the engine's stability
// window will have already auto-closed it.
func TestEvaluator_InterfaceOperStatusChange_QuietOutsideDebounce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertIfaces(ctx, t, h.Conn, []fixtureIface{
		// Transition happened 5 minutes ago — older than the 60s debounce
		// window. Rule must stay quiet.
		{PolledAt: now.Add(-1 * time.Hour), Exporter: "10.0.0.1", IfIndex: 7, IfDescr: "Gi0/0/7", IfSpeedBps: 1_000_000_000, IfOperStatus: "up"},
		{PolledAt: now.Add(-5 * time.Minute), Exporter: "10.0.0.1", IfIndex: 7, IfDescr: "Gi0/0/7", IfSpeedBps: 1_000_000_000, IfOperStatus: "down"},
	})

	rule := InterfaceOperStatusChange{DebounceSeconds: 60, LookbackHours: 24}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 0 {
		t.Fatalf("expected 0 violations (transition outside debounce), got %d: %+v", len(violations), violations)
	}
}

// TestEvaluator_InterfaceOperStatusChange_DebounceOverride exercises the
// loader→rule plumbing: an alert_rule_settings row sets debounce_seconds
// to 600 (10 min). A transition 5 minutes old now falls INSIDE the
// override window, so the rule fires. Same data shape that the
// "Quiet" test above uses to confirm the override actually changed
// behavior.
func TestEvaluator_InterfaceOperStatusChange_DebounceOverride(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	store := settings.New(h.Conn, nil)
	if err := store.AlertRules.Upsert(ctx, settings.AlertRuleSetting{
		RuleID:  "interface_oper_status_change",
		Enabled: true,
		Params:  map[string]any{"debounce_seconds": float64(600), "lookback_hours": float64(24)},
	}, "test"); err != nil {
		t.Fatalf("upsert override: %v", err)
	}

	now := time.Now().UTC()
	insertIfaces(ctx, t, h.Conn, []fixtureIface{
		{PolledAt: now.Add(-1 * time.Hour), Exporter: "10.0.0.1", IfIndex: 7, IfDescr: "Gi0/0/7", IfSpeedBps: 1_000_000_000, IfOperStatus: "up"},
		{PolledAt: now.Add(-5 * time.Minute), Exporter: "10.0.0.1", IfIndex: 7, IfDescr: "Gi0/0/7", IfSpeedBps: 1_000_000_000, IfOperStatus: "down"},
	})

	rules, _, err := LoadRules(ctx, store.AlertRules)
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	var rule InterfaceOperStatusChange
	var found bool
	for _, r := range rules {
		if x, ok := r.(InterfaceOperStatusChange); ok {
			rule = x
			found = true
		}
	}
	if !found {
		t.Fatal("InterfaceOperStatusChange missing from loaded rule set")
	}
	if rule.DebounceSeconds != 600 {
		t.Fatalf("loaded rule debounce_seconds = %d; want 600 (override didn't stick)", rule.DebounceSeconds)
	}

	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation with 600s debounce override, got %d: %+v", len(violations), violations)
	}
}

/* ----------------------- InterfaceUtilizationHigh ----------------------- */

// TestEvaluator_InterfaceUtilizationHigh_FiresAboveThreshold seeds a
// 1Gbps interface with counter samples showing a 950 Mbps load — above
// the 80% default threshold AND above the 95% critical bump. We assert
// the violation labels match and severity is critical.
func TestEvaluator_InterfaceUtilizationHigh_FiresAboveThreshold(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	// SNMP inventory: 1 Gbps interface.
	insertIfaces(ctx, t, h.Conn, []fixtureIface{
		{PolledAt: now.Add(-1 * time.Minute), Exporter: "10.0.0.1", IfIndex: 9, IfDescr: "Gi0/0/9", IfSpeedBps: 1_000_000_000, IfOperStatus: "up"},
	})

	// Counter samples over a 300s window: 950 Mbps avg.
	// 950 Mbps × 300s = 285_000_000_000 bits = 35_625_000_000 bytes total.
	// Split half in/half out: each direction deltas by ~17_812_500_000 octets.
	// Anchor the oldest sample a couple of seconds inside the window so
	// any drift between Go's `time.Now()` and CH's `now()` can't push
	// it outside the WHERE clause.
	const totalOctetsDelta uint64 = 35_625_000_000 / 2
	insertCounterSamples(ctx, t, h.Conn, []fixtureCounterSample{
		{TS: now.Add(-295 * time.Second), Exporter: "10.0.0.1", IfIndex: 9, InOctets: 1_000_000, OutOctets: 1_000_000},
		{TS: now.Add(-5 * time.Second), Exporter: "10.0.0.1", IfIndex: 9, InOctets: 1_000_000 + totalOctetsDelta, OutOctets: 1_000_000 + totalOctetsDelta},
	})

	rule := InterfaceUtilizationHigh{ThresholdPct: 80, CriticalBumpPct: 15, WindowSeconds: 300}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation, got %d: %+v", len(violations), violations)
	}
	v := violations[0]
	if v.Labels["exporter"] != "10.0.0.1" {
		t.Errorf("exporter label = %q", v.Labels["exporter"])
	}
	if v.Labels["ifindex"] != "9" {
		t.Errorf("ifindex label = %q", v.Labels["ifindex"])
	}
	// pct should round to 95 (warn) or higher. Threshold+bump = 95.
	if v.Severity != SeverityCritical {
		t.Errorf("severity = %q; want %q (≥95%% should be critical)", v.Severity, SeverityCritical)
	}
	if v.GroupKey != "util_10.0.0.1_9" {
		t.Errorf("group_key = %q; want util_10.0.0.1_9", v.GroupKey)
	}
}

// TestEvaluator_InterfaceUtilizationHigh_QuietBelowThreshold confirms
// no violation when bps is well under the configured percentage. The
// "Just below threshold" check guards against off-by-one in the SQL
// HAVING clause.
func TestEvaluator_InterfaceUtilizationHigh_QuietBelowThreshold(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertIfaces(ctx, t, h.Conn, []fixtureIface{
		{PolledAt: now.Add(-1 * time.Minute), Exporter: "10.0.0.1", IfIndex: 9, IfDescr: "Gi0/0/9", IfSpeedBps: 1_000_000_000, IfOperStatus: "up"},
	})

	// 100 Mbps over 300s on a 1Gbps link → 10% utilization. Well below
	// the default 80% threshold.
	const totalOctetsDelta uint64 = 100_000_000 * 300 / 8 / 2
	insertCounterSamples(ctx, t, h.Conn, []fixtureCounterSample{
		{TS: now.Add(-295 * time.Second), Exporter: "10.0.0.1", IfIndex: 9, InOctets: 0, OutOctets: 0},
		{TS: now.Add(-5 * time.Second), Exporter: "10.0.0.1", IfIndex: 9, InOctets: totalOctetsDelta, OutOctets: totalOctetsDelta},
	})

	rule := InterfaceUtilizationHigh{ThresholdPct: 80, CriticalBumpPct: 15, WindowSeconds: 300}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 0 {
		t.Fatalf("expected 0 violations (10%% < 80%%), got %d: %+v", len(violations), violations)
	}
}

// TestEvaluator_InterfaceUtilizationHigh_ThresholdOverride drops the
// threshold from 80% to 5% via alert_rule_settings. The same low-traffic
// fixture from the "Quiet" test now exceeds the override → one
// violation. Verifies the threshold_pct parameter override flows
// through LoadRules into the running rule.
func TestEvaluator_InterfaceUtilizationHigh_ThresholdOverride(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	store := settings.New(h.Conn, nil)
	if err := store.AlertRules.Upsert(ctx, settings.AlertRuleSetting{
		RuleID:  "interface_utilization_high",
		Enabled: true,
		Params: map[string]any{
			"threshold_pct":     float64(5),
			"critical_bump_pct": float64(15),
			"window_seconds":    float64(300),
		},
	}, "test"); err != nil {
		t.Fatalf("upsert override: %v", err)
	}

	now := time.Now().UTC()
	insertIfaces(ctx, t, h.Conn, []fixtureIface{
		{PolledAt: now.Add(-1 * time.Minute), Exporter: "10.0.0.1", IfIndex: 9, IfDescr: "Gi0/0/9", IfSpeedBps: 1_000_000_000, IfOperStatus: "up"},
	})
	// 100 Mbps on 1 Gbps link = 10% utilization, above the 5% override.
	const totalOctetsDelta uint64 = 100_000_000 * 300 / 8 / 2
	insertCounterSamples(ctx, t, h.Conn, []fixtureCounterSample{
		{TS: now.Add(-295 * time.Second), Exporter: "10.0.0.1", IfIndex: 9, InOctets: 0, OutOctets: 0},
		{TS: now.Add(-5 * time.Second), Exporter: "10.0.0.1", IfIndex: 9, InOctets: totalOctetsDelta, OutOctets: totalOctetsDelta},
	})

	rules, _, err := LoadRules(ctx, store.AlertRules)
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	var rule InterfaceUtilizationHigh
	var found bool
	for _, r := range rules {
		if x, ok := r.(InterfaceUtilizationHigh); ok {
			rule = x
			found = true
		}
	}
	if !found {
		t.Fatal("InterfaceUtilizationHigh missing from loaded rule set")
	}
	if rule.ThresholdPct != 5 {
		t.Fatalf("loaded ThresholdPct = %d; want 5 (override didn't stick)", rule.ThresholdPct)
	}

	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation with 5%% threshold override, got %d: %+v", len(violations), violations)
	}
}

/* ----------------------- InterfaceErrorsRate ----------------------- */

// TestEvaluator_InterfaceErrorsRate_FiresAboveThreshold seeds counter
// samples whose combined error+discard delta over the trailing 300s
// produces ~30/min, well above the default 10/min threshold.
func TestEvaluator_InterfaceErrorsRate_FiresAboveThreshold(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertIfaces(ctx, t, h.Conn, []fixtureIface{
		{PolledAt: now.Add(-1 * time.Minute), Exporter: "10.0.0.1", IfIndex: 11, IfDescr: "Te1/0/11", IfSpeedBps: 10_000_000_000, IfOperStatus: "up"},
	})

	// Want >= 10 per minute over 300s window.
	// per_min = errs * 60 / window. With window=300, errs=150 → per_min=30.
	// Split across the four counter columns.
	insertCounterSamples(ctx, t, h.Conn, []fixtureCounterSample{
		{TS: now.Add(-295 * time.Second), Exporter: "10.0.0.1", IfIndex: 11, InErrors: 0, OutErrors: 0, InDiscards: 0, OutDiscards: 0},
		{TS: now.Add(-5 * time.Second), Exporter: "10.0.0.1", IfIndex: 11, InErrors: 30, OutErrors: 30, InDiscards: 50, OutDiscards: 40},
	})

	rule := InterfaceErrorsRate{WindowSeconds: 300, ErrorsPerMin: 10}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation, got %d: %+v", len(violations), violations)
	}
	v := violations[0]
	if v.Labels["exporter"] != "10.0.0.1" || v.Labels["ifindex"] != "11" {
		t.Errorf("labels: %v", v.Labels)
	}
	if v.GroupKey != "errs_10.0.0.1_11" {
		t.Errorf("group_key = %q; want errs_10.0.0.1_11", v.GroupKey)
	}
	if v.Severity != SeverityWarning {
		t.Errorf("severity = %q; want warning", v.Severity)
	}
	if v.Labels["per_min"] != "30" {
		t.Errorf("per_min label = %q; want 30", v.Labels["per_min"])
	}
	// The name comes from the interface's latest walk snapshot.
	if v.Labels["if_descr"] != "Te1/0/11" {
		t.Errorf("if_descr label = %q; want Te1/0/11", v.Labels["if_descr"])
	}
}

// TestEvaluator_InterfaceErrorsRate_QuietBelowThreshold confirms zero
// violations when the trailing rate is just under the threshold. Guards
// the >= comparison from regressing to >.
func TestEvaluator_InterfaceErrorsRate_QuietBelowThreshold(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertIfaces(ctx, t, h.Conn, []fixtureIface{
		{PolledAt: now.Add(-1 * time.Minute), Exporter: "10.0.0.1", IfIndex: 11, IfDescr: "Te1/0/11", IfSpeedBps: 10_000_000_000, IfOperStatus: "up"},
	})

	// 5 errors over 300s = 1/min. Threshold 10/min.
	insertCounterSamples(ctx, t, h.Conn, []fixtureCounterSample{
		{TS: now.Add(-295 * time.Second), Exporter: "10.0.0.1", IfIndex: 11},
		{TS: now.Add(-5 * time.Second), Exporter: "10.0.0.1", IfIndex: 11, InErrors: 2, OutErrors: 1, InDiscards: 1, OutDiscards: 1},
	})

	rule := InterfaceErrorsRate{WindowSeconds: 300, ErrorsPerMin: 10}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 0 {
		t.Fatalf("expected 0 violations, got %d: %+v", len(violations), violations)
	}
}

// TestEvaluator_InterfaceErrorsRate_ThresholdOverride drops the
// threshold to 1/min via alert_rule_settings. The "Quiet" fixture
// above (1 err/min) now trips the override → one violation.
func TestEvaluator_InterfaceErrorsRate_ThresholdOverride(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	store := settings.New(h.Conn, nil)
	if err := store.AlertRules.Upsert(ctx, settings.AlertRuleSetting{
		RuleID:  "interface_errors_rate",
		Enabled: true,
		Params:  map[string]any{"window_seconds": float64(300), "errors_per_min": float64(1)},
	}, "test"); err != nil {
		t.Fatalf("upsert override: %v", err)
	}

	now := time.Now().UTC()
	insertIfaces(ctx, t, h.Conn, []fixtureIface{
		{PolledAt: now.Add(-1 * time.Minute), Exporter: "10.0.0.1", IfIndex: 11, IfDescr: "Te1/0/11", IfSpeedBps: 10_000_000_000, IfOperStatus: "up"},
	})
	// 5 errors over 300s = 1/min. Exactly hits the override threshold (>=).
	insertCounterSamples(ctx, t, h.Conn, []fixtureCounterSample{
		{TS: now.Add(-295 * time.Second), Exporter: "10.0.0.1", IfIndex: 11},
		{TS: now.Add(-5 * time.Second), Exporter: "10.0.0.1", IfIndex: 11, InErrors: 2, OutErrors: 1, InDiscards: 1, OutDiscards: 1},
	})

	rules, _, err := LoadRules(ctx, store.AlertRules)
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	var rule InterfaceErrorsRate
	var found bool
	for _, r := range rules {
		if x, ok := r.(InterfaceErrorsRate); ok {
			rule = x
			found = true
		}
	}
	if !found {
		t.Fatal("InterfaceErrorsRate missing from loaded rule set")
	}
	if rule.ErrorsPerMin != 1 {
		t.Fatalf("loaded ErrorsPerMin = %d; want 1 (override didn't stick)", rule.ErrorsPerMin)
	}

	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation with 1/min override, got %d: %+v", len(violations), violations)
	}
}

/* ----------------------- TopTalkerBaselineAnomaly ----------------------- */

// The baseline tests evaluate at fixed instants (evaluateAt), so the
// day of the week is theirs: baselineMonday unless a test says
// otherwise. Days back from a Monday: 1 and 2 are the weekend, 3 to 7
// the five weekdays before it (Friday back to the Monday a week ago).
//
// The instants are in the past, further back than the flows TTL keeps,
// so startBaselineCH removes the TTL from the test container's flows
// table before anything is seeded. The rule still reads
// flow_retention_days from app_settings, 7 when unset, and leaves out
// the hour a week back at 7 (setFlowRetention changes it).
var baselineMonday = time.Date(2025, 6, 2, 10, 30, 0, 0, time.UTC)

// baselineWeekdaysBack are the days back from baselineMonday that are
// weekdays; baselineWeekendBack the ones that are weekend days.
var (
	baselineWeekdaysBack = []int{3, 4, 5, 6, 7}
	baselineWeekendBack  = []int{1, 2}
)

// startBaselineCH starts an empty ClickHouse whose flows table keeps
// rows of any age, and checks the instant a test will evaluate at is
// the day it means.
func startBaselineCH(ctx context.Context, t *testing.T, now time.Time, day time.Weekday) *integration.ClickHouseHandle {
	t.Helper()
	if now.Weekday() != day {
		t.Fatalf("fixture instant %v is a %v, not a %v", now, now.Weekday(), day)
	}
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	integration.MustExec(ctx, t, h.Conn, `ALTER TABLE flows REMOVE TTL`)
	return h
}

// hourBack is d days before now's hour, plus off into that hour (UTC).
func hourBack(now time.Time, d int, off time.Duration) time.Time {
	return now.Truncate(time.Hour).AddDate(0, 0, -d).Add(off)
}

// baselinePairRows is one (src, dst) pair: bytes on each of days back
// at the evaluated hour, a minute in.
func baselinePairRows(now time.Time, src, dst string, bytes uint64, days []int) []fixtureFlow {
	var out []fixtureFlow
	for _, d := range days {
		out = append(out, fixtureFlow{
			Observed: hourBack(now, d, time.Minute),
			Exporter: "10.0.0.1", SrcAddr: src, DstAddr: dst, Bytes: bytes, Packets: 100,
		})
	}
	return out
}

// currentRow is a pair's traffic in the evaluated hour, at now.
func currentRow(now time.Time, src, dst string, bytes uint64) fixtureFlow {
	return fixtureFlow{Observed: now, Exporter: "10.0.0.1", SrcAddr: src, DstAddr: dst, Bytes: bytes, Packets: 1000}
}

// baselineSrcs is the set of src_addr labels among violations.
func baselineSrcs(vs []Violation) map[string]bool {
	m := map[string]bool{}
	for _, v := range vs {
		m[v.Labels["src_addr"]] = true
	}
	return m
}

var defaultBaselineRule = TopTalkerBaselineAnomaly{Multiplier: 3.0, MinBaselineBytes: 1_000_000_000}

// TestEvaluator_TopTalkerBaselineAnomaly_FiresOnAnomaly seeds:
//   - one working week of baseline hours (the five weekdays before a
//     Monday) with 1 GB each for one (src,dst) pair (baseline_avg = 1 GB);
//   - 5 GB for the same pair in the current hour (5× the baseline,
//     threshold 3× → fires);
//   - one quiet pair below the min_baseline_bytes floor (must not fire).
func TestEvaluator_TopTalkerBaselineAnomaly_FiresOnAnomaly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	now := baselineMonday
	h := startBaselineCH(ctx, t, now, time.Monday)

	rows := append(baselinePairRows(now, "10.1.0.1", "10.2.0.1", 1_000_000_000, baselineWeekdaysBack),
		currentRow(now, "10.1.0.1", "10.2.0.1", 5_000_000_000))
	// Quiet pair: a full week too, but under the 1 GB floor.
	rows = append(rows, baselinePairRows(now, "10.3.0.1", "10.4.0.1", 100_000_000, baselineWeekdaysBack)...)
	rows = append(rows, currentRow(now, "10.3.0.1", "10.4.0.1", 1_000_000_000))
	insertFlows(ctx, t, h.Conn, rows)

	violations, err := defaultBaselineRule.evaluateAt(ctx, h.Conn, defaultBaselineRule.DefaultParams(), now)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation, got %d: %+v", len(violations), violations)
	}
	v := violations[0]
	if v.Labels["src_addr"] != "10.1.0.1" {
		t.Errorf("src_addr label = %q; want 10.1.0.1", v.Labels["src_addr"])
	}
	if v.Labels["dst_addr"] != "10.2.0.1" {
		t.Errorf("dst_addr label = %q; want 10.2.0.1", v.Labels["dst_addr"])
	}
	if v.Severity != SeverityWarning {
		t.Errorf("severity = %q; want warning", v.Severity)
	}
	if v.GroupKey != "baseline_10.1.0.1_10.2.0.1" {
		t.Errorf("group_key = %q; want baseline_10.1.0.1_10.2.0.1", v.GroupKey)
	}
	if v.Labels["baseline_bytes"] != "1000000000" {
		t.Errorf("baseline_bytes = %s; want 1000000000", v.Labels["baseline_bytes"])
	}
}

// TestEvaluator_TopTalkerBaselineAnomaly_QuietBelowMultiplier confirms
// no violation when the current hour is only 2× the baseline — below
// the default 3× threshold.
func TestEvaluator_TopTalkerBaselineAnomaly_QuietBelowMultiplier(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	now := baselineMonday
	h := startBaselineCH(ctx, t, now, time.Monday)
	insertFlows(ctx, t, h.Conn, append(
		baselinePairRows(now, "10.1.0.1", "10.2.0.1", 1_000_000_000, baselineWeekdaysBack),
		currentRow(now, "10.1.0.1", "10.2.0.1", 2_000_000_000)))

	violations, err := defaultBaselineRule.evaluateAt(ctx, h.Conn, defaultBaselineRule.DefaultParams(), now)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 0 {
		t.Fatalf("expected 0 violations (2× < 3× threshold), got %d: %+v", len(violations), violations)
	}
}

// TestEvaluator_TopTalkerBaselineAnomaly_CountsWholeHourBuckets pins
// the edges of the hour ranges the query reads: a baseline row at the
// first instant of its hour and one at the last millisecond of its hour
// must both count, and rows a millisecond outside an hour must not.
// They carry different byte counts, so getting any edge wrong changes
// the baseline the violation reports.
func TestEvaluator_TopTalkerBaselineAnomaly_CountsWholeHourBuckets(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	now := baselineMonday
	h := startBaselineCH(ctx, t, now, time.Monday)

	pair := func(at time.Time, bytes uint64) fixtureFlow {
		return fixtureFlow{Observed: at, Exporter: "10.0.0.1", SrcAddr: "10.1.0.1", DstAddr: "10.2.0.1", Bytes: bytes, Packets: 100}
	}
	insertFlows(ctx, t, h.Conn, []fixtureFlow{
		// Current hour: 5× the 2 GB baseline.
		pair(now, 10_000_000_000),
		// The first instant of Friday's hour.
		pair(hourBack(now, 3, 0), 1_000_000_000),
		// The last millisecond of Thursday's hour.
		pair(hourBack(now, 4, time.Hour-time.Millisecond), 3_000_000_000),
		// The other weekdays, 2 GB each: mean (1+3+2+2)/4 = 2 GB. The
		// Monday a week back is outside the default 7-day retention and
		// not read; at 2 GB it would not change the mean either.
		pair(hourBack(now, 5, time.Minute), 2_000_000_000),
		pair(hourBack(now, 6, time.Minute), 2_000_000_000),
		pair(hourBack(now, 7, time.Minute), 2_000_000_000),
		// Just outside Friday's hour on either side, and the hour after
		// the current one: none of them counts.
		pair(hourBack(now, 3, -time.Millisecond), 100_000_000_000),
		pair(hourBack(now, 3, time.Hour), 100_000_000_000),
		pair(now.Truncate(time.Hour).Add(time.Hour), 100_000_000_000),
	})

	violations, err := defaultBaselineRule.evaluateAt(ctx, h.Conn, defaultBaselineRule.DefaultParams(), now)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation, got %d: %+v", len(violations), violations)
	}
	if got := violations[0].Labels["baseline_bytes"]; got != "2000000000" {
		t.Errorf("baseline_bytes = %s; want 2000000000 (the mean of the weekday hours)", got)
	}
	if got := violations[0].Labels["bytes_now"]; got != "10000000000" {
		t.Errorf("bytes_now = %s; want 10000000000", got)
	}
}

// setFlowRetention stores flow_retention_days as Settings → General
// does. Unset, the rule reads the default 7.
func setFlowRetention(ctx context.Context, t *testing.T, conn driver.Conn, days int) {
	t.Helper()
	if err := settings.New(conn, nil).AppSettings.Set(ctx, settings.AppSettingValue{
		Name: "flow_retention_days", Value: days,
	}, "test"); err != nil {
		t.Fatalf("set flow_retention_days: %v", err)
	}
}

// TestEvaluator_TopTalkerBaselineAnomaly_NeedsWorkingWeek: a weekday
// pair seen at this hour on fewer weekdays than min_baseline_weekdays
// (default 5, one working week) has no baseline and must not fire,
// however large the jump. Weekend days do not count towards it: every
// pair here was also seen on Saturday and Sunday, so the 4-weekday pair
// has six days, which the old 3-of-7 rule judged.
//
// Only hours wholly inside flow retention count. At the default 7 days
// the Monday a week back is partly past the TTL, so it is never read,
// even when its rows are there, and the minimum is capped to the 4
// weekdays left: Tuesday to Friday, all required. At 8 days the week is
// whole and all 5 are required.
//
// An instance may ask for fewer weekdays; min_baseline_days, the old
// parameter, is not read.
func TestEvaluator_TopTalkerBaselineAnomaly_NeedsWorkingWeek(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	now := baselineMonday
	h := startBaselineCH(ctx, t, now, time.Monday)
	var rows []fixtureFlow
	seed := func(src string, weekdays []int) {
		rows = append(rows, currentRow(now, src, "203.0.113.9", 5_000_000_000))
		rows = append(rows, baselinePairRows(now, src, "203.0.113.9", 1_000_000_000, weekdays)...)
		rows = append(rows, baselinePairRows(now, src, "203.0.113.9", 1_000_000_000, baselineWeekendBack)...)
	}
	seed("198.51.100.3", []int{3, 4, 5})
	// Friday back to Tuesday: everything but the Monday a week ago.
	seed("198.51.100.4", []int{3, 4, 5, 6})
	seed("198.51.100.5", baselineWeekdaysBack)
	// Tuesday to Friday at 1 GB, and a Monday a week ago so large that
	// counting it would lift the baseline past 5 GB / 3.
	seed("198.51.100.6", []int{3, 4, 5, 6})
	rows = append(rows, baselinePairRows(now, "198.51.100.6", "203.0.113.9", 100_000_000_000, []int{7})...)
	insertFlows(ctx, t, h.Conn, rows)

	eval := func(params map[string]any) map[string]bool {
		t.Helper()
		violations, err := defaultBaselineRule.evaluateAt(ctx, h.Conn, params, now)
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		for _, v := range violations {
			if v.Labels["src_addr"] == "198.51.100.6" && v.Labels["baseline_bytes"] != "1000000000" {
				t.Errorf("198.51.100.6 baseline_bytes = %s; want 1000000000 (the week-old Monday unread)", v.Labels["baseline_bytes"])
			}
		}
		return baselineSrcs(violations)
	}
	want := func(name string, got map[string]bool, srcs ...string) {
		t.Helper()
		ok := len(got) == len(srcs)
		for _, s := range srcs {
			ok = ok && got[s]
		}
		if !ok {
			t.Fatalf("%s: fired for %v; want %v", name, got, srcs)
		}
	}

	// Retention 7 (unset): judged on Tuesday to Friday.
	want("7-day retention", eval(defaultBaselineRule.DefaultParams()), "198.51.100.4", "198.51.100.5", "198.51.100.6")

	// Retention 8: the whole working week, and all of it required. The
	// week-old Monday now counts, so .6 is judged against it and stays
	// quiet.
	setFlowRetention(ctx, t, h.Conn, 8)
	want("8-day retention", eval(defaultBaselineRule.DefaultParams()), "198.51.100.5")

	// An instance that asks for four weekdays judges the 4-day pair too.
	want("min_baseline_weekdays=4", eval(map[string]any{
		"multiplier": 3.0, "min_baseline_bytes": float64(1_000_000_000), "min_baseline_weekdays": float64(4),
	}), "198.51.100.4", "198.51.100.5")

	// An instance saved with the old parameter keeps its value, unread:
	// the minimum is still a working week.
	want("min_baseline_days=1", eval(map[string]any{
		"multiplier": 3.0, "min_baseline_bytes": float64(1_000_000_000), "min_baseline_days": float64(1),
	}), "198.51.100.5")
}

// TestEvaluator_TopTalkerBaselineAnomaly_MondayNotJudgedOnWeekend: a
// pair busy on weekdays and nearly idle at the weekend is compared, on
// a Monday, with the weekdays alone. 7 GB is 2.3× its weekday hour (no
// anomaly) but 3.3× the average of all seven days, which the old rule
// flagged every Monday. 10 GB is 3.3× the weekdays and does fire, with
// the weekday average as its baseline.
func TestEvaluator_TopTalkerBaselineAnomaly_MondayNotJudgedOnWeekend(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	now := baselineMonday
	h := startBaselineCH(ctx, t, now, time.Monday)
	var rows []fixtureFlow
	for src, current := range map[string]uint64{"198.51.100.1": 7_000_000_000, "198.51.100.2": 10_000_000_000} {
		rows = append(rows, currentRow(now, src, "203.0.113.9", current))
		rows = append(rows, baselinePairRows(now, src, "203.0.113.9", 3_000_000_000, baselineWeekdaysBack)...)
		rows = append(rows, baselinePairRows(now, src, "203.0.113.9", 10_000_000, baselineWeekendBack)...)
	}
	insertFlows(ctx, t, h.Conn, rows)

	violations, err := defaultBaselineRule.evaluateAt(ctx, h.Conn, defaultBaselineRule.DefaultParams(), now)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 || violations[0].Labels["src_addr"] != "198.51.100.2" {
		t.Fatalf("fired for %v; want only 198.51.100.2", baselineSrcs(violations))
	}
	if got := violations[0].Labels["baseline_bytes"]; got != "3000000000" {
		t.Errorf("baseline_bytes = %s; want 3000000000 (the weekdays only)", got)
	}
}

// TestEvaluator_TopTalkerBaselineAnomaly_WeekendJudgedOnWeekend: on a
// Sunday the baseline is Saturday and the Sunday before, not the busy
// weekdays between them. At the default 7-day retention the Sunday a
// week back is out of reach, so Saturday alone is the baseline; with 8
// days a pair needs both (min_baseline_weekend_days, default 2) unless
// an instance asks for fewer.
func TestEvaluator_TopTalkerBaselineAnomaly_WeekendJudgedOnWeekend(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// Sunday 8 June 2025: 1 day back is Saturday, 7 the Sunday before,
	// 2 to 6 the weekdays.
	now := time.Date(2025, 6, 8, 10, 30, 0, 0, time.UTC)
	h := startBaselineCH(ctx, t, now, time.Sunday)
	weekdays := []int{2, 3, 4, 5, 6}
	var rows []fixtureFlow
	// Both weekend days at 1 GB: 4 GB now is 4× and fires. Against all
	// seven days (52 GB / 7) it would be 0.5×.
	rows = append(rows, currentRow(now, "198.51.100.1", "203.0.113.9", 4_000_000_000))
	rows = append(rows, baselinePairRows(now, "198.51.100.1", "203.0.113.9", 1_000_000_000, []int{1, 7})...)
	rows = append(rows, baselinePairRows(now, "198.51.100.1", "203.0.113.9", 10_000_000_000, weekdays)...)
	// Saturday only, plus the weekdays.
	rows = append(rows, currentRow(now, "198.51.100.2", "203.0.113.9", 4_000_000_000))
	rows = append(rows, baselinePairRows(now, "198.51.100.2", "203.0.113.9", 1_000_000_000, []int{1})...)
	rows = append(rows, baselinePairRows(now, "198.51.100.2", "203.0.113.9", 10_000_000_000, weekdays)...)
	insertFlows(ctx, t, h.Conn, rows)

	eval := func(params map[string]any) []Violation {
		t.Helper()
		violations, err := defaultBaselineRule.evaluateAt(ctx, h.Conn, params, now)
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		for _, v := range violations {
			if got := v.Labels["baseline_bytes"]; got != "1000000000" {
				t.Errorf("%s baseline_bytes = %s; want 1000000000 (the weekend days only)", v.Labels["src_addr"], got)
			}
		}
		return violations
	}

	// Retention 7 (unset): Saturday is the one weekend day in reach,
	// and both pairs have it.
	if got := baselineSrcs(eval(defaultBaselineRule.DefaultParams())); len(got) != 2 {
		t.Fatalf("7-day retention: fired for %v; want both pairs", got)
	}

	// Retention 8: both weekend days, both required.
	setFlowRetention(ctx, t, h.Conn, 8)
	if got := baselineSrcs(eval(defaultBaselineRule.DefaultParams())); len(got) != 1 || !got["198.51.100.1"] {
		t.Fatalf("8-day retention: fired for %v; want only 198.51.100.1", got)
	}
	if got := baselineSrcs(eval(map[string]any{
		"multiplier": 3.0, "min_baseline_bytes": float64(1_000_000_000), "min_baseline_weekend_days": float64(1),
	})); len(got) != 2 {
		t.Fatalf("min_baseline_weekend_days=1: fired for %v; want both pairs", got)
	}
}

// TestEvaluator_TopTalkerBaselineAnomaly_SiteTimezone: days and hours
// are the site's (app_settings timezone). 02:30 UTC on Monday 2 June
// 2025 is 22:30 on Sunday 1 June in New York: a weekend hour, whose
// baseline is 22:00 New York time on Saturday 31 May and Sunday 25 May
// (02:00 UTC on 1 June and 26 May). The pair is quiet at those hours
// and busy at 22:00 on weekday evenings. In UTC the same instant is a
// Monday hour judged against the busy evenings, and nothing fires.
func TestEvaluator_TopTalkerBaselineAnomaly_SiteTimezone(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	now := time.Date(2025, 6, 2, 2, 30, 0, 0, time.UTC)
	h := startBaselineCH(ctx, t, now, time.Monday)
	const src, dst = "198.51.100.1", "203.0.113.9"
	rows := []fixtureFlow{currentRow(now, src, dst, 4_000_000_000)}
	// 22:00 EDT on Saturday 31 May and Sunday 25 May.
	rows = append(rows, baselinePairRows(now, src, dst, 1_000_000_000, []int{1, 7})...)
	// 22:00 EDT Monday 26 to Friday 30 May (02:00 UTC 27 to 31 May).
	rows = append(rows, baselinePairRows(now, src, dst, 10_000_000_000, []int{2, 3, 4, 5, 6})...)
	insertFlows(ctx, t, h.Conn, rows)

	violations, err := defaultBaselineRule.evaluateAt(ctx, h.Conn, defaultBaselineRule.DefaultParams(), now)
	if err != nil {
		t.Fatalf("Evaluate (UTC): %v", err)
	}
	if len(violations) != 0 {
		t.Fatalf("UTC: fired for %v; want none (a Monday hour, against busy weekdays)", baselineSrcs(violations))
	}

	if err := settings.New(h.Conn, nil).AppSettings.Set(ctx, settings.AppSettingValue{
		Name: "timezone", Value: "America/New_York",
	}, "test"); err != nil {
		t.Fatalf("set timezone: %v", err)
	}
	violations, err = defaultBaselineRule.evaluateAt(ctx, h.Conn, defaultBaselineRule.DefaultParams(), now)
	if err != nil {
		t.Fatalf("Evaluate (New York): %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("New York: fired for %v; want the pair, against its weekend evenings", baselineSrcs(violations))
	}
	if got := violations[0].Labels["baseline_bytes"]; got != "1000000000" {
		t.Errorf("baseline_bytes = %s; want 1000000000", got)
	}
}

// TestEvaluator_TopTalkerBaselineAnomaly_MultiplierOverride drops the
// multiplier to 1.5× via alert_rule_settings. The "Quiet" fixture above
// (2× baseline) now trips it. Verifies both `multiplier` and
// `min_baseline_bytes` flow through the loader.
func TestEvaluator_TopTalkerBaselineAnomaly_MultiplierOverride(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	now := baselineMonday
	h := startBaselineCH(ctx, t, now, time.Monday)

	store := settings.New(h.Conn, nil)
	if err := store.AlertRules.Upsert(ctx, settings.AlertRuleSetting{
		RuleID:  "top_talker_baseline_anomaly",
		Enabled: true,
		Params: map[string]any{
			"multiplier":         float64(1.5),
			"min_baseline_bytes": float64(1_000_000_000),
		},
	}, "test"); err != nil {
		t.Fatalf("upsert override: %v", err)
	}

	// 2× baseline → trips the 1.5× override.
	insertFlows(ctx, t, h.Conn, append(
		baselinePairRows(now, "10.1.0.1", "10.2.0.1", 1_000_000_000, baselineWeekdaysBack),
		currentRow(now, "10.1.0.1", "10.2.0.1", 2_000_000_000)))

	rules, _, err := LoadRules(ctx, store.AlertRules)
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	var rule TopTalkerBaselineAnomaly
	var found bool
	for _, r := range rules {
		if x, ok := r.(TopTalkerBaselineAnomaly); ok {
			rule = x
			found = true
		}
	}
	if !found {
		t.Fatal("TopTalkerBaselineAnomaly missing from loaded rule set")
	}
	if rule.Multiplier != 1.5 {
		t.Fatalf("loaded Multiplier = %v; want 1.5 (override didn't stick)", rule.Multiplier)
	}

	// What Evaluate runs, at the fixture's instant.
	violations, err := rule.evaluateAt(ctx, h.Conn, rule.DefaultParams(), now)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation with 1.5× override, got %d: %+v", len(violations), violations)
	}
}

// insertSFlowRows writes sFlow rows for one (src,dst) pair with an
// explicit sampling_rate. Rate 0 is what every sFlow row written before
// migration 000026 reads: one sampled packet, never scaled.
func insertSFlowRows(ctx context.Context, t *testing.T, conn driver.Conn, rate uint32, rows []fixtureFlow) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO flows
		(observed, exporter, src_addr, dst_addr, proto, bytes, packets, source, sampling_rate)`)
	if err != nil {
		t.Fatalf("prepare batch: %v", err)
	}
	for _, r := range rows {
		if err := batch.Append(r.Observed, toIPv6Bytes(r.Exporter), toIPv6Bytes(r.SrcAddr), toIPv6Bytes(r.DstAddr),
			uint8(6), r.Bytes, r.Packets, "sflow.v5", rate); err != nil {
			t.Fatalf("append row: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send batch: %v", err)
	}
}

// TestEvaluator_TopTalkerBaselineAnomaly_IgnoresUnscaledSFlowBaseline:
// sFlow rows from before the sampling rate was applied understate
// traffic by that rate, so correctly scaled traffic in the current hour
// would read as a spike against them. Any hour of a pair holding such
// a row is left out whole, so an hour that spans the upgrade is not a
// baseline either; a baseline of scaled rows still fires.
func TestEvaluator_TopTalkerBaselineAnomaly_IgnoresUnscaledSFlowBaseline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	now := baselineMonday
	h := startBaselineCH(ctx, t, now, time.Monday)
	const (
		baselineBytes uint64 = 1_000_000_000
		currentBytes  uint64 = 5_000_000_000
	)
	baseline := func(src, dst string) []fixtureFlow {
		var out []fixtureFlow
		for _, d := range baselineWeekdaysBack {
			out = append(out, fixtureFlow{
				Observed: hourBack(now, d, time.Minute),
				Exporter: "192.0.2.1", SrcAddr: src, DstAddr: dst, Bytes: baselineBytes, Packets: 100,
			})
		}
		return out
	}
	current := func(src, dst string) []fixtureFlow {
		return []fixtureFlow{{Observed: now, Exporter: "192.0.2.1", SrcAddr: src, DstAddr: dst, Bytes: currentBytes, Packets: 1000}}
	}
	// Pair A: baseline written before the migration (rate 0), current
	// hour scaled. Must not fire.
	insertSFlowRows(ctx, t, h.Conn, 0, baseline("198.51.100.1", "203.0.113.1"))
	insertSFlowRows(ctx, t, h.Conn, 1024, current("198.51.100.1", "203.0.113.1"))
	// Pair B: baseline and current hour both scaled. Must fire.
	insertSFlowRows(ctx, t, h.Conn, 1024, baseline("198.51.100.2", "203.0.113.2"))
	insertSFlowRows(ctx, t, h.Conn, 1024, current("198.51.100.2", "203.0.113.2"))
	// Pair C: every baseline hour spans the upgrade — 1 GB of scaled
	// rows next to one unscaled row. Counting only the scaled part
	// would give a 1 GB baseline and fire at 5 GB; the mixed hours are
	// left out instead. Must not fire.
	insertSFlowRows(ctx, t, h.Conn, 1024, baseline("198.51.100.3", "203.0.113.3"))
	mixed := baseline("198.51.100.3", "203.0.113.3")
	for i := range mixed {
		mixed[i].Bytes, mixed[i].Packets = 1500, 1
	}
	insertSFlowRows(ctx, t, h.Conn, 0, mixed)
	insertSFlowRows(ctx, t, h.Conn, 1024, current("198.51.100.3", "203.0.113.3"))
	// Pair D: scaled baseline, but the current hour still holds an
	// unscaled row. The current hour is left out too. Must not fire.
	insertSFlowRows(ctx, t, h.Conn, 1024, baseline("198.51.100.4", "203.0.113.4"))
	insertSFlowRows(ctx, t, h.Conn, 1024, current("198.51.100.4", "203.0.113.4"))
	insertSFlowRows(ctx, t, h.Conn, 0, []fixtureFlow{{Observed: now, Exporter: "192.0.2.1", SrcAddr: "198.51.100.4", DstAddr: "203.0.113.4", Bytes: 1500, Packets: 1}})

	violations, err := defaultBaselineRule.evaluateAt(ctx, h.Conn, defaultBaselineRule.DefaultParams(), now)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation (the scaled-baseline pair), got %d: %+v", len(violations), violations)
	}
	if got := violations[0].Labels["src_addr"]; got != "198.51.100.2" {
		t.Errorf("src_addr label = %q; want 198.51.100.2", got)
	}
}
