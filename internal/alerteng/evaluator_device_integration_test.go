//go:build integration

// Integration tests for the four rules added in rules_device.go:
//
//   - DeviceCPUHigh
//   - DeviceMemoryHigh
//   - DeviceStorageHigh
//   - DeviceUnreachable
//
// Same conventions as evaluator_extra_integration_test.go: one fresh
// container per test via integration.StartClickHouse, no t.Parallel(),
// Truncate before seeding. Run with:
//
//	go test -race -tags=integration ./internal/alerteng/...
package alerteng

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

/* ----------------------- fixture helpers ----------------------- */

// fixtureResource is the columns of device_resource_samples the device
// rules read. Source is optional — the tests that don't care leave it
// blank and the violation copy degrades cleanly.
type fixtureResource struct {
	PolledAt     time.Time
	Exporter     string
	Kind         string // "cpu" | "memory" | "storage" | …
	Component    string
	ValuePercent float32
	ValueBytes   uint64
	MaxBytes     uint64
	Source       string
}

// insertResources seeds device_resource_samples. 000012_device_resources.sql
// declares 8 columns — match exactly so the batch lands cleanly.
func insertResources(ctx context.Context, t *testing.T, conn driver.Conn, rows []fixtureResource) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO device_resource_samples (
        polled_at, exporter, kind, component,
        value_percent, value_bytes, max_bytes, source
    )`)
	if err != nil {
		t.Fatalf("prepare device_resource_samples batch: %v", err)
	}
	for _, r := range rows {
		if err := batch.Append(
			r.PolledAt,
			toIPv6Bytes(r.Exporter),
			r.Kind,
			r.Component,
			r.ValuePercent,
			r.ValueBytes,
			r.MaxBytes,
			r.Source,
		); err != nil {
			t.Fatalf("append resource row: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send resource batch: %v", err)
	}
}

// fixtureInventory is the subset of device_inventory columns the
// unreachable rule reads. The full table has 11 columns; we fill the
// rest with sensible zero defaults.
type fixtureInventory struct {
	PolledAt   time.Time
	Exporter   string
	SysName    string
	PollStatus string // "ok" | "partial" | "error"
}

func insertInventory(ctx context.Context, t *testing.T, conn driver.Conn, rows []fixtureInventory) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO device_inventory (
        polled_at, exporter, sys_descr, sys_object_id, sys_uptime_ms,
        sys_name, sys_location, sys_contact, iface_count,
        poll_duration_ms, poll_status
    )`)
	if err != nil {
		t.Fatalf("prepare device_inventory batch: %v", err)
	}
	for _, r := range rows {
		if err := batch.Append(
			r.PolledAt,
			toIPv6Bytes(r.Exporter),
			"",            // sys_descr
			"",            // sys_object_id
			uint64(0),     // sys_uptime_ms
			r.SysName,
			"",            // sys_location
			"",            // sys_contact
			uint32(0),     // iface_count
			uint32(0),     // poll_duration_ms
			r.PollStatus,
		); err != nil {
			t.Fatalf("append inventory row: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send inventory batch: %v", err)
	}
}

/* ----------------------- DeviceCPUHigh ----------------------- */

