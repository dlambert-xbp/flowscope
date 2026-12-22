import { describe, expect, it } from 'vitest'
import {
  CLUSTER_GAP_PX,
  alertMarkers,
  alertsListState,
  anomalyMarkers,
  clusterMarkers,
  clusterSummary,
  clustersKey,
  deviceAlerts,
  eventCountText,
  markersInWindow,
  readEventsOn,
  withEventsOn,
  worstSeverity,
  type ChartMarker,
} from './chartMarkers'
import { DEVICES_TAB_PARAMS } from './fleet'

const alert = (t: number, severity: ChartMarker['severity'] = 'warning', label = `alert ${t}`): ChartMarker => ({
  t,
  kind: 'alert',
  severity,
  label,
})
const anomaly = (t: number, label = `anomaly ${t}`): ChartMarker => ({ t, kind: 'anomaly', label })

// One pixel per second from t = 1000.
const px = (t: number) => t - 1000

describe('markersInWindow', () => {
  it('keeps the markers in the window, both ends included, oldest first', () => {
    const got = markersInWindow([alert(300), anomaly(100), alert(200), alert(99), anomaly(301)], 100, 300)
    expect(got.map((m) => m.t)).toEqual([100, 200, 300])
  })

  it('drops a marker whose time is not a number', () => {
    expect(markersInWindow([alert(NaN), alert(Infinity), alert(150)], 100, 300).map((m) => m.t)).toEqual([150])
  })

  it('answers nothing for a window that is not one', () => {
    expect(markersInWindow([alert(150)], 300, 100)).toEqual([])
    expect(markersInWindow([alert(150)], NaN, 300)).toEqual([])
  })

  it('leaves the list it was given as it was', () => {
    const given = [alert(300), alert(100)]
    markersInWindow(given, 0, 1000)
    expect(given.map((m) => m.t)).toEqual([300, 100])
  })
})

describe('worstSeverity', () => {
  it('ranks critical over warning over info', () => {
    expect(worstSeverity(['info', 'critical', 'warning'])).toBe('critical')
    expect(worstSeverity(['info', 'warning'])).toBe('warning')
    expect(worstSeverity(['info'])).toBe('info')
  })

  it('skips the missing and answers undefined for none', () => {
    expect(worstSeverity([undefined, 'info', undefined])).toBe('info')
    expect(worstSeverity([undefined])).toBeUndefined()
    expect(worstSeverity([])).toBeUndefined()
  })
})

