// Flows → Anomalies: the window the list covers, which lives in the
// address, and what a row says about one anomaly. An anomaly is an
// alert whose rule has the class "anomaly": it is listed here instead
// of in the Alerts tab and notifies nobody.

// The windows the list offers. Flows are kept 7 days, so a longer
// window would list anomalies whose flows can no longer be looked at.
export type AnomalyRange = '1h' | '24h' | '7d'

export const ANOMALY_RANGES: readonly AnomalyRange[] = ['1h', '24h', '7d']
export const DEFAULT_ANOMALY_RANGE: AnomalyRange = '24h'

// What /api/anomalies is asked for.
export const ANOMALY_RANGE_HOURS: Record<AnomalyRange, number> = { '1h': 1, '24h': 24, '7d': 168 }

// As a phrase: "no anomalies in the last 24 hours".
export const ANOMALY_RANGE_PHRASE: Record<AnomalyRange, string> = {
  '1h': 'the last hour',
  '24h': 'the last 24 hours',
  '7d': 'the last 7 days',
}

// ?tab=flows&fs=anomalies&anomalies=7d. The default window is left out.
export const ANOMALY_RANGE_PARAM = 'anomalies'
// ?anomalies_device=192.0.2.10 narrows the list to the anomalies seen
// on one device. It is how the device page, an alert's detail and
// Investigate link here.
export const ANOMALY_DEVICE_PARAM = 'anomalies_device'
// The parameters that mean something only on the Flows tab's Anomalies
// view, so the app drops them when another tab is opened.
export const ANOMALIES_TAB_PARAMS: readonly string[] = [ANOMALY_RANGE_PARAM, ANOMALY_DEVICE_PARAM]

// readAnomalyRange reads the window from a query string. Anything it
// does not know is the default.
export function readAnomalyRange(search: string): AnomalyRange {
  const v = new URLSearchParams(search).get(ANOMALY_RANGE_PARAM)
  return (ANOMALY_RANGES as readonly string[]).includes(v ?? '') ? (v as AnomalyRange) : DEFAULT_ANOMALY_RANGE
}

// withAnomalyRange is the query string with the window written into it
// and every other parameter kept ("" when nothing is left).
export function withAnomalyRange(search: string, range: AnomalyRange): string {
  const q = new URLSearchParams(search)
  if (range === DEFAULT_ANOMALY_RANGE) q.delete(ANOMALY_RANGE_PARAM)
  else q.set(ANOMALY_RANGE_PARAM, range)
  const s = q.toString()
  return s ? `?${s}` : ''
}

// readAnomalyDevice reads the device filter from a query string: the
// device's address, or '' when the list is not narrowed.
export function readAnomalyDevice(search: string): string {
  return (new URLSearchParams(search).get(ANOMALY_DEVICE_PARAM) ?? '').trim()
}

// withAnomalyDevice is the query string with the device filter written
// into it ('' removes it) and every other parameter kept.
export function withAnomalyDevice(search: string, device: string): string {
  const q = new URLSearchParams(search)
  const d = device.trim()
  if (d) q.set(ANOMALY_DEVICE_PARAM, d)
  else q.delete(ANOMALY_DEVICE_PARAM)
  const s = q.toString()
  return s ? `?${s}` : ''
}

// The part of an anomaly these helpers read (api.Anomaly has it all).
export type AnomalyLike = {
  opened_at: string
  ended_at: string | null
  active: boolean
  labels: Record<string, string> | null
}

// AnomalyPair is the source and destination an anomaly is about.
export type AnomalyPair = { src: string; dst: string }

// anomalyPair reads the pair from the labels a flow-pair rule writes
// (src_addr, dst_addr). null when either is missing: there is then
// nothing to filter Investigate by.
export function anomalyPair(labels: Record<string, string> | null | undefined): AnomalyPair | null {
  const src = labels?.src_addr?.trim() ?? ''
  const dst = labels?.dst_addr?.trim() ?? ''
  return src && dst ? { src, dst } : null
}

// AnomalyMagnitude is by how much an anomaly is off: the ratio to the
// baseline and the two byte counts behind it. Each is null when its
// label is missing or is not a number.
export type AnomalyMagnitude = {
  ratio: number | null
  bytesNow: number | null
  baselineBytes: number | null
}

// anomalyMagnitude reads the labels the baseline rule writes (ratio,
// bytes_now, baseline_bytes). null when it carries none of them, as
// for a rule of another kind that an operator made an anomaly.
export function anomalyMagnitude(labels: Record<string, string> | null | undefined): AnomalyMagnitude | null {
  const m: AnomalyMagnitude = {
    ratio: positive(labels?.ratio),
    bytesNow: nonNegative(labels?.bytes_now),
    baselineBytes: nonNegative(labels?.baseline_bytes),
  }
  // A ratio the rule did not write can still be worked out.
  if (m.ratio === null && m.bytesNow !== null && m.baselineBytes !== null && m.baselineBytes > 0) {
    m.ratio = m.bytesNow / m.baselineBytes
  }
  return m.ratio === null && m.bytesNow === null && m.baselineBytes === null ? null : m
}

