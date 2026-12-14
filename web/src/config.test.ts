// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

const NY = { default_theme: 'system', default_time_range: '5m', new_devices: 'auto', timezone: 'America/New_York' }

function ok(body: unknown): Response {
  return { ok: true, json: async () => body } as Response
}

// A fresh copy of the module per test: its cache is module state.
async function fresh() {
  vi.resetModules()
  return import('./config')
}

describe('hydrateConfig', () => {
  beforeEach(() => {
    localStorage.clear()
    vi.useFakeTimers()
  })
  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  it('uses what the api answers and remembers it', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => ok(NY)))
    const cfg = await fresh()
    await cfg.hydrateConfig()
    expect(cfg.getConfig().timezone).toBe('America/New_York')
    expect(JSON.parse(localStorage.getItem('flowscope.config') ?? '{}').timezone).toBe('America/New_York')
  })

  it('starts from the last config this browser received when the request fails', async () => {
    localStorage.setItem('flowscope.config', JSON.stringify(NY))
    vi.stubGlobal('fetch', vi.fn(async () => { throw new Error('timeout') }))
    const cfg = await fresh()
    await cfg.hydrateConfig()
    expect(cfg.getConfig().timezone).toBe('America/New_York')
  })

  it('falls back to the defaults on a first visit, and ignores a stored value it cannot read', async () => {
    localStorage.setItem('flowscope.config', '[not json')
    vi.stubGlobal('fetch', vi.fn(async () => { throw new Error('timeout') }))
    const cfg = await fresh()
    await cfg.hydrateConfig()
    expect(cfg.getConfig().timezone).toBe('UTC')
  })

  it('keeps retrying after a failed start and tells listeners when the answer changes the config', async () => {
    let calls = 0
    vi.stubGlobal('fetch', vi.fn(async () => {
      calls++
      if (calls < 3) throw new Error('down')
      return ok(NY)
    }))
    const cfg = await fresh()
    const heard: string[] = []
    cfg.onConfigChange((c) => heard.push(c.timezone))
    await cfg.hydrateConfig()
    expect(cfg.getConfig().timezone).toBe('UTC')
    // First retry fails too; the second succeeds.
    await vi.advanceTimersByTimeAsync(cfg.RETRY_DELAYS_MS[0])
    expect(calls).toBe(2)
    expect(heard).toEqual([])
    await vi.advanceTimersByTimeAsync(cfg.RETRY_DELAYS_MS[1])
    expect(calls).toBe(3)
    expect(cfg.getConfig().timezone).toBe('America/New_York')
    expect(heard).toEqual(['America/New_York'])
    // Nothing more is asked once it has answered.
    await vi.advanceTimersByTimeAsync(120_000)
    expect(calls).toBe(3)
  })

  it('says nothing when the late answer matches what the page was drawn with', async () => {
    localStorage.setItem('flowscope.config', JSON.stringify(NY))
    let calls = 0
    vi.stubGlobal('fetch', vi.fn(async () => {
      calls++
      if (calls < 2) throw new Error('down')
      return ok(NY)
    }))
    const cfg = await fresh()
    const heard: string[] = []
    cfg.onConfigChange((c) => heard.push(c.timezone))
    await cfg.hydrateConfig()
    await vi.advanceTimersByTimeAsync(cfg.RETRY_DELAYS_MS[0])
    expect(calls).toBe(2)
    expect(heard).toEqual([])
  })
})
