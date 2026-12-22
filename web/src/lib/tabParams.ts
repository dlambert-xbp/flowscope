// Which address parameters belong to one tab only. App drops them when
// another tab is opened, and so does any link that lands on a tab from
// somewhere else, so a parameter never lingers where it means nothing.

import { ALERTS_TAB_PARAMS } from './alertFilter'
import { ANOMALIES_TAB_PARAMS } from './anomalies'
import { DEVICES_TAB_PARAMS } from './fleet'

export type AppTab = 'overview' | 'flows' | 'devices' | 'alerts' | 'settings'

// ?device= is meaningful only on Devices, as are ?discovered= and the
// fleet table's view; ?s= (Settings sub-section) only on Settings;
// ?alerts=, ?sev=, ?alert= and ?alerts_device= (the Alerts tab's state,
// severity, open alert and device) only on
// Alerts; ?anomalies= and ?anomalies_device= (the window and device of
// Flows → Anomalies) only on Flows.
export const TAB_SCOPED_PARAMS: Partial<Record<AppTab, readonly string[]>> = {
  alerts: ALERTS_TAB_PARAMS,
  devices: DEVICES_TAB_PARAMS,
  flows: ANOMALIES_TAB_PARAMS,
  settings: ['s', 'item'],
}

// dropOtherTabsParams removes from sp every parameter that belongs to
// a tab other than the one being opened.
export function dropOtherTabsParams(sp: URLSearchParams, opening: AppTab): void {
  for (const [tab, params] of Object.entries(TAB_SCOPED_PARAMS) as [AppTab, readonly string[]][]) {
    if (tab === opening) continue
    for (const p of params) sp.delete(p)
  }
}
