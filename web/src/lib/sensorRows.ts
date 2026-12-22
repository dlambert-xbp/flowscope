// The "power" resource kind carries two different things. A power
// supply's health is a state: unit 'state', value_percent 0 (OK) or 100
// (FAULT). A measured power is a sensor reading with a real unit (W,
// or mW for an optic's light level) in value_numeric. A tile must not
// count measured readings as supplies.

// powerStateRows returns the rows that are power-supply states.
export function powerStateRows<T extends { unit: string }>(comps: readonly T[]): T[] {
  return comps.filter((c) => c.unit === 'state')
}

// powerIsState says whether a device's power rows are judged as supply
// states (any state row present) or shown as measured readings.
export function powerIsState(comps: readonly { unit: string }[]): boolean {
  return comps.some((c) => c.unit === 'state')
}

// isOpticSensor says whether a sensor belongs to a pluggable optic
// (its light levels, laser bias, temperature and supply voltage, read
// by digital optical monitoring), going by the name the device gives
// it: Arista's all start "DOM ". An optic's readings describe a link,
// not the health of the device. The device_hardware_fault rule uses the
// same test in SQL (hwOpticComponentRE, internal/alerteng/rules_hardware.go):
// change both together.
export function isOpticSensor(component: string): boolean {
  return /^DOM\s/i.test(component) || /\b(xcvr|transceiver)\b/i.test(component)
}

// healthRows is what the device health tiles are built from: every
// row but the optics', and, on a device that reports the state of its
// power supplies, only those states under "power". `optics` is how
// many optic rows were left out.
export function healthRows<T extends { kind: string; component: string; unit: string }>(
  rows: readonly T[],
): { rows: T[]; optics: number } {
  const kept = rows.filter((r) => !isOpticSensor(r.component))
  const power = kept.filter((r) => r.kind === 'power')
  const states = powerIsState(power)
  return {
    rows: kept.filter((r) => r.kind !== 'power' || !states || r.unit === 'state'),
    optics: rows.length - kept.length,
  }
}

// A sensor that reports itself broken (ENTITY-SENSOR nonoperational) is
// stored as a fault: unit 'fault', value_percent 100, and no reading
// (value_numeric 0 is not a value). It is shown as FAULT, never as 0.
// A sensor inside a power supply never gets one; its supply's state
// row says FAULT.
export const SENSOR_FAULT_UNIT = 'fault'

// isSensorFault says whether a sensor's newest row is a fault.
export function isSensorFault(r: { unit: string }): boolean {
  return r.unit === SENSOR_FAULT_UNIT
}

// isFaultPoint says whether one point of a sensor's history was a
// fault: a reading leaves value_percent at 0, a fault sets it to 100.
// Only for sensor kinds (temperature, fan, voltage, current, measured
// power), whose readings are in value_numeric.
export function isFaultPoint(p: { value_percent: number }): boolean {
  return p.value_percent >= 50
}

// sensorPointValue is the reading a chart draws for one point of a
// sensor: value_numeric, or NaN (a gap) where the sensor was faulted.
export function sensorPointValue(p: { value_percent: number; value_numeric: number }): number {
  return isFaultPoint(p) ? Number.NaN : p.value_numeric
}

// readingUnit is the unit of a kind's readings, taken from a component
// whose newest row is a reading: a faulted one's unit is 'fault'.
export function readingUnit(comps: readonly { unit: string }[]): string {
  return comps.find((c) => !isSensorFault(c))?.unit ?? ''
}
