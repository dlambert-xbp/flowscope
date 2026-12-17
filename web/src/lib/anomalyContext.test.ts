import { describe, expect, it } from 'vitest'
import {
  alertAnomalyWindow,
  anomaliesSearch,
  contextList,
  contextRatio,
  contextSubject,
  contextView,
  countText,
  investigateLookup,
  matchesInvestigate,
  rangeReaching,
} from './anomalyContext'

const HOUR = 3_600_000
const NOW = Date.parse('2026-12-17T12:00:00Z')

describe('anomaliesSearch', () => {
  it('lands on Flows → Anomalies for a device', () => {
    const q = new URLSearchParams(anomaliesSearch('', { device: '192.0.2.10' }))
    expect(q.get('tab')).toBe('flows')
    expect(q.get('fs')).toBe('anomalies')
    expect(q.get('anomalies_device')).toBe('192.0.2.10')
    // The default window is left out of the address.
    expect(q.has('anomalies')).toBe(false)
  })

  it('writes a window that is not the default', () => {
    const q = new URLSearchParams(anomaliesSearch('', { device: '192.0.2.10', range: '7d' }))
    expect(q.get('anomalies')).toBe('7d')
  })

  it('replaces what the address said about the list', () => {
    const q = new URLSearchParams(
      anomaliesSearch('?tab=flows&fs=anomalies&anomalies=7d&anomalies_device=192.0.2.99', { device: '192.0.2.10' }),
    )
    expect(q.get('anomalies_device')).toBe('192.0.2.10')
    expect(q.has('anomalies')).toBe(false)
  })

  it('shows every device when the target names none', () => {
    const q = new URLSearchParams(anomaliesSearch('?tab=flows&fs=investigate&anomalies_device=192.0.2.99', {}))
    expect(q.get('fs')).toBe('anomalies')
    expect(q.has('anomalies_device')).toBe(false)
  })

  it('drops the parameters of the tab it leaves and keeps the rest', () => {
    const fromDevice = new URLSearchParams(
      anomaliesSearch('?tab=devices&device=192.0.2.10&iface=7&window=6h', { device: '192.0.2.10' }),
    )
    expect(fromDevice.has('device')).toBe(false)
    expect(fromDevice.has('iface')).toBe(false)
    expect(fromDevice.get('window')).toBe('6h')
    expect(fromDevice.get('tab')).toBe('flows')

    const fromAlerts = new URLSearchParams(anomaliesSearch('?tab=alerts&alerts=closed&sev=critical', { device: '192.0.2.10' }))
    expect(fromAlerts.has('alerts')).toBe(false)
    expect(fromAlerts.has('sev')).toBe(false)

    // Flow filter chips belong to the Flows tab as a whole: they stay.
    const fromInvestigate = new URLSearchParams(
      anomaliesSearch('?tab=flows&fs=investigate&exporter=192.0.2.10&src_addr=198.51.100.7', { device: '192.0.2.10' }),
    )
    expect(fromInvestigate.get('exporter')).toBe('192.0.2.10')
    expect(fromInvestigate.get('src_addr')).toBe('198.51.100.7')
    expect(fromInvestigate.get('fs')).toBe('anomalies')
  })
})

describe('rangeReaching', () => {
  it('picks the narrowest window that reaches back far enough', () => {
    expect(rangeReaching(NOW - 20 * 60_000, NOW)).toBe('1h')
    expect(rangeReaching(NOW - HOUR, NOW)).toBe('1h')
    expect(rangeReaching(NOW - HOUR - 1, NOW)).toBe('24h')
    expect(rangeReaching(NOW - 24 * HOUR, NOW)).toBe('24h')
    expect(rangeReaching(NOW - 25 * HOUR, NOW)).toBe('7d')
  })

  it('falls back to the widest when none reaches', () => {
    expect(rangeReaching(NOW - 30 * 24 * HOUR, NOW)).toBe('7d')
  })

  it('takes a start in the future for the narrowest', () => {
    expect(rangeReaching(NOW + HOUR, NOW)).toBe('1h')
  })
})

