// How a temperature is shown. Sensors are stored, and returned by the
// api, in degrees Celsius, as devices report them. The site setting
// `temperature_unit` (Settings → General) decides what the operator
// sees: Fahrenheit unless Celsius was chosen. Only display converts;
// thresholds are still judged on the Celsius value.

export type TemperatureUnit = 'F' | 'C'

// temperatureUnitOf reads the setting. Anything that is not exactly
// 'C' is Fahrenheit, the default.
export function temperatureUnitOf(v: unknown): TemperatureUnit {
  return v === 'C' ? 'C' : 'F'
}

export function celsiusTo(unit: TemperatureUnit, celsius: number): number {
  return unit === 'F' ? (celsius * 9) / 5 + 32 : celsius
}

export type SensorDisplay = {
  // Turns a stored reading into the number to show.
  convert: (v: number) => number
  // Unit label to print after the number; '' when the sensor has none.
  unit: string
}

const IDENTITY = (v: number) => v

// isCelsiusLabel reports whether a stored unit label means degrees
// Celsius. The label is whatever the device or the walker wrote: 'C',
// 'Celsius' (Arista), '°C', or nothing.
function isCelsiusLabel(storedUnit: string): boolean {
  const u = storedUnit
    .trim()
    .toLowerCase()
    .replace(/^(°|deg(rees)?\.?)\s*/, '')
  return u === '' || u === 'c' || u === 'celsius' || u === 'centigrade'
}

// sensorDisplay says how readings of one sensor kind are shown. Only a
// temperature stored in Celsius is converted; every other kind, and a
// temperature whose label this does not know, is shown as stored.
export function sensorDisplay(kind: string, storedUnit: string, unit: TemperatureUnit): SensorDisplay {
  if (kind === 'temperature' && isCelsiusLabel(storedUnit)) {
    return { convert: (v) => celsiusTo(unit, v), unit: unit === 'F' ? '°F' : '°C' }
  }
  return { convert: IDENTITY, unit: storedUnit }
}
