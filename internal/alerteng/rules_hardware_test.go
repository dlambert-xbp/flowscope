package alerteng

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/settings"
)

func TestBuildHardwareViolation(t *testing.T) {
	at := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	row := func(kind, component, source, unit string, v float64) hardwareRow {
		return hardwareRow{exporter: "10.0.0.1", kind: kind, component: component, source: source, unit: unit, valueNumeric: v, polledAt: at}
	}

	cases := []struct {
		name      string
		row       hardwareRow
		tempMax   int
		want      bool
		severity  string
		groupKey  string
		titleHas  string
		fault     string
		extraKey  string
		extraWant string
	}{
		{name: "entity-sensor supply in FAULT", row: row("power", "PowerSupply2", "entity-sensor", "state", 0),
			want: true, severity: SeverityCritical, groupKey: "hw_psu_10.0.0.1_PowerSupply2", titleHas: "Power supply FAULT", fault: "power_supply"},
		{name: "Cisco FRU supply keeps its status code", row: row("power", "PS 1", "cisco-fru", "state", 8),
			want: true, severity: SeverityCritical, groupKey: "hw_psu_10.0.0.1_PS 1", titleHas: "Power supply FAULT", fault: "power_supply",
			extraKey: "status", extraWant: "8"},
		{name: "failed fan", row: row("fan", "Fan 2", "entity-sensor", "fault", 0),
			want: true, severity: SeverityWarning, groupKey: "hw_sensor_10.0.0.1_fan_Fan 2", titleHas: "Fan failed", fault: "sensor"},
		{name: "failed voltage sensor", row: row("voltage", "Board 3V3", "entity-sensor", "fault", 0),
			want: true, severity: SeverityWarning, groupKey: "hw_sensor_10.0.0.1_voltage_Board 3V3", titleHas: "Voltage sensor failed", fault: "sensor"},
		// A failed power sensor is a measured power, not a supply.
		{name: "failed power sensor is not a supply", row: row("power", "System power", "entity-sensor", "fault", 0), want: false},
		{name: "temperature with the threshold off", row: row("temperature", "Hotspot", "entity-sensor", "Celsius", 95), want: false},
		{name: "temperature under the threshold", row: row("temperature", "Hotspot", "entity-sensor", "Celsius", 69.9), tempMax: 70, want: false},
		{name: "temperature at the threshold", row: row("temperature", "Hotspot", "entity-sensor", "Celsius", 70), tempMax: 70,
			want: true, severity: SeverityWarning, groupKey: "hw_temp_10.0.0.1_Hotspot", titleHas: "Temperature 70.0 °C", fault: "temperature",
			extraKey: "threshold_c", extraWant: "70"},
		{name: "failed temperature sensor is a sensor fault, not a reading", row: row("temperature", "Hotspot", "entity-sensor", "fault", 0), tempMax: 70,
			want: true, severity: SeverityWarning, groupKey: "hw_sensor_10.0.0.1_temperature_Hotspot", titleHas: "Temperature sensor failed", fault: "sensor"},
		{name: "a fan reading", row: row("fan", "Fan 1", "entity-sensor", "RPM", 0), want: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v, ok := buildHardwareViolation(c.row, c.tempMax)
			if ok != c.want {
				t.Fatalf("violation = %v, want %v (%+v)", ok, c.want, v)
			}
			if !ok {
				return
			}
			if v.Severity != c.severity || v.GroupKey != c.groupKey || !strings.Contains(v.Title, c.titleHas) {
				t.Errorf("got severity %q, group %q, title %q; want %q, %q, title with %q",
					v.Severity, v.GroupKey, v.Title, c.severity, c.groupKey, c.titleHas)
			}
			if v.Labels["fault"] != c.fault || v.Labels["exporter"] != "10.0.0.1" || v.Labels["component"] != c.row.component {
				t.Errorf("labels = %v", v.Labels)
			}
			if c.extraKey != "" && v.Labels[c.extraKey] != c.extraWant {
				t.Errorf("label %s = %q, want %q", c.extraKey, v.Labels[c.extraKey], c.extraWant)
			}
			if v.Scope != "10.0.0.1 · "+c.row.component {
				t.Errorf("scope = %q", v.Scope)
			}
		})
	}
}

