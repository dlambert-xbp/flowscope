import { describe, expect, it } from 'vitest'
import { celsiusTo, sensorDisplay, temperatureUnitOf } from './temperature'

describe('temperatureUnitOf', () => {
  it('is Fahrenheit unless Celsius was chosen', () => {
    expect(temperatureUnitOf('C')).toBe('C')
    expect(temperatureUnitOf('F')).toBe('F')
    expect(temperatureUnitOf(undefined)).toBe('F')
    expect(temperatureUnitOf('c')).toBe('F')
    expect(temperatureUnitOf(1)).toBe('F')
  })
})

describe('celsiusTo', () => {
  it('converts to Fahrenheit', () => {
    expect(celsiusTo('F', 0)).toBe(32)
    expect(celsiusTo('F', 100)).toBe(212)
    expect(celsiusTo('F', -40)).toBe(-40)
    expect(celsiusTo('F', 40.1)).toBeCloseTo(104.18, 6)
  })
  it('leaves Celsius alone', () => {
    expect(celsiusTo('C', 40.1)).toBe(40.1)
  })
})

describe('sensorDisplay', () => {
  it('shows a temperature in the chosen unit', () => {
    const f = sensorDisplay('temperature', 'C', 'F')
    expect(f.unit).toBe('°F')
    expect(f.convert(45)).toBe(113)
    const c = sensorDisplay('temperature', 'C', 'C')
    expect(c.unit).toBe('°C')
    expect(c.convert(45)).toBe(45)
  })
  it('knows the Celsius labels devices send', () => {
    for (const label of ['', 'C', 'Celsius', 'celsius', '°C', 'deg C', 'degrees Celsius']) {
      const d = sensorDisplay('temperature', label, 'F')
      expect(d.unit, label).toBe('°F')
      expect(d.convert(10), label).toBe(50)
    }
  })
  it('does not convert other sensors, or a temperature in another unit', () => {
    const fan = sensorDisplay('fan', 'RPM', 'F')
    expect(fan.unit).toBe('RPM')
    expect(fan.convert(4200)).toBe(4200)
    const volts = sensorDisplay('voltage', 'V', 'F')
    expect(volts.convert(12)).toBe(12)
    for (const label of ['K', 'Fahrenheit', 'F', 'counts']) {
      const d = sensorDisplay('temperature', label, 'F')
      expect(d.unit, label).toBe(label)
      expect(d.convert(300), label).toBe(300)
    }
  })
})