// TestEvaluator_DeviceCPUHigh_FiresAboveThreshold seeds two CPU rows on
// one exporter — an old below-threshold reading and a fresh 96% reading.
// argMax picks the fresh row, the WHERE pct >= 80 filter accepts it, and
// because 96 >= 95 we expect severity=critical.
func TestEvaluator_DeviceCPUHigh_FiresAboveThreshold(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertResources(ctx, t, h.Conn, []fixtureResource{
		{PolledAt: now.Add(-15 * time.Minute), Exporter: "10.0.0.1", Kind: "cpu", Component: "Processor 1", ValuePercent: 20, Source: "cisco-process"},
		{PolledAt: now.Add(-5 * time.Second), Exporter: "10.0.0.1", Kind: "cpu", Component: "Processor 1", ValuePercent: 96, Source: "cisco-process"},
		// Quiet control: different component below threshold, latest reading.
		{PolledAt: now.Add(-5 * time.Second), Exporter: "10.0.0.1", Kind: "cpu", Component: "Processor 2", ValuePercent: 35, Source: "cisco-process"},
		// Wrong kind — should never reach the CPU rule's scan.
		{PolledAt: now.Add(-5 * time.Second), Exporter: "10.0.0.1", Kind: "memory", Component: "Pool: Processor", ValuePercent: 99, Source: "cisco-mempool"},
	})

	rule := DeviceCPUHigh{ThresholdPct: 80, CriticalBumpPct: 15, LookbackSeconds: 1800}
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
	if v.Labels["component"] != "Processor 1" {
		t.Errorf("component label = %q", v.Labels["component"])
	}
	if v.Labels["pct"] != "96" {
		t.Errorf("pct label = %q; want 96", v.Labels["pct"])
	}
	if v.Severity != SeverityCritical {
		t.Errorf("severity = %q; want %q (96%% >= 95%% crit)", v.Severity, SeverityCritical)
	}
	if v.GroupKey != "cpu_10.0.0.1_Processor 1" {
		t.Errorf("group_key = %q", v.GroupKey)
	}
}

// TestEvaluator_DeviceResourceRules_BumpZeroKeepsWarning: an instance
// whose critical_bump_pct is 0 keeps a 99% reading at warning, on each
// of the three percent rules; an instance whose params leave the key
// out escalates at the template default.
func TestEvaluator_DeviceResourceRules_BumpZeroKeepsWarning(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertResources(ctx, t, h.Conn, []fixtureResource{
		{PolledAt: now.Add(-5 * time.Second), Exporter: "10.0.0.1", Kind: "cpu", Component: "Processor 1", ValuePercent: 99},
		{PolledAt: now.Add(-5 * time.Second), Exporter: "10.0.0.1", Kind: "memory", Component: "Physical memory", ValuePercent: 99},
		{PolledAt: now.Add(-5 * time.Second), Exporter: "10.0.0.1", Kind: "storage", Component: "flash:", ValuePercent: 99},
	})

	for _, tpl := range []Template{
		DeviceCPUHigh{ThresholdPct: 80, CriticalBumpPct: 15, LookbackSeconds: 1800},
		DeviceMemoryHigh{ThresholdPct: 85, CriticalBumpPct: 10, LookbackSeconds: 1800},
		DeviceStorageHigh{ThresholdPct: 85, CriticalBumpPct: 10, LookbackSeconds: 3600},
	} {
		for _, c := range []struct {
			name   string
			params map[string]any
			want   string
		}{
			{"bump 0", map[string]any{"threshold_pct": float64(80), "critical_bump_pct": float64(0)}, SeverityWarning},
			{"bump absent", map[string]any{"threshold_pct": float64(80)}, SeverityCritical},
		} {
			r := NewInstanceRule(tpl, settings.AlertRuleInstance{
				InstanceID: "inst_bump", TemplateID: tpl.ID(), Enabled: true, Params: c.params,
			})
			violations, err := r.Evaluate(ctx, h.Conn)
			if err != nil {
				t.Fatalf("%s %s: Evaluate: %v", tpl.ID(), c.name, err)
			}
			if len(violations) != 1 {
				t.Fatalf("%s %s: want 1 violation, got %d: %+v", tpl.ID(), c.name, len(violations), violations)
			}
			if got := violations[0].Severity; got != c.want {
				t.Errorf("%s %s: severity = %q; want %q", tpl.ID(), c.name, got, c.want)
			}
		}
	}
}

// TestEvaluator_DeviceCPUHigh_QuietBelowThreshold confirms a sub-threshold
// fresh reading produces no violation. Guards the >= comparison from
// regressing to >.
func TestEvaluator_DeviceCPUHigh_QuietBelowThreshold(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertResources(ctx, t, h.Conn, []fixtureResource{
		{PolledAt: now.Add(-5 * time.Second), Exporter: "10.0.0.1", Kind: "cpu", Component: "Processor 1", ValuePercent: 79},
	})

	rule := DeviceCPUHigh{ThresholdPct: 80, CriticalBumpPct: 15, LookbackSeconds: 1800}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 0 {
		t.Fatalf("expected 0 violations, got %d: %+v", len(violations), violations)
	}
}