describe('clusterMarkers', () => {
  it('gives each marker its own glyph when they are far apart', () => {
    const got = clusterMarkers([alert(1000), anomaly(1100), alert(1200)], px, 12)
    expect(got.map((c) => c.x)).toEqual([0, 100, 200])
    expect(got.map((c) => c.markers.length)).toEqual([1, 1, 1])
    expect(got.map((c) => c.kind)).toEqual(['alert', 'anomaly', 'alert'])
  })

  it('puts markers within the gap under one glyph, at the middle of them', () => {
    const got = clusterMarkers([alert(1000), alert(1004), alert(1012), alert(1013)], px, 12)
    expect(got).toHaveLength(2)
    expect(got[0].markers.map((m) => m.t)).toEqual([1000, 1004, 1012])
    expect(got[0].x).toBe(6)
    expect(got[1].markers.map((m) => m.t)).toEqual([1013])
  })

  it('measures from the first marker of a group, so a long run does not become one glyph', () => {
    // Each is 10 px from the one before: chained by neighbour they
    // would all join; measured from the first, every second one starts
    // a new group.
    const run = [1000, 1010, 1020, 1030, 1040].map((t) => alert(t))
    const got = clusterMarkers(run, px, 12)
    expect(got.map((c) => c.markers.map((m) => m.t))).toEqual([[1000, 1010], [1020, 1030], [1040]])
    for (const c of got) {
      const xs = c.markers.map((m) => px(m.t))
      expect(Math.max(...xs) - Math.min(...xs)).toBeLessThanOrEqual(12)
    }
  })

  it('turns a wall of markers into a few glyphs with counts', () => {
    // 200 markers over 100 px.
    const many = Array.from({ length: 200 }, (_, i) => anomaly(1000 + i * 0.5))
    const got = clusterMarkers(many, px, 12)
    expect(got.length).toBeLessThanOrEqual(9)
    expect(got.reduce((n, c) => n + c.markers.length, 0)).toBe(200)
  })

  it('sorts by pixel whatever order it was given', () => {
    const got = clusterMarkers([alert(1200), alert(1000), alert(1003)], px, 12)
    expect(got.map((c) => c.markers.map((m) => m.t))).toEqual([[1000, 1003], [1200]])
  })

  it('takes the worst member as the severity of a cluster', () => {
    const [c] = clusterMarkers([alert(1000, 'info'), alert(1002, 'critical'), alert(1004, 'warning')], px, 12)
    expect(c.severity).toBe('critical')
    expect(c.kind).toBe('alert')
  })

  it('is an alert cluster when any member is an alert, coloured by its alerts only', () => {
    const loud: ChartMarker = { t: 1001, kind: 'anomaly', severity: 'critical', label: 'anomaly with a severity' }
    const [c] = clusterMarkers([anomaly(1000), loud, alert(1002, 'warning')], px, 12)
    expect(c.kind).toBe('alert')
    expect(c.severity).toBe('warning')
  })

  it('is an anomaly cluster when no member is an alert', () => {
    const [c] = clusterMarkers([anomaly(1000), anomaly(1003)], px, 12)
    expect(c.kind).toBe('anomaly')
    expect(c.severity).toBeUndefined()
  })

  it('drops a marker that cannot be placed', () => {
    const got = clusterMarkers([alert(1000), alert(2000)], (t) => (t === 2000 ? NaN : px(t)), 12)
    expect(got).toHaveLength(1)
    expect(got[0].markers[0].t).toBe(1000)
  })

  it('with no gap groups only markers at the same pixel', () => {
    const got = clusterMarkers([alert(1000), alert(1000), alert(1001)], px, 0)
    expect(got.map((c) => c.markers.length)).toEqual([2, 1])
  })

  it('uses the default gap when none is given', () => {
    const got = clusterMarkers([alert(1000), alert(1000 + CLUSTER_GAP_PX), alert(1000 + CLUSTER_GAP_PX + 1)], px)
    expect(got.map((c) => c.markers.length)).toEqual([2, 1])
  })

  it('answers nothing for nothing', () => {
    expect(clusterMarkers([], px)).toEqual([])
  })
})

describe('clusterSummary', () => {
  it('names the first few and counts the rest', () => {
    const [c] = clusterMarkers([1000, 1001, 1002, 1003, 1004].map((t) => alert(t)), px, 12)
    const s = clusterSummary(c)
    expect(s.shown.map((m) => m.t)).toEqual([1000, 1001, 1002])
    expect(s.more).toBe(2)
  })

  it('leaves nothing out of a small cluster', () => {
    const s = clusterSummary({ markers: [alert(1000), alert(1001)] })
    expect(s.shown).toHaveLength(2)
    expect(s.more).toBe(0)
  })
})

describe('clustersKey', () => {
  it('is the same for the same picture and changes when a glyph moves or its content does', () => {
    const a = clusterMarkers([alert(1000), anomaly(1100)], px, 12)
    expect(clustersKey(a)).toBe(clustersKey(clusterMarkers([alert(1000), anomaly(1100)], px, 12)))
    expect(clustersKey(a)).not.toBe(clustersKey(clusterMarkers([alert(1000), anomaly(1100)], (t) => px(t) + 5, 12)))
    expect(clustersKey(a)).not.toBe(clustersKey(clusterMarkers([alert(1000, 'critical'), anomaly(1100)], px, 12)))
    expect(clustersKey([])).toBe('')
  })
})

describe('deviceAlerts', () => {
  const at = (s: number) => new Date(s * 1000).toISOString()
  const a = (exporter: string | undefined, opened: number) => ({
    severity: 'warning',
    title: 't',
    opened_at: at(opened),
    exporter,
  })

  it('keeps the alerts about the device that opened in the window', () => {
    const got = deviceAlerts(
      [a('192.0.2.1', 150), a('192.0.2.2', 150), a('192.0.2.1', 99), a('192.0.2.1', 301), a('192.0.2.1', 300)],
      '192.0.2.1',
      100,
      300,
    )
    expect(got.map((x) => x.opened_at)).toEqual([at(150), at(300)])
  })

  it('matches an alert that names no device to no device', () => {
    expect(deviceAlerts([a('', 150), a(undefined, 150)], '', 100, 300)).toEqual([])
    expect(deviceAlerts([a('', 150), a(undefined, 150)], '192.0.2.1', 100, 300)).toEqual([])
  })

  it('drops an alert whose time cannot be read', () => {
    expect(deviceAlerts([{ ...a('192.0.2.1', 150), opened_at: 'never' }], '192.0.2.1', 100, 300)).toEqual([])
  })
})

