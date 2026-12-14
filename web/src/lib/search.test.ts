import { describe, expect, it } from 'vitest'
import type { SearchResults } from '../api'
import { flowSuggestions, isIPv4, isIPv6, stillMatching } from './search'

describe('isIPv4', () => {
  it('holds for a dotted quad', () => {
    expect(isIPv4('192.0.2.7')).toBe(true)
    expect(isIPv4('0.0.0.0')).toBe(true)
    expect(isIPv4('255.255.255.255')).toBe(true)
  })

  it('does not hold for a partial, out-of-range or zero-padded one', () => {
    expect(isIPv4('192.0.2')).toBe(false)
    expect(isIPv4('192.0.2.256')).toBe(false)
    expect(isIPv4('192.0.2.07')).toBe(false)
    expect(isIPv4('192.0.2.7.1')).toBe(false)
    expect(isIPv4('192.0.2.7/32')).toBe(false)
  })
})

describe('isIPv6', () => {
  it('holds for full, compressed and IPv4-tailed addresses', () => {
    expect(isIPv6('2001:db8:0:0:0:0:0:1')).toBe(true)
    expect(isIPv6('2001:db8::1')).toBe(true)
    expect(isIPv6('::')).toBe(true)
    expect(isIPv6('::1')).toBe(true)
    expect(isIPv6('::ffff:192.0.2.7')).toBe(true)
  })

  it('does not hold for anything else', () => {
    expect(isIPv6('192.0.2.7')).toBe(false)
    expect(isIPv6('2001:db8')).toBe(false)
    expect(isIPv6('2001:db8:::1')).toBe(false)
    expect(isIPv6('2001:db8::1::2')).toBe(false)
    expect(isIPv6('2001:db8::12345')).toBe(false)
    expect(isIPv6('2001:db8::g')).toBe(false)
    expect(isIPv6('1:2:3:4:5:6:7:8:9')).toBe(false)
    expect(isIPv6('[2001:db8::1]')).toBe(false)
    expect(isIPv6('2001:db8::/32')).toBe(false)
  })
})

describe('flowSuggestions', () => {
  it('offers flows from and to an IPv4 address', () => {
    expect(flowSuggestions(' 192.0.2.7 ')).toEqual([
      { id: 'src_addr', label: 'flows from 192.0.2.7', chips: [{ key: 'src_addr', value: '192.0.2.7' }] },
      { id: 'dst_addr', label: 'flows to 192.0.2.7', chips: [{ key: 'dst_addr', value: '192.0.2.7' }] },
    ])
  })

  it('lower-cases an IPv6 address', () => {
    expect(flowSuggestions('2001:DB8::1')).toEqual([
      { id: 'src_addr', label: 'flows from 2001:db8::1', chips: [{ key: 'src_addr', value: '2001:db8::1' }] },
      { id: 'dst_addr', label: 'flows to 2001:db8::1', chips: [{ key: 'dst_addr', value: '2001:db8::1' }] },
    ])
  })

  it('offers flows to a port for an integer 1–65535', () => {
    expect(flowSuggestions('443')).toEqual([
      { id: 'dst_port', label: 'flows to port 443', chips: [{ key: 'dst_port', value: '443' }] },
    ])
    expect(flowSuggestions('65535')).toHaveLength(1)
    expect(flowSuggestions('0')).toEqual([])
    expect(flowSuggestions('65536')).toEqual([])
    expect(flowSuggestions('123456')).toEqual([])
  })

  it('drops leading zeros from a port', () => {
    expect(flowSuggestions('0443')[0].chips).toEqual([{ key: 'dst_port', value: '443' }])
  })

  it('offers flows from and to an AS number', () => {
    const want = [
      { id: 'src_as', label: 'flows from AS64500', chips: [{ key: 'src_as', value: '64500', label: 'AS64500' }] },
      { id: 'dst_as', label: 'flows to AS64500', chips: [{ key: 'dst_as', value: '64500', label: 'AS64500' }] },
    ]
    expect(flowSuggestions('AS64500')).toEqual(want)
    expect(flowSuggestions('as 64500')).toEqual(want)
  })

  it('accepts AS numbers 1–4294967295 only', () => {
    expect(flowSuggestions('AS4294967295')).toHaveLength(2)
    expect(flowSuggestions('AS4294967296')).toEqual([])
    expect(flowSuggestions('AS0')).toEqual([])
  })

  it('offers nothing for other text', () => {
    expect(flowSuggestions('')).toEqual([])
    expect(flowSuggestions('   ')).toEqual([])
    expect(flowSuggestions('edge-01')).toEqual([])
    expect(flowSuggestions('192.0.2')).toEqual([])
    expect(flowSuggestions('-1')).toEqual([])
    expect(flowSuggestions('AS')).toEqual([])
  })
})

describe('stillMatching', () => {
  const res: SearchResults = {
    query: 'ed',
    limit: 8,
    devices: [
      { exporter: '192.0.2.1', sys_name: 'edge-01' },
      { exporter: '192.0.2.2', sys_name: 'core-02' },
    ],
    interfaces: [
      { exporter: '192.0.2.1', sys_name: 'edge-01', ifindex: 1, if_descr: 'Ethernet1', if_alias: 'uplink to core' },
      { exporter: '192.0.2.1', sys_name: 'edge-01', ifindex: 2, if_descr: 'Ethernet2', if_alias: '' },
    ],
    truncated: { devices: false, interfaces: false },
  }

  it('keeps devices whose name or address contains the text, ignoring case', () => {
    expect(stillMatching(res, 'EDGE').devices.map((d) => d.exporter)).toEqual(['192.0.2.1'])
    expect(stillMatching(res, '0.2.2').devices.map((d) => d.exporter)).toEqual(['192.0.2.2'])
  })

  it('keeps interfaces whose name or description contains the text', () => {
    expect(stillMatching(res, 'ethernet2').interfaces.map((i) => i.ifindex)).toEqual([2])
    expect(stillMatching(res, ' Uplink ').interfaces.map((i) => i.ifindex)).toEqual([1])
  })

  it('keeps the rest of the answer as it was', () => {
    const out = stillMatching(res, 'zzz')
    expect(out.devices).toEqual([])
    expect(out.interfaces).toEqual([])
    expect(out.query).toBe('ed')
    expect(out.truncated).toEqual({ devices: false, interfaces: false })
  })
})
