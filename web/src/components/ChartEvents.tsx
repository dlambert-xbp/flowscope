import { useQuery } from '@tanstack/react-query'
import { useSyncExternalStore } from 'react'
import { api } from '../api'
import type { Alert } from '../api'
import { withAlertView, type AlertState } from '../lib/alertFilter'
import { anomaliesSearch, rangeReaching } from '../lib/anomalyContext'
import {
  alertCountText,
  alertMarkers,
  alertsListState,
  anomalyCountText,
  anomalyMarkers,
  deviceAlerts,
  readEventsOn,
  withEventsOn,
  type ChartMarker,
} from '../lib/chartMarkers'
import { dropOtherTabsParams } from '../lib/tabParams'
import { rangeSeconds, useLiveInterval, type TimeRange } from '../timeRange'
import { followAppLink } from './TimeseriesChart'

// The events of a device on its charts: the alerts that opened in the
// charted window and the anomalies seen in it, as markers for
// TimeseriesChart, with the switch that turns them off and the count
// under the chart. What a marker is, and which share a glyph, is
// lib/chartMarkers.ts; this file is where they come from.

/* ----------------------------- the switch ----------------------------- */

// The switch lives in the address (?events=0 is off). Several charts
// can be open at once and they share it, so a change is announced to
// every one of them; back/forward is listened for like everywhere else.
const listeners = new Set<() => void>()

function subscribe(onChange: () => void): () => void {
  listeners.add(onChange)
  window.addEventListener('popstate', onChange)
  return () => {
    listeners.delete(onChange)
    window.removeEventListener('popstate', onChange)
  }
}

const readSwitch = () => readEventsOn(window.location.search)

// useEventsOn is whether charts show their event markers, and the way
// to change it. Render on state change: the address is written and
// every chart re-renders in the same pass, before anything is fetched.
export function useEventsOn(): [boolean, (on: boolean) => void] {
  const on = useSyncExternalStore(subscribe, readSwitch, () => true)
  const set = (next: boolean) => {
    const search = withEventsOn(window.location.search, next)
    if (search !== window.location.search) {
      window.history.replaceState(window.history.state, '', window.location.pathname + search + window.location.hash)
    }
    for (const l of listeners) l()
  }
  return [on, set]
}

// EventsToggle is the "Events" switch on a chart's header.
export function EventsToggle({ on, onChange }: { on: boolean; onChange: (on: boolean) => void }) {
  return (
    <button
      type="button"
      data-testid="chart-events-toggle"
      aria-pressed={on}
      title={on ? 'Hide alerts and anomalies on the charts' : 'Show alerts and anomalies on the charts'}
      onClick={() => onChange(!on)}
      className={`px-1.5 py-0.5 border font-mono text-[10px] tracking-[0.06em] ${
        on ? 'border-accent text-accent' : 'border-line text-dim hover:text-text'
      }`}
    >
      EVENTS · {on ? 'ON' : 'OFF'}
    </button>
  )
}

/* ----------------------------- the lookups ----------------------------- */

// The most anomalies asked for: the api's page limit. A window with
// more is counted in full (the api's total) and marked with the newest.
const ANOMALY_PAGE = 500

// alertsSearch is the query string of the Alerts tab on one state,
// built from the current one: other tabs' parameters are dropped, the
// page time range is kept.
function alertsSearch(search: string, state: AlertState): string {
  const sp = new URLSearchParams(search)
  dropOtherTabsParams(sp, 'alerts')
  sp.set('tab', 'alerts')
  return withAlertView(`?${sp.toString()}`, { state, sev: 'all' })
}

const ALERT_STATE: Record<Alert['state'], AlertState> = {
  opened: 'open',
  acknowledged: 'acknowledged',
  closed: 'closed',
}

export type ChartEvents = {
  // Markers for TimeseriesChart: whatever could be read.
  markers: ChartMarker[]
  // How many of each are in the window; null when that lookup has no
  // answer (still loading, or failed).
  alerts: number | null
  anomalies: number | null
  loading: boolean
  // Which lookup failed, in words, or '' when none did.
  unavailable: '' | 'events unavailable' | 'alerts unavailable' | 'anomalies unavailable'
  // Where the counts link to.
  alertsHref: string
  anomaliesHref: string
}

