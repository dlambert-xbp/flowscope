// Retention helpers for Settings → General. Pure, so the arithmetic
// behind the size estimate and the warnings is tested on its own.

const DAY_MS = 86_400_000

// FLOW_BASELINE_MIN_DAYS is the flow retention the baseline anomaly
// rule needs to judge on a whole baseline: it compares an hour with the
// same hour on the previous 5 weekdays (or 2 weekend days) of the last
// 7 days, and only reads hours wholly inside flow retention, so at 7
// days the oldest of those days is already partly gone (CLAUDE.md,
// "What a baseline anomaly is judged against").
export const FLOW_BASELINE_MIN_DAYS = 8

// daysHeld is how many days of data a table holds: from its oldest
// time to the server's clock. null when it holds none, or less than an
// hour (too little to project from).
export function daysHeld(oldest: string | undefined, serverTime: string): number | null {
  if (!oldest) return null
  const from = Date.parse(oldest)
  const now = Date.parse(serverTime)
  if (!Number.isFinite(from) || !Number.isFinite(now)) return null
  const days = (now - from) / DAY_MS
  return days >= 1 / 24 ? days : null
}

// projectedBytes estimates a table's size at `days` of retention: its
// size now, divided by the days of data it holds, times `days`. A
// rough figure: it assumes the rate of the days held carries on, and
// that the table already holds what its TTL allows (a table younger
// than its TTL reads its growth so far). null when there is nothing to
// project from.
export function projectedBytes(
  bytesOnDisk: number,
  oldest: string | undefined,
  serverTime: string,
  days: number,
): number | null {
  const held = daysHeld(oldest, serverTime)
  if (held === null || bytesOnDisk <= 0 || !(days > 0)) return null
  return (bytesOnDisk / held) * days
}

// flowRetentionWarning is the note shown under flow retention when it
// is too short for the baseline anomaly rule's full baseline; null when
// it is long enough.
export function flowRetentionWarning(days: number): string | null {
  if (!(days > 0) || days >= FLOW_BASELINE_MIN_DAYS) return null
  return (
    `below ${FLOW_BASELINE_MIN_DAYS} days the baseline anomaly rule loses part of its ` +
    `baseline (5 weekdays + 2 weekend days in the previous 7) and judges on fewer days`
  )
}

// validRetentionDays is whether the input holds a whole number of days
// in the range the api accepts.
export function validRetentionDays(days: number, min = 1, max = 3650): boolean {
  return Number.isInteger(days) && days >= min && days <= max
}