// TestEvaluator_DeviceCPUHigh_ThresholdOverride drops the threshold to 5%
// via alert_rule_settings. A modest 35% reading now trips it. Verifies
// the threshold_pct parameter flows through LoadRules.
func TestEvaluator_DeviceCPUHigh_ThresholdOverride(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	store := settings.New(h.Conn, nil)
	if err := store.AlertRules.Upsert(ctx, settings.AlertRuleSetting{
		RuleID:  "device_cpu_high",
		Enabled: true,
		Params: map[string]any{
			"threshold_pct":     float64(5),
			"critical_bump_pct": float64(15),
			"lookback_seconds":  float64(1800),
		},
	}, "test"); err != nil {
		t.Fatalf("upsert override: %v", err)
	}

	now := time.Now().UTC()
	insertResources(ctx, t, h.Conn, []fixtureResource{
		{PolledAt: now.Add(-5 * time.Second), Exporter: "10.0.0.1", Kind: "cpu", Component: "Processor 1", ValuePercent: 35},
	})

	rules, _, err := LoadRules(ctx, store.AlertRules)
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	var rule DeviceCPUHigh
	var found bool
	for _, r := range rules {
		if x, ok := r.(DeviceCPUHigh); ok {
			rule = x
			found = true
		}
	}
	if !found {
		t.Fatal("DeviceCPUHigh missing from loaded rule set")
	}
	if rule.ThresholdPct != 5 {
		t.Fatalf("loaded ThresholdPct = %d; want 5", rule.ThresholdPct)
	}

	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation with 5%% threshold, got %d: %+v", len(violations), violations)
	}
}

/* ----------------------- DeviceMemoryHigh ----------------------- */

// TestEvaluator_DeviceMemoryHigh_BytesRatioDrivesPercent seeds a memory
// row with value_bytes/max_bytes ratio at 90%. The rule's threshold is
// 85% so it fires; value_percent on the row is zero (devices that report
// absolute bytes sometimes leave the derived percent unset). Severity
// should be warning (90 < 95 crit).
func TestEvaluator_DeviceMemoryHigh_BytesRatioDrivesPercent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertResources(ctx, t, h.Conn, []fixtureResource{
		{
			PolledAt: now.Add(-5 * time.Second), Exporter: "10.0.0.1",
			Kind: "memory", Component: "Pool: Processor",
			ValuePercent: 0, // unset — drives the if(bytes_total > 0, ...) branch
			ValueBytes:   900 * 1024 * 1024,
			MaxBytes:     1024 * 1024 * 1024,
			Source:       "cisco-mempool",
		},
	})

	rule := DeviceMemoryHigh{ThresholdPct: 85, CriticalBumpPct: 10, LookbackSeconds: 1800}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation, got %d: %+v", len(violations), violations)
	}
	v := violations[0]
	if v.Labels["component"] != "Pool: Processor" {
		t.Errorf("component label = %q", v.Labels["component"])
	}
	// 900/1024 ≈ 87.89; toUInt32 truncates → 87.
	if v.Labels["pct"] != "87" {
		t.Errorf("pct label = %q; want 87 (900MiB/1GiB)", v.Labels["pct"])
	}
	if v.Severity != SeverityWarning {
		t.Errorf("severity = %q; want warning (87%% < 95%% crit)", v.Severity)
	}
	if v.Labels["bytes_used"] == "" || v.Labels["bytes_total"] == "" {
		t.Errorf("expected bytes labels to be set when bytes_total > 0: %v", v.Labels)
	}
}

