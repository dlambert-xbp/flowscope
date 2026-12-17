import { describe, expect, it } from 'vitest'
import type { Device } from '../api'
import { compareDeviceName, groupDevices } from './deviceGroups'

function dev(exporter: string, sys_name: string, sys_location: string): Device {
  return { exporter, sys_name, sys_location } as Device
}

describe('compareDeviceName', () => {
  it('orders by name ignoring case, numbers by value, then the nameless by address', () => {
    const list = [
      dev('192.0.2.1', 'sw-10', ''),
      dev('192.0.2.2', 'Sw-2', ''),
      dev('192.0.2.3', 'core-01', ''),
      dev('192.0.2.40', '', ''),
      dev('192.0.2.5', '', ''),
    ]
    expect([...list].sort(compareDeviceName).map((d) => d.sys_name || d.exporter)).toEqual([
      'core-01',
      'Sw-2',
      'sw-10',
      '192.0.2.5',
      '192.0.2.40',
    ])
  })

  it('tells two devices with one name apart by address, either way round', () => {
    const a = dev('192.0.2.9', 'twin', '')
    const b = dev('192.0.2.10', 'twin', '')
    expect([a, b].sort(compareDeviceName)).toEqual([a, b])
    expect([b, a].sort(compareDeviceName)).toEqual([a, b])
  })
})

describe('groupDevices', () => {
  it('lists locations A to Z and the devices in each by name, not in the order the api gave', () => {
    // The api lists the busiest first.
    const groups = groupDevices([
      dev('192.0.2.1', 'troy-leaf-02', 'Troy, MI'),
      dev('192.0.2.2', 'austin-leaf-01', 'Austin, TX'),
      dev('192.0.2.3', 'troy-leaf-01', 'Troy, MI'),
      dev('192.0.2.4', 'zeta', ''),
      dev('192.0.2.5', 'alpha', ''),
    ])
    expect(groups.map((g) => [g.name, g.devices.map((d) => d.sys_name)])).toEqual([
      ['Austin, TX', ['austin-leaf-01']],
      ['Troy, MI', ['troy-leaf-01', 'troy-leaf-02']],
      [groups[2].name, ['alpha', 'zeta']],
    ])
    expect(groups[2].isUncategorized).toBe(true)
  })
})
