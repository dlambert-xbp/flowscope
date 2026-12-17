// Anomalies where troubleshooting happens: next to an alert, on a
// device's page and above Investigate. Each of those asks
// /api/anomalies for the anomalies around what is on screen and links
// to Flows → Anomalies for the rest. This file is what they ask for,
// what they show, and where the link goes.

import {
  ANOMALY_RANGES,
  ANOMALY_RANGE_HOURS,
  DEFAULT_ANOMALY_RANGE,
  anomalyMagnitude,
  anomalyPair,
  ratioText,
  withAnomalyDevice,
  withAnomalyRange,
  type AnomalyRange,
} from './anomalies'
import { dropOtherTabsParams } from './tabParams'

const HOUR_MS = 3_600_000

// The api refuses a window longer than the 90 days the ledger keeps.
const MAX_WINDOW_MS = 2160 * HOUR_MS

// How many rows a section shows before "+N more".
export const CONTEXT_ROWS = 5

/* ----------------------------- the link ----------------------------- */

// AnomaliesTarget is where a link into Flows → Anomalies lands: the
// device the list is narrowed to (none when left out) and its window
// (the default when left out).
export type AnomaliesTarget = { device?: string; range?: AnomalyRange }

// anomaliesSearch is the query string of Flows → Anomalies for a
// target, built from the current one: the tab and sub-view are set,
// the list's own parameters are replaced, the parameters of other tabs
// are dropped, and everything else (the page time range, the flow
// filter chips) is kept.
export function anomaliesSearch(search: string, target: AnomaliesTarget): string {
  const sp = new URLSearchParams(search)
  dropOtherTabsParams(sp, 'flows')
  sp.set('tab', 'flows')
  sp.set('fs', 'anomalies')
  const base = sp.toString()
  const withDevice = withAnomalyDevice(base ? `?${base}` : '', target.device ?? '')
  return withAnomalyRange(withDevice, target.range ?? DEFAULT_ANOMALY_RANGE)
}

// openAnomalies goes to Flows → Anomalies for a target. The address is
// written first and then announced the way back/forward is, because
// the app, the Flows tab and the list each read the address when they
// mount or on that event; they all re-render in the one pass.
export function openAnomalies(target: AnomaliesTarget): void {
  const href = window.location.pathname + anomaliesSearch(window.location.search, target) + window.location.hash
  window.history.replaceState(window.history.state, '', href)
  window.dispatchEvent(new PopStateEvent('popstate'))
}

// rangeReaching is the narrowest window of the Anomalies list that
// reaches back to fromMs, so a link from a section lands on a list
// that holds what the section showed. The widest when none does.
export function rangeReaching(fromMs: number, nowMs: number): AnomalyRange {
  const back = nowMs - fromMs
  for (const r of ANOMALY_RANGES) {
    if (ANOMALY_RANGE_HOURS[r] * HOUR_MS >= back) return r
  }
  return ANOMALY_RANGES[ANOMALY_RANGES.length - 1]
}

/* ----------------------------- around an alert ----------------------------- */

// The part of an alert the window is worked out from.
export type AlertSpan = {
  state: string
  opened_at: string
  first_opened_at?: string
  last_active_at: string
}

// alertAnomalyWindow is the time around an alert in which anomalies on
// its device are worth showing next to it: from an hour before it
// opened to an hour after it ended, or to an hour after nowMs while it
// is still open (nothing has opened in the future, so that reads "up
// to now" and keeps reading so as the list refreshes). The start is
// its first open since it was last closed. Held to the longest window
// the api takes, measured back from the end. null when its times
// cannot be read.
export function alertAnomalyWindow(alert: AlertSpan, nowMs: number): { from: Date; to: Date } | null {
  const opened = Date.parse(alert.first_opened_at || alert.opened_at)
  if (!Number.isFinite(opened)) return null
  const closed = alert.state === 'closed'
  const lastActive = Date.parse(alert.last_active_at)
  const end = closed && Number.isFinite(lastActive) ? lastActive : nowMs
  const to = Math.max(end, opened) + HOUR_MS
  const from = Math.max(opened - HOUR_MS, to - MAX_WINDOW_MS)
  return { from: new Date(from), to: new Date(to) }
}

/* ----------------------------- rows of a section ----------------------------- */

// The part of an anomaly a section's row reads.
export type ContextAnomaly = {
  id: string
  scope: string
  scope_display?: string
  labels: Record<string, string> | null
}

// ContextList is what a section shows: its first rows, how many more
// there are behind the link, and how many there are in all.
export type ContextList<T> = { rows: T[]; more: number; count: number }

// contextList cuts a page of anomalies down to a section. total is the
// api's count for the whole window. selfId is the alert the section
// sits under when that alert is itself an anomaly: it is in its own
// window by definition, so it is taken out of the rows and the count
// rather than listed under itself. It is taken off the count even when
// the page did not reach it.
export function contextList<T extends { id: string }>(
  page: readonly T[],
  total: number,
  selfId?: string,
  max: number = CONTEXT_ROWS,
): ContextList<T> {
  const others = selfId ? page.filter((a) => a.id !== selfId) : [...page]
  const count = Math.max(others.length, selfId ? total - 1 : total)
  const rows = others.slice(0, max)
  return { rows, more: count - rows.length, count }
}

