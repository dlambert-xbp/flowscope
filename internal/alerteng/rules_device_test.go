package alerteng

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/settings"
)

// Unit tests for the pure-function violation builders in rules_device.go
// and for loader_test-style override plumbing. End-to-end ClickHouse
// coverage lives in evaluator_device_integration_test.go.

func TestBuildResourceHighViolation_CriticalAtBump(t *testing.T) {
	row := resourceRow{
		exporter:   "10.0.0.5",
		component:  "Processor 1",
		source:     "cisco-process",
		pct:        96,
		bytesUsed:  0,
		bytesTotal: 0,
	}
	v := buildResourceHighViolation("CPU", "cpu_", row, 80, 95)
	if v.Severity != SeverityCritical {
		t.Errorf("severity = %q; want %q (96%% >= 95%% crit)", v.Severity, SeverityCritical)
	}
	if v.GroupKey != "cpu_10.0.0.5_Processor 1" {
		t.Errorf("group_key = %q", v.GroupKey)
	}
	if !strings.Contains(v.Title, "CPU at 96%") {
		t.Errorf("title %q missing pct", v.Title)
	}
	if v.Labels["pct"] != "96" {
		t.Errorf("pct label = %q", v.Labels["pct"])
	}
	if _, ok := v.Labels["bytes_used"]; ok {
		t.Errorf("CPU row with zero bytesTotal should not emit bytes_used label")
	}
}

func TestBuildResourceHighViolation_WarnBelowBump(t *testing.T) {
	row := resourceRow{exporter: "10.0.0.5", component: "Processor 1", pct: 88}
	v := buildResourceHighViolation("CPU", "cpu_", row, 80, 95)
	if v.Severity != SeverityWarning {
		t.Errorf("severity = %q; want %q (88%% between thresholds)", v.Severity, SeverityWarning)
	}
}

func TestBuildResourceHighViolation_BytesRendered(t *testing.T) {
	row := resourceRow{
		exporter:   "10.0.0.5",
		component:  "Pool: Processor",
		source:     "cisco-mempool",
		pct:        92,
		bytesUsed:  900 * 1024 * 1024,
		bytesTotal: 1024 * 1024 * 1024,
	}
	v := buildResourceHighViolation("Memory", "mem_", row, 85, 95)
	if v.Severity != SeverityWarning {
		t.Errorf("severity = %q; want warning (92%% < 95%% crit)", v.Severity)
	}
	if !strings.Contains(v.Body, "Bytes used: 900.0 MiB") {
		t.Errorf("body should render bytes used: %s", v.Body)
	}
	if v.Labels["bytes_used"] != "943718400" {
		t.Errorf("bytes_used label = %q", v.Labels["bytes_used"])
	}
	if v.Labels["bytes_total"] != "1073741824" {
		t.Errorf("bytes_total label = %q", v.Labels["bytes_total"])
	}
}

func TestBuildResourceHighViolation_EmptyComponentFallsBack(t *testing.T) {
	row := resourceRow{exporter: "10.0.0.5", component: "", pct: 90}
	v := buildResourceHighViolation("Storage", "stor_", row, 85, 95)
	if !strings.Contains(v.Scope, "default") {
		t.Errorf("scope %q should contain 'default' fallback when component empty", v.Scope)
	}
	if v.GroupKey != "stor_10.0.0.5_" {
		t.Errorf("group_key = %q; want trailing underscore for empty component", v.GroupKey)
	}
}

func TestBuildUnreachableViolation_ErrorStatus(t *testing.T) {
	v := buildUnreachableViolation("10.0.0.7", "core-sw-01", "error", 1200, 2700)
	if v.Severity != SeverityCritical {
		t.Errorf("severity = %q; want critical", v.Severity)
	}
	if !strings.Contains(v.Title, "core-sw-01") {
		t.Errorf("title %q should include sys_name", v.Title)
	}
	if !strings.Contains(v.Title, "poll failing") {
		t.Errorf("title %q should describe the error status", v.Title)
	}
	if v.GroupKey != "unreachable_10.0.0.7" {
		t.Errorf("group_key = %q", v.GroupKey)
	}
	if v.Labels["status"] != "error" {
		t.Errorf("status label = %q", v.Labels["status"])
	}
}

