import { describe, expect, it } from 'vitest'
import { snmpFreshSeconds } from './snmpFresh'

describe('snmpFreshSeconds', () => {
  it('never goes under five minutes', () => {
    expect(snmpFreshSeconds(15)).toBe(300)
    expect(snmpFreshSeconds(60)).toBe(300)
  })
  it('covers two walks of a slow device', () => {
    // A 15-minute binding is walked about every 17 minutes on the box:
    // the badge must stay lit between two walks.
    expect(snmpFreshSeconds(900)).toBe(1920)
    expect(snmpFreshSeconds(3600)).toBe(7320)
  })
  it('uses the service default when no credential is bound', () => {
    expect(snmpFreshSeconds(0)).toBe(1920)
    expect(snmpFreshSeconds(undefined)).toBe(1920)
    expect(snmpFreshSeconds(null)).toBe(1920)
    expect(snmpFreshSeconds(Number.NaN)).toBe(1920)
  })
})