describe('alertMarkers and anomalyMarkers', () => {
  const base = { opened_at: '2026-12-15T10:00:00Z', exporter: '192.0.2.1' }
  const T = Date.parse('2026-12-15T10:00:00Z') / 1000

  it('marks an alert at the time it opened, with its severity and where it is', () => {
    const got = alertMarkers([{ ...base, severity: 'critical', title: 'Interface down', scope_display: 'edge-1 · Ethernet1' }])
    expect(got).toEqual([
      { t: T, kind: 'alert', severity: 'critical', label: 'Interface down · edge-1 · Ethernet1', href: undefined },
    ])
  })

  it('falls back to the scope, and does not repeat one the title already has', () => {
    expect(alertMarkers([{ ...base, severity: 'info', title: 'High CPU', scope: '192.0.2.1' }])[0].label).toBe(
      'High CPU · 192.0.2.1',
    )
    expect(alertMarkers([{ ...base, severity: 'info', title: 'High CPU on 192.0.2.1', scope: '192.0.2.1' }])[0].label).toBe(
      'High CPU on 192.0.2.1',
    )
  })

  it('reads a severity it does not know as info', () => {
    expect(alertMarkers([{ ...base, severity: 'page-everyone', title: 't' }])[0].severity).toBe('info')
  })

  it('gives an anomaly no severity', () => {
    const got = anomalyMarkers([{ ...base, severity: 'critical', title: '5.0× the baseline' }])
    expect(got).toEqual([{ t: T, kind: 'anomaly', label: '5.0× the baseline', href: undefined }])
  })

  it('writes the link it is given and skips what has no time', () => {
    const got = alertMarkers(
      [
        { ...base, severity: 'warning', title: 'a' },
        { ...base, severity: 'warning', title: 'b', opened_at: '' },
      ],
      (a) => `/?tab=alerts#${a.title}`,
    )
    expect(got.map((m) => m.href)).toEqual(['/?tab=alerts#a'])
    expect(anomalyMarkers([{ ...base, severity: 'warning', title: 'b', opened_at: '' }])).toEqual([])
  })
})

describe('alertsListState', () => {
  it('opens the list where the alerts are', () => {
    expect(alertsListState([{ state: 'closed' }, { state: 'opened' }])).toBe('open')
    expect(alertsListState([{ state: 'closed' }, { state: 'acknowledged' }])).toBe('acknowledged')
    expect(alertsListState([{ state: 'closed' }])).toBe('closed')
    expect(alertsListState([])).toBe('open')
  })
})

describe('eventCountText', () => {
  it('counts both in words', () => {
    expect(eventCountText(3, 12)).toBe('3 alerts · 12 anomalies in this window')
    expect(eventCountText(1, 1)).toBe('1 alert · 1 anomaly in this window')
    expect(eventCountText(0, 0)).toBe('0 alerts · 0 anomalies in this window')
  })

  it('leaves out a count that could not be read', () => {
    expect(eventCountText(null, 2)).toBe('2 anomalies in this window')
    expect(eventCountText(4, null)).toBe('4 alerts in this window')
    expect(eventCountText(null, null)).toBe('')
  })
})

describe('the events switch in the address', () => {
  it('is on unless the address says 0', () => {
    expect(readEventsOn('')).toBe(true)
    expect(readEventsOn('?tab=devices&device=192.0.2.1')).toBe(true)
    expect(readEventsOn('?events=1')).toBe(true)
    expect(readEventsOn('?tab=devices&events=0')).toBe(false)
  })

  it('writes only the off state and keeps every other parameter', () => {
    expect(withEventsOn('?tab=devices&device=192.0.2.1', false)).toBe('?tab=devices&device=192.0.2.1&events=0')
    expect(withEventsOn('?tab=devices&events=0&device=192.0.2.1', true)).toBe('?tab=devices&device=192.0.2.1')
    expect(withEventsOn('?events=0', true)).toBe('')
    expect(readEventsOn(withEventsOn('?window=6h', false))).toBe(false)
  })

  it('belongs to the Devices tab, so another tab does not keep it', () => {
    expect(DEVICES_TAB_PARAMS).toContain('events')
  })
})
