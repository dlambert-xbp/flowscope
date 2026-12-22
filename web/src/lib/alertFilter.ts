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
// The parameters that mean something only on the Alerts tab: the state,
// the severity, the alert to open (ALERT_PARAM) and the device filter
// (ALERTS_DEVICE_PARAM), written out because those are declared below.
export const ALERTS_TAB_PARAMS: readonly string[] = [STATE_PARAM, SEV_PARAM, 'alert', 'alerts_device']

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

/* ----------------------------- one alert, one device ----------------------------- */

// ?alert=<id> opens that alert's detail over the list, whichever state
// the list shows. It is how a chart marker links to one alert.
export const ALERT_PARAM = 'alert'
// ?alerts_device=192.0.2.10 narrows the list to the alerts about one
// device (the api filters by the alert's exporter label). Not
// ?exporter=, which Flows → Investigate uses for something else.
export const ALERTS_DEVICE_PARAM = 'alerts_device'

// readAlertId reads the alert to open from a query string: its id as
// written, or nothing when there is none. Any text is kept: the detail
// asks the api for it and says so when no alert has it.
export function readAlertId(search: string): string {
  return (new URLSearchParams(search).get(ALERT_PARAM) ?? '').trim()
}


// withAlertId is the query string with the alert to open written into
// it ('' removes it) and every other parameter kept.
export function withAlertId(search: string, id: string): string {
  return withParam(search, ALERT_PARAM, id.trim())
}

// readAlertsDevice reads the device filter from a query string: the
// device's address, or '' when the list is not narrowed.
export function readAlertsDevice(search: string): string {
  return (new URLSearchParams(search).get(ALERTS_DEVICE_PARAM) ?? '').trim()
}

// withAlertsDevice is the query string with the device filter written
// into it ('' removes it) and every other parameter kept.
export function withAlertsDevice(search: string, device: string): string {
  return withParam(search, ALERTS_DEVICE_PARAM, device.trim())
}

function withParam(search: string, name: string, value: string): string {
  const q = new URLSearchParams(search)
  if (value) q.set(name, value)
  else q.delete(name)
  const s = q.toString()
  return s ? `?${s}` : ''
}

// AlertsTarget is where a link into the Alerts tab lands: a state and
// severity (the defaults when left out), a device filter, an alert to
// open. Each part left out is left out of the address.
export type AlertsTarget = { state?: AlertState; sev?: SeverityFilter; device?: string; alert?: string }

// withAlertsTarget writes a whole target into a query string: the
// view, the device and the alert, replacing what the string said about
// them and keeping every other parameter. The caller sets the tab and
// drops other tabs' parameters.
export function withAlertsTarget(search: string, target: AlertsTarget): string {
  const view: AlertView = { state: target.state ?? DEFAULT_ALERT_VIEW.state, sev: target.sev ?? DEFAULT_ALERT_VIEW.sev }
  const s = withAlertView(search, view)
  return withAlertId(withAlertsDevice(s, target.device ?? ''), target.alert ?? '')
}
