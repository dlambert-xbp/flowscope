package alerteng

// rules_hardware.go — a device's own hardware: power supplies, fans and
// the other ENTITY-SENSOR-MIB sensors the snmp service stores in
// device_resource_samples (see internal/snmpx walkEntitySensors and
// walkCiscoPSU for how they are written).

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/alertclass"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

const (
	deviceHardwareFaultID = "device_hardware_fault"

	defaultHardwareLookbackHours = 24
)

// Row markers written by the snmp service (internal/snmpx): a power
// supply's state is a "power" row with unit "state" (value_percent 0 OK,
// 100 FAULT); a sensor that reported itself nonoperational is a row of
// its kind with unit "fault" (value_percent 100, no reading).
const (
	hwSupplyStateUnit = "state"
	hwSensorFaultUnit = "fault"
)

// hwOpticComponentRE is how an optic's own sensors are known by name:
// the same test as isOpticSensor in web/src/lib/sensorRows.ts (Arista
// names them "DOM …"). An optic's readings describe a link, not the
// device, so they never raise a hardware fault. Written for a
// ClickHouse string literal: \\ is one backslash to re2.
const hwOpticComponentRE = `(?i)^DOM\\s|\\b(xcvr|transceiver)\\b`

// DeviceHardwareFault fires per (device, component) when the newest
// walk of a device reports:
//
//   - a power supply in FAULT (critical): a "power" row with unit
//     "state", which only a real supply has (an entity of class
//     powerSupply, or Cisco FRU power status). A measured power — a
//     supply's watts, an optic's light — is never judged;
//   - a fan, temperature, voltage or current sensor that reported itself
//     nonoperational (warning);
//   - when TemperatureCMax > 0, a temperature at or above it, in °C
//     (warning). Off by default.
//
// Optics' sensors are left out by name (hwOpticComponentRE).
//
// "Newest walk" is per sensor family: the newest polled_at of the
// device's ENTITY-SENSOR rows and, separately, of its Cisco FRU rows,
// within LookbackHours. So a walk whose sensor table could not be read
// (it writes no rows of that family) changes nothing, and neither does a
// device that stops answering: its faults stay open, held on the last
// walk that read them, until LookbackHours after that walk. Telling that
// the device is down is device_unreachable's job. A fault clears when a
// later walk of the same family reports the component OK, or no longer
// reports it (a supply pulled, a sensor gone).
type DeviceHardwareFault struct {
	LookbackHours   int
	TemperatureCMax int // 0 = no temperature threshold
}

func (DeviceHardwareFault) ID() string { return deviceHardwareFaultID }

// Severity is the default for a violation that names none; every
// violation names its own: critical for a power supply, warning
// otherwise.
func (DeviceHardwareFault) Severity() string        { return SeverityWarning }
func (DeviceHardwareFault) DefaultSeverity() string { return SeverityWarning }

// DefaultClass: see alertclass for which templates are anomalies.
func (r DeviceHardwareFault) DefaultClass() string { return alertclass.Default(r.ID()) }

// MinInterval: a device is walked every few minutes at most (15 min by
// default), so once a minute loses nothing against every 10 s tick, and
// the newest-walk read over the lookback runs a sixth as often.
func (DeviceHardwareFault) MinInterval() time.Duration { return time.Minute }

func (DeviceHardwareFault) Runbook() string {
	return "Fires when the newest SNMP walk of a device reports a power supply in FAULT " +
		"(critical), or a fan, temperature, voltage or current sensor that reports itself " +
		"broken (warning). Only real power supplies count, never a measured power such as " +
		"an optic's light level, and an optic's own sensors are left out. With " +
		"temperature_c_max set (in °C, whatever unit the site shows), a temperature at or " +
		"above it fires too. A supply in FAULT has usually lost its feed (check the PDU and " +
		"cable), been switched off, or failed; the device runs on the other supply with no " +
		"redundancy left. A failed fan raises the device's temperature: check the Devices " +
		"page's temperature tile. The alert holds while the device is not walked (see " +
		"device_unreachable) and clears when a walk reports the part OK or no longer lists it."
}