describe('alertAnomalyWindow', () => {
  const opened = '2026-12-17T09:00:00Z'

  it('runs from an hour before an open alert opened to an hour past now', () => {
    const w = alertAnomalyWindow({ state: 'opened', opened_at: opened, last_active_at: '2026-12-17T11:59:00Z' }, NOW)
    expect(w?.from.toISOString()).toBe('2026-12-17T08:00:00.000Z')
    expect(w?.to.toISOString()).toBe('2026-12-17T13:00:00.000Z')
  })

  it('treats an acknowledged alert as still open', () => {
    const w = alertAnomalyWindow({ state: 'acknowledged', opened_at: opened, last_active_at: opened }, NOW)
    expect(w?.to.toISOString()).toBe('2026-12-17T13:00:00.000Z')
  })

  it('ends an hour after a closed alert ended', () => {
    const w = alertAnomalyWindow({ state: 'closed', opened_at: opened, last_active_at: '2026-12-17T09:40:00Z' }, NOW)
    expect(w?.from.toISOString()).toBe('2026-12-17T08:00:00.000Z')
    expect(w?.to.toISOString()).toBe('2026-12-17T10:40:00.000Z')
  })

  it('starts from the first open of the episode', () => {
    const w = alertAnomalyWindow(
      { state: 'opened', opened_at: opened, first_opened_at: '2026-12-17T06:30:00Z', last_active_at: opened },
      NOW,
    )
    expect(w?.from.toISOString()).toBe('2026-12-17T05:30:00.000Z')
  })

  it('never ends before it starts when the times disagree', () => {
    const w = alertAnomalyWindow({ state: 'closed', opened_at: opened, last_active_at: '2026-12-17T08:00:00Z' }, NOW)
    expect(w).not.toBeNull()
    expect(w!.to.getTime()).toBeGreaterThan(w!.from.getTime())
    expect(w?.to.toISOString()).toBe('2026-12-17T10:00:00.000Z')
  })

  it('falls back to now when a closed alert has no readable end', () => {
    const w = alertAnomalyWindow({ state: 'closed', opened_at: opened, last_active_at: '' }, NOW)
    expect(w?.to.toISOString()).toBe('2026-12-17T13:00:00.000Z')
  })

  it('is held to the longest window the api takes', () => {
    const w = alertAnomalyWindow({ state: 'opened', opened_at: '2026-01-01T00:00:00Z', last_active_at: opened }, NOW)
    expect(w).not.toBeNull()
    expect(w!.to.getTime() - w!.from.getTime()).toBe(2160 * HOUR)
    expect(w!.to.getTime()).toBe(NOW + HOUR)
  })

  it('is null when the alert has no readable open time', () => {
    expect(alertAnomalyWindow({ state: 'opened', opened_at: 'soon', last_active_at: opened }, NOW)).toBeNull()
  })
})

describe('contextList', () => {
  const page = ['a', 'b', 'c', 'd', 'e', 'f'].map((id) => ({ id }))

  it('shows the first five and counts the rest', () => {
    const l = contextList(page, 14)
    expect(l.rows.map((r) => r.id)).toEqual(['a', 'b', 'c', 'd', 'e'])
    expect(l.count).toBe(14)
    expect(l.more).toBe(9)
  })

  it('has nothing more when everything fits', () => {
    const l = contextList(page.slice(0, 3), 3)
    expect(l.rows).toHaveLength(3)
    expect(l.more).toBe(0)
    expect(l.count).toBe(3)
  })

  it('is empty for an empty answer', () => {
    expect(contextList([], 0)).toEqual({ rows: [], more: 0, count: 0 })
  })

  it('leaves the alert itself out of its own section', () => {
    const l = contextList(page, 6, 'c')
    expect(l.rows.map((r) => r.id)).toEqual(['a', 'b', 'd', 'e', 'f'])
    expect(l.count).toBe(5)
    expect(l.more).toBe(0)
  })

  it('is empty when the alert itself is the only one', () => {
    expect(contextList([{ id: 'c' }], 1, 'c')).toEqual({ rows: [], more: 0, count: 0 })
  })

  it('takes the alert off the count even when the page did not reach it', () => {
    const l = contextList(page, 20, 'z')
    expect(l.rows).toHaveLength(5)
    expect(l.count).toBe(19)
    expect(l.more).toBe(14)
  })

  it('never counts fewer than it shows', () => {
    // A total read a moment before the rows can be behind them.
    const l = contextList(page.slice(0, 4), 2)
    expect(l.count).toBe(4)
    expect(l.more).toBe(0)
  })
})

