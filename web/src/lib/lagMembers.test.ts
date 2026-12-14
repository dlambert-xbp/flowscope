import { describe, expect, it } from 'vitest'
import {
  flipRedirect,
  groupLagMembers,
  lagMemberNames,
  lagOf,
  lagRedirect,
  provenNoFlows,
  redirectNote,
  type IfaceFlowsSeen,
  type LagIface,
} from './lagMembers'

const PC = 1000010

const eth1: LagIface = { ifindex: 1, if_descr: 'Ethernet1', lag_ifindex: PC, lag_name: 'Port-Channel10' }
const eth2: LagIface = { ifindex: 2, if_descr: 'Ethernet2', lag_ifindex: PC, lag_name: 'Port-Channel10' }
const eth3: LagIface = { ifindex: 3, if_descr: 'Ethernet3', lag_ifindex: 0, lag_name: '' }
const pc10: LagIface = { ifindex: PC, if_descr: 'Port-Channel10', lag_ifindex: 0, lag_name: '' }
const ALL = [eth1, eth2, eth3, pc10]

function seen(flows: Record<number, number>, opts: Partial<IfaceFlowsSeen> = {}): IfaceFlowsSeen {
  return { known: true, complete: true, flowsOf: (i) => flows[i], ...opts }
}

describe('lagOf', () => {
  it('names the port-channel of a member', () => {
    expect(lagOf(eth1)).toEqual({ ifindex: PC, name: 'Port-Channel10' })
  })
  it('falls back to the ifindex when the port-channel has no name', () => {
    expect(lagOf({ ifindex: 1, if_descr: 'Ethernet1', lag_ifindex: 77, lag_name: '' })).toEqual({
      ifindex: 77,
      name: 'ifindex 77',
    })
  })
  it('is null for a port in no port-channel, an api without the fields, and a self-reference', () => {
    expect(lagOf(eth3)).toBeNull()
    expect(lagOf({ ifindex: 4, if_descr: 'Ethernet4' })).toBeNull()
    expect(lagOf({ ifindex: 5, if_descr: 'Ethernet5', lag_ifindex: 5 })).toBeNull()
    expect(lagOf(undefined)).toBeNull()
  })
})

describe('provenNoFlows', () => {
  it('needs the totals to be known', () => {
    expect(provenNoFlows(1, seen({}, { known: false }))).toBe(false)
  })
  it('takes a listed interface with zero flows as proof', () => {
    expect(provenNoFlows(1, seen({ 1: 0 }, { complete: false }))).toBe(true)
  })
  it('takes an unlisted interface as proof only when the list is complete', () => {
    expect(provenNoFlows(1, seen({}))).toBe(true)
    expect(provenNoFlows(1, seen({}, { complete: false }))).toBe(false)
  })
  it('is false for an interface with flows', () => {
    expect(provenNoFlows(1, seen({ 1: 12 }))).toBe(false)
  })
})

describe('lagRedirect', () => {
  it('swaps a member with no flows of its own for its port-channel', () => {
    expect(lagRedirect(eth1, seen({ [PC]: 40 }))).toEqual({ ifindex: PC, name: 'Port-Channel10' })
  })
  it('leaves a member with flows of its own alone', () => {
    expect(lagRedirect(eth1, seen({ 1: 5, [PC]: 40 }))).toBeNull()
  })
  it('leaves a member alone while the totals are loading, failed or empty', () => {
    expect(lagRedirect(eth1, seen({}, { known: false }))).toBeNull()
  })
  it('leaves a member alone when a full-length reply may have left it out', () => {
    expect(lagRedirect(eth1, seen({ [PC]: 40 }, { complete: false }))).toBeNull()
  })
  it('never swaps an interface that is in no known port-channel', () => {
    expect(lagRedirect(eth3, seen({}))).toBeNull()
    expect(lagRedirect(pc10, seen({}))).toBeNull()
  })
})

