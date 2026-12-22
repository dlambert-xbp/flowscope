// Event markers on a time-series chart: the alerts that opened in the
// charted window and the anomalies seen in it, drawn as thin vertical
// lines with a glyph at the top (TimeseriesChart draws them; this file
// decides what is drawn). Everything here is a pure function: which
// markers fall in the window, which of them share a glyph because they
// are a few pixels apart, what a shared glyph says, and whether the
// markers are switched on in the address.

export type MarkerKind = 'alert' | 'anomaly'
export type MarkerSeverity = 'critical' | 'warning' | 'info'

// ChartMarker is one event on a chart's time axis. t is unix seconds,
// like the chart's xs. severity colours an alert; an anomaly is drawn
// in a neutral colour whatever its rule's severity, because it is not
// an alert. href, when set, is where the marker's glyph links to (a
// path and query string inside the app).
export type ChartMarker = {
  t: number
  kind: MarkerKind
  severity?: MarkerSeverity
  label: string
  href?: string
}

/* ----------------------------- the window ----------------------------- */

// markersInWindow keeps the markers whose time is in [from, to] (unix
// seconds, both ends included), oldest first. A marker whose time is
// not a number is dropped, as is everything when the window is not one.
export function markersInWindow(markers: readonly ChartMarker[], from: number, to: number): ChartMarker[] {
  if (!Number.isFinite(from) || !Number.isFinite(to) || to < from) return []
  return markers
    .filter((m) => Number.isFinite(m.t) && m.t >= from && m.t <= to)
    .sort((a, b) => a.t - b.t)
}

/* ----------------------------- severity ----------------------------- */

const SEVERITY_RANK: Record<MarkerSeverity, number> = { info: 1, warning: 2, critical: 3 }

// worstSeverity is the most severe of the given severities; undefined
// when none is given.
export function worstSeverity(severities: readonly (MarkerSeverity | undefined)[]): MarkerSeverity | undefined {
  let worst: MarkerSeverity | undefined
  for (const s of severities) {
    if (s === undefined || SEVERITY_RANK[s] === undefined) continue
    if (worst === undefined || SEVERITY_RANK[s] > SEVERITY_RANK[worst]) worst = s
  }
  return worst
}

/* ----------------------------- clusters ----------------------------- */

// MarkerCluster is one glyph: the markers drawn at one place. x is the
// pixel position of its line, in whatever unit toPx answered in. kind
// is 'alert' when any member is an alert (an alert must not be hidden
// behind an anomaly's glyph). severity is the worst member's: of the
// alerts when there are any, so an anomaly never raises an alert
// cluster's colour, and of every member otherwise.
export type MarkerCluster = {
  x: number
  kind: MarkerKind
  severity: MarkerSeverity | undefined
  markers: ChartMarker[]
}

// How close two markers may be, in pixels, before they share a glyph.
// A glyph is about ten pixels wide.
export const CLUSTER_GAP_PX = 12

// clusterMarkers groups markers that fall within gapPx of the first
// marker of their group, left to right, so a group is never wider than
// gapPx however many markers pile up. toPx maps a marker's time to a
// pixel; a marker it cannot place (not a finite number) is dropped. The
// answer is in pixel order and each cluster's members are oldest first.
export function clusterMarkers(
  markers: readonly ChartMarker[],
  toPx: (t: number) => number,
  gapPx: number = CLUSTER_GAP_PX,
): MarkerCluster[] {
  const placed = markers
    .map((m) => ({ m, px: toPx(m.t) }))
    .filter((p) => Number.isFinite(p.px))
    .sort((a, b) => a.px - b.px || a.m.t - b.m.t)
  const gap = Number.isFinite(gapPx) && gapPx > 0 ? gapPx : 0
  const groups: { first: number; last: number; members: ChartMarker[] }[] = []
  for (const p of placed) {
    const g = groups[groups.length - 1]
    if (g && p.px - g.first <= gap) {
      g.last = p.px
      g.members.push(p.m)
    } else {
      groups.push({ first: p.px, last: p.px, members: [p.m] })
    }
  }
  return groups.map((g) => {
    const alerts = g.members.filter((m) => m.kind === 'alert')
    return {
      // The middle of the group, so the glyph sits over what it stands for.
      x: (g.first + g.last) / 2,
      kind: alerts.length > 0 ? 'alert' : 'anomaly',
      severity: worstSeverity((alerts.length > 0 ? alerts : g.members).map((m) => m.severity)),
      markers: g.members,
    }
  })
}

// How many of a cluster's markers its tooltip names before "+N more".
export const CLUSTER_TOOLTIP_ROWS = 3

// clusterSummary is what a cluster's tooltip lists: its first few
// markers and how many it leaves out.
export function clusterSummary(
  cluster: Pick<MarkerCluster, 'markers'>,
  rows: number = CLUSTER_TOOLTIP_ROWS,
): { shown: ChartMarker[]; more: number } {
  const n = Math.max(0, Math.floor(rows))
  const shown = cluster.markers.slice(0, n)
  return { shown, more: cluster.markers.length - shown.length }
}

