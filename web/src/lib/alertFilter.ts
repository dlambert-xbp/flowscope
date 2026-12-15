// What the Alerts tab is showing: one state (open, acknowledged,
// closed in the last 24 hours) and, within it, one severity or all.
// Both live in the address (?tab=alerts&alerts=closed&sev=critical) so
// a reload or a shared link shows the same list; the defaults (open,
// all severities) are left out of it.

export type AlertState = 'open' | 'acknowledged' | 'closed'
export type AlertSeverity = 'critical' | 'warning' | 'info'
export type SeverityFilter = 'all' | AlertSeverity

export type AlertView = { state: AlertState; sev: SeverityFilter }

export const ALERT_STATES: readonly AlertState[] = ['open', 'acknowledged', 'closed']
export const SEVERITY_FILTERS: readonly SeverityFilter[] = ['all', 'critical', 'warning', 'info']

export const STATE_PARAM = 'alerts'
export const SEV_PARAM = 'sev'
// The parameters that mean something only on the Alerts tab.
export const ALERTS_TAB_PARAMS: readonly string[] = [STATE_PARAM, SEV_PARAM]

export const DEFAULT_ALERT_VIEW: AlertView = { state: 'open', sev: 'all' }

// readAlertView reads the view from a query string. Anything it does
// not know is the default.
export function readAlertView(search: string): AlertView {
  const q = new URLSearchParams(search)
  const state = q.get(STATE_PARAM)
  const sev = q.get(SEV_PARAM)
  return {
    state: (ALERT_STATES as readonly string[]).includes(state ?? '') ? (state as AlertState) : 'open',
    sev: (SEVERITY_FILTERS as readonly string[]).includes(sev ?? '') ? (sev as SeverityFilter) : 'all',
  }
}

// withAlertView is the query string with the view written into it and
// every other parameter kept ("" when nothing is left).
export function withAlertView(search: string, view: AlertView): string {
  const q = new URLSearchParams(search)
  // Taken out and put back, so the two are always in the same order
  // whichever was chosen first.
  q.delete(STATE_PARAM)
  q.delete(SEV_PARAM)
  if (view.state !== DEFAULT_ALERT_VIEW.state) q.set(STATE_PARAM, view.state)
  if (view.sev !== DEFAULT_ALERT_VIEW.sev) q.set(SEV_PARAM, view.sev)
  const s = q.toString()
  return s ? `?${s}` : ''
}

// severityCounts is how many of these alerts each filter would show.
// A severity this page does not know counts under "all" only.
export function severityCounts(alerts: readonly { severity: string }[]): Record<SeverityFilter, number> {
  const n: Record<SeverityFilter, number> = { all: alerts.length, critical: 0, warning: 0, info: 0 }
  for (const a of alerts) {
    if (a.severity === 'critical' || a.severity === 'warning' || a.severity === 'info') n[a.severity]++
  }
  return n
}

// bySeverity keeps the alerts the filter shows, in the order given.
export function bySeverity<T extends { severity: string }>(alerts: readonly T[], sev: SeverityFilter): T[] {
  return sev === 'all' ? alerts.slice() : alerts.filter((a) => a.severity === sev)
}