// TestEvaluator_DeviceMemoryHigh_PercentFallback covers the second branch
// of the if(bytes_total > 0, …, value_percent) expression: when max_bytes
// is zero, the rule trusts the device-reported value_percent. Seed a
// row at 92% with bytes columns zero, threshold 85 → warning.
func TestEvaluator_DeviceMemoryHigh_PercentFallback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertResources(ctx, t, h.Conn, []fixtureResource{
		{
			PolledAt: now.Add(-5 * time.Second), Exporter: "10.0.0.1",
			Kind: "memory", Component: "Physical memory",
			ValuePercent: 92,
			ValueBytes:   0,
			MaxBytes:     0,
			Source:       "hrmib",
		},
	})

	rule := DeviceMemoryHigh{ThresholdPct: 85, CriticalBumpPct: 10, LookbackSeconds: 1800}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation, got %d: %+v", len(violations), violations)
	}
	if violations[0].Labels["pct"] != "92" {
		t.Errorf("pct label = %q; want 92", violations[0].Labels["pct"])
	}
	if _, ok := violations[0].Labels["bytes_used"]; ok {
		t.Errorf("bytes_used label should be absent when bytes_total = 0: %v", violations[0].Labels)
	}
}

// TestEvaluator_DeviceMemoryHigh_AristaJudgedOnUnavailable seeds the four
// RAM rows an Arista switch reports. "RAM" is at 97% because it counts
// the page cache; "RAM (Unavailable)" is at 28%. The first switch must
// not alert. The second is short of memory for real (Unavailable 92%)
// and alerts once, on that row.
func TestEvaluator_DeviceMemoryHigh_AristaJudgedOnUnavailable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	const gib = 1024 * 1024 * 1024
	now := time.Now().UTC()
	row := func(exporter, component string, pct float32) fixtureResource {
		return fixtureResource{
			PolledAt: now.Add(-5 * time.Second), Exporter: exporter,
			Kind: "memory", Component: component,
			ValuePercent: pct,
			ValueBytes:   uint64(float64(pct) / 100 * 8 * gib),
			MaxBytes:     8 * gib,
			Source:       "hrmib",
		}
	}
	insertResources(ctx, t, h.Conn, []fixtureResource{
		row("10.0.0.1", "RAM", 97),
		row("10.0.0.1", "RAM (Buffers)", 4),
		row("10.0.0.1", "RAM (Cache)", 90),
		row("10.0.0.1", "RAM (Unavailable)", 28),
		row("10.0.0.2", "RAM", 99),
		row("10.0.0.2", "RAM (Buffers)", 1),
		row("10.0.0.2", "RAM (Cache)", 6),
		row("10.0.0.2", "RAM (Unavailable)", 92),
	})

	rule := DeviceMemoryHigh{ThresholdPct: 85, CriticalBumpPct: 10, LookbackSeconds: 1800}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation, got %d: %+v", len(violations), violations)
	}
	v := violations[0]
	if v.Labels["exporter"] != "10.0.0.2" || v.Labels["component"] != "RAM (Unavailable)" {
		t.Errorf("violation on %s / %q; want 10.0.0.2 / RAM (Unavailable)", v.Labels["exporter"], v.Labels["component"])
	}
	if v.Severity != SeverityWarning {
		t.Errorf("severity = %q; want warning", v.Severity)
	}
}

/* ----------------------- DeviceStorageHigh ----------------------- */

// TestEvaluator_DeviceStorageHigh_PerComponent confirms storage rules fire
// per-component: two filesystems on one exporter, one above threshold,
// one below. Expect exactly one violation tied to the saturated mount.
func TestEvaluator_DeviceStorageHigh_PerComponent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertResources(ctx, t, h.Conn, []fixtureResource{
		// 480MB used / 500MB total = 96% — critical.
		{PolledAt: now.Add(-5 * time.Second), Exporter: "10.0.0.1", Kind: "storage", Component: "bootflash:", ValueBytes: 480 * 1024 * 1024, MaxBytes: 500 * 1024 * 1024, Source: "hrmib"},
		// 100MB / 500MB = 20% — quiet.
		{PolledAt: now.Add(-5 * time.Second), Exporter: "10.0.0.1", Kind: "storage", Component: "flash:", ValueBytes: 100 * 1024 * 1024, MaxBytes: 500 * 1024 * 1024, Source: "hrmib"},
	})

	rule := DeviceStorageHigh{ThresholdPct: 85, CriticalBumpPct: 10, LookbackSeconds: 3600}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation, got %d: %+v", len(violations), violations)
	}
	v := violations[0]
	if v.Labels["component"] != "bootflash:" {
		t.Errorf("component = %q; want bootflash:", v.Labels["component"])
	}
	if v.Severity != SeverityCritical {
		t.Errorf("severity = %q; want critical (96%% >= 95%% crit)", v.Severity)
	}
	if v.GroupKey != "stor_10.0.0.1_bootflash:" {
		t.Errorf("group_key = %q", v.GroupKey)
	}
}