func TestHardwareFaultQuery(t *testing.T) {
	scope := ScopeSelector{Exporters: []string{"10.0.0.1"}}
	q, args := hardwareFaultQuery(scope, 24, 80)
	if n := placeholders(q); n != len(args) {
		t.Fatalf("%d placeholders, %d args\n%s", n, len(args), q)
	}
	// lookback, scope, lookback, scope (outer and newest-walk subquery),
	// then the temperature threshold twice.
	if args[0] != uint64(24) || args[2] != uint64(24) || args[4] != int64(80) || args[5] != float64(80) {
		t.Errorf("args = %v", args)
	}
	if args[1] != "::ffff:10.0.0.1" || args[3] != "::ffff:10.0.0.1" {
		t.Errorf("scope args = %v, %v; want the device in both the walk and its rows", args[1], args[3])
	}
	for _, want := range []string{
		"max(polled_at)",
		"GROUP BY exporter, source",
		"unit = 'state'",
		"unit = 'fault'",
		"NOT match(component,",
		"exporter NOT IN (",
		"source IN ('entity-sensor', 'cisco-fru')",
	} {
		if !strings.Contains(q, want) {
			t.Errorf("query lacks %q\n%s", want, q)
		}
	}

	q, args = hardwareFaultQuery(ScopeSelector{}, 6, 0)
	if n := placeholders(q); n != len(args) || len(args) != 4 {
		t.Fatalf("unscoped: %d placeholders, %d args, want 4", n, len(args))
	}
}

// The optic test in SQL is the SPA's isOpticSensor (sensorRows.ts):
// checked here with Go's RE2, which ClickHouse's match() also uses,
// after the SQL literal's \\ is read as one backslash.
func TestHardwareOpticPattern(t *testing.T) {
	re := regexp.MustCompile(strings.ReplaceAll(hwOpticComponentRE, `\\`, `\`))
	for _, name := range []string{
		"DOM RX Power Sensor for Ethernet1",
		"dom voltage sensor for Ethernet2",
		"Xcvr Slot 3 temperature",
		"Ethernet1 transceiver temperature",
	} {
		if !re.MatchString(name) {
			t.Errorf("%q not taken for an optic", name)
		}
	}
	for _, name := range []string{"PowerSupply1", "Fan Tray 1 Fan 1", "Board sensor", "DOMAIN temp", "Random sensor"} {
		if re.MatchString(name) {
			t.Errorf("%q taken for an optic", name)
		}
	}
}

func TestDeviceHardwareFaultTemplate(t *testing.T) {
	registry := BuildTemplateRegistry()
	tpl, ok := registry[deviceHardwareFaultID]
	if !ok {
		t.Fatal("device_hardware_fault is not registered")
	}
	if got := tpl.DefaultParams(); got["lookback_hours"] != 24 || got["temperature_c_max"] != 0 {
		t.Errorf("default params = %v", got)
	}
	if tpl.DefaultClass() != "alert" || tpl.DefaultSeverity() != SeverityWarning {
		t.Errorf("class %q severity %q", tpl.DefaultClass(), tpl.DefaultSeverity())
	}
	if kinds := ScopeKindsFor(deviceHardwareFaultID); len(kinds) != 1 || kinds[0] != ScopeKindExporter {
		t.Errorf("scope kinds = %v, want exporter", kinds)
	}
	if err := ValidateScope(deviceHardwareFaultID, ScopeSelector{IfIndex: []uint32{1}}); err == nil {
		t.Error("an interface scope was accepted")
	}
	rule := NewInstanceRule(tpl, settings.AlertRuleInstance{InstanceID: "seed_device_hardware_fault", TemplateID: deviceHardwareFaultID, Enabled: true})
	if minIntervalOf(rule) != time.Minute {
		t.Errorf("instance MinInterval = %v, want 1m", minIntervalOf(rule))
	}
	found := false
	for _, r := range DefaultRules() {
		found = found || r.ID() == deviceHardwareFaultID
	}
	if !found {
		t.Error("device_hardware_fault is not in DefaultRules")
	}
}

// placeholders counts the bind parameters in q: every ? but those of
// the optic pattern's (?i) flag.
func placeholders(q string) int {
	return strings.Count(q, "?") - strings.Count(q, "(?i)")
}