describe('groupLagMembers', () => {
  const names = (rows: { iface: LagIface; under: boolean }[]) =>
    rows.map((r) => (r.under ? '  ' : '') + r.iface.if_descr)

  it('lists members with no flows of their own under their port-channel', () => {
    expect(names(groupLagMembers([pc10, eth1, eth2, eth3], () => false))).toEqual([
      'Port-Channel10',
      '  Ethernet1',
      '  Ethernet2',
      'Ethernet3',
    ])
  })
  it('moves members listed before the port-channel, keeping their order', () => {
    expect(names(groupLagMembers(ALL, () => false))).toEqual([
      'Ethernet3',
      'Port-Channel10',
      '  Ethernet1',
      '  Ethernet2',
    ])
  })
  it('keeps the place of a member the picker wants where it is', () => {
    expect(names(groupLagMembers(ALL, (i) => i.ifindex === 1))).toEqual([
      'Ethernet1',
      'Ethernet3',
      'Port-Channel10',
      '  Ethernet2',
    ])
  })
  it('leaves members where they are when the port-channel is not listed', () => {
    expect(names(groupLagMembers([eth1, eth2, eth3], () => false))).toEqual(['Ethernet1', 'Ethernet2', 'Ethernet3'])
  })
  it('drops and repeats nothing, even when membership loops', () => {
    const a: LagIface = { ifindex: 1, if_descr: 'a', lag_ifindex: 2 }
    const b: LagIface = { ifindex: 2, if_descr: 'b', lag_ifindex: 1 }
    const rows = groupLagMembers([a, b, eth3], () => false)
    expect(rows.map((r) => r.iface.ifindex).sort()).toEqual([1, 2, 3])
  })
})

describe('redirectNote', () => {
  it('names the member and the port-channel the inventory confirms', () => {
    expect(redirectNote(PC, 1, ALL)).toEqual({
      member: { ifindex: 1, name: 'Ethernet1' },
      lag: { ifindex: PC, name: 'Port-Channel10' },
    })
  })
  it('is null when the member is not in that port-channel', () => {
    expect(redirectNote(PC, 3, ALL)).toBeNull()
    expect(redirectNote(999, 1, ALL)).toBeNull()
    expect(redirectNote(PC, 42, ALL)).toBeNull()
  })
  it('is null until the inventory has loaded, and for values that are not numbers', () => {
    expect(redirectNote(PC, 1, undefined)).toBeNull()
    expect(redirectNote(PC, Number('x'), ALL)).toBeNull()
  })
})

describe('flipRedirect', () => {
  it('keeps the port-channel and the note when the member has no flows the other way either', () => {
    expect(flipRedirect(PC, 1, ALL, seen({ [PC]: 40 }))).toEqual({ show: 'lag', noted: true })
    expect(flipRedirect(PC, 1, ALL, seen({ 1: 0, [PC]: 40 }))).toEqual({ show: 'lag', noted: true })
  })
  it('goes back to the member when it has flows of its own the other way', () => {
    expect(flipRedirect(PC, 2, ALL, seen({ 2: 10, [PC]: 40 }))).toEqual({
      show: 'member',
      member: { ifindex: 2, name: 'Ethernet2' },
    })
  })
  it('goes back to the member when nothing proves it has no flows the other way', () => {
    const member = { show: 'member', member: { ifindex: 1, name: 'Ethernet1' } }
    expect(flipRedirect(PC, 1, ALL, seen({}, { known: false }))).toEqual(member)
    expect(flipRedirect(PC, 1, ALL, seen({ [PC]: 40 }, { complete: false }))).toEqual(member)
  })
  it('drops the note when the device does not confirm the member', () => {
    const plain = { show: 'lag', noted: false }
    expect(flipRedirect(PC, 3, ALL, seen({}))).toEqual(plain)
    expect(flipRedirect(999, 1, ALL, seen({}))).toEqual(plain)
    expect(flipRedirect(PC, 1, undefined, seen({}))).toEqual(plain)
  })
})

describe('lagMemberNames', () => {
  it('lists the members of a port-channel in ifindex order', () => {
    expect(lagMemberNames(PC, [eth2, pc10, eth3, eth1])).toEqual(['Ethernet1', 'Ethernet2'])
  })
  it('is empty for an interface with no members or no inventory', () => {
    expect(lagMemberNames(3, ALL)).toEqual([])
    expect(lagMemberNames(PC, undefined)).toEqual([])
  })
})