describe('contextSubject and contextRatio', () => {
  const pairAnomaly = {
    id: '1',
    scope: '198.51.100.7 → 203.0.113.9',
    scope_display: '198.51.100.7 → 203.0.113.9 · edge-01',
    labels: { src_addr: '198.51.100.7', dst_addr: '203.0.113.9', ratio: '44.30', exporter: '192.0.2.10' },
  }

  it('names the pair', () => {
    expect(contextSubject(pairAnomaly)).toBe('198.51.100.7 → 203.0.113.9')
    expect(contextRatio(pairAnomaly)).toBe('44.3×')
  })

  it('falls back to the scope for a rule with no pair or baseline', () => {
    const other = { id: '2', scope: '192.0.2.10 · Ethernet1', scope_display: '', labels: { exporter: '192.0.2.10' } }
    expect(contextSubject(other)).toBe('192.0.2.10 · Ethernet1')
    expect(contextRatio(other)).toBe('')
    expect(contextSubject({ ...other, scope_display: 'edge-01 · Ethernet1' })).toBe('edge-01 · Ethernet1')
    expect(contextRatio({ ...other, labels: null })).toBe('')
  })
})

describe('countText', () => {
  it('counts in words', () => {
    expect(countText(1)).toBe('1 anomaly')
    expect(countText(0)).toBe('0 anomalies')
    expect(countText(14)).toBe('14 anomalies')
  })
})

describe('contextView', () => {
  const none = { count: 0 }
  const some = { count: 3 }

  it('follows the lookup before its first answer', () => {
    expect(contextView(null, true, false)).toBe('loading')
    expect(contextView(null, false, true)).toBe('error')
    expect(contextView(null, false, false)).toBe('hidden')
  })

  it('says none only when the lookup said so', () => {
    expect(contextView(none, false, false)).toBe('empty')
  })

  it('does not go on saying none when a refresh fails after an empty answer', () => {
    // The query keeps its last data, the empty page, next to the error.
    expect(contextView(none, false, true)).toBe('error')
  })

  it('keeps rows that loaded before a failed refresh, marked', () => {
    expect(contextView(some, false, false)).toBe('rows')
    expect(contextView(some, false, true)).toBe('stale')
  })
})

