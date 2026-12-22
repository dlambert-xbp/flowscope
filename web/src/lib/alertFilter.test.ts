import { describe, expect, it } from 'vitest'
import {
  bySeverity,
  readAlertId,
  readAlertsDevice,
  readAlertView,
  severityCounts,
  withAlertId,
  withAlertsDevice,
  withAlertsTarget,
  withAlertView,
} from './alertFilter'

describe('readAlertView', () => {
  it('defaults to open, all severities', () => {
    expect(readAlertView('')).toEqual({ state: 'open', sev: 'all' })
    expect(readAlertView('?tab=alerts')).toEqual({ state: 'open', sev: 'all' })
  })

  it('reads a state and a severity', () => {
    expect(readAlertView('?tab=alerts&alerts=closed&sev=critical')).toEqual({ state: 'closed', sev: 'critical' })
    expect(readAlertView('?alerts=acknowledged')).toEqual({ state: 'acknowledged', sev: 'all' })
    expect(readAlertView('?sev=info')).toEqual({ state: 'open', sev: 'info' })
  })

  it('takes what it does not know for the default', () => {
    expect(readAlertView('?alerts=opened&sev=fatal')).toEqual({ state: 'open', sev: 'all' })
    expect(readAlertView('?alerts=&sev=')).toEqual({ state: 'open', sev: 'all' })
    expect(readAlertView('?sev=toString')).toEqual({ state: 'open', sev: 'all' })
  })
})

describe('withAlertView', () => {
  it('writes the view and keeps the other parameters', () => {
    expect(withAlertView('?tab=alerts', { state: 'closed', sev: 'critical' })).toBe(
      '?tab=alerts&alerts=closed&sev=critical',
    )
  })

  it('leaves the defaults out', () => {
    expect(withAlertView('?tab=alerts&alerts=closed&sev=critical', { state: 'open', sev: 'all' })).toBe('?tab=alerts')
    expect(withAlertView('?alerts=closed', { state: 'open', sev: 'all' })).toBe('')
    expect(withAlertView('?tab=alerts', { state: 'open', sev: 'warning' })).toBe('?tab=alerts&sev=warning')
  })

  it('writes the two in the same order whichever was set first', () => {
    expect(withAlertView('?tab=alerts&sev=critical', { state: 'closed', sev: 'critical' })).toBe(
      '?tab=alerts&alerts=closed&sev=critical',
    )
  })

  it('round-trips', () => {
    for (const state of ['open', 'acknowledged', 'closed'] as const) {
      for (const sev of ['all', 'critical', 'warning', 'info'] as const) {
        expect(readAlertView(withAlertView('?tab=alerts', { state, sev }))).toEqual({ state, sev })
      }
    }
  })
})

const ALERTS = [
  { id: 'a', severity: 'warning' },
  { id: 'b', severity: 'critical' },
  { id: 'c', severity: 'warning' },
  { id: 'd', severity: 'info' },
  { id: 'e', severity: 'notice' },
]

describe('severityCounts', () => {
  it('counts each severity, and everything under all', () => {
    expect(severityCounts(ALERTS)).toEqual({ all: 5, critical: 1, warning: 2, info: 1 })
    expect(severityCounts([])).toEqual({ all: 0, critical: 0, warning: 0, info: 0 })
  })
})

describe('bySeverity', () => {
  it('keeps one severity in the order given', () => {
    expect(bySeverity(ALERTS, 'warning').map((a) => a.id)).toEqual(['a', 'c'])
    expect(bySeverity(ALERTS, 'critical').map((a) => a.id)).toEqual(['b'])
  })

  it('all keeps everything, a severity it does not know included', () => {
    expect(bySeverity(ALERTS, 'all').map((a) => a.id)).toEqual(['a', 'b', 'c', 'd', 'e'])
  })
})

describe('the alert to open', () => {
  it('reads the id, or nothing', () => {
    expect(readAlertId('?tab=alerts&alert=0123456789abcdef')).toBe('0123456789abcdef')
    expect(readAlertId('?alert=%20abc%20')).toBe('abc')
    expect(readAlertId('?tab=alerts')).toBe('')
    expect(readAlertId('?alert=')).toBe('')
  })

  it('writes it and takes it out, keeping the rest', () => {
    expect(withAlertId('?tab=alerts&alerts=closed', '0123456789abcdef')).toBe('?tab=alerts&alerts=closed&alert=0123456789abcdef')
    expect(withAlertId('?tab=alerts&alert=0123456789abcdef&sev=info', '')).toBe('?tab=alerts&sev=info')
    expect(withAlertId('?alert=x', '')).toBe('')
    expect(withAlertId('?tab=alerts&alert=a', 'b')).toBe('?tab=alerts&alert=b')
  })
})

describe('the device filter', () => {
  it('reads the device, or nothing', () => {
    expect(readAlertsDevice('?tab=alerts&alerts_device=192.0.2.10')).toBe('192.0.2.10')
    expect(readAlertsDevice('?alerts_device=%202001%3Adb8%3A%3A1%20')).toBe('2001:db8::1')
    // Investigate's chip is not this filter.
    expect(readAlertsDevice('?tab=alerts&exporter=192.0.2.10')).toBe('')
  })

  it('writes it and takes it out, keeping the rest', () => {
    expect(withAlertsDevice('?tab=alerts', '192.0.2.10')).toBe('?tab=alerts&alerts_device=192.0.2.10')
    expect(withAlertsDevice('?tab=alerts&alerts_device=192.0.2.10&alerts=closed', '')).toBe('?tab=alerts&alerts=closed')
    expect(withAlertsDevice('?tab=alerts', '  ')).toBe('?tab=alerts')
  })
})

describe('withAlertsTarget', () => {
  it('writes the state, the device and the alert, the defaults left out', () => {
    const q = new URLSearchParams(
      withAlertsTarget('?tab=alerts&window=6h', { state: 'closed', device: '192.0.2.10', alert: '0123456789abcdef' }),
    )
    expect(q.get('tab')).toBe('alerts')
    expect(q.get('window')).toBe('6h')
    expect(q.get('alerts')).toBe('closed')
    expect(q.has('sev')).toBe(false)
    expect(q.get('alerts_device')).toBe('192.0.2.10')
    expect(q.get('alert')).toBe('0123456789abcdef')
  })

  it('replaces what the address said about the Alerts tab', () => {
    expect(withAlertsTarget('?tab=alerts&alerts=closed&sev=info&alert=x&alerts_device=192.0.2.9', {})).toBe('?tab=alerts')
    expect(withAlertsTarget('?tab=alerts&sev=info', { device: '192.0.2.10' })).toBe('?tab=alerts&alerts_device=192.0.2.10')
  })
})