func (r DeviceHardwareFault) DefaultParams() map[string]any {
	return map[string]any{
		"lookback_hours":    r.LookbackHours,
		"temperature_c_max": r.TemperatureCMax,
	}
}

func (r DeviceHardwareFault) Evaluate(ctx context.Context, conn driver.Conn) ([]Violation, error) {
	return r.EvaluateScoped(ctx, conn, ScopeSelector{}, r.DefaultParams())
}

func (r DeviceHardwareFault) EvaluateScoped(ctx context.Context, conn driver.Conn, scope ScopeSelector, params map[string]any) ([]Violation, error) {
	lookback := paramInt(params, "lookback_hours", r.LookbackHours)
	if lookback <= 0 {
		lookback = defaultHardwareLookbackHours
	}
	tempMax := paramInt(params, "temperature_c_max", r.TemperatureCMax)
	if tempMax < 0 {
		tempMax = 0
	}
	q, args := hardwareFaultQuery(scope, lookback, tempMax)
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", deviceHardwareFaultID, err)
	}
	defer func() { _ = rows.Close() }()
	var out []Violation
	for rows.Next() {
		var hw hardwareRow
		var rawExporter string
		if err := rows.Scan(&rawExporter, &hw.kind, &hw.component, &hw.source, &hw.unit, &hw.valueNumeric, &hw.polledAt); err != nil {
			return nil, fmt.Errorf("%s: scan: %w", deviceHardwareFaultID, err)
		}
		hw.exporter = unmap4in6(rawExporter)
		if v, ok := buildHardwareViolation(hw, tempMax); ok {
			out = append(out, v)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", deviceHardwareFaultID, err)
	}
	return out, nil
}

// hardwareRow is one row of a device's newest walk that the query found
// faulted (or over the temperature threshold).
type hardwareRow struct {
	exporter     string
	kind         string
	component    string
	source       string
	unit         string
	valueNumeric float64
	polledAt     time.Time
}

// hardwareFaultQuery returns the rows of each device's newest walk, per
// sensor family, that are a fault: a supply in FAULT, a sensor fault, or
// (tempMax > 0) a temperature at or above tempMax °C. The inner query
// finds the newest walk per (device, family) within lookbackHours,
// reading three narrow columns of the sensor kinds only; the outer one
// keeps only that walk's rows. Hidden senders (store.SQLHiddenExporters)
// are left out, as by the other device rules.
func hardwareFaultQuery(scope ScopeSelector, lookbackHours, tempMax int) (string, []any) {
	scopeFrag, scopeArgs := scopeWhere("exporter", "", scope)
	const families = `kind IN ('power', 'fan', 'temperature', 'voltage', 'current')
      AND source IN ('entity-sensor', 'cisco-fru')`
	q := `
SELECT IPv6NumToString(exporter) AS exporter_ip, kind, component, source, unit, value_numeric, polled_at
FROM device_resource_samples
WHERE polled_at >= now() - INTERVAL ? HOUR
  AND ` + families + scopeFrag + `
  AND (exporter, source, polled_at) IN (
      SELECT exporter, source, max(polled_at)
      FROM device_resource_samples
      WHERE polled_at >= now() - INTERVAL ? HOUR
        AND ` + families + scopeFrag + `
      GROUP BY exporter, source)
  AND exporter NOT IN (` + store.SQLHiddenExporters + `)
  AND NOT match(component, '` + hwOpticComponentRE + `')
  AND ((kind = 'power' AND unit = '` + hwSupplyStateUnit + `' AND value_percent >= 50)
    OR (kind != 'power' AND unit = '` + hwSensorFaultUnit + `')
    OR (? > 0 AND kind = 'temperature' AND unit NOT IN ('` + hwSensorFaultUnit + `', '` + hwSupplyStateUnit + `') AND value_numeric >= ?))
ORDER BY exporter_ip, kind, component`
	args := []any{uint64(lookbackHours)}
	args = append(args, scopeArgs...)
	args = append(args, uint64(lookbackHours))
	args = append(args, scopeArgs...)
	args = append(args, int64(tempMax), float64(tempMax))
	return q, args
}

