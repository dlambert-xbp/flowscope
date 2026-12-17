// The Logs sub-tab of a device: what is in the address, how a syslog
// severity is named and coloured, and the small pure steps of the list
// (merging pages, cleaning device-supplied text for display).
//
// The address holds ?dsub=logs (the device page is on its Logs
// sub-tab), ?dlsev=<0..7> (this severity or worse) and ?dlq=<text>
// (message or app contains it). The defaults are left out. The three
// belong to the Devices tab and leave the address with it.

export const DEVICE_SUB_PARAM = 'dsub'
export const DEVICE_LOG_SEV_PARAM = 'dlsev'
export const DEVICE_LOG_Q_PARAM = 'dlq'
export const DEVICE_LOG_PARAMS: readonly string[] = [
  DEVICE_SUB_PARAM,
  DEVICE_LOG_SEV_PARAM,
  DEVICE_LOG_Q_PARAM,
]

// The api refuses a text filter longer than this many bytes of UTF-8.
export const DEVICE_LOG_Q_MAX = 200

// DeviceLogView is the filter of the Logs sub-tab. severity null = all
// severities; a number means "this severity or worse" (syslog numbers
// run from 0, emergency, to 7, debug, so worse is lower). q '' = no
// text filter.
export type DeviceLogView = { severity: number | null; q: string }

export const DEFAULT_DEVICE_LOG_VIEW: DeviceLogView = { severity: null, q: '' }

// cutQuery keeps as much of the text as the api accepts: at most
// DEVICE_LOG_Q_MAX bytes of UTF-8, without cutting a character in half.
export function cutQuery(q: string): string {
  // One UTF-16 unit is never more than three bytes of UTF-8.
  if (q.length * 3 <= DEVICE_LOG_Q_MAX) return q
  const enc = new TextEncoder()
  let bytes = 0
  let out = ''
  for (const ch of q) {
    const n = enc.encode(ch).length
    if (bytes + n > DEVICE_LOG_Q_MAX) break
    bytes += n
    out += ch
  }
  return out
}

function parseSeverity(v: string | null): number | null {
  if (v === null || !/^[0-7]$/.test(v)) return null
  return Number(v)
}

// readDeviceLogView reads the filter from a query string. Anything it
// does not know is the default.
export function readDeviceLogView(search: string): DeviceLogView {
  const sp = new URLSearchParams(search)
  return {
    severity: parseSeverity(sp.get(DEVICE_LOG_SEV_PARAM)),
    q: cutQuery(sp.get(DEVICE_LOG_Q_PARAM) ?? ''),
  }
}

// withDeviceLogView is the query string with the filter written into
// it and every other parameter kept ("" when nothing is left).
export function withDeviceLogView(search: string, view: DeviceLogView): string {
  const sp = new URLSearchParams(search)
  // Taken out and put back, so the two are always in the same order.
  sp.delete(DEVICE_LOG_SEV_PARAM)
  sp.delete(DEVICE_LOG_Q_PARAM)
  if (view.severity !== null && Number.isInteger(view.severity) && view.severity >= 0 && view.severity <= 7) {
    sp.set(DEVICE_LOG_SEV_PARAM, String(view.severity))
  }
  const q = cutQuery(view.q)
  if (q !== '') sp.set(DEVICE_LOG_Q_PARAM, q)
  const s = sp.toString()
  return s ? `?${s}` : ''
}

// readDeviceSub says whether the address asks for the Logs sub-tab.
// The other sub-tabs are not in the address.
export function readDeviceSub(search: string): 'logs' | null {
  return new URLSearchParams(search).get(DEVICE_SUB_PARAM) === 'logs' ? 'logs' : null
}

// withDeviceSub writes the sub-tab. Leaving Logs (null) takes its
// filter out of the address too.
export function withDeviceSub(search: string, sub: 'logs' | null): string {
  const sp = new URLSearchParams(search)
  if (sub === 'logs') {
    sp.set(DEVICE_SUB_PARAM, 'logs')
  } else {
    for (const p of DEVICE_LOG_PARAMS) sp.delete(p)
  }
  const s = sp.toString()
  return s ? `?${s}` : ''
}

