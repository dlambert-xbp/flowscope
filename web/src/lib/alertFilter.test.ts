import { describe, expect, it } from 'vitest'
import { bySeverity, readAlertView, severityCounts, withAlertView } from './alertFilter'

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