describe('investigateLookup', () => {
  it('is null without a device or an address', () => {
    expect(investigateLookup([])).toBeNull()
    expect(investigateLookup([{ key: 'dst_port', value: '443' }, { key: 'proto', value: '6' }])).toBeNull()
  })

  it('reads the device chip, named as the chip names it', () => {
    const l = investigateLookup([{ key: 'exporter', value: '192.0.2.10', label: 'edge-01' }])
    expect(l).toEqual({ exporter: '192.0.2.10', subject: 'edge-01' })
  })

  it('asks the api for the source when both ends are named', () => {
    const l = investigateLookup([
      { key: 'src_addr', value: '198.51.100.7' },
      { key: 'dst_addr', value: '203.0.113.9' },
    ])
    expect(l).toEqual({
      src: '198.51.100.7',
      dst: '203.0.113.9',
      addr: '198.51.100.7',
      subject: 'src 198.51.100.7 · dst 203.0.113.9',
    })
  })

  it('asks for the destination when it is the only address', () => {
    const l = investigateLookup([
      { key: 'exporter', value: '192.0.2.10' },
      { key: 'dst_addr', value: '2001:db8::2' },
    ])
    expect(l).toEqual({
      exporter: '192.0.2.10',
      dst: '2001:db8::2',
      addr: '2001:db8::2',
      subject: '192.0.2.10 · dst 2001:db8::2',
    })
  })

  it('takes the device of a device-scoped Investigate, not a chip', () => {
    const l = investigateLookup([{ key: 'exporter', value: '192.0.2.99' }], { exporter: '192.0.2.10', label: 'edge-01' })
    expect(l).toEqual({ exporter: '192.0.2.10', subject: 'edge-01' })
    expect(investigateLookup([], { exporter: '192.0.2.10' })?.subject).toBe('192.0.2.10')
  })

  it('does not look up what is not one address', () => {
    expect(investigateLookup([{ key: 'src_addr', value: '198.51.100.0/24' }])).toBeNull()
    expect(investigateLookup([{ key: 'exporter', value: 'edge-01' }])).toBeNull()
    expect(investigateLookup([{ key: 'dst_addr', value: '  ' }])).toBeNull()
    // The address that is one is still looked up.
    expect(
      investigateLookup([
        { key: 'src_addr', value: '198.51.100.0/24' },
        { key: 'dst_addr', value: '203.0.113.9' },
      ]),
    ).toEqual({ dst: '203.0.113.9', addr: '203.0.113.9', subject: 'dst 203.0.113.9' })
  })
})

describe('matchesInvestigate', () => {
  const a = { id: '1', scope: 's', labels: { src_addr: '198.51.100.7', dst_addr: '203.0.113.9' } }

  it('matches everything when the lookup names no address', () => {
    expect(matchesInvestigate(a, { exporter: '192.0.2.10', subject: 'x' })).toBe(true)
    expect(matchesInvestigate({ id: '2', scope: 's', labels: null }, { exporter: '192.0.2.10', subject: 'x' })).toBe(true)
  })

  it('matches an address in the direction the filter gives it', () => {
    expect(matchesInvestigate(a, { src: '198.51.100.7', addr: '198.51.100.7', subject: 'x' })).toBe(true)
    expect(matchesInvestigate(a, { dst: '203.0.113.9', addr: '203.0.113.9', subject: 'x' })).toBe(true)
    // The api returns it for addr=203.0.113.9, but as a source it is
    // not what the flow table shows.
    expect(matchesInvestigate(a, { src: '203.0.113.9', addr: '203.0.113.9', subject: 'x' })).toBe(false)
    expect(matchesInvestigate(a, { dst: '198.51.100.7', addr: '198.51.100.7', subject: 'x' })).toBe(false)
  })

  it('needs both ends when both are named', () => {
    expect(matchesInvestigate(a, { src: '198.51.100.7', dst: '203.0.113.9', addr: '198.51.100.7', subject: 'x' })).toBe(true)
    expect(matchesInvestigate(a, { src: '198.51.100.7', dst: '203.0.113.10', addr: '198.51.100.7', subject: 'x' })).toBe(false)
  })

  it('does not match an anomaly with no pair to an address', () => {
    const noPair = { id: '3', scope: '192.0.2.10', labels: { exporter: '192.0.2.10' } }
    expect(matchesInvestigate(noPair, { src: '198.51.100.7', addr: '198.51.100.7', subject: 'x' })).toBe(false)
  })

  it('forgives case and an IPv4-mapped form', () => {
    const v6 = { id: '4', scope: 's', labels: { src_addr: '2001:DB8::1', dst_addr: '::ffff:203.0.113.9' } }
    expect(matchesInvestigate(v6, { src: '2001:db8::1', dst: '203.0.113.9', addr: '2001:db8::1', subject: 'x' })).toBe(true)
  })
})