/* ----------------------- DeviceUnreachable ----------------------- */

// TestEvaluator_DeviceUnreachable_FiresOnErrorStatus seeds a recent
// poll with status=error and asserts the rule fires critical with the
// labels the UI consumes.
func TestEvaluator_DeviceUnreachable_FiresOnErrorStatus(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertInventory(ctx, t, h.Conn, []fixtureInventory{
		// Previously healthy.
		{PolledAt: now.Add(-1 * time.Hour), Exporter: "10.0.0.1", SysName: "core-sw-01", PollStatus: "ok"},
		// Latest poll: error, fresh.
		{PolledAt: now.Add(-30 * time.Second), Exporter: "10.0.0.1", SysName: "core-sw-01", PollStatus: "error"},
		// Quiet control: a different exporter polling cleanly.
		{PolledAt: now.Add(-30 * time.Second), Exporter: "10.0.0.2", SysName: "edge-sw-01", PollStatus: "ok"},
	})

	rule := DeviceUnreachable{StaleSeconds: 2700, LookbackHours: 24}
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
	if v.Labels["status"] != "error" {
		t.Errorf("status label = %q", v.Labels["status"])
	}
	if v.Severity != SeverityCritical {
		t.Errorf("severity = %q; want critical", v.Severity)
	}
	if v.GroupKey != "unreachable_10.0.0.1" {
		t.Errorf("group_key = %q", v.GroupKey)
	}
}

// TestEvaluator_DeviceUnreachable_FiresOnStaleness seeds a device whose
// latest "ok" poll is older than StaleSeconds. The rule should still
// fire because we haven't seen a fresh walk.
func TestEvaluator_DeviceUnreachable_FiresOnStaleness(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertInventory(ctx, t, h.Conn, []fixtureInventory{
		// Latest poll 90 minutes ago, status ok — but it's stale per the
		// 30-minute StaleSeconds the test passes in.
		{PolledAt: now.Add(-90 * time.Minute), Exporter: "10.0.0.1", SysName: "core-sw-01", PollStatus: "ok"},
		// Fresh control.
		{PolledAt: now.Add(-1 * time.Minute), Exporter: "10.0.0.2", SysName: "edge-sw-01", PollStatus: "ok"},
	})

	rule := DeviceUnreachable{StaleSeconds: 1800, LookbackHours: 24}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation, got %d: %+v", len(violations), violations)
	}
	if violations[0].Labels["exporter"] != "10.0.0.1" {
		t.Errorf("exporter label = %q", violations[0].Labels["exporter"])
	}
	// status should still be "ok" — the trigger here is staleness, not
	// the poll status itself.
	if violations[0].Labels["status"] != "ok" {
		t.Errorf("status label = %q; want ok (stale path)", violations[0].Labels["status"])
	}
}

