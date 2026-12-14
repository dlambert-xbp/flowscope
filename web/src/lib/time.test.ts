import { afterEach, describe, expect, it, vi } from 'vitest'
import { hydrateConfig } from '../config'
import {
  clock,
  dateTime,
  displayTimeZone,
  fromInputValue,
  isTimeZone,
  toInputValue,
  zoneLabel,
} from './time'

const NY = 'America/New_York'

// The display zone comes from the effective config, which only
// hydrateConfig can change: answer its request with the given zone.
async function setConfiguredZone(timezone: string): Promise<void> {
  vi.stubGlobal('fetch', async () => ({ ok: true, json: async () => ({ timezone }) }))
  await hydrateConfig()
}

afterEach(async () => {
  await setConfiguredZone('UTC')
  vi.unstubAllGlobals()
})

describe('isTimeZone', () => {
  it('knows IANA zone names and rejects anything else', () => {
    expect(isTimeZone('UTC')).toBe(true)
    expect(isTimeZone(NY)).toBe(true)
    expect(isTimeZone('Not/AZone')).toBe(false)
  })
})

describe('displayTimeZone', () => {
  it('is UTC until a zone is configured', () => {
    expect(displayTimeZone()).toBe('UTC')
  })

  it('is the configured zone', async () => {
    await setConfiguredZone(NY)
    expect(displayTimeZone()).toBe(NY)
  })

  it('falls back to UTC for a zone the runtime does not know', async () => {
    await setConfiguredZone('Not/AZone')
    expect(displayTimeZone()).toBe('UTC')
  })
})

describe('dateTime and clock', () => {
  const at = '2026-12-13T21:37:36Z'

  it('renders in UTC', () => {
    expect(dateTime(at, 'UTC')).toBe('2026-12-13 21:37:36 UTC')
    expect(clock(at, 'UTC')).toBe('21:37:36')
  })

  it('renders the same moment in New York', () => {
    expect(dateTime(at, NY)).toBe('2026-12-13 16:37:36 EST')
    expect(clock(at, NY)).toBe('16:37:36')
  })

  it('takes a Date, an ISO string or epoch milliseconds', () => {
    const want = '2026-12-13 21:37:36 UTC'
    expect(dateTime(new Date(at), 'UTC')).toBe(want)
    expect(dateTime(Date.parse(at), 'UTC')).toBe(want)
  })

  it('writes midnight as 00, not 24', () => {
    expect(dateTime('2026-12-13T00:00:00Z', 'UTC')).toBe('2026-12-13 00:00:00 UTC')
  })

  it('renders a dash for text that is not a time', () => {
    expect(dateTime('not a time', 'UTC')).toBe('—')
    expect(clock('not a time', 'UTC')).toBe('—')
  })

  it('uses the configured zone when none is given', async () => {
    expect(dateTime(at)).toBe('2026-12-13 21:37:36 UTC')
    await setConfiguredZone(NY)
    expect(dateTime(at)).toBe('2026-12-13 16:37:36 EST')
    expect(clock(at)).toBe('16:37:36')
  })
})

describe('daylight saving time in New York', () => {
  // 2026: clocks go forward on 8 March at 07:00 UTC (02:00 EST becomes
  // 03:00 EDT) and back on 1 November at 06:00 UTC (02:00 EDT becomes
  // 01:00 EST).
  it('jumps from 01:59:59 EST to 03:00:00 EDT in spring', () => {
    expect(dateTime('2026-03-08T06:59:59Z', NY)).toBe('2026-03-08 01:59:59 EST')
    expect(dateTime('2026-03-08T07:00:00Z', NY)).toBe('2026-03-08 03:00:00 EDT')
  })

  it('repeats the 01:00 hour in autumn', () => {
    expect(dateTime('2026-11-01T05:59:59Z', NY)).toBe('2026-11-01 01:59:59 EDT')
    expect(dateTime('2026-11-01T06:00:00Z', NY)).toBe('2026-11-01 01:00:00 EST')
  })

  it('names the zone as it is at that moment', () => {
    expect(zoneLabel(new Date('2026-07-01T12:00:00Z'), NY)).toBe('EDT')
    expect(zoneLabel(new Date('2026-12-13T12:00:00Z'), NY)).toBe('EST')
    expect(zoneLabel(new Date('2026-07-01T12:00:00Z'), 'UTC')).toBe('UTC')
  })

  it('reads a wall time repeated by the change as its first occurrence', () => {
    expect(fromInputValue('2026-11-01T01:30:00', NY)?.toISOString()).toBe('2026-11-01T05:30:00.000Z')
  })
})

describe('toInputValue and fromInputValue', () => {
  it('writes the wall time of the zone', () => {
    const at = new Date('2026-12-13T21:37:36Z')
    expect(toInputValue(at, 'UTC')).toBe('2026-12-13T21:37:36')
    expect(toInputValue(at, NY)).toBe('2026-12-13T16:37:36')
  })

  it('reads a wall time back to the moment', () => {
    expect(fromInputValue('2026-12-13T16:37:36', NY)?.toISOString()).toBe('2026-12-13T21:37:36.000Z')
    expect(fromInputValue('2026-07-01T08:00:00', NY)?.toISOString()).toBe('2026-07-01T12:00:00.000Z')
    expect(fromInputValue('2026-12-13T21:37:36', 'UTC')?.toISOString()).toBe('2026-12-13T21:37:36.000Z')
  })

  it('takes a value without seconds', () => {
    expect(fromInputValue('2026-12-13T16:37', NY)?.toISOString()).toBe('2026-12-13T21:37:00.000Z')
  })

  it('returns null for text that is not a date', () => {
    expect(fromInputValue('', NY)).toBeNull()
    expect(fromInputValue('yesterday', NY)).toBeNull()
  })
})
