import { describe, expect, it } from 'vitest'
import { TAB_SCOPED_PARAMS, dropOtherTabsParams } from './tabParams'

describe('dropOtherTabsParams', () => {
  const everything =
    '?tab=devices&device=192.0.2.10&discovered=1&alerts=closed&sev=critical&anomalies=7d&anomalies_device=192.0.2.10&s=general&item=x&window=6h&exporter=192.0.2.10'

  it('keeps the parameters of the tab being opened and of no tab', () => {
    const sp = new URLSearchParams(everything)
    dropOtherTabsParams(sp, 'flows')
    expect(sp.get('anomalies')).toBe('7d')
    expect(sp.get('anomalies_device')).toBe('192.0.2.10')
    // The page time range and the flow chips belong to no one tab.
    expect(sp.get('window')).toBe('6h')
    expect(sp.get('exporter')).toBe('192.0.2.10')
    for (const gone of ['device', 'discovered', 'alerts', 'sev', 's', 'item']) {
      expect(sp.has(gone)).toBe(false)
    }
  })

  it('drops the Anomalies list parameters on every other tab', () => {
    for (const tab of ['overview', 'devices', 'alerts', 'settings'] as const) {
      const sp = new URLSearchParams(everything)
      dropOtherTabsParams(sp, tab)
      expect(sp.has('anomalies')).toBe(false)
      expect(sp.has('anomalies_device')).toBe(false)
    }
  })

  it('keeps a tab its own', () => {
    const sp = new URLSearchParams(everything)
    dropOtherTabsParams(sp, 'devices')
    expect(sp.get('device')).toBe('192.0.2.10')
    expect(sp.get('discovered')).toBe('1')
    expect(sp.has('alerts')).toBe(false)
  })

  it('lists the device filter of the Anomalies list under Flows', () => {
    expect(TAB_SCOPED_PARAMS.flows).toContain('anomalies_device')
    expect(TAB_SCOPED_PARAMS.flows).toContain('anomalies')
  })
})
