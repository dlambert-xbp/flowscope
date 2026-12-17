import { describe, expect, it } from 'vitest'
import { DEVICES_TAB_PARAMS } from './fleet'
import {
  DEVICE_LOG_PARAMS,
  DEVICE_LOG_Q_MAX,
  LONG_MESSAGE_CHARS,
  SEVERITIES,
  SEVERITY_CHOICES,
  cutQuery,
  deviceClockDiffers,
  displayText,
  isLongMessage,
  mergeLogs,
  readDeviceLogView,
  readDeviceSub,
  severityOf,
  withDeviceLogView,
  withDeviceSub,
} from './deviceLogs'

describe('readDeviceLogView', () => {
  it('defaults to every severity and no text', () => {
    expect(readDeviceLogView('')).toEqual({ severity: null, q: '' })
    expect(readDeviceLogView('?tab=devices&device=192.0.2.10&dsub=logs')).toEqual({ severity: null, q: '' })
  })

  it('reads a severity and a text', () => {
    expect(readDeviceLogView('?dlsev=3&dlq=LINEPROTO')).toEqual({ severity: 3, q: 'LINEPROTO' })
    expect(readDeviceLogView('?dlsev=0')).toEqual({ severity: 0, q: '' })
    expect(readDeviceLogView('?dlsev=7')).toEqual({ severity: 7, q: '' })
    expect(readDeviceLogView('?dlq=link%20down%20%25')).toEqual({ severity: null, q: 'link down %' })
  })

  it('takes a severity that is not a whole number from 0 to 7 for none', () => {
    for (const bad of ['8', '-1', '3.5', '03', ' 3', '3 ', 'error', '', '1e0', '٣', 'toString']) {
      expect(readDeviceLogView(`?dlsev=${encodeURIComponent(bad)}`).severity).toBeNull()
    }
  })

  it('cuts a text longer than the api accepts', () => {
    const long = 'x'.repeat(DEVICE_LOG_Q_MAX + 50)
    expect(readDeviceLogView(`?dlq=${long}`).q).toHaveLength(DEVICE_LOG_Q_MAX)
  })
})

describe('withDeviceLogView', () => {
  it('writes the filter and keeps the other parameters', () => {
    expect(withDeviceLogView('?tab=devices&device=192.0.2.10&dsub=logs', { severity: 3, q: 'bgp' })).toBe(
      '?tab=devices&device=192.0.2.10&dsub=logs&dlsev=3&dlq=bgp',
    )
  })

  it('leaves the defaults out', () => {
    expect(withDeviceLogView('?tab=devices&dlsev=3&dlq=bgp', { severity: null, q: '' })).toBe('?tab=devices')
    expect(withDeviceLogView('?dlsev=3', { severity: null, q: '' })).toBe('')
  })

  it('keeps severity 0, which is a filter and not "none"', () => {
    expect(withDeviceLogView('', { severity: 0, q: '' })).toBe('?dlsev=0')
  })

  it('does not write a severity outside 0 to 7', () => {
    expect(withDeviceLogView('', { severity: 8, q: '' })).toBe('')
    expect(withDeviceLogView('', { severity: -1, q: '' })).toBe('')
    expect(withDeviceLogView('', { severity: 2.5, q: '' })).toBe('')
  })

  it('writes the two in one order whichever was set first', () => {
    const a = withDeviceLogView(withDeviceLogView('?tab=devices', { severity: 4, q: '' }), { severity: 4, q: 'x' })
    const b = withDeviceLogView(withDeviceLogView('?tab=devices', { severity: null, q: 'x' }), { severity: 4, q: 'x' })
    expect(a).toBe('?tab=devices&dlsev=4&dlq=x')
    expect(b).toBe(a)
  })

  it('round-trips text with characters that mean something in an address', () => {
    for (const q of ['a&b=c', '100%', 'x_y', 'a+b', ' two  spaces ', '#5', 'Ünïcode ✓', '<img src=x>']) {
      const view = { severity: 5, q }
      expect(readDeviceLogView(withDeviceLogView('?tab=devices', view))).toEqual(view)
    }
  })

  it('cuts a text longer than the api accepts', () => {
    const s = withDeviceLogView('', { severity: null, q: 'y'.repeat(DEVICE_LOG_Q_MAX + 1) })
    expect(readDeviceLogView(s).q).toBe('y'.repeat(DEVICE_LOG_Q_MAX))
  })
})