// ContextView is what a section shows for the state of its lookup:
//
//   - 'error': nothing to show and the lookup failing.
//   - 'loading': the first answer is on its way.
//   - 'hidden': nothing asked yet.
//   - 'empty': the lookup answered that there are none.
//   - 'rows': the rows. 'stale' is 'rows' whose refresh failed.
export type ContextView = 'error' | 'loading' | 'hidden' | 'empty' | 'rows' | 'stale'

// contextView decides that. A failed lookup is never shown as "none":
// that would read as all clear when nothing was checked. It holds for
// a refresh that failed after an empty answer too, since the query
// keeps its last data and "none" may no longer be true. Rows that
// loaded before a failed refresh stay, marked as not refreshed: they
// did happen.
export function contextView(list: { count: number } | null, loading: boolean, failed: boolean): ContextView {
  if (!list) return failed ? 'error' : loading ? 'loading' : 'hidden'
  if (list.count === 0) return failed ? 'error' : 'empty'
  return failed ? 'stale' : 'rows'
}

// contextSubject is what an anomaly is about, as a section's row says
// it: the pair, or its scope when it is not about a pair.
export function contextSubject(a: ContextAnomaly): string {
  const pair = anomalyPair(a.labels)
  return pair ? `${pair.src} → ${pair.dst}` : a.scope_display || a.scope
}

// contextRatio is by how much, as a row says it: "5.0×", or '' when
// the anomaly's rule reports no baseline.
export function contextRatio(a: ContextAnomaly): string {
  const ratio = anomalyMagnitude(a.labels)?.ratio
  return ratio === null || ratio === undefined ? '' : ratioText(ratio)
}

// countText is "1 anomaly" / "14 anomalies".
export function countText(n: number): string {
  return n === 1 ? '1 anomaly' : `${n} anomalies`
}

/* ----------------------------- above Investigate ----------------------------- */

// The part of a filter chip the notice reads.
export type ChipLike = { key: string; value: string; label?: string }

// InvestigateLookup is what Investigate's notice asks about: the
// device and the addresses its filters name. addr is the one address
// the api is asked to match (the source when there is one, else the
// destination); src and dst are what a row must then agree with.
export type InvestigateLookup = {
  exporter?: string
  addr?: string
  src?: string
  dst?: string
  // What the notice says the anomalies are for: "edge-01", or
  // "src 198.51.100.7", or both.
  subject: string
}

// investigateLookup reads the lookup from Investigate's filters.
// locked is the device of a device-scoped Investigate, which has no
// exporter chip. null when the filters name neither a device nor an
// address: there is then nothing to look up. A value that is not one
// address (a prefix, a name) is not looked up either.
export function investigateLookup(
  filters: readonly ChipLike[],
  locked?: { exporter: string; label?: string },
): InvestigateLookup | null {
  const chip = (key: string) => filters.find((f) => f.key === key)
  const exporterChip = locked ? undefined : chip('exporter')
  const exporter = one(locked ? locked.exporter : exporterChip?.value)
  const src = one(chip('src_addr')?.value)
  const dst = one(chip('dst_addr')?.value)
  if (!exporter && !src && !dst) return null
  const parts: string[] = []
  if (exporter) parts.push((locked ? locked.label : exporterChip?.label) || exporter)
  if (src) parts.push(`src ${src}`)
  if (dst) parts.push(`dst ${dst}`)
  const out: InvestigateLookup = { subject: parts.join(' · ') }
  if (exporter) out.exporter = exporter
  if (src) out.src = src
  if (dst) out.dst = dst
  if (src || dst) out.addr = src ?? dst
  return out
}

// one is v when it reads as a single IP address, else undefined. It is
// a screen for what is worth asking the api about, not a validator:
// the api refuses what is not an address.
function one(v: string | undefined): string | undefined {
  const s = (v ?? '').trim()
  if (!s || s.includes('/')) return undefined
  const v4 = /^\d{1,3}(\.\d{1,3}){3}$/.test(s)
  const v6 = s.includes(':') && /^[0-9a-fA-F:.]+$/.test(s)
  return v4 || v6 ? s : undefined
}

// matchesInvestigate reports whether an anomaly agrees with the
// lookup's addresses in the direction the filters give them. The api
// matches an address as source or destination; Investigate's src chip
// means source, so an anomaly the other way round is about flows the
// table below does not show. An anomaly with no pair matches only a
// lookup that names no address.
export function matchesInvestigate(a: ContextAnomaly, lookup: InvestigateLookup): boolean {
  if (!lookup.src && !lookup.dst) return true
  const pair = anomalyPair(a.labels)
  if (!pair) return false
  if (lookup.src && !sameAddr(pair.src, lookup.src)) return false
  if (lookup.dst && !sameAddr(pair.dst, lookup.dst)) return false
  return true
}

// sameAddr compares two addresses as text, forgiving case and an
// IPv4-mapped prefix, which is as far as the forms the app writes
// differ.
function sameAddr(a: string, b: string): boolean {
  const norm = (s: string) => s.trim().toLowerCase().replace(/^::ffff:(?=\d+\.\d+\.\d+\.\d+$)/, '')
  return norm(a) === norm(b)
}