func TestBuildUnreachableViolation_StaleNoSysName(t *testing.T) {
	v := buildUnreachableViolation("10.0.0.7", "", "ok", 3600, 2700)
	if !strings.Contains(v.Title, "10.0.0.7") {
		t.Errorf("title %q should fall back to exporter address", v.Title)
	}
	if !strings.Contains(v.Title, "no successful walk in 3600s") {
		t.Errorf("title %q should describe stale reason", v.Title)
	}
	if v.Labels["age_sec"] != "3600" {
		t.Errorf("age_sec label = %q", v.Labels["age_sec"])
	}
}

func TestDefaultRules_IncludesDeviceRules(t *testing.T) {
	rules := DefaultRules()
	want := map[string]bool{
		"device_cpu_high":     false,
		"device_memory_high":  false,
		"device_storage_high": false,
		"device_unreachable":  false,
	}
	for _, r := range rules {
		if _, ok := want[r.ID()]; ok {
			want[r.ID()] = true
		}
	}
	for id, present := range want {
		if !present {
			t.Errorf("default rule %q missing from DefaultRules()", id)
		}
	}
}

// deviceOverrideSrc returns a stubSource carrying one alert_rule_settings
// row with the given rule_id, params, and a fresh UpdatedAt. Mirrors the
// inline literals in loader_test.go to keep the device-rule overrides
// readable at the call site.
func deviceOverrideSrc(ruleID string, params map[string]any) stubSource {
	return stubSource{rows: []settings.AlertRuleSetting{{
		RuleID:    ruleID,
		Enabled:   true,
		Params:    params,
		UpdatedAt: time.Now().UTC(),
	}}}
}

