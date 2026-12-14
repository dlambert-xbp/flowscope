import { afterEach, describe, expect, it, vi } from 'vitest'
import { hydrateConfig } from './config'
import {
  DEFAULT_PRESET,
  DEFAULT_TIME_RANGE,
  PRESETS,
  freshnessRefMs,
  isLive,
  rangeLabel,
  rangeSeconds,
  rangeToParams,
  toApi,
  type TimeRange,
} from './timeRange'

// rangeLabel renders in the display zone, which comes from the
// effective config: answer hydrateConfig's request with the given zone.
async function setConfiguredZone(timezone: string): Promise<void> {
  vi.stubGlobal('fetch', async () => ({ ok: true, json: async () => ({ timezone }) }))
  await hydrateConfig()
}

afterEach(async () => {
  await setConfiguredZone('UTC')
  vi.unstubAllGlobals()
})

const absolute: TimeRange = {
  kind: 'absolute',
  from: new Date('2026-12-13T14:00:00Z'),
  to: new Date('2026-12-13T15:30:00Z'),
}

describe('presets', () => {
  it('offers five trailing windows and defaults to one hour', () => {
    expect([...PRESETS]).toEqual(['5m', '15m', '1h', '6h', '24h'])
    expect(DEFAULT_PRESET).toBe('1h')
    expect(DEFAULT_TIME_RANGE).toEqual({ kind: 'preset', window: '1h' })
  })
})

describe('rangeSeconds', () => {
  it('is the duration of a preset', () => {
    const seconds = PRESETS.map((window) => rangeSeconds({ kind: 'preset', window }))
    expect(seconds).toEqual([300, 900, 3600, 21600, 86400])
  })

  it('is the whole seconds between the ends of an absolute range', () => {
    expect(rangeSeconds(absolute)).toBe(5400)
    const from = new Date('2026-12-13T14:00:00.000Z')
    expect(rangeSeconds({ kind: 'absolute', from, to: new Date('2026-12-13T14:01:30.900Z') })).toBe(90)
  })

  it('is never less than one second', () => {
    const at = new Date('2026-12-13T14:00:00Z')
    expect(rangeSeconds({ kind: 'absolute', from: at, to: at })).toBe(1)
    expect(rangeSeconds({ kind: 'absolute', from: absolute.to, to: absolute.from })).toBe(1)
  })
})

describe('rangeLabel', () => {
  it('names each preset', () => {
    const labels = PRESETS.map((window) => rangeLabel({ kind: 'preset', window }))
    expect(labels).toEqual(['5 min', '15 min', '1 hour', '6 hours', '24 hours'])
  })

  it('writes an absolute range in the display zone, naming the zone once', async () => {
    expect(rangeLabel(absolute)).toBe('12-13 14:00 → 12-13 15:30 UTC')
    await setConfiguredZone('America/New_York')
    expect(rangeLabel(absolute)).toBe('12-13 09:00 → 12-13 10:30 EST')
  })
})

describe('rangeToParams and toApi', () => {
  it('sends a preset as window', () => {
    expect(rangeToParams({ kind: 'preset', window: '15m' }).toString()).toBe('window=15m')
    expect(toApi({ kind: 'preset', window: '15m' })).toBe('15m')
  })

  it('sends an absolute range as from and to in UTC, whatever the display zone', async () => {
    await setConfiguredZone('America/New_York')
    const sp = rangeToParams(absolute)
    expect(sp.get('from')).toBe('2026-12-13T14:00:00.000Z')
    expect(sp.get('to')).toBe('2026-12-13T15:30:00.000Z')
    expect(sp.has('window')).toBe(false)
    expect(toApi(absolute)).toEqual({ from: absolute.from, to: absolute.to })
  })
})

describe('freshnessRefMs', () => {
  it('is the end of an absolute range in the past', () => {
    expect(freshnessRefMs(absolute)).toBe(absolute.to.getTime())
  })

  it('is now for a preset, and for an absolute range that ends in the future', () => {
    const future: TimeRange = {
      kind: 'absolute',
      from: new Date(Date.now() - 60_000),
      to: new Date(Date.now() + 3_600_000),
    }
    for (const r of [DEFAULT_TIME_RANGE, future]) {
      const before = Date.now()
      const ref = freshnessRefMs(r)
      const after = Date.now()
      expect(ref >= before && ref <= after).toBe(true)
    }
  })
})

describe('isLive', () => {
  it('is true until a provider pins an absolute range', () => {
    expect(isLive()).toBe(true)
  })
})
