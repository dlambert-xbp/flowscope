import { describe, expect, it } from 'vitest'
import { FILTER_KEYS, keyLabelFor, toQuery } from './filters'

describe('FILTER_KEYS', () => {
  it('lists the ten dimensions a flow can be filtered on', () => {
    expect([...FILTER_KEYS]).toEqual([
      'exporter',
      'src_addr',
      'dst_addr',
      'src_port',
      'dst_port',
      'proto',
      'input_ifindex',
      'output_ifindex',
      'src_as',
      'dst_as',
    ])
  })
})

describe('keyLabelFor', () => {
  it('is the chip text for each key', () => {
    expect(FILTER_KEYS.map(keyLabelFor)).toEqual([
      'exporter',
      'src',
      'dst',
      'src port',
      'dst port',
      'proto',
      'in iface',
      'out iface',
      'src AS',
      'dst AS',
    ])
  })
})

describe('toQuery', () => {
  it('sends each filter as key=value, in order', () => {
    const sp = toQuery([
      { key: 'exporter', value: '192.0.2.1' },
      { key: 'dst_port', value: '443' },
    ])
    expect(sp.toString()).toBe('exporter=192.0.2.1&dst_port=443')
  })

  it('sends the value, never the chip labels', () => {
    const sp = toQuery([{ key: 'dst_port', value: '443', label: 'https', keyLabel: 'service' }])
    expect(sp.toString()).toBe('dst_port=443')
  })

  it('leaves out a filter with an empty value', () => {
    expect(toQuery([{ key: 'src_addr', value: '' }]).toString()).toBe('')
    expect(toQuery([]).toString()).toBe('')
  })

  it('keeps the last value when a key is given twice', () => {
    const sp = toQuery([
      { key: 'exporter', value: '192.0.2.1' },
      { key: 'exporter', value: '192.0.2.2' },
    ])
    expect(sp.toString()).toBe('exporter=192.0.2.2')
  })

  it('percent-encodes an IPv6 address', () => {
    expect(toQuery([{ key: 'src_addr', value: '2001:db8::1' }]).toString()).toBe('src_addr=2001%3Adb8%3A%3A1')
  })
})
