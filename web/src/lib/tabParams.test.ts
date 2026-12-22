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

describe('the Alerts tab parameters', () => {
  it('lists the open alert and the device filter under Alerts', () => {
    expect(TAB_SCOPED_PARAMS.alerts).toContain('alert')
    expect(TAB_SCOPED_PARAMS.alerts).toContain('alerts_device')
  })

  it('drops them on every other tab and keeps them on Alerts', () => {
    const search = '?tab=alerts&alert=0123456789abcdef&alerts_device=192.0.2.10&exporter=192.0.2.10'
    for (const tab of ['overview', 'flows', 'devices', 'settings'] as const) {
      const sp = new URLSearchParams(search)
      dropOtherTabsParams(sp, tab)
      expect(sp.has('alert')).toBe(false)
      expect(sp.has('alerts_device')).toBe(false)
      // Investigate's device chip is not the Alerts tab's.
      expect(sp.get('exporter')).toBe('192.0.2.10')
    }
    const sp = new URLSearchParams(search)
    dropOtherTabsParams(sp, 'alerts')
    expect(sp.get('alert')).toBe('0123456789abcdef')
    expect(sp.get('alerts_device')).toBe('192.0.2.10')
  })
})
