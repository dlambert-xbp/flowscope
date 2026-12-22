import { describe, expect, it } from 'vitest'
import {
  SENSOR_FAULT_UNIT,
  healthRows,
  isFaultPoint,
  isOpticSensor,
  isSensorFault,
  powerIsState,
  powerStateRows,
  readingUnit,
  sensorPointValue,
} from './sensorRows'

const row = (kind: string, component: string, unit: string) => ({ kind, component, unit })

describe('power rows', () => {
  const psu = row('power', 'PowerSupply1', 'state')
  const watts = row('power', 'PowerSupply1 output power', 'W')

  it('takes supply states as states', () => {
    expect(powerIsState([psu, psu])).toBe(true)
    expect(powerStateRows([psu, watts])).toEqual([psu])
    expect(powerIsState([psu, watts])).toBe(true)
  })

  it('does not take measured readings for supplies', () => {
    expect(powerIsState([watts, { unit: 'mW' }, { unit: '' }])).toBe(false)
    expect(powerStateRows([watts])).toEqual([])
    expect(powerIsState([])).toBe(false)
  })
})

describe('isOpticSensor', () => {
  it('knows an optic by the name the device gives its sensors', () => {
    for (const name of [
      'DOM RX Power Sensor for Ethernet1',
      'DOM TX Bias Sensor for Ethernet49/1',
      'DOM Temperature Sensor for Ethernet10',
      'dom voltage sensor for Ethernet2',
      'Xcvr Slot 3 temperature',
      'Transceiver 1/1/1 RX power',
    ]) {
      expect(isOpticSensor(name), name).toBe(true)
    }
  })

  it('leaves the device\'s own sensors alone', () => {
    for (const name of [
      'PowerSupply1 Output current sensor',
      'Fan Tray 1 Fan 1 Sensor 1',
      'Hotspot',
      'Board sensor',
      'CpucardPwrCon Rail1 12V standby',
      'Domain controller temp',
      'RAM',
    ]) {
      expect(isOpticSensor(name), name).toBe(false)
    }
  })
})

describe('healthRows', () => {
  const rows = [
    row('cpu', 'Core 1', ''),
    row('temperature', 'Hotspot', 'Celsius'),
    row('temperature', 'DOM Temperature Sensor for Ethernet1', 'Celsius'),
    row('current', 'PowerSupply1 Output current sensor', 'Amperes'),
    row('current', 'DOM TX Bias Sensor for Ethernet1', 'mA'),
    row('power', 'DOM RX Power Sensor for Ethernet1', 'mW'),
    row('power', 'DOM TX Power Sensor for Ethernet1', 'mW'),
    row('power', 'PowerSupply1', 'state'),
    row('power', 'PowerSupply2', 'state'),
  ]

  it('leaves optics out of every kind and counts them', () => {
    const got = healthRows(rows)
    expect(got.optics).toBe(4)
    expect(got.rows.map((r) => r.component)).toEqual([
      'Core 1',
      'Hotspot',
      'PowerSupply1 Output current sensor',
      'PowerSupply1',
      'PowerSupply2',
    ])
  })

  it('keeps only supply states under power when the device reports them', () => {
    const got = healthRows([row('power', 'PSU 1', 'state'), row('power', 'PSU 1 output', 'W')])
    expect(got.rows.map((r) => r.component)).toEqual(['PSU 1'])
  })

  it('keeps measured power when there is no supply state', () => {
    const got = healthRows([row('power', 'PSU 1 output', 'W'), row('power', 'PSU 2 output', 'W')])
    expect(got.rows).toHaveLength(2)
    expect(got.optics).toBe(0)
  })
})

describe('faulted sensors', () => {
  const fan = row('fan', 'Fan 1', 'RPM')
  const failed = row('fan', 'Fan 2', SENSOR_FAULT_UNIT)

  it('knows a fault row by its unit', () => {
    expect(isSensorFault(failed)).toBe(true)
    expect(isSensorFault(fan)).toBe(false)
  })

  it('draws a faulted point as a gap, not as 0', () => {
    expect(sensorPointValue({ value_percent: 100, value_numeric: 0 })).toBeNaN()
    expect(sensorPointValue({ value_percent: 0, value_numeric: 0 })).toBe(0)
    expect(sensorPointValue({ value_percent: 0, value_numeric: 7200 })).toBe(7200)
    expect(isFaultPoint({ value_percent: 100 })).toBe(true)
  })

  it('takes the reading unit from a component that is not faulted', () => {
    expect(readingUnit([failed, fan])).toBe('RPM')
    expect(readingUnit([failed])).toBe('')
    expect(readingUnit([])).toBe('')
  })

  it('keeps a faulted sensor in the health rows, and leaves out an optic one', () => {
    const optic = row('power', 'DOM TX Power Sensor for Ethernet1', SENSOR_FAULT_UNIT)
    expect(healthRows([fan, failed, optic]).rows).toEqual([fan, failed])
  })
})
