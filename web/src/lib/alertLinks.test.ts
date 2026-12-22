import { describe, expect, it } from 'vitest'
import { alertsSearch } from './alertLinks'

describe('alertsSearch', () => {
  it('lands on the Alerts tab with the target, dropping other tabs and keeping the range', () => {
    const q = new URLSearchParams(
      alertsSearch('?tab=devices&device=192.0.2.10&dsub=interfaces&window=6h&events=0', {
        state: 'acknowledged',
        device: '192.0.2.10',
        alert: '0123456789abcdef',
      }),
    )
    expect(q.get('tab')).toBe('alerts')
    expect(q.get('alerts')).toBe('acknowledged')
    expect(q.get('alerts_device')).toBe('192.0.2.10')
    expect(q.get('alert')).toBe('0123456789abcdef')
    expect(q.get('window')).toBe('6h')
    expect(q.has('device')).toBe(false)
  })

  it('opens the list of a device on the defaults', () => {
    expect(alertsSearch('?tab=devices&device=192.0.2.10', { device: '192.0.2.10' })).toBe('?tab=alerts&alerts_device=192.0.2.10')
  })

  it('replaces an alert already open', () => {
    expect(alertsSearch('?tab=alerts&alert=aaaaaaaaaaaaaaaa', { alert: 'bbbbbbbbbbbbbbbb' })).toBe('?tab=alerts&alert=bbbbbbbbbbbbbbbb')
  })
})
