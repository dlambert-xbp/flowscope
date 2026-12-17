import { describe, expect, it } from 'vitest'
import type { SeenByNeighbor } from '../api'
import { otherEndOnly, reporterLabel } from './seenBy'

function row(over: Partial<SeenByNeighbor>): SeenByNeighbor {
  return {
    reporter: '192.0.2.1',
    reporter_name: 'sw1',
    reporter_port: 'Ethernet1',
    reporter_ifindex: 1,
    port: 'eth1-01',
    ifindex: 4,
    discovery_proto: 'lldp',
    last_seen: '2026-01-02T03:04:05Z',
    reported_here: false,
    ...over,
  }
}

describe('otherEndOnly', () => {
  it('drops the links the device reported itself', () => {
    const rows = [row({ reporter_port: 'Ethernet1' }), row({ reporter_port: 'Ethernet2', reported_here: true })]
    expect(otherEndOnly(rows).map((r) => r.reporter_port)).toEqual(['Ethernet1'])
  })
  it('reads a missing list as none', () => {
    expect(otherEndOnly(undefined)).toEqual([])
    expect(otherEndOnly(null)).toEqual([])
  })
})

describe('reporterLabel', () => {
  it('prefers the name and falls back to the address', () => {
    expect(reporterLabel(row({}))).toBe('sw1')
    expect(reporterLabel(row({ reporter_name: ' ' }))).toBe('192.0.2.1')
  })
})
