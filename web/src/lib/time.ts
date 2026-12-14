// Every time the app shows is rendered in one zone: the one chosen in
// Settings > General (default UTC). Queries and URLs stay in UTC.

import { getConfig } from '../config'

const valid = new Map<string, boolean>()

// isTimeZone reports whether the browser knows the IANA zone name.
export function isTimeZone(tz: string): boolean {
  let ok = valid.get(tz)
  if (ok === undefined) {
    try {
      new Intl.DateTimeFormat('en-US', { timeZone: tz })
      ok = true
    } catch {
      ok = false
    }
    valid.set(tz, ok)
  }
  return ok
}

// displayTimeZone is the configured zone, or UTC when it is missing or
// not one this browser knows.
export function displayTimeZone(): string {
  const tz = getConfig().timezone
  return tz && isTimeZone(tz) ? tz : 'UTC'
}

type Parts = { y: string; mo: string; d: string; h: string; mi: string; s: string; zone: string }

const formatters = new Map<string, Intl.DateTimeFormat>()

function parts(at: Date, tz: string): Parts {
  let f = formatters.get(tz)
  if (!f) {
    f = new Intl.DateTimeFormat('en-US', {
      timeZone: tz,
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
      hourCycle: 'h23',
      timeZoneName: 'short',
    })
    formatters.set(tz, f)
  }
  const p: Record<string, string> = {}
  for (const { type, value } of f.formatToParts(at)) p[type] = value
  return { y: p.year, mo: p.month, d: p.day, h: p.hour, mi: p.minute, s: p.second, zone: p.timeZoneName ?? tz }
}

function toDate(at: Date | string | number): Date | null {
  const d = at instanceof Date ? at : new Date(at)
  return isNaN(d.getTime()) ? null : d
}

// dateTime renders "2026-12-13 16:37:36 EST" in the display zone.
export function dateTime(at: Date | string | number, tz = displayTimeZone()): string {
  const d = toDate(at)
  if (!d) return '—'
  const p = parts(d, tz)
  return `${p.y}-${p.mo}-${p.d} ${p.h}:${p.mi}:${p.s} ${p.zone}`
}

// clock renders "16:37:36" in the display zone.
export function clock(at: Date | string | number, tz = displayTimeZone()): string {
  const d = toDate(at)
  if (!d) return '—'
  const p = parts(d, tz)
  return `${p.h}:${p.mi}:${p.s}`
}

// zoneLabel is the short name of the display zone at that moment
// ("EST", "EDT", "UTC", "GMT+9").
export function zoneLabel(at: Date = new Date(), tz = displayTimeZone()): string {
  return parts(at, tz).zone
}

// toInputValue renders a moment as the wall time of the display zone in
// the "YYYY-MM-DDTHH:MM:SS" form an <input type="datetime-local"> takes.
export function toInputValue(at: Date, tz = displayTimeZone()): string {
  const p = parts(at, tz)
  return `${p.y}-${p.mo}-${p.d}T${p.h}:${p.mi}:${p.s}`
}

// wallAsUTC reads the zone's wall time at a moment as if it were UTC.
function wallAsUTC(at: Date, tz: string): number {
  const p = parts(at, tz)
  return Date.UTC(+p.y, +p.mo - 1, +p.d, +p.h, +p.mi, +p.s)
}

// fromInputValue is the inverse of toInputValue: the moment at which
// the display zone's wall clock reads the given value. Returns null for
// text that is not a date. A wall time skipped by a clock change maps
// to the moment just after the change; one repeated by it maps to the
// first occurrence.
export function fromInputValue(value: string, tz = displayTimeZone()): Date | null {
  const m = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})(?::(\d{2}))?/.exec(value)
  if (!m) return null
  const want = Date.UTC(+m[1], +m[2] - 1, +m[3], +m[4], +m[5], +(m[6] ?? 0))
  // Start from the wall time read as UTC and correct by the zone's
  // offset there; a second pass settles a value near a clock change.
  let guess = want
  for (let i = 0; i < 2; i++) {
    guess -= wallAsUTC(new Date(guess), tz) - want
  }
  const d = new Date(guess)
  return isNaN(d.getTime()) ? null : d
}
