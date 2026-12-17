import { describe, expect, it } from 'vitest'
import { healthRows, isOpticSensor, powerIsState, powerStateRows } from './sensorRows'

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
