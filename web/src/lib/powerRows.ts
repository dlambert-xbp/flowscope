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
