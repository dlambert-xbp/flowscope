// Links into the Alerts tab from elsewhere: a chart marker to one
// alert, a device page to the alerts about it. Kept apart from
// alertFilter.ts because it needs tabParams, which needs alertFilter.

import { withAlertsTarget, type AlertsTarget } from './alertFilter'
import { dropOtherTabsParams } from './tabParams'

// alertsSearch is the query string of the Alerts tab on a target,
// built from the current one: other tabs' parameters are dropped, the
// page time range and the rest are kept.
export function alertsSearch(search: string, target: AlertsTarget): string {
  const sp = new URLSearchParams(search)
  dropOtherTabsParams(sp, 'alerts')
  sp.set('tab', 'alerts')
  return withAlertsTarget(`?${sp.toString()}`, target)
}

// openAlerts goes to the Alerts tab on a target. The address is written
// first and then announced the way back/forward is: the app and the
// Alerts tab read it on that event and re-render in the one pass.
export function openAlerts(target: AlertsTarget): void {
  const href = window.location.pathname + alertsSearch(window.location.search, target) + window.location.hash
  window.history.replaceState(window.history.state, '', href)
  window.dispatchEvent(new PopStateEvent('popstate'))
}