func TestLoadRules_DeviceCPUOverride(t *testing.T) {
	src := deviceOverrideSrc("device_cpu_high", map[string]any{
		"threshold_pct":     float64(70),
		"critical_bump_pct": float64(20),
		"lookback_seconds":  float64(900),
	})
	rules, _, err := LoadRules(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rules {
		if x, ok := r.(DeviceCPUHigh); ok {
			if x.ThresholdPct != 70 || x.CriticalBumpPct != 20 || x.LookbackSeconds != 900 {
				t.Errorf("override not applied: %+v", x)
			}
			return
		}
	}
	t.Fatal("DeviceCPUHigh missing from loaded rule set")
}

func TestLoadRules_DeviceMemoryOverride(t *testing.T) {
	src := deviceOverrideSrc("device_memory_high", map[string]any{
		"threshold_pct":     float64(90),
		"critical_bump_pct": float64(5),
		"lookback_seconds":  float64(1200),
	})
	rules, _, err := LoadRules(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rules {
		if x, ok := r.(DeviceMemoryHigh); ok {
			if x.ThresholdPct != 90 || x.CriticalBumpPct != 5 || x.LookbackSeconds != 1200 {
				t.Errorf("override not applied: %+v", x)
			}
			return
		}
	}
	t.Fatal("DeviceMemoryHigh missing from loaded rule set")
}

func TestLoadRules_DeviceStorageOverride(t *testing.T) {
	src := deviceOverrideSrc("device_storage_high", map[string]any{
		"threshold_pct":     float64(75),
		"critical_bump_pct": float64(15),
		"lookback_seconds":  float64(7200),
	})
	rules, _, err := LoadRules(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rules {
		if x, ok := r.(DeviceStorageHigh); ok {
			if x.ThresholdPct != 75 || x.CriticalBumpPct != 15 || x.LookbackSeconds != 7200 {
				t.Errorf("override not applied: %+v", x)
			}
			return
		}
	}
	t.Fatal("DeviceStorageHigh missing from loaded rule set")
}

func TestLoadRules_DeviceUnreachableOverride(t *testing.T) {
	src := deviceOverrideSrc("device_unreachable", map[string]any{
		"stale_seconds":  float64(900),
		"lookback_hours": float64(48),
	})
	rules, _, err := LoadRules(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rules {
		if x, ok := r.(DeviceUnreachable); ok {
			if x.StaleSeconds != 900 || x.LookbackHours != 48 {
				t.Errorf("override not applied: %+v", x)
			}
			return
		}
	}
	t.Fatal("DeviceUnreachable missing from loaded rule set")
}

func TestEffective_DeviceRulesPresent(t *testing.T) {
	eff, err := Effective(context.Background(), stubSource{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"device_cpu_high", "device_memory_high", "device_storage_high", "device_unreachable"}
	have := map[string]EffectiveRule{}
	for _, r := range eff {
		have[r.RuleID] = r
	}
	for _, id := range want {
		r, ok := have[id]
		if !ok {
			t.Errorf("effective view missing %q", id)
			continue
		}
		if !r.Enabled {
			t.Errorf("%q should default to enabled", id)
		}
		if r.Params == nil {
			t.Errorf("%q has nil params; describe() switch needs a case", id)
		}
	}
}

// An Arista switch reports four RAM rows; only "RAM (Unavailable)" says
// how short of memory it is. A device without that row keeps its rows.
func TestMemoryPressureRows(t *testing.T) {
	rows := []resourceRow{
		{exporter: "192.0.2.1", component: "RAM", pct: 97},
		{exporter: "192.0.2.1", component: "RAM (Buffers)", pct: 4},
		{exporter: "192.0.2.1", component: "RAM (Cache)", pct: 77},
		{exporter: "192.0.2.1", component: "RAM (Unavailable)", pct: 28},
		{exporter: "192.0.2.2", component: "RAM", pct: 91},
		{exporter: "192.0.2.2", component: "RAM (Cache)", pct: 90},
		{exporter: "192.0.2.3", component: "Processor", pct: 88},
		{exporter: "192.0.2.3", component: "I/O", pct: 40},
		{exporter: "192.0.2.4", component: "Physical memory", pct: 95},
	}
	got := memoryPressureRows(rows)
	want := []string{
		"192.0.2.1/RAM (Unavailable)",
		"192.0.2.2/RAM",
		"192.0.2.3/Processor",
		"192.0.2.3/I/O",
		"192.0.2.4/Physical memory",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d rows %+v, want %d", len(got), got, len(want))
	}
	for i, r := range got {
		if k := r.exporter + "/" + r.component; k != want[i] {
			t.Errorf("row %d = %s, want %s", i, k, want[i])
		}
	}
	if out := memoryPressureRows(nil); len(out) != 0 {
		t.Errorf("nil input gave %+v", out)
	}
}

// TestParamCriticalBump: an explicit 0 turns escalation off; an absent
// key, a non-number or a negative number falls back to the rule's own
// value, and to the default when that is not positive.
func TestParamCriticalBump(t *testing.T) {
	cases := []struct {
		name         string
		params       map[string]any
		fallback     int
		wantBump     int
		wantEscalate bool
	}{
		{"explicit 0 from JSON", map[string]any{"critical_bump_pct": float64(0)}, 15, 0, false},
		{"explicit 0 as int", map[string]any{"critical_bump_pct": 0}, 15, 0, false},
		{"positive", map[string]any{"critical_bump_pct": float64(5)}, 15, 5, true},
		{"absent uses the rule's value", map[string]any{"threshold_pct": float64(80)}, 12, 12, true},
		{"nil params", nil, 12, 12, true},
		{"absent, rule value unset, uses default", map[string]any{}, 0, 15, true},
		{"negative is not a choice", map[string]any{"critical_bump_pct": float64(-3)}, 12, 12, true},
		{"null is not a choice", map[string]any{"critical_bump_pct": nil}, 12, 12, true},
		{"string is not a choice", map[string]any{"critical_bump_pct": "0"}, 12, 12, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bump, escalate := paramCriticalBump(c.params, c.fallback, 15)
			if bump != c.wantBump || escalate != c.wantEscalate {
				t.Errorf("paramCriticalBump = (%d, %v); want (%d, %v)", bump, escalate, c.wantBump, c.wantEscalate)
			}
		})
	}
}

func TestCriticalAt(t *testing.T) {
	if got := criticalAt(map[string]any{"critical_bump_pct": float64(0)}, 80, 15, 15); got != 0 {
		t.Errorf("bump 0: criticalAt = %d; want 0 (never critical)", got)
	}
	if got := criticalAt(map[string]any{}, 80, 15, 15); got != 95 {
		t.Errorf("absent bump: criticalAt = %d; want 95", got)
	}
	if got := criticalAt(map[string]any{"critical_bump_pct": float64(5)}, 80, 15, 15); got != 85 {
		t.Errorf("bump 5: criticalAt = %d; want 85", got)
	}
}

func TestBuildResourceHighViolation_NoEscalation(t *testing.T) {
	row := resourceRow{exporter: "10.0.0.5", component: "Processor 1", pct: 100}
	v := buildResourceHighViolation("CPU", "cpu_", row, 80, 0)
	if v.Severity != SeverityWarning {
		t.Errorf("severity = %q; want warning with escalation off, even at 100%%", v.Severity)
	}
	if !strings.Contains(v.Body, "no critical escalation") {
		t.Errorf("body %q should say escalation is off", v.Body)
	}
}

// TestStoredSeedParams_KeepDefaultBump: a seed instance stores the
// template's DefaultParams, which carry the default bump, so it keeps
// escalating.
func TestStoredSeedParams_KeepDefaultBump(t *testing.T) {
	for _, tpl := range []Template{
		DeviceCPUHigh{ThresholdPct: 80, CriticalBumpPct: 15, LookbackSeconds: 1800},
		DeviceMemoryHigh{ThresholdPct: 85, CriticalBumpPct: 10, LookbackSeconds: 1800},
		DeviceStorageHigh{ThresholdPct: 85, CriticalBumpPct: 10, LookbackSeconds: 3600},
	} {
		// As stored and read back: JSON numbers.
		params := map[string]any{}
		for k, v := range tpl.DefaultParams() {
			params[k] = float64(v.(int))
		}
		bump, escalate := paramCriticalBump(params, 0, 99)
		if !escalate || bump <= 0 {
			t.Errorf("%s: seed params (%v) → (%d, %v); want the template's bump", tpl.ID(), params, bump, escalate)
		}
	}
}

func TestTemplateRegistry_WithSNMPWalkInterval(t *testing.T) {
	base := BuildTemplateRegistry()
	reg := base.WithSNMPWalkInterval(time.Hour)
	du, ok := reg["device_unreachable"].(DeviceUnreachable)
	if !ok {
		t.Fatalf("device_unreachable is %T", reg["device_unreachable"])
	}
	if du.DefaultWalkInterval != time.Hour {
		t.Errorf("DefaultWalkInterval = %v; want 1h", du.DefaultWalkInterval)
	}
	if du.StaleSeconds != 2700 || du.LookbackHours != 24 {
		t.Errorf("params changed: %+v", du)
	}
	if len(reg) != len(base) {
		t.Errorf("registry has %d templates; want %d", len(reg), len(base))
	}
	// The registry it came from is not modified.
	if base["device_unreachable"].(DeviceUnreachable).DefaultWalkInterval != 0 {
		t.Error("WithSNMPWalkInterval modified the registry it was called on")
	}
	// The interval is not a parameter: seeds and the Settings UI do not
	// see it.
	if _, ok := du.DefaultParams()["default_walk_interval"]; ok || len(du.DefaultParams()) != 2 {
		t.Errorf("DefaultParams = %v; want stale_seconds and lookback_hours only", du.DefaultParams())
	}
}

// TestDeviceUnreachableQuery_Binds checks the placeholders line up with
// what EvaluateScoped binds, and that snmp_credentials is read for its
// interval only: no secret column is selected.
func TestDeviceUnreachableQuery_Binds(t *testing.T) {
	frag, scopeArgs := scopeWhere("exporter", "", ScopeSelector{Exporters: []string{"10.0.0.1", "10.0.0.2"}})
	q := deviceUnreachableQuery(frag)
	// stale_seconds, the default interval, the lookback, the scope.
	if got, want := strings.Count(q, "?"), 3+len(scopeArgs); got != want {
		t.Fatalf("placeholders = %d; want %d", got, want)
	}
	cred := q[strings.Index(q, "LEFT JOIN"):]
	for _, secret := range []string{"_ct", "community", "v3_", "SELECT *"} {
		if strings.Contains(cred, secret) {
			t.Errorf("snmp_credentials read selects %q:\n%s", secret, cred)
		}
	}
	if !strings.Contains(q, "argMax(interval_sec, updated_at)") {
		t.Error("the binding's interval must be the newest row's, as store.QueryDevices reads it")
	}
}
