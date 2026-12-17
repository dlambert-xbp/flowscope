import { describe, expect, it } from 'vitest'
import {
  ANOMALY_RANGE_HOURS,
  anomalyMagnitude,
  anomalyPair,
  anomalySeconds,
  durationText,
  effectiveClass,
  investigateRange,
  investigateWindow,
  ratioText,
  readAnomalyDevice,
  readAnomalyRange,
  withAnomalyDevice,
  withAnomalyRange,
} from './anomalies'

describe('readAnomalyRange', () => {
  it('defaults to 24 hours', () => {
    expect(readAnomalyRange('')).toBe('24h')
    expect(readAnomalyRange('?tab=flows&fs=anomalies')).toBe('24h')
  })

  it('reads a window', () => {
    expect(readAnomalyRange('?tab=flows&fs=anomalies&anomalies=1h')).toBe('1h')
    expect(readAnomalyRange('?anomalies=7d')).toBe('7d')
  })

  it('takes what it does not know for the default', () => {
    expect(readAnomalyRange('?anomalies=30d')).toBe('24h')
    expect(readAnomalyRange('?anomalies=')).toBe('24h')
    expect(readAnomalyRange('?anomalies=toString')).toBe('24h')
  })
})

describe('withAnomalyRange', () => {
  it('writes the window and keeps the other parameters', () => {
    expect(withAnomalyRange('?tab=flows&fs=anomalies', '7d')).toBe('?tab=flows&fs=anomalies&anomalies=7d')
    expect(withAnomalyRange('?tab=flows&anomalies=7d&fs=anomalies', '1h')).toBe('?tab=flows&anomalies=1h&fs=anomalies')
  })

  it('leaves the default out', () => {
    expect(withAnomalyRange('?tab=flows&fs=anomalies&anomalies=7d', '24h')).toBe('?tab=flows&fs=anomalies')
    expect(withAnomalyRange('?anomalies=1h', '24h')).toBe('')
  })

  it('round-trips every window', () => {
    for (const r of ['1h', '24h', '7d'] as const) {
      expect(readAnomalyRange(withAnomalyRange('?tab=flows', r))).toBe(r)
    }
  })
})

describe('ANOMALY_RANGE_HOURS', () => {
  it('asks the api for the hours each window names', () => {
    expect(ANOMALY_RANGE_HOURS).toEqual({ '1h': 1, '24h': 24, '7d': 168 })
  })
})

describe('anomalyPair', () => {
  it('reads the pair a flow-pair rule labels', () => {
    expect(anomalyPair({ src_addr: '192.0.2.10', dst_addr: '198.51.100.20' })).toEqual({
      src: '192.0.2.10',
      dst: '198.51.100.20',
    })
  })

  it('is null unless both ends are named', () => {
    expect(anomalyPair({ src_addr: '192.0.2.10' })).toBeNull()
    expect(anomalyPair({ src_addr: '192.0.2.10', dst_addr: ' ' })).toBeNull()
    expect(anomalyPair({ exporter: '203.0.113.1' })).toBeNull()
    expect(anomalyPair({})).toBeNull()
    expect(anomalyPair(null)).toBeNull()
    expect(anomalyPair(undefined)).toBeNull()
  })
})

describe('anomalyMagnitude', () => {
  it('reads what the baseline rule labels', () => {
    expect(anomalyMagnitude({ ratio: '5.00', bytes_now: '5000000000', baseline_bytes: '1000000000' })).toEqual({
      ratio: 5,
      bytesNow: 5_000_000_000,
      baselineBytes: 1_000_000_000,
    })
  })

  it('works the ratio out when only the byte counts are there', () => {
    expect(anomalyMagnitude({ bytes_now: '300', baseline_bytes: '100' })).toEqual({
      ratio: 3,
      bytesNow: 300,
      baselineBytes: 100,
    })
  })

  it('leaves the ratio out when there is no baseline to divide by', () => {
    expect(anomalyMagnitude({ ratio: '0.00', bytes_now: '300', baseline_bytes: '0' })).toEqual({
      ratio: null,
      bytesNow: 300,
      baselineBytes: 0,
    })
  })

  it('drops a label that is not a number', () => {
    expect(anomalyMagnitude({ ratio: 'lots', bytes_now: '-4', baseline_bytes: '' })).toBeNull()
    expect(anomalyMagnitude({ ratio: '2.5', bytes_now: 'n/a' })).toEqual({
      ratio: 2.5,
      bytesNow: null,
      baselineBytes: null,
    })
  })

  it('is null for a rule that labels none of it', () => {
    expect(anomalyMagnitude({ src_addr: '192.0.2.10', dst_addr: '198.51.100.20', bytes: '9' })).toBeNull()
    expect(anomalyMagnitude(null)).toBeNull()
  })
})