function nonNegative(v: string | undefined): number | null {
  if (v === undefined || v.trim() === '') return null
  const n = Number(v)
  return Number.isFinite(n) && n >= 0 ? n : null
}

function positive(v: string | undefined): number | null {
  const n = nonNegative(v)
  return n !== null && n > 0 ? n : null
}

// ratioText writes a ratio the way the rule's own title does: "5.0×".
export function ratioText(ratio: number): string {
  return `${ratio.toFixed(1)}×`
}

// anomalySeconds is how long an anomaly has lasted: to its end when it
// has ended, to nowMs while it is ongoing. Never negative, so a clock
// that runs a little behind the server's reads as zero.
export function anomalySeconds(a: AnomalyLike, nowMs: number): number {
  const from = Date.parse(a.opened_at)
  const to = !a.active && a.ended_at ? Date.parse(a.ended_at) : nowMs
  if (!Number.isFinite(from) || !Number.isFinite(to)) return 0
  return Math.max(0, Math.floor((to - from) / 1000))
}

// durationText writes a span in its two largest units: "under a
// minute", "45 min", "3 h 12 min", "2 d 4 h".
export function durationText(seconds: number): string {
  const minutes = Math.floor(seconds / 60)
  if (minutes < 1) return 'under a minute'
  if (minutes < 60) return `${minutes} min`
  const hours = Math.floor(minutes / 60)
  if (hours < 24) {
    const m = minutes % 60
    return m ? `${hours} h ${m} min` : `${hours} h`
  }
  const days = Math.floor(hours / 24)
  const h = hours % 24
  return h ? `${days} d ${h} h` : `${days} d`
}

// The baseline rule compares the hour before each evaluation with the
// same hour on earlier days, so the flows behind an anomaly start up
// to an hour before it opened.
const LEAD_MS = 60 * 60 * 1000

// investigateWindow is the time range that holds the flows behind an
// anomaly: from an hour before it opened to its end, or to nowMs while
// it is ongoing. null when its times cannot be read.
export function investigateWindow(a: AnomalyLike, nowMs: number): { from: Date; to: Date } | null {
  const opened = Date.parse(a.opened_at)
  if (!Number.isFinite(opened)) return null
  const ended = !a.active && a.ended_at ? Date.parse(a.ended_at) : nowMs
  const to = Number.isFinite(ended) && ended > opened ? ended : nowMs
  return { from: new Date(opened - LEAD_MS), to: new Date(Math.max(to, opened)) }
}

// The page presets wide enough to be worth choosing here, narrowest
// first, with their lengths.
const LIVE_PRESETS: readonly { window: '1h' | '6h' | '24h'; ms: number }[] = [
  { window: '1h', ms: 3_600_000 },
  { window: '6h', ms: 21_600_000 },
  { window: '24h', ms: 86_400_000 },
]

// investigateRange is the page time range Investigate should show for
// an anomaly. An ongoing one gets the narrowest trailing preset that
// reaches back to investigateWindow's start, so the flow table keeps
// refreshing while it lasts; one that has ended, or started longer ago
// than any preset reaches, gets the fixed window. null when its times
// cannot be read, and the page range is then left as it is.
export function investigateRange(
  a: AnomalyLike,
  nowMs: number,
): { kind: 'preset'; window: '1h' | '6h' | '24h' } | { kind: 'absolute'; from: Date; to: Date } | null {
  const w = investigateWindow(a, nowMs)
  if (!w) return null
  if (a.active) {
    const span = nowMs - w.from.getTime()
    const fit = LIVE_PRESETS.find((p) => p.ms >= span)
    if (fit) return { kind: 'preset', window: fit.window }
  }
  return { kind: 'absolute', from: w.from, to: w.to }
}

// Class of a rule instance, as Settings edits it. '' leaves it to the
// template.
export type AlertClass = 'alert' | 'anomaly'
export type AlertClassChoice = '' | AlertClass

export const ALERT_CLASS_LABEL: Record<AlertClass, string> = { alert: 'Alert', anomaly: 'Anomaly' }

// effectiveClass is the class in force for a choice: the choice, or
// the template's class when none was made. An unknown template class
// (an api older than classes) reads as alert, which is what it does.
export function effectiveClass(choice: string | undefined, templateDefault: string | undefined): AlertClass {
  if (choice === 'alert' || choice === 'anomaly') return choice
  return templateDefault === 'anomaly' ? 'anomaly' : 'alert'
}
