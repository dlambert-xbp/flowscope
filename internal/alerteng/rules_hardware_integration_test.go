//go:build integration

// Integration tests for DeviceHardwareFault (rules_hardware.go). Same
// conventions as evaluator_device_integration_test.go: one fresh
// container per test, no t.Parallel(), Truncate before seeding. Run with:
//
//	go test -race -tags=integration -run DeviceHardwareFault ./internal/alerteng/
package alerteng

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/test/integration"
)

// hwSample is one device_resource_samples row as the snmp service writes
// a sensor, a supply state or a sensor fault.
type hwSample struct {
	at        time.Time
	exporter  string
	kind      string
	component string
	pct       float32
	numeric   float64
	unit      string
	source    string
}

func insertHW(ctx context.Context, t *testing.T, conn driver.Conn, rows []hwSample) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO device_resource_samples
        (polled_at, exporter, kind, component, value_percent, value_bytes, max_bytes, value_numeric, unit, source)`)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	for _, r := range rows {
		if err := batch.Append(r.at, toIPv6Bytes(r.exporter), r.kind, r.component,
			r.pct, uint64(0), uint64(0), r.numeric, r.unit, r.source); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send: %v", err)
	}
}

// Row builders, as internal/snmpx writes them.
func hwSupply(at time.Time, exp, name string, fault bool) hwSample {
	s := hwSample{at: at, exporter: exp, kind: "power", component: name, numeric: 1, unit: "state", source: "entity-sensor"}
	if fault {
		s.pct, s.numeric = 100, 0
	}
	return s
}

func hwReading(at time.Time, exp, kind, name string, v float64, unit string) hwSample {
	return hwSample{at: at, exporter: exp, kind: kind, component: name, numeric: v, unit: unit, source: "entity-sensor"}
}

func hwFault(at time.Time, exp, kind, name string) hwSample {
	return hwSample{at: at, exporter: exp, kind: kind, component: name, pct: 100, unit: "fault", source: "entity-sensor"}
}

// hwFired runs the rule and returns "exporter|component|severity" per
// violation, sorted.
func hwFired(ctx context.Context, t *testing.T, conn driver.Conn, scope ScopeSelector, params map[string]any) []string {
	t.Helper()
	rule := DeviceHardwareFault{LookbackHours: defaultHardwareLookbackHours}
	if params == nil {
		params = rule.DefaultParams()
	}
	vs, err := rule.EvaluateScoped(ctx, conn, scope, params)
	if err != nil {
		t.Fatalf("EvaluateScoped: %v", err)
	}
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.Labels["exporter"]+"|"+v.Labels["component"]+"|"+v.Severity)
	}
	sort.Strings(out)
	return out
}

func startHW(t *testing.T) (context.Context, driver.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	return ctx, h.Conn
}

func expectHW(t *testing.T, got []string, want ...string) {
	t.Helper()
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("fired = %v\nwant    %v", got, want)
	}
}

// A supply in FAULT fires critical, from either source; a healthy one
// does not. A failed fan fires warning.
func TestEvaluator_DeviceHardwareFault_SupplyAndFanFire(t *testing.T) {
	ctx, conn := startHW(t)
	walk := time.Now().UTC().Add(-2 * time.Minute)
	insertHW(ctx, t, conn, []hwSample{
		hwSupply(walk, "10.0.0.1", "PowerSupply1", false),
		hwSupply(walk, "10.0.0.1", "PowerSupply2", true),
		hwReading(walk, "10.0.0.1", "fan", "Fan 1", 7200, "RPM"),
		hwFault(walk, "10.0.0.1", "fan", "Fan 2"),
		hwReading(walk, "10.0.0.1", "temperature", "Hotspot", 45, "Celsius"),
		// Cisco FRU: status 8 (failed) and 2 (on).
		{at: walk, exporter: "10.0.0.2", kind: "power", component: "PS 1", pct: 100, numeric: 8, unit: "state", source: "cisco-fru"},
		{at: walk, exporter: "10.0.0.2", kind: "power", component: "PS 2", numeric: 2, unit: "state", source: "cisco-fru"},
	})
	expectHW(t, hwFired(ctx, t, conn, ScopeSelector{}, nil),
		"10.0.0.1|PowerSupply2|critical",
		"10.0.0.1|Fan 2|warning",
		"10.0.0.2|PS 1|critical",
	)
	// Scoped to one device.
	expectHW(t, hwFired(ctx, t, conn, ScopeSelector{Exporters: []string{"10.0.0.2"}}, nil), "10.0.0.2|PS 1|critical")
}

// Only real supplies count: an optic's power (light) sensor that faults,
// a measured power sensor that faults, and an optic's temperature sensor
// that faults are all left out.
func TestEvaluator_DeviceHardwareFault_OpticsAndMeasuredPowerIgnored(t *testing.T) {
	ctx, conn := startHW(t)
	walk := time.Now().UTC().Add(-2 * time.Minute)
	insertHW(ctx, t, conn, []hwSample{
		hwSupply(walk, "10.0.0.1", "PowerSupply1", false),
		hwFault(walk, "10.0.0.1", "power", "DOM TX Power Sensor for Ethernet1"),
		hwFault(walk, "10.0.0.1", "power", "System power consumption"),
		hwReading(walk, "10.0.0.1", "power", "DOM RX Power Sensor for Ethernet2", 0, "mW"),
		hwFault(walk, "10.0.0.1", "temperature", "DOM Temperature Sensor for Ethernet1"),
		hwFault(walk, "10.0.0.1", "voltage", "Xcvr Slot 3 voltage"),
	})
	expectHW(t, hwFired(ctx, t, conn, ScopeSelector{}, nil))
}

// A later walk that reports the part OK, or no longer reports it,
// clears the fault.
func TestEvaluator_DeviceHardwareFault_RecoveryClears(t *testing.T) {
	ctx, conn := startHW(t)
	now := time.Now().UTC()
	first, second := now.Add(-20*time.Minute), now.Add(-5*time.Minute)
	insertHW(ctx, t, conn, []hwSample{
		hwSupply(first, "10.0.0.1", "PowerSupply2", true),
		hwFault(first, "10.0.0.1", "fan", "Fan 2"),
		hwFault(first, "10.0.0.1", "fan", "Fan 3"),
		hwReading(first, "10.0.0.1", "temperature", "Hotspot", 40, "Celsius"),
	})
	expectHW(t, hwFired(ctx, t, conn, ScopeSelector{}, nil),
		"10.0.0.1|PowerSupply2|critical", "10.0.0.1|Fan 2|warning", "10.0.0.1|Fan 3|warning")

	// The supply is back, Fan 2 reads again, Fan 3 was pulled.
	insertHW(ctx, t, conn, []hwSample{
		hwSupply(second, "10.0.0.1", "PowerSupply2", false),
		hwReading(second, "10.0.0.1", "fan", "Fan 2", 7100, "RPM"),
		hwReading(second, "10.0.0.1", "temperature", "Hotspot", 41, "Celsius"),
	})
	expectHW(t, hwFired(ctx, t, conn, ScopeSelector{}, nil))
}

// A device that is not walked any more, or whose newest walk could not
// read its sensors, keeps its faults (device_unreachable says it is
// down) until lookback_hours after the walk that saw them.
func TestEvaluator_DeviceHardwareFault_HoldsWhileNotWalked(t *testing.T) {
	ctx, conn := startHW(t)
	now := time.Now().UTC()
	insertHW(ctx, t, conn, []hwSample{
		// Unreachable for 3 hours since its last walk.
		hwSupply(now.Add(-3*time.Hour), "10.0.0.1", "PowerSupply2", true),
		// Walked a minute ago, but only the host resources were read:
		// no sensor rows in that walk.
		hwFault(now.Add(-20*time.Minute), "10.0.0.2", "fan", "Fan 1"),
		{at: now.Add(-time.Minute), exporter: "10.0.0.2", kind: "cpu", component: "CPU0", pct: 12, source: "hrmib"},
		// Last walked 30 hours ago: out of the 24 h lookback.
		hwSupply(now.Add(-30*time.Hour), "10.0.0.3", "PowerSupply1", true),
	})
	expectHW(t, hwFired(ctx, t, conn, ScopeSelector{}, nil),
		"10.0.0.1|PowerSupply2|critical", "10.0.0.2|Fan 1|warning")

	// A shorter lookback lets the unreachable device's fault go.
	expectHW(t, hwFired(ctx, t, conn, ScopeSelector{}, map[string]any{"lookback_hours": 2, "temperature_c_max": 0}),
		"10.0.0.2|Fan 1|warning")
}

// The temperature threshold is off by default; set, it fires at or
// above it (in °C) on the device's own sensors, never an optic's.
func TestEvaluator_DeviceHardwareFault_TemperatureThreshold(t *testing.T) {
	ctx, conn := startHW(t)
	walk := time.Now().UTC().Add(-2 * time.Minute)
	insertHW(ctx, t, conn, []hwSample{
		hwReading(walk, "10.0.0.1", "temperature", "Hotspot", 85, "Celsius"),
		hwReading(walk, "10.0.0.1", "temperature", "Inlet", 30, "Celsius"),
		hwReading(walk, "10.0.0.1", "temperature", "DOM Temperature Sensor for Ethernet1", 95, "Celsius"),
		hwReading(walk.Add(-time.Hour), "10.0.0.2", "temperature", "Hotspot", 99, "C"), // an older walk
		hwReading(walk, "10.0.0.2", "temperature", "Hotspot", 60, "C"),
	})
	expectHW(t, hwFired(ctx, t, conn, ScopeSelector{}, nil))
	expectHW(t, hwFired(ctx, t, conn, ScopeSelector{}, map[string]any{"lookback_hours": 24, "temperature_c_max": 85}),
		"10.0.0.1|Hotspot|warning")
	expectHW(t, hwFired(ctx, t, conn, ScopeSelector{}, map[string]any{"lookback_hours": 24, "temperature_c_max": 90}))
}

// A forgotten device's hardware is not alerted on.
func TestEvaluator_DeviceHardwareFault_SkipsForgottenDevices(t *testing.T) {
	ctx, conn := startHW(t)
	now := time.Now().UTC()
	insertHW(ctx, t, conn, []hwSample{
		hwSupply(now.Add(-10*time.Minute), "10.0.0.1", "PowerSupply2", true),
		hwSupply(now.Add(-10*time.Minute), "10.0.0.2", "PowerSupply2", true),
	})
	insertOne(ctx, t, conn, `INSERT INTO device_forgotten (exporter, forgotten_at, forgotten_by)`,
		toIPv6Bytes("10.0.0.1"), now.Add(-time.Minute), "tester")
	expectHW(t, hwFired(ctx, t, conn, ScopeSelector{}, nil), "10.0.0.2|PowerSupply2|critical")
}
