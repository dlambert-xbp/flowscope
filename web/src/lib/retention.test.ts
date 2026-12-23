import { describe, expect, it } from 'vitest'
import {
  FLOW_BASELINE_MIN_DAYS,
  daysHeld,
  flowRetentionWarning,
  projectedBytes,
  validRetentionDays,
} from './retention'

const NOW = '2026-12-23T12:00:00Z'

describe('daysHeld', () => {
  it('is the days from the oldest time to the server clock', () => {
    expect(daysHeld('2026-12-16T12:00:00Z', NOW)).toBe(7)
    expect(daysHeld('2026-12-23T00:00:00Z', NOW)).toBe(0.5)
  })
  it('is null with no data, under an hour of it, or a bad time', () => {
    expect(daysHeld(undefined, NOW)).toBeNull()
    expect(daysHeld('2026-12-23T11:30:00Z', NOW)).toBeNull()
    expect(daysHeld('not a time', NOW)).toBeNull()
  })
})

describe('projectedBytes', () => {
  it('scales the size now by the new days over the days held', () => {
    // 7 GiB over 7 days → 1 GiB a day.
    const gib = 1024 ** 3
    expect(projectedBytes(7 * gib, '2026-12-16T12:00:00Z', NOW, 30)).toBeCloseTo(30 * gib, 0)
    expect(projectedBytes(7 * gib, '2026-12-16T12:00:00Z', NOW, 1)).toBeCloseTo(gib, 0)
  })
  it('is null when there is nothing to project from', () => {
    expect(projectedBytes(0, '2026-12-16T12:00:00Z', NOW, 30)).toBeNull()
    expect(projectedBytes(100, undefined, NOW, 30)).toBeNull()
    expect(projectedBytes(100, '2026-12-16T12:00:00Z', NOW, 0)).toBeNull()
    expect(projectedBytes(100, '2026-12-16T12:00:00Z', NOW, Number.NaN)).toBeNull()
  })
})

describe('flowRetentionWarning', () => {
  it('warns below 8 days only', () => {
    expect(FLOW_BASELINE_MIN_DAYS).toBe(8)
    expect(flowRetentionWarning(7)).toMatch(/baseline/)
    expect(flowRetentionWarning(1)).toMatch(/baseline/)
    expect(flowRetentionWarning(8)).toBeNull()
    expect(flowRetentionWarning(90)).toBeNull()
    expect(flowRetentionWarning(0)).toBeNull()
  })
})

describe('validRetentionDays', () => {
  it('takes whole days from 1 to 3650', () => {
    expect(validRetentionDays(1)).toBe(true)
    expect(validRetentionDays(3650)).toBe(true)
    expect(validRetentionDays(0)).toBe(false)
    expect(validRetentionDays(3651)).toBe(false)
    expect(validRetentionDays(8.5)).toBe(false)
    expect(validRetentionDays(Number.NaN)).toBe(false)
  })
})