// TestEvaluator_DeviceUnreachable_SkipsForgottenDevices: forgetting a
// device stops its walks, so its inventory goes stale by design and
// must not alert. A credential bound after the forget brings the device
// back, and the alert with it.
func TestEvaluator_DeviceUnreachable_SkipsForgottenDevices(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertInventory(ctx, t, h.Conn, []fixtureInventory{
		// All three: last walked 90 minutes ago, stale at 30 minutes.
		{PolledAt: now.Add(-90 * time.Minute), Exporter: "10.0.0.1", SysName: "forgotten-sw", PollStatus: "ok"},
		{PolledAt: now.Add(-90 * time.Minute), Exporter: "10.0.0.2", SysName: "rebound-sw", PollStatus: "ok"},
		{PolledAt: now.Add(-90 * time.Minute), Exporter: "10.0.0.3", SysName: "plain-sw", PollStatus: "ok"},
		// Forgotten while failing: its error status must not alert either.
		{PolledAt: now.Add(-5 * time.Minute), Exporter: "10.0.0.4", SysName: "dead-sw", PollStatus: "error"},
	})
	forgetAt := func(ip string, at time.Time) {
		insertOne(ctx, t, h.Conn, `INSERT INTO device_forgotten (exporter, forgotten_at, forgotten_by)`,
			toIPv6Bytes(ip), at, "tester")
	}
	forgetAt("10.0.0.1", now.Add(-80*time.Minute))
	forgetAt("10.0.0.4", now.Add(-time.Minute))
	// .2 forgotten 80 minutes ago, bound again 10 minutes ago: back.
	forgetAt("10.0.0.2", now.Add(-80*time.Minute))
	insertOne(ctx, t, h.Conn, `INSERT INTO snmp_credentials (exporter, version, updated_at)`,
		toIPv6Bytes("10.0.0.2"), "v2c", now.Add(-10*time.Minute))

	violations, err := DeviceUnreachable{StaleSeconds: 1800, LookbackHours: 24}.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	got := make([]string, 0, len(violations))
	for _, v := range violations {
		got = append(got, v.Labels["exporter"])
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "10.0.0.2,10.0.0.3" {
		t.Fatalf("unreachable = %v, want [10.0.0.2 10.0.0.3]", got)
	}
}

// TestEvaluator_DeviceUnreachable_QuietWhenHealthy seeds two devices
// polling cleanly, fresh. No violations expected.
func TestEvaluator_DeviceUnreachable_QuietWhenHealthy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertInventory(ctx, t, h.Conn, []fixtureInventory{
		{PolledAt: now.Add(-30 * time.Second), Exporter: "10.0.0.1", SysName: "core-sw-01", PollStatus: "ok"},
		{PolledAt: now.Add(-30 * time.Second), Exporter: "10.0.0.2", SysName: "edge-sw-01", PollStatus: "partial"},
	})

	rule := DeviceUnreachable{StaleSeconds: 2700, LookbackHours: 24}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(violations) != 0 {
		t.Fatalf("expected 0 violations on healthy poll, got %d: %+v", len(violations), violations)
	}
}

// TestEvaluator_DeviceUnreachable_SkipsIgnoredAndPendingSenders:
// ignoring a sender stops its walks (its credential binding is kept),
// and a sender pending approval is not walked either, so a stale
// inventory is expected for both and must not alert.
func TestEvaluator_DeviceUnreachable_SkipsIgnoredAndPendingSenders(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	// All three: last walked 90 minutes ago, stale at 30 minutes, and
	// heard from a minute ago.
	insertInventory(ctx, t, h.Conn, []fixtureInventory{
		{PolledAt: now.Add(-90 * time.Minute), Exporter: "192.0.2.1", SysName: "ignored-sw", PollStatus: "ok"},
		{PolledAt: now.Add(-90 * time.Minute), Exporter: "192.0.2.2", SysName: "undecided-sw", PollStatus: "ok"},
		{PolledAt: now.Add(-90 * time.Minute), Exporter: "192.0.2.3", SysName: "added-sw", PollStatus: "ok"},
	})
	for _, ip := range []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"} {
		insertOne(ctx, t, h.Conn, `INSERT INTO exporter_last_seen (exporter, source, last_seen)`,
			toIPv6Bytes(ip), "flows", now.Add(-time.Minute))
	}
	insertOne(ctx, t, h.Conn, `INSERT INTO device_decisions (exporter, decision, decided_at, decided_by)`,
		toIPv6Bytes("192.0.2.1"), "ignored", now.Add(-time.Hour), "tester")
	insertOne(ctx, t, h.Conn, `INSERT INTO device_decisions (exporter, decision, decided_at, decided_by)`,
		toIPv6Bytes("192.0.2.3"), "added", now.Add(-time.Hour), "tester")

	unreachable := func() string {
		t.Helper()
		violations, err := DeviceUnreachable{StaleSeconds: 1800, LookbackHours: 24}.Evaluate(ctx, h.Conn)
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		got := make([]string, 0, len(violations))
		for _, v := range violations {
			got = append(got, v.Labels["exporter"])
		}
		sort.Strings(got)
		return strings.Join(got, ",")
	}
	// Auto mode: only the ignored sender is skipped.
	if got := unreachable(); got != "192.0.2.2,192.0.2.3" {
		t.Fatalf("auto mode: unreachable = %s, want 192.0.2.2,192.0.2.3", got)
	}
	// Approval mode: the undecided sender is pending and skipped too.
	insertOne(ctx, t, h.Conn, `INSERT INTO app_settings (name, value_json, updated_at, updated_by)`,
		"new_devices", `"approval"`, time.Now().UTC(), "tester")
	if got := unreachable(); got != "192.0.2.3" {
		t.Fatalf("approval mode: unreachable = %s, want 192.0.2.3", got)
	}
}