describe('ratioText', () => {
  it('writes one decimal, like the rule title', () => {
    expect(ratioText(5)).toBe('5.0×')
    expect(ratioText(3.14159)).toBe('3.1×')
  })
})

describe('anomalySeconds', () => {
  const opened = '2026-12-15T10:00:00Z'
  const now = Date.parse('2026-12-15T12:30:00Z')

  it('runs to now while the anomaly is ongoing', () => {
    expect(anomalySeconds({ opened_at: opened, ended_at: null, active: true, labels: {} }, now)).toBe(9000)
  })

  it('runs to its end once it has ended', () => {
    expect(
      anomalySeconds({ opened_at: opened, ended_at: '2026-12-15T10:45:00Z', active: false, labels: {} }, now),
    ).toBe(2700)
  })

  it('is never negative', () => {
    const before = Date.parse('2026-12-15T09:59:00Z')
    expect(anomalySeconds({ opened_at: opened, ended_at: null, active: true, labels: {} }, before)).toBe(0)
  })

  it('is zero when a time cannot be read', () => {
    expect(anomalySeconds({ opened_at: 'soon', ended_at: null, active: true, labels: {} }, now)).toBe(0)
  })
})

describe('durationText', () => {
  it('writes the two largest units', () => {
    expect(durationText(0)).toBe('under a minute')
    expect(durationText(59)).toBe('under a minute')
    expect(durationText(60)).toBe('1 min')
    expect(durationText(45 * 60)).toBe('45 min')
    expect(durationText(3600)).toBe('1 h')
    expect(durationText(3 * 3600 + 12 * 60 + 30)).toBe('3 h 12 min')
    expect(durationText(24 * 3600)).toBe('1 d')
    expect(durationText(2 * 86400 + 4 * 3600 + 59 * 60)).toBe('2 d 4 h')
  })
})

describe('investigateWindow', () => {
  const opened = '2026-12-15T10:00:00Z'
  const now = Date.parse('2026-12-15T12:30:00Z')

  it('starts an hour before the anomaly opened and ends when it did', () => {
    const w = investigateWindow({ opened_at: opened, ended_at: '2026-12-15T10:45:00Z', active: false, labels: {} }, now)
    expect(w?.from.toISOString()).toBe('2026-12-15T09:00:00.000Z')
    expect(w?.to.toISOString()).toBe('2026-12-15T10:45:00.000Z')
  })

  it('ends now while the anomaly is ongoing', () => {
    const w = investigateWindow({ opened_at: opened, ended_at: null, active: true, labels: {} }, now)
    expect(w?.from.toISOString()).toBe('2026-12-15T09:00:00.000Z')
    expect(w?.to.toISOString()).toBe('2026-12-15T12:30:00.000Z')
  })

  it('never ends before it opened', () => {
    const before = Date.parse('2026-12-15T09:59:00Z')
    const w = investigateWindow({ opened_at: opened, ended_at: null, active: true, labels: {} }, before)
    expect(w?.to.toISOString()).toBe('2026-12-15T10:00:00.000Z')
  })

  it('is null when the open time cannot be read', () => {
    expect(investigateWindow({ opened_at: '', ended_at: null, active: true, labels: {} }, now)).toBeNull()
  })
})