describe('cutQuery', () => {
  it('leaves a short text as it is', () => {
    expect(cutQuery('')).toBe('')
    expect(cutQuery('abc')).toBe('abc')
    expect(cutQuery('z'.repeat(DEVICE_LOG_Q_MAX))).toHaveLength(DEVICE_LOG_Q_MAX)
  })

  it('counts bytes of UTF-8, as the api does, and does not cut a character in half', () => {
    const bytes = (s: string) => new TextEncoder().encode(s).length
    // Four bytes each: 50 fit.
    const faces = cutQuery('😀'.repeat(80))
    expect(Array.from(faces)).toHaveLength(DEVICE_LOG_Q_MAX / 4)
    expect(Array.from(faces).every((c) => c === '😀')).toBe(true)
    // Two bytes each: 100 fit.
    expect(Array.from(cutQuery('é'.repeat(150)))).toHaveLength(DEVICE_LOG_Q_MAX / 2)
    // 199 one-byte characters leave no room for a three-byte one.
    const mixed = cutQuery('a'.repeat(DEVICE_LOG_Q_MAX - 1) + '€€')
    expect(mixed).toBe('a'.repeat(DEVICE_LOG_Q_MAX - 1))
    expect(bytes(cutQuery('€'.repeat(100)))).toBeLessThanOrEqual(DEVICE_LOG_Q_MAX)
    // Under the limit in bytes, a text is left alone.
    expect(cutQuery('é'.repeat(100))).toBe('é'.repeat(100))
  })
})

describe('the Logs sub-tab in the address', () => {
  it('is read only as "logs"', () => {
    expect(readDeviceSub('?dsub=logs')).toBe('logs')
    expect(readDeviceSub('?tab=devices&device=192.0.2.10&dsub=logs&dlsev=3')).toBe('logs')
    expect(readDeviceSub('')).toBeNull()
    expect(readDeviceSub('?dsub=flows')).toBeNull()
    expect(readDeviceSub('?dsub=LOGS')).toBeNull()
    expect(readDeviceSub('?dsub=')).toBeNull()
  })

  it('is written beside what is there', () => {
    expect(withDeviceSub('?tab=devices&device=192.0.2.10', 'logs')).toBe('?tab=devices&device=192.0.2.10&dsub=logs')
    // Entering Logs again keeps its filter.
    expect(withDeviceSub('?dsub=logs&dlsev=3&dlq=x', 'logs')).toBe('?dsub=logs&dlsev=3&dlq=x')
  })

  it('takes all three parameters out when Logs is left', () => {
    expect(withDeviceSub('?tab=devices&device=192.0.2.10&dsub=logs&dlsev=3&dlq=bgp&window=1h', null)).toBe(
      '?tab=devices&device=192.0.2.10&window=1h',
    )
    expect(withDeviceSub('?dsub=logs&dlq=x', null)).toBe('')
    expect(withDeviceSub('?tab=devices', null)).toBe('?tab=devices')
  })

  it('belongs to the Devices tab, so it leaves the address with it', () => {
    expect(DEVICE_LOG_PARAMS).toEqual(['dsub', 'dlsev', 'dlq'])
    for (const p of DEVICE_LOG_PARAMS) expect(DEVICES_TAB_PARAMS).toContain(p)
  })
})

describe('severities', () => {
  it('names 0 to 7 in order', () => {
    expect(SEVERITIES.map((s) => s.n)).toEqual([0, 1, 2, 3, 4, 5, 6, 7])
    expect(SEVERITIES.map((s) => s.word)).toEqual([
      'emergency',
      'alert',
      'critical',
      'error',
      'warning',
      'notice',
      'info',
      'debug',
    ])
  })

  it('colours with theme token classes only', () => {
    for (const s of SEVERITIES) expect(s.tone).toMatch(/^text-(crit|warn|text|dim|faint)$/)
    expect(severityOf(3).tone).toBe('text-crit')
    expect(severityOf(4).tone).toBe('text-warn')
  })

  it('shows a number it does not know as the number', () => {
    expect(severityOf(9)).toEqual({ n: 9, word: '9', tone: 'text-dim' })
    expect(severityOf(-1).word).toBe('-1')
    expect(severityOf(2.5).word).toBe('2.5')
    expect(severityOf(Number.NaN).word).toBe('NaN')
  })

  it('offers "this or worse" for every severity but debug, which is everything', () => {
    expect(SEVERITY_CHOICES.map((c) => c.severity)).toEqual([0, 1, 2, 3, 4, 5, 6])
    expect(SEVERITY_CHOICES[0].label).toBe('emergency only')
    expect(SEVERITY_CHOICES[3].label).toBe('error or worse')
    expect(SEVERITY_CHOICES[6].label).toBe('info or worse')
  })
})

describe('displayText', () => {
  it('leaves ordinary text alone, markup included', () => {
    const s = '%LINEPROTO-5-UPDOWN: Line protocol on Interface Ethernet1, changed state to down'
    expect(displayText(s)).toBe(s)
    expect(displayText('<img src=x onerror=alert(1)>')).toBe('<img src=x onerror=alert(1)>')
    expect(displayText('two  spaces — ünïcode ✓')).toBe('two  spaces — ünïcode ✓')
    expect(displayText('')).toBe('')
  })

  it('turns control characters into spaces', () => {
    expect(displayText('a\u0000b\u0007c\u001b[31md\u007fe')).toBe('a b c [31md e')
    expect(displayText('line1\r\nline2\tend')).toBe('line1  line2 end')
    expect(displayText('c1\u0085\u009bx')).toBe('c1  x')
  })

  it('turns the characters that reorder text into spaces', () => {
    expect(displayText('abc\u202edef')).toBe('abc def')
    expect(displayText('\u2066x\u2069\u200e\u200f')).toBe(' x   ')
    expect(displayText('a\u2028b\u2029c')).toBe('a b c')
  })
})