// TestEvaluator_DeviceUnreachable_FollowsWalkInterval: a device's
// staleness is max(stale_seconds, 3 × its walk interval), the interval
// being its binding's newest interval_sec, else the snmp service's
// default.
func TestEvaluator_DeviceUnreachable_FollowsWalkInterval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC()
	insertInventory(ctx, t, h.Conn, []fixtureInventory{
		// Bound hourly: stale after 3 h.
		{PolledAt: now.Add(-90 * time.Minute), Exporter: "10.0.1.1", SysName: "hourly-recent", PollStatus: "ok"},
		{PolledAt: now.Add(-4 * time.Hour), Exporter: "10.0.1.2", SysName: "hourly-late", PollStatus: "ok"},
		// Bound every 15 minutes: stale after 45 min (= stale_seconds).
		{PolledAt: now.Add(-50 * time.Minute), Exporter: "10.0.1.3", SysName: "quarter-late", PollStatus: "ok"},
		// Bound with interval 0: the default interval.
		{PolledAt: now.Add(-90 * time.Minute), Exporter: "10.0.1.4", SysName: "zero", PollStatus: "ok"},
		// No binding: the default interval.
		{PolledAt: now.Add(-90 * time.Minute), Exporter: "10.0.1.5", SysName: "unbound", PollStatus: "ok"},
		// Rebound from hourly to 5 minutes: the newest binding wins, so
		// stale_seconds (45 min) applies.
		{PolledAt: now.Add(-50 * time.Minute), Exporter: "10.0.1.6", SysName: "rebound", PollStatus: "ok"},
	})
	bind := func(ip string, intervalSec uint32, at time.Time) {
		insertOne(ctx, t, h.Conn, `INSERT INTO snmp_credentials (exporter, version, interval_sec, updated_at)`,
			toIPv6Bytes(ip), "v2c", intervalSec, at)
	}
	bind("10.0.1.1", 3600, now.Add(-24*time.Hour))
	bind("10.0.1.2", 3600, now.Add(-24*time.Hour))
	bind("10.0.1.3", 900, now.Add(-24*time.Hour))
	bind("10.0.1.4", 0, now.Add(-24*time.Hour))
	bind("10.0.1.6", 3600, now.Add(-24*time.Hour))
	bind("10.0.1.6", 300, now.Add(-12*time.Hour))

	unreachable := func(defaultInterval time.Duration) string {
		t.Helper()
		reg := BuildTemplateRegistry().WithSNMPWalkInterval(defaultInterval)
		rule := reg["device_unreachable"].(DeviceUnreachable)
		violations, err := rule.Evaluate(ctx, h.Conn)
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		got := make([]string, 0, len(violations))
		for _, v := range violations {
			got = append(got, v.Labels["sys_name"]+"@"+v.Labels["stale_sec"])
		}
		sort.Strings(got)
		return strings.Join(got, ",")
	}
	// Default interval 15 min: 3 × 15 min = stale_seconds.
	if got, want := unreachable(15*time.Minute), "hourly-late@10800,quarter-late@2700,rebound@2700,unbound@2700,zero@2700"; got != want {
		t.Errorf("default 15m: unreachable = %s\nwant %s", got, want)
	}
	// Default interval 1 h: devices without an interval of their own
	// get 3 h.
	if got, want := unreachable(time.Hour), "hourly-late@10800,quarter-late@2700,rebound@2700"; got != want {
		t.Errorf("default 1h: unreachable = %s\nwant %s", got, want)
	}
}