// buildHardwareViolation turns one faulted row into a violation, or
// reports false for a row that is not one (the query should return
// none). Group keys are per (device, component) and per kind of fault,
// so a sensor that is both failed and, later, over the threshold is two
// alerts, not one that changes meaning.
func buildHardwareViolation(hw hardwareRow, tempMax int) (Violation, bool) {
	component := hw.component
	if component == "" {
		component = "unnamed"
	}
	labels := map[string]string{
		"exporter":  hw.exporter,
		"component": hw.component,
		"kind":      hw.kind,
		"source":    hw.source,
		"polled_at": hw.polledAt.UTC().Format(time.RFC3339),
	}
	scope := hw.exporter + " · " + component
	switch {
	case hw.kind == "power" && hw.unit == hwSupplyStateUnit:
		labels["fault"] = "power_supply"
		body := fmt.Sprintf("The newest SNMP walk of %s (%s) reports power supply %q in FAULT: "+
			"it is not delivering, so the device has no power redundancy left. ",
			hw.exporter, hw.polledAt.UTC().Format(time.RFC3339), component)
		if hw.source == "cisco-fru" {
			labels["status"] = fmt.Sprintf("%d", int(hw.valueNumeric))
			body += fmt.Sprintf("cefcFRUPowerOperStatus is %d (2 is on). ", int(hw.valueNumeric))
		}
		body += "Check the supply's feed (PDU, cable, breaker) and the supply itself."
		return Violation{
			Scope:    scope,
			GroupKey: "hw_psu_" + hw.exporter + "_" + hw.component,
			Title:    fmt.Sprintf("Power supply FAULT on %s · %s", hw.exporter, component),
			Body:     body,
			Severity: SeverityCritical,
			Labels:   labels,
		}, true
	case hw.kind != "power" && hw.unit == hwSensorFaultUnit:
		labels["fault"] = "sensor"
		what := hw.kind + " sensor"
		title := fmt.Sprintf("%s failed on %s · %s", strings.ToUpper(hw.kind[:1])+hw.kind[1:]+" sensor", hw.exporter, component)
		if hw.kind == "fan" {
			what = "fan"
			title = fmt.Sprintf("Fan failed on %s · %s", hw.exporter, component)
		}
		return Violation{
			Scope:    scope,
			GroupKey: "hw_sensor_" + hw.exporter + "_" + hw.kind + "_" + hw.component,
			Title:    title,
			Body: fmt.Sprintf("The newest SNMP walk of %s (%s) reports %s %q as nonoperational "+
				"(ENTITY-SENSOR-MIB): the device says it is broken and gives no reading. "+
				"Check the part on the device (show environment) and its temperature.",
				hw.exporter, hw.polledAt.UTC().Format(time.RFC3339), what, component),
			Severity: SeverityWarning,
			Labels:   labels,
		}, true
	case tempMax > 0 && hw.kind == "temperature" && hw.unit != hwSensorFaultUnit && hw.valueNumeric >= float64(tempMax):
		labels["fault"] = "temperature"
		labels["celsius"] = fmt.Sprintf("%.1f", hw.valueNumeric)
		labels["threshold_c"] = fmt.Sprintf("%d", tempMax)
		return Violation{
			Scope:    scope,
			GroupKey: "hw_temp_" + hw.exporter + "_" + hw.component,
			Title:    fmt.Sprintf("Temperature %.1f °C on %s · %s", hw.valueNumeric, hw.exporter, component),
			Body: fmt.Sprintf("The newest SNMP walk of %s (%s) reads %.1f °C on %q, at or above "+
				"the threshold of %d °C. Check the fans, the airflow and the room.",
				hw.exporter, hw.polledAt.UTC().Format(time.RFC3339), hw.valueNumeric, component, tempMax),
			Severity: SeverityWarning,
			Labels:   labels,
		}, true
	}
	return Violation{}, false
}