// useChartEvents reads the events of one device over the page's time
// range. Nothing is asked while it is switched off.
//
// Alerts: /api/alerts takes neither a device nor a window, so the two
// lists it has (unresolved, and closed in the last 24 hours) are read
// whole and narrowed here to this device and the window by the time
// each opened. They are the lists the Alerts tab and Overview already
// poll, under the same keys. An alert closed more than 24 hours ago is
// in neither list, so a window further back than that shows only the
// alerts that are still unresolved.
//
// Anomalies: /api/anomalies is asked for this device and the window. It
// never lists alerts and /api/alerts never lists anomalies, so nothing
// is counted twice. The api counts an anomaly that was active in the
// window even if it opened before it; such an anomaly is in the count
// but has no marker, because its marker would be left of the chart.
export function useChartEvents(exporter: string, range: TimeRange, rangeKey: unknown, enabled: boolean): ChartEvents {
  const live = useLiveInterval(30_000)
  const unresolved = useQuery({
    queryKey: ['alerts', 'list', 'unresolved'],
    queryFn: () => api.alerts(),
    refetchInterval: 30_000,
    enabled,
  })
  const closed = useQuery({
    queryKey: ['alerts', 'list', 'closed'],
    queryFn: () => api.alerts('closed'),
    refetchInterval: 30_000,
    enabled,
  })
  const anomalies = useQuery({
    queryKey: ['alerts', 'anomalies', 'chart', exporter, rangeKey],
    // The window is read when the lookup runs, so a trailing range ends
    // now, like the chart's.
    queryFn: () => {
      const w = windowOf(range, Date.now())
      return api.anomalies({ from: new Date(w.fromMs), to: new Date(w.toMs), exporter, limit: ANOMALY_PAGE })
    },
    refetchInterval: live,
    enabled: enabled && exporter !== '',
    // Keep the previous window's markers while a new range loads, but
    // never another device's.
    placeholderData: (prev, prevQuery) => (prevQuery?.queryKey[3] === exporter ? prev : undefined),
  })

  const nowMs = Date.now()
  const w = windowOf(range, nowMs)
  const search = typeof window === 'undefined' ? '' : window.location.search
  const path = typeof window === 'undefined' ? '/' : window.location.pathname

  const alertsReady = unresolved.data !== undefined && closed.data !== undefined
  const alertsFailed = unresolved.isError || closed.isError
  const anomaliesReady = anomalies.data !== undefined
  const anomaliesFailed = anomalies.isError

  // One list, an alert once: the two answers are read at different
  // moments, and an alert closed in between is in both.
  const byId = new Map<string, Alert>()
  for (const a of [...(closed.data?.alerts ?? []), ...(unresolved.data?.alerts ?? [])]) byId.set(a.id, a)
  const inWindow = deviceAlerts([...byId.values()], exporter, Math.floor(w.fromMs / 1000), Math.ceil(w.toMs / 1000))

  const anomaliesHref = path + anomaliesSearch(search, { device: exporter, range: rangeReaching(w.fromMs, nowMs) })
  const markers: ChartMarker[] = enabled
    ? [
        ...alertMarkers(inWindow, (a) => path + alertsSearch(search, ALERT_STATE[a.state] ?? 'open')),
        ...anomalyMarkers(anomalies.data?.anomalies ?? [], () => anomaliesHref),
      ]
    : []

  return {
    markers,
    alerts: enabled && alertsReady ? inWindow.length : null,
    anomalies: enabled ? (anomalies.data?.total ?? null) : null,
    loading: enabled && ((!alertsReady && !alertsFailed) || (!anomaliesReady && !anomaliesFailed)),
    unavailable: !enabled
      ? ''
      : alertsFailed && anomaliesFailed
        ? 'events unavailable'
        : alertsFailed
          ? 'alerts unavailable'
          : anomaliesFailed
            ? 'anomalies unavailable'
            : '',
    alertsHref: path + alertsSearch(search, alertsListState(inWindow)),
    anomaliesHref,
  }
}

// windowOf is the charted window: the fixed range, or the trailing one
// ending at nowMs.
function windowOf(range: TimeRange, nowMs: number): { fromMs: number; toMs: number } {
  if (range.kind === 'absolute') return { fromMs: range.from.getTime(), toMs: range.to.getTime() }
  return { fromMs: nowMs - rangeSeconds(range) * 1000, toMs: nowMs }
}

/* ----------------------------- the count ----------------------------- */

// EventsCount is the line under a chart: "3 alerts · 12 anomalies in
// this window", each count a link to its list when there are any, and
// a note when a lookup failed. A failed lookup never takes the chart
// away: the chart is drawn from its own data whatever happens here.
export function EventsCount({ events }: { events: ChartEvents }) {
  const { alerts, anomalies, loading, unavailable } = events
  const counted = alerts !== null || anomalies !== null
  return (
    <span data-testid="chart-events" className="ml-auto flex items-baseline gap-2 font-mono text-[11px] text-dim tabular">
      {counted && (
        <span data-testid="chart-events-count" data-alerts={alerts ?? ''} data-anomalies={anomalies ?? ''}>
          {alerts !== null && (
            <CountLink testid="chart-events-alerts-link" n={alerts} text={alertCountText(alerts)} href={events.alertsHref} />
          )}
          {alerts !== null && anomalies !== null && ' · '}
          {anomalies !== null && (
            <CountLink
              testid="chart-events-anomalies-link"
              n={anomalies}
              text={anomalyCountText(anomalies)}
              href={events.anomaliesHref}
            />
          )}{' '}
          in this window
        </span>
      )}
      {!counted && loading && <span data-testid="chart-events-loading">events loading…</span>}
      {unavailable && (
        <span data-testid="chart-events-unavailable" role="status" className="text-warn">
          {unavailable}
        </span>
      )}
    </span>
  )
}

// A count links to its list only when there is something on it.
function CountLink({ testid, n, text, href }: { testid: string; n: number; text: string; href: string }) {
  if (n === 0) return <span>{text}</span>
  return (
    <a
      data-testid={testid}
      href={href}
      onClick={(e) => followAppLink(e, href)}
      className="text-accent hover:text-text hover:underline"
    >
      {text}
    </a>
  )
}
