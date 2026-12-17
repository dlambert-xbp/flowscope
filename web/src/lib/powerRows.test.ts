import { describe, expect, it } from 'vitest'
import { powerIsState, powerStateRows } from './powerRows'

describe('power rows', () => {
  const psu = { unit: 'state', component: 'PSU 1' }
  const optic = { unit: 'mW', component: 'DOM RX Power Sensor for Ethernet1' }

  it('takes supply states as states', () => {
    expect(powerIsState([psu, psu])).toBe(true)
    expect(powerStateRows([psu, optic])).toEqual([psu])
    expect(powerIsState([psu, optic])).toBe(true)
  })

  it('does not take measured readings for supplies', () => {
    expect(powerIsState([optic, { unit: 'W' }, { unit: '' }])).toBe(false)
    expect(powerStateRows([optic])).toEqual([])
    expect(powerIsState([])).toBe(false)
  })
})