describe('isLongMessage', () => {
  it('is past the limit, not at it', () => {
    expect(isLongMessage('m'.repeat(LONG_MESSAGE_CHARS))).toBe(false)
    expect(isLongMessage('m'.repeat(LONG_MESSAGE_CHARS + 1))).toBe(true)
    expect(isLongMessage('')).toBe(false)
  })
})

describe('mergeLogs', () => {
  const row = (id: string) => ({ id })

  it('appends a page in order', () => {
    expect(mergeLogs([row('5-3'), row('5-2')], [row('5-1'), row('4-9')]).map((r) => r.id)).toEqual([
      '5-3',
      '5-2',
      '5-1',
      '4-9',
    ])
  })

  it('leaves out a row already listed, and one repeated inside the page', () => {
    expect(
      mergeLogs([row('5-3'), row('5-2')], [row('5-2'), row('5-1'), row('5-1')]).map((r) => r.id),
    ).toEqual(['5-3', '5-2', '5-1'])
  })

  it('keeps rows of one millisecond that differ only in their sequence', () => {
    const ms = '1797502502123'
    const merged = mergeLogs([row(`${ms}-12`), row(`${ms}-11`)], [row(`${ms}-10`), row(`${ms}-9`)])
    expect(merged).toHaveLength(4)
  })

  it('does not change what it was given', () => {
    const have = [row('2-1')]
    const page = [row('1-1')]
    mergeLogs(have, page)
    expect(have).toHaveLength(1)
    expect(page).toHaveLength(1)
    expect(mergeLogs(have, [])).toEqual(have)
    expect(mergeLogs([], page)).toEqual(page)
  })
})

describe('deviceClockDiffers', () => {
  const at = '2026-12-17T10:15:02.980Z'

  it('is false with no device time, or one that cannot be read', () => {
    expect(deviceClockDiffers(at, null)).toBe(false)
    expect(deviceClockDiffers(at, undefined)).toBe(false)
    expect(deviceClockDiffers(at, '')).toBe(false)
    expect(deviceClockDiffers(at, 'yesterday')).toBe(false)
    expect(deviceClockDiffers('not a time', at)).toBe(false)
  })

  it('is false within two seconds either way', () => {
    expect(deviceClockDiffers(at, '2026-12-17T10:15:02Z')).toBe(false)
    expect(deviceClockDiffers(at, '2026-12-17T10:15:04.980Z')).toBe(false)
    expect(deviceClockDiffers(at, '2026-12-17T10:15:00.980Z')).toBe(false)
  })

  it('is true further away, behind or ahead', () => {
    expect(deviceClockDiffers(at, '2026-12-17T10:15:00.979Z')).toBe(true)
    expect(deviceClockDiffers(at, '2026-12-17T10:15:04.981Z')).toBe(true)
    expect(deviceClockDiffers(at, '2000-03-01T00:00:36Z')).toBe(true)
  })

  it('takes a zone-less stamp a whole zone offset away for local time, not a wrong clock', () => {
    // Eastern standard time, read as UTC: five hours behind.
    expect(deviceClockDiffers(at, '2026-12-17T05:15:02Z', 'rfc3164')).toBe(false)
    expect(deviceClockDiffers(at, '2026-12-17T05:15:04Z', 'rfc3164')).toBe(false)
    // Ahead of UTC, and zones on the half and quarter hour.
    expect(deviceClockDiffers(at, '2026-12-17T15:45:02Z', 'rfc3164')).toBe(false)
    expect(deviceClockDiffers(at, '2026-12-18T00:15:02Z', 'rfc3164')).toBe(false)
  })

  it('still shows a zone-less stamp that is off by something else', () => {
    expect(deviceClockDiffers(at, '2026-12-17T05:10:02Z', 'rfc3164')).toBe(true)
    expect(deviceClockDiffers(at, '2026-12-17T10:14:02Z', 'rfc3164')).toBe(true)
    // Further than any zone is from UTC.
    expect(deviceClockDiffers(at, '2026-12-16T10:15:02Z', 'rfc3164')).toBe(true)
    expect(deviceClockDiffers(at, '2026-03-01T00:00:36Z', 'rfc3164')).toBe(true)
  })

  it('never excuses a stamp that carries its zone', () => {
    expect(deviceClockDiffers(at, '2026-12-17T05:15:02Z', 'rfc5424')).toBe(true)
    expect(deviceClockDiffers(at, '2026-12-17T05:15:02Z')).toBe(true)
  })
})