// Severity is one syslog severity: its number, its word, and the theme
// token class its word is drawn in. The word carries the meaning; the
// colour only helps the eye.
export type Severity = { n: number; word: string; tone: string }

export const SEVERITIES: readonly Severity[] = [
  { n: 0, word: 'emergency', tone: 'text-crit' },
  { n: 1, word: 'alert', tone: 'text-crit' },
  { n: 2, word: 'critical', tone: 'text-crit' },
  { n: 3, word: 'error', tone: 'text-crit' },
  { n: 4, word: 'warning', tone: 'text-warn' },
  { n: 5, word: 'notice', tone: 'text-text' },
  { n: 6, word: 'info', tone: 'text-dim' },
  { n: 7, word: 'debug', tone: 'text-faint' },
]

// severityOf names a severity number. One outside 0..7 is shown as the
// number itself.
export function severityOf(n: number): Severity {
  const known = Number.isInteger(n) ? SEVERITIES[n] : undefined
  return known ?? { n, word: String(n), tone: 'text-dim' }
}

// The severity filter's choices: "this severity or worse". Debug or
// worse is every message, which is the "all severities" choice.
export const SEVERITY_CHOICES: readonly { severity: number; label: string }[] = SEVERITIES.slice(0, 7).map(
  (s) => ({ severity: s.n, label: s.n === 0 ? `${s.word} only` : `${s.word} or worse` }),
)

// displayText is device-supplied text made safe to lay out: control
// characters (C0, DEL, C1), the line and paragraph separators, and the
// bidirectional controls that reorder what is on screen each become a
// space. Ingest already replaces the C0 range and DEL before storing;
// this is the same rule held again where the text is drawn.
const UNSAFE_CHARS = /[\u0000-\u001f\u007f-\u009f\u200e\u200f\u2028-\u202e\u2066-\u2069]/g

export function displayText(s: string): string {
  return s.replace(UNSAFE_CHARS, ' ')
}

// A message longer than this is shown cut to a few lines until the
// operator opens it.
export const LONG_MESSAGE_CHARS = 300

export function isLongMessage(message: string): boolean {
  return message.length > LONG_MESSAGE_CHARS
}

// mergeLogs appends a page to the rows already listed, leaving out any
// row whose id is already there. Order is kept: both are newest first
// and a page continues where the last one ended.
export function mergeLogs<T extends { id: string }>(have: readonly T[], page: readonly T[]): T[] {
  const seen = new Set(have.map((r) => r.id))
  const out = have.slice()
  for (const r of page) {
    if (seen.has(r.id)) continue
    seen.add(r.id)
    out.push(r)
  }
  return out
}

// How far the device's stamp may be from the receive time before it is
// worth showing.
const CLOCK_SLACK_MS = 2000
const QUARTER_HOUR_MS = 15 * 60 * 1000
// The widest offsets from UTC in use are -12:00 and +14:00.
const MAX_ZONE_OFFSET_MS = 14 * 60 * 60 * 1000

// deviceClockDiffers says whether the device's own timestamp is worth
// showing beside the receive time: it is present, readable, and more
// than two seconds away from it.
//
// An RFC 3164 stamp carries no zone and ingest reads it as UTC, so a
// device that stamps local time looks hours off although its clock is
// right. Every zone is a whole number of quarter hours from UTC: when
// such a stamp is that far from the receive time (within the same two
// seconds), it is the device's zone, not a wrong clock, and is not
// shown.
export function deviceClockDiffers(
  receivedAt: string,
  deviceTime: string | null | undefined,
  format?: string,
): boolean {
  if (!deviceTime) return false
  const r = new Date(receivedAt).getTime()
  const d = new Date(deviceTime).getTime()
  if (Number.isNaN(r) || Number.isNaN(d)) return false
  const diff = Math.abs(r - d)
  if (diff <= CLOCK_SLACK_MS) return false
  if (format === 'rfc3164' && diff <= MAX_ZONE_OFFSET_MS + CLOCK_SLACK_MS) {
    const off = diff % QUARTER_HOUR_MS
    if (Math.min(off, QUARTER_HOUR_MS - off) <= CLOCK_SLACK_MS) return false
  }
  return true
}
