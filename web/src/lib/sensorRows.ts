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
// not the health of the device.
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