// clustersKey is a string that changes when what is drawn changes:
// where each glyph is (to the half pixel) and what it holds. The chart
// compares it between draws so it only re-renders its hover targets
// when they moved.
export function clustersKey(clusters: readonly MarkerCluster[]): string {
  return clusters
    .map(
      (c) =>
        `${Math.round(c.x * 2) / 2}:${c.kind}:${c.severity ?? ''}:${c.markers
          .map((m) => `${m.t}/${m.kind}/${m.severity ?? ''}/${m.label}/${m.href ?? ''}`)
          .join(',')}`,
    )
    .join('|')
}

/* ----------------------------- from the api ----------------------------- */

// The part of an alert or an anomaly a marker is made from (api.Alert
// and api.Anomaly have it all).
export type EventLike = {
  severity: string
  state?: string
  title: string
  scope?: string
  scope_display?: string
  opened_at: string
  exporter?: string
}

function severityOf(s: string): MarkerSeverity | undefined {
  return s === 'critical' || s === 'warning' || s === 'info' ? s : undefined
}

function seconds(iso: string): number {
  const ms = Date.parse(iso)
  return Number.isFinite(ms) ? Math.floor(ms / 1000) : NaN
}

function eventLabel(e: EventLike): string {
  const where = (e.scope_display || e.scope || '').trim()
  const title = e.title.trim()
  if (!title) return where || 'untitled'
  return where && !title.includes(where) ? `${title} · ${where}` : title
}

// deviceAlerts keeps the alerts about one device that opened in
// [from, to] (unix seconds). The chart asks /api/alerts for the device
// and the window, but the api lists the alerts active in it, some of
// which opened before it, so both are applied here too. An alert that
// names no device belongs to none.
export function deviceAlerts<T extends EventLike>(alerts: readonly T[], exporter: string, from: number, to: number): T[] {
  return alerts.filter((a) => {
    if (!exporter || a.exporter !== exporter) return false
    const t = seconds(a.opened_at)
    return Number.isFinite(t) && t >= from && t <= to
  })
}

// alertMarkers turns alerts into markers at the time each opened.
// hrefOf, when given, says where each one links to.
export function alertMarkers<T extends EventLike>(alerts: readonly T[], hrefOf?: (a: T) => string | undefined): ChartMarker[] {
  const out: ChartMarker[] = []
  for (const a of alerts) {
    const t = seconds(a.opened_at)
    if (!Number.isFinite(t)) continue
    out.push({ t, kind: 'alert', severity: severityOf(a.severity) ?? 'info', label: eventLabel(a), href: hrefOf?.(a) })
  }
  return out
}

// anomalyMarkers turns anomalies into markers at the time each opened.
// They carry no severity: an anomaly is drawn in the neutral colour.
export function anomalyMarkers<T extends EventLike>(anomalies: readonly T[], hrefOf?: (a: T) => string | undefined): ChartMarker[] {
  const out: ChartMarker[] = []
  for (const a of anomalies) {
    const t = seconds(a.opened_at)
    if (!Number.isFinite(t)) continue
    out.push({ t, kind: 'anomaly', label: eventLabel(a), href: hrefOf?.(a) })
  }
  return out
}

// alertsListState is the state the Alerts tab should open on to show
// these alerts: open when any is, else acknowledged when any is, else
// closed. Open when there are none.
export function alertsListState(alerts: readonly { state?: string }[]): 'open' | 'acknowledged' | 'closed' {
  if (alerts.length === 0 || alerts.some((a) => a.state === 'opened')) return 'open'
  return alerts.some((a) => a.state === 'acknowledged') ? 'acknowledged' : 'closed'
}

/* ----------------------------- the count ----------------------------- */

function plural(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`
}

export const alertCountText = (n: number): string => plural(n, 'alert', 'alerts')
export const anomalyCountText = (n: number): string => plural(n, 'anomaly', 'anomalies')

// eventCountText is the line under a chart: "3 alerts · 12 anomalies
// in this window". A count that could not be read (null) is left out;
// with neither there is nothing to say and the answer is ''.
export function eventCountText(alerts: number | null, anomalies: number | null): string {
  const parts: string[] = []
  if (alerts !== null) parts.push(alertCountText(alerts))
  if (anomalies !== null) parts.push(anomalyCountText(anomalies))
  return parts.length ? `${parts.join(' · ')} in this window` : ''
}

/* ----------------------------- the address ----------------------------- */

// ?events=0 switches the markers off on every chart of the Devices
// tab. They are on by default, and the default is left out.
export const EVENTS_PARAM = 'events'

// readEventsOn reads the switch from a query string: off only when it
// says 0.
export function readEventsOn(search: string): boolean {
  return new URLSearchParams(search).get(EVENTS_PARAM) !== '0'
}

// withEventsOn is the query string with the switch written into it and
// every other parameter kept ("" when nothing is left).
export function withEventsOn(search: string, on: boolean): string {
  const q = new URLSearchParams(search)
  if (on) q.delete(EVENTS_PARAM)
  else q.set(EVENTS_PARAM, '0')
  const s = q.toString()
  return s ? `?${s}` : ''
}