describe('investigateRange', () => {
  const now = Date.parse('2026-12-15T12:30:00Z')

  it('pins the window of an anomaly that has ended', () => {
    const r = investigateRange(
      { opened_at: '2026-12-15T10:00:00Z', ended_at: '2026-12-15T10:45:00Z', active: false, labels: {} },
      now,
    )
    expect(r).toEqual({
      kind: 'absolute',
      from: new Date('2026-12-15T09:00:00Z'),
      to: new Date('2026-12-15T10:45:00Z'),
    })
  })

  it('keeps an ongoing anomaly on the narrowest live preset that covers it', () => {
    // Opened 2.5 h ago, so its flows start 3.5 h ago.
    expect(investigateRange({ opened_at: '2026-12-15T10:00:00Z', ended_at: null, active: true, labels: {} }, now)).toEqual({
      kind: 'preset',
      window: '6h',
    })
    // Opened this instant: the hour before it is exactly the 1 h preset.
    expect(investigateRange({ opened_at: '2026-12-15T12:30:00Z', ended_at: null, active: true, labels: {} }, now)).toEqual({
      kind: 'preset',
      window: '1h',
    })
    expect(investigateRange({ opened_at: '2026-12-14T20:00:00Z', ended_at: null, active: true, labels: {} }, now)).toEqual({
      kind: 'preset',
      window: '24h',
    })
  })

  it('pins the window of an ongoing anomaly older than any preset', () => {
    const r = investigateRange({ opened_at: '2026-12-13T10:00:00Z', ended_at: null, active: true, labels: {} }, now)
    expect(r).toEqual({
      kind: 'absolute',
      from: new Date('2026-12-13T09:00:00Z'),
      to: new Date(now),
    })
  })

  it('is null when the open time cannot be read', () => {
    expect(investigateRange({ opened_at: '', ended_at: null, active: true, labels: {} }, now)).toBeNull()
  })
})

describe('effectiveClass', () => {
  it('is the choice when one was made', () => {
    expect(effectiveClass('alert', 'anomaly')).toBe('alert')
    expect(effectiveClass('anomaly', 'alert')).toBe('anomaly')
  })

  it('is the template class when none was made', () => {
    expect(effectiveClass('', 'anomaly')).toBe('anomaly')
    expect(effectiveClass(undefined, 'alert')).toBe('alert')
  })

  it('is alert when the api names no template class', () => {
    expect(effectiveClass('', undefined)).toBe('alert')
    expect(effectiveClass('page', undefined)).toBe('alert')
  })
})

describe('the device filter', () => {
  it('is empty when the address names none', () => {
    expect(readAnomalyDevice('')).toBe('')
    expect(readAnomalyDevice('?tab=flows&fs=anomalies&anomalies=7d')).toBe('')
    expect(readAnomalyDevice('?anomalies_device=')).toBe('')
  })

  it('reads a device', () => {
    expect(readAnomalyDevice('?tab=flows&fs=anomalies&anomalies_device=192.0.2.10')).toBe('192.0.2.10')
    expect(readAnomalyDevice('?anomalies_device=2001%3Adb8%3A%3A10')).toBe('2001:db8::10')
    expect(readAnomalyDevice('?anomalies_device=%20192.0.2.10%20')).toBe('192.0.2.10')
  })

  it('is not the flow filter of the same device', () => {
    expect(readAnomalyDevice('?exporter=192.0.2.10&device=192.0.2.10')).toBe('')
  })

  it('writes a device and keeps everything else', () => {
    const q = new URLSearchParams(withAnomalyDevice('?tab=flows&fs=anomalies&anomalies=7d', '192.0.2.10'))
    expect(q.get('anomalies_device')).toBe('192.0.2.10')
    expect(q.get('anomalies')).toBe('7d')
    expect(q.get('fs')).toBe('anomalies')
  })

  it('removes the device', () => {
    expect(withAnomalyDevice('?tab=flows&anomalies_device=192.0.2.10', '')).toBe('?tab=flows')
    expect(withAnomalyDevice('?anomalies_device=192.0.2.10', '  ')).toBe('')
  })

  it('round-trips through the window helper', () => {
    const s = withAnomalyRange(withAnomalyDevice('?tab=flows', '192.0.2.10'), '1h')
    expect(readAnomalyDevice(s)).toBe('192.0.2.10')
    expect(readAnomalyRange(s)).toBe('1h')
  })
})
