// fleet is the per-device picture shared by Overview's fleet summary
// and the Devices fleet table: one row per listed device, joining the
// device list with per-source datagram loss and unresolved alerts, and
// the one definition of which devices need attention and in what
// order. Pure functions over what the api returned, plus the fleet
// table's view (filters, sort, page) as it is kept in the URL.

import { compareDeviceName } from './deviceGroups'
import { fmt, isEpoch } from '../api'
import type { Alert, Device, ExporterHealthRow } from '../api'
import { DEVICE_STATE_LABEL, deviceState, type DeviceState } from './deviceState'
import { deviceVendorModel, vendorModelLabel } from './oidModels'
import { EVENTS_PARAM } from './chartMarkers'
import { DEVICE_LOG_PARAMS } from './deviceLogs'

/* --------------------------------- Rows --------------------------------- */

// One source's datagram loss for a device over the selected range.
export type FleetLossSource = {
  source: string
  datagrams: number
  seq_gaps: number
  loss_pct: number
}

// A device's datagram loss over the selected range, summed over its
// sources; the per-source rows are kept for the detail.
export type FleetLoss = {
  datagrams: number
  seq_gaps: number
  loss_pct: number
  sources: FleetLossSource[]
}

export type AlertSeverity = Alert['severity']

// A device's unresolved alerts: opened and acknowledged alike, since an
// acknowledged alert is still firing.
export type FleetAlerts = {
  total: number
  bySeverity: Record<AlertSeverity, number>
  // The most severe one, the newest of those: named when it is the
  // device's only alert.
  worst: Alert
}

export type AttentionKind = 'down' | 'alerts' | 'loss'

export type AttentionReason = { kind: AttentionKind; text: string }

export type FleetRow = {
  device: Device
  state: DeviceState
  // From the latest SNMP walk (lib/oidModels); '' when not known.
  vendor: string
  model: string
  // undefined: the figures could not be loaded (see FleetInputs), which
  // is not the same as none. null: loaded, and this device has none.
  loss: FleetLoss | null | undefined
  alerts: FleetAlerts | null | undefined
  // Why the device needs attention, worst reason first; empty when it
  // does not (as far as the loaded figures say).
  reasons: AttentionReason[]
}

export type FleetInputs = {
  devices: Device[]
  // The server's clock, from the same response as the devices.
  nowMs: number
  // Per-(exporter, source) loss rows; undefined when they are not
  // loaded or the fetch failed.
  health: ExporterHealthRow[] | undefined
  // Opened and acknowledged alerts; undefined when they are not loaded
  // or the fetch failed.
  alerts: Alert[] | undefined
  // A pinned range does not refetch, so an age ("2d ago") would go
  // stale: reasons then give the time itself.
  pinned: boolean
}

const SEVERITY_RANK: Record<AlertSeverity, number> = { critical: 0, warning: 1, info: 2 }
const SEVERITIES: AlertSeverity[] = ['critical', 'warning', 'info']

// formatAgo renders an age in seconds as "42s ago" / "5m ago" /
// "3h ago" / "2d ago".
export function formatAgo(seconds: number): string {
  if (!Number.isFinite(seconds)) return '—'
  if (seconds < 60) return `${Math.floor(seconds)}s ago`
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ago`
  if (seconds < 86400) return `${Math.floor(seconds / 3600)}h ago`
  return `${Math.floor(seconds / 86400)}d ago`
}

export function fmtLossPct(pct: number): string {
  return `${pct.toFixed(2)}%`
}

function plural(n: number, one: string, many = `${one}s`): string {
  return `${fmt.num(n)} ${n === 1 ? one : many}`
}

// lossByExporter sums the per-source rows into one figure per device.
function lossByExporter(rows: ExporterHealthRow[]): Map<string, FleetLoss> {
  const out = new Map<string, FleetLoss>()
  for (const r of rows) {
    let l = out.get(r.exporter)
    if (!l) {
      l = { datagrams: 0, seq_gaps: 0, loss_pct: 0, sources: [] }
      out.set(r.exporter, l)
    }
    l.datagrams += r.datagrams
    l.seq_gaps += r.seq_gaps
    l.sources.push({
      source: r.source,
      datagrams: r.datagrams,
      seq_gaps: r.seq_gaps,
      loss_pct: r.loss_pct,
    })
  }
  for (const l of out.values()) {
    // The same ratio the api computes per source: gaps over datagrams
    // received plus datagrams missed.
    const denom = l.datagrams + l.seq_gaps
    l.loss_pct = denom > 0 ? (l.seq_gaps / denom) * 100 : 0
  }
  return out
}

// alertsByExporter groups alerts by the device the api says each is
// about (Alert.exporter). An alert about no one device, or from an api
// that does not send the field, belongs to no row.
function alertsByExporter(alerts: Alert[]): Map<string, FleetAlerts> {
  const out = new Map<string, FleetAlerts>()
  for (const a of alerts) {
    if (!a.exporter) continue
    if (a.state !== 'opened' && a.state !== 'acknowledged') continue
    let f = out.get(a.exporter)
    if (!f) {
      f = { total: 0, bySeverity: { critical: 0, warning: 0, info: 0 }, worst: a }
      out.set(a.exporter, f)
    }
    f.total++
    f.bySeverity[a.severity] = (f.bySeverity[a.severity] ?? 0) + 1
    if (
      SEVERITY_RANK[a.severity] < SEVERITY_RANK[f.worst.severity] ||
      (a.severity === f.worst.severity &&
        new Date(a.opened_at).getTime() > new Date(f.worst.opened_at).getTime())
    ) {
      f.worst = a
    }
  }
  return out
}

function alertsText(a: FleetAlerts): string {
  if (a.total === 1) return `${a.worst.severity} alert · ${a.worst.title}`
  const parts = SEVERITIES.filter((s) => a.bySeverity[s] > 0).map((s) => `${a.bySeverity[s]} ${s}`)
  return `${fmt.num(a.total)} alerts · ${parts.join(' · ')}`
}

// lastHeardText is when a device was last heard from: its age while
// the page refreshes, the time itself under a pinned range.
export function lastHeardText(
  state: DeviceState,
  lastHeard: string | undefined,
  pinned: boolean,
): string {
  if (state.kind === 'snmp_only' || !lastHeard) return 'never'
  return pinned ? fmt.time(lastHeard) : formatAgo(state.since)
}

function reasonsFor(
  state: DeviceState,
  d: Device,
  loss: FleetLoss | null | undefined,
  alerts: FleetAlerts | null | undefined,
  pinned: boolean,
): AttentionReason[] {
  const out: AttentionReason[] = []
  if (state.kind === 'down') {
    out.push({
      kind: 'down',
      text: `${DEVICE_STATE_LABEL.down} · last heard ${lastHeardText(state, d.last_heard, pinned)}`,
    })
  }
  if (alerts) out.push({ kind: 'alerts', text: alertsText(alerts) })
  if (loss && loss.seq_gaps > 0) {
    out.push({
      kind: 'loss',
      text: `loss ${fmtLossPct(loss.loss_pct)} · ${plural(loss.seq_gaps, 'sequence gap')}`,
    })
  }
  return out
}

// buildFleetRows returns one row per listed device, in the order the
// api listed them (most bytes first). Loss rows for an address that is
// not a listed device are not dropped: unlistedLoss returns them.
export function buildFleetRows(inp: FleetInputs): FleetRow[] {
  const loss = inp.health ? lossByExporter(inp.health) : undefined
  const alerts = inp.alerts ? alertsByExporter(inp.alerts) : undefined
  return inp.devices.map((d) => {
    const state = deviceState(d.last_heard, inp.nowMs)
    const l = loss ? (loss.get(d.exporter) ?? null) : undefined
    const a = alerts ? (alerts.get(d.exporter) ?? null) : undefined
    const vm = deviceVendorModel(d.sys_object_id, d.sys_descr)
    return {
      device: d,
      state,
      vendor: vm.vendor,
      model: vm.model,
      loss: l,
      alerts: a,
      reasons: reasonsFor(state, d, l, a, inp.pinned),
    }
  })
}

export function fleetName(r: FleetRow): string {
  return r.device.sys_name || r.device.exporter
}

// fleetModel is a row's vendor and model as one text, '' when SNMP has
// not said.
export function fleetModel(r: FleetRow): string {
  return vendorModelLabel(r)
}

// A sender with datagram counts that is not a listed device. sFlow
// loss is counted against the UDP source address while the device is
// listed under its agent address, so the two differ wherever a device
// sends from another address than the one it reports (a loopback agent
// address, source NAT).
export type UnlistedLoss = { exporter: string; loss: FleetLoss }

// unlistedLoss returns the loss of every sender in the health rows
// that is not a listed device, most loss first. The api has already
// left out hidden senders (forgotten, ignored, pending), so each of
// these is loss that would otherwise be shown nowhere.
export function unlistedLoss(devices: Device[], health: ExporterHealthRow[]): UnlistedLoss[] {
  const listed = new Set(devices.map((d) => d.exporter))
  const out: UnlistedLoss[] = []
  for (const [exporter, loss] of lossByExporter(health)) {
    if (!listed.has(exporter)) out.push({ exporter, loss })
  }
  return out.sort(
    (a, b) =>
      b.loss.loss_pct - a.loss.loss_pct ||
      b.loss.seq_gaps - a.loss.seq_gaps ||
      a.exporter.localeCompare(b.exporter, undefined, { numeric: true }),
  )
}

// What the state column says of an unlisted sender in the CSV.
export const UNLISTED_STATE_LABEL = 'not listed as a device'

/* --------------------------- Needs attention --------------------------- */

export function needsAttention(r: FleetRow): boolean {
  return r.reasons.length > 0
}

export function hasLoss(r: FleetRow): boolean {
  return !!r.loss && r.loss.seq_gaps > 0
}

// The tier a row is ranked in is that of its first (worst) reason.
const TIER: Record<AttentionKind, number> = { down: 0, alerts: 1, loss: 2 }

function compareAttention(a: FleetRow, b: FleetRow): number {
  const ta = TIER[a.reasons[0].kind]
  const tb = TIER[b.reasons[0].kind]
  if (ta !== tb) return ta - tb
  let d = 0
  if (ta === TIER.down) {
    // Longest silent first.
    const sa = a.state.kind === 'down' ? a.state.since : 0
    const sb = b.state.kind === 'down' ? b.state.since : 0
    d = sb - sa
  } else if (ta === TIER.alerts && a.alerts && b.alerts) {
    // Critical before warning before info, then the device with more.
    d =
      SEVERITY_RANK[a.alerts.worst.severity] - SEVERITY_RANK[b.alerts.worst.severity] ||
      b.alerts.total - a.alerts.total
  } else if (a.loss && b.loss) {
    // Highest loss first.
    d = b.loss.loss_pct - a.loss.loss_pct || b.loss.seq_gaps - a.loss.seq_gaps
  }
  return d || fleetName(a).localeCompare(fleetName(b), undefined, { numeric: true })
}

// attentionOrder returns the rows that need attention, worst first:
// down devices (longest silent first), then devices with unresolved
// alerts (critical before warning), then devices with sequence loss
// (highest loss first). A device is listed once, under its worst
// reason.
export function attentionOrder(rows: FleetRow[]): FleetRow[] {
  return rows.filter(needsAttention).sort(compareAttention)
}

/* ------------------------------ Table view ------------------------------ */

export type SortDir = 'asc' | 'desc'

type SortValue = number | string | null | undefined

// A fleet table column: how it sorts, and which way a first click
// sorts it (text A→Z, numbers largest first, state worst first).
export type FleetColumn = { get: (r: FleetRow) => SortValue; first: SortDir }

const STATE_RANK: Record<DeviceState['kind'], number> = { down: 0, reporting: 1, snmp_only: 2 }

// Ascending: down devices, longest silent first; then reporting ones,
// most recently heard first; then SNMP only.
function stateSortValue(s: DeviceState): number {
  const base = STATE_RANK[s.kind] * 1e11
  if (s.kind === 'down') return base - Math.min(s.since, 9e10)
  if (s.kind === 'reporting') return base + s.since
  return base
}

export const FLEET_COLUMNS = {
  name: { get: (r) => r.device.sys_name || null, first: 'asc' },
  model: { get: (r) => fleetModel(r) || null, first: 'asc' },
  address: { get: (r) => r.device.exporter, first: 'asc' },
  location: { get: (r) => r.device.sys_location.trim() || null, first: 'asc' },
  state: { get: (r) => stateSortValue(r.state), first: 'asc' },
  flows: { get: (r) => r.device.flows, first: 'desc' },
  bytes: { get: (r) => r.device.bytes, first: 'desc' },
  packets: { get: (r) => r.device.packets, first: 'desc' },
  interfaces: { get: (r) => r.device.iface_count, first: 'desc' },
  loss: { get: (r) => r.loss?.loss_pct, first: 'desc' },
  seq_gaps: { get: (r) => r.loss?.seq_gaps, first: 'desc' },
  alerts: { get: (r) => (r.alerts === undefined ? null : (r.alerts?.total ?? 0)), first: 'desc' },
  last_walked: {
    get: (r) => (isEpoch(r.device.last_walked) ? null : new Date(r.device.last_walked).getTime()),
    first: 'desc',
  },
} satisfies Record<string, FleetColumn>

export type FleetSortKey = keyof typeof FLEET_COLUMNS

export function isFleetSortKey(v: string | null): v is FleetSortKey {
  return v !== null && Object.prototype.hasOwnProperty.call(FLEET_COLUMNS, v)
}

export type FleetStateFilter = 'all' | DeviceState['kind']

export const FLEET_STATE_FILTERS: FleetStateFilter[] = ['all', 'reporting', 'down', 'snmp_only']

// The vendor filter's value for devices with no vendor: SNMP has not
// walked them, or their enterprise number is not a listed one. No
// vendor is named this.
export const FLEET_VENDOR_UNKNOWN = 'unknown'

// One entry of the vendor filter: a vendor present in the fleet and how
// many devices are its.
export type FleetVendorCount = { vendor: string; count: number }

// fleetVendors lists the vendors present, most devices first, with the
// devices of no known vendor last as FLEET_VENDOR_UNKNOWN.
export function fleetVendors(rows: FleetRow[]): FleetVendorCount[] {
  const counts = new Map<string, number>()
  let unknown = 0
  for (const r of rows) {
    if (r.vendor) counts.set(r.vendor, (counts.get(r.vendor) ?? 0) + 1)
    else unknown++
  }
  const out = [...counts]
    .map(([vendor, count]) => ({ vendor, count }))
    .sort((a, b) => b.count - a.count || a.vendor.localeCompare(b.vendor))
  if (unknown > 0) out.push({ vendor: FLEET_VENDOR_UNKNOWN, count: unknown })
  return out
}

// FleetView is everything about the fleet table an operator can
// change, and so everything a link to it can carry.
export type FleetView = {
  // Text matched against name, address, location, vendor and model.
  q: string
  state: FleetStateFilter
  // '' is every vendor; a vendor's name; or FLEET_VENDOR_UNKNOWN.
  vendor: string
  alerting: boolean
  loss: boolean
  // Only devices that need attention: down, alerting or losing.
  attention: boolean
  // null is the default order: by name (see sortFleet).
  sort: FleetSortKey | null
  dir: SortDir
  // 1-based.
  page: number
}

export const DEFAULT_FLEET_VIEW: FleetView = {
  q: '',
  state: 'all',
  vendor: '',
  alerting: false,
  loss: false,
  attention: false,
  sort: null,
  dir: 'desc',
  page: 1,
}

export const FLEET_PAGE_SIZE = 50

// How many devices of the whole fleet each "show only" refinement
// matches on its own, whatever else is filtered. null: not known,
// because the alerts or the loss it is counted from could not be
// loaded (see FleetRow), which is not the same as none.
export type FleetRefinementCounts = {
  alerting: number | null
  loss: number | null
  // Counted from both: a count without one of them would be short.
  attention: number | null
}

// countFleetRefinements counts the rows each of filterFleet's
// alerting, loss and attention tests lets through.
export function countFleetRefinements(rows: FleetRow[]): FleetRefinementCounts {
  let alerting = 0
  let loss = 0
  let attention = 0
  let alertsKnown = true
  let lossKnown = true
  for (const r of rows) {
    if (r.alerts === undefined) alertsKnown = false
    if (r.loss === undefined) lossKnown = false
    if (r.alerts) alerting++
    if (hasLoss(r)) loss++
    if (needsAttention(r)) attention++
  }
  return {
    alerting: alertsKnown ? alerting : null,
    loss: lossKnown ? loss : null,
    attention: alertsKnown && lossKnown ? attention : null,
  }
}

export function filterFleet(rows: FleetRow[], v: FleetView): FleetRow[] {
  const needle = v.q.trim().toLowerCase()
  return rows.filter((r) => {
    if (v.state !== 'all' && r.state.kind !== v.state) return false
    if (v.vendor !== '' && (r.vendor || FLEET_VENDOR_UNKNOWN) !== v.vendor) return false
    if (v.alerting && !r.alerts) return false
    if (v.loss && !hasLoss(r)) return false
    if (v.attention && !needsAttention(r)) return false
    if (needle === '') return true
    const d = r.device
    return (
      d.exporter.toLowerCase().includes(needle) ||
      d.sys_name.toLowerCase().includes(needle) ||
      d.sys_location.toLowerCase().includes(needle) ||
      fleetModel(r).toLowerCase().includes(needle)
    )
  })
}

// filterUnlisted applies the fleet table's filters to the unlisted
// senders. All that is known of one is its address and its loss, so it
// matches the text filter by address, and no state, vendor or alert
// filter.
export function filterUnlisted(unlisted: UnlistedLoss[], v: FleetView): UnlistedLoss[] {
  if (v.state !== 'all' || v.vendor !== '' || v.alerting) return []
  const needle = v.q.trim().toLowerCase()
  return unlisted.filter((u) => {
    if ((v.loss || v.attention) && u.loss.seq_gaps === 0) return false
    return needle === '' || u.exporter.toLowerCase().includes(needle)
  })
}

// sortFleet orders rows by one column; rows with no value there sort
// last either way. With no column it is the default order: by name, A
// to Z. The one exception is the table narrowed to the devices that
// need attention (attentionOnly), which is a triage list and keeps the
// order Overview shows it in, worst first.
export function sortFleet(
  rows: FleetRow[],
  sort: FleetSortKey | null,
  dir: SortDir,
  attentionOnly = false,
): FleetRow[] {
  if (!sort) {
    if (attentionOnly) return [...attentionOrder(rows), ...rows.filter((r) => !needsAttention(r))]
    // The same order compareDeviceName gives the sidebar: named devices
    // A to Z, then the ones with no name by address.
    return [...rows].sort((a, b) => compareDeviceName(a.device, b.device))
  }
  const get = FLEET_COLUMNS[sort].get
  const sign = dir === 'asc' ? 1 : -1
  return [...rows].sort((a, b) => {
    const av = get(a)
    const bv = get(b)
    if (av == null && bv == null) return 0
    if (av == null) return 1
    if (bv == null) return -1
    if (typeof av === 'number' && typeof bv === 'number') return (av - bv) * sign
    return String(av).localeCompare(String(bv), undefined, { numeric: true }) * sign
  })
}

export function pageCount(total: number): number {
  return Math.max(1, Math.ceil(total / FLEET_PAGE_SIZE))
}

/* ------------------------------ URL state ------------------------------ */

// The fleet table's query parameters. All start with "d" (Devices) so
// they cannot collide with the Flows filter chips or the time range.
const P = {
  q: 'dq',
  state: 'dstate',
  vendor: 'dvendor',
  alerting: 'dalerting',
  loss: 'dloss',
  attention: 'dattention',
  sort: 'dsort',
  dir: 'ddir',
  page: 'dpage',
} as const

export const FLEET_PARAMS: readonly string[] = Object.values(P)

// ?iface=<ifindex> beside ?device= opens that device on its Interfaces
// sub-tab with that interface's chart open: where the header search
// lands for an interface.
export const DEVICE_IFACE_PARAM = 'iface'

// The Topology pane's parameters (lib/topology reads and writes them;
// they are declared here so this file does not import that one). All
// start with "t": src_addr / dst_addr in the address are Flows filter
// chips, so the trace keeps its pair under names of its own.
//
//   topo=map|trace  which sub-view; its presence shows the pane
//   tfocus          the node the map is centred on
//   thops           how many hops around it (1-3, default 2)
//   tunmon=1        show neighbours that are not monitored devices
//   tsrc, tdst, tproto, tsport, tdport   the traced flow
//   tdir=rev        show the reverse direction
export const TOPOLOGY_PARAMS: readonly string[] = [
  'topo',
  'tfocus',
  'thops',
  'tunmon',
  'tsrc',
  'tdst',
  'tproto',
  'tsport',
  'tdport',
  'tdir',
]

// Every parameter that belongs to the Devices tab: the selected device
// (an interface of it, and its Logs sub-tab with that tab's filter),
// the Discovered inbox, the fleet table's view, the Topology pane, and
// the switch for the event markers on its charts.
export const DEVICES_TAB_PARAMS: readonly string[] = [
  'device',
  DEVICE_IFACE_PARAM,
  EVENTS_PARAM,
  ...DEVICE_LOG_PARAMS,
  'discovered',
  ...FLEET_PARAMS,
  ...TOPOLOGY_PARAMS,
]

export function readFleetView(search: string = window.location.search): FleetView {
  const sp = new URLSearchParams(search)
  const state = sp.get(P.state)
  const sort = sp.get(P.sort)
  const page = Number(sp.get(P.page))
  const sortKey = isFleetSortKey(sort) ? sort : null
  const dir = sp.get(P.dir)
  return {
    q: sp.get(P.q) ?? '',
    state: (FLEET_STATE_FILTERS as string[]).includes(state ?? '') ? (state as FleetStateFilter) : 'all',
    vendor: sp.get(P.vendor) ?? '',
    alerting: sp.get(P.alerting) === '1',
    loss: sp.get(P.loss) === '1',
    attention: sp.get(P.attention) === '1',
    sort: sortKey,
    dir: dir === 'asc' || dir === 'desc' ? dir : sortKey ? FLEET_COLUMNS[sortKey].first : 'desc',
    page: Number.isInteger(page) && page >= 1 ? page : 1,
  }
}

// applyFleetView writes a view into sp, leaving out whatever is at its
// default so a plain link stays short.
function applyFleetView(sp: URLSearchParams, v: Partial<FleetView>): void {
  for (const p of FLEET_PARAMS) sp.delete(p)
  if (v.q) sp.set(P.q, v.q)
  if (v.state && v.state !== 'all') sp.set(P.state, v.state)
  if (v.vendor) sp.set(P.vendor, v.vendor)
  if (v.alerting) sp.set(P.alerting, '1')
  if (v.loss) sp.set(P.loss, '1')
  if (v.attention) sp.set(P.attention, '1')
  if (v.sort) {
    sp.set(P.sort, v.sort)
    sp.set(P.dir, v.dir ?? FLEET_COLUMNS[v.sort].first)
  }
  if (v.page && v.page > 1) sp.set(P.page, String(v.page))
}

function hrefFor(sp: URLSearchParams): string {
  const qs = sp.toString()
  return qs ? `${window.location.pathname}?${qs}` : window.location.pathname
}

export function writeFleetView(v: FleetView): void {
  if (typeof window === 'undefined') return
  const sp = new URLSearchParams(window.location.search)
  applyFleetView(sp, v)
  const next = hrefFor(sp)
  if (window.location.pathname + window.location.search !== next) {
    window.history.replaceState({}, '', next)
  }
}

// Where on the Devices tab a link lands: one device (optionally one of
// its interfaces, by ifindex), the Discovered inbox, or the fleet table
// in a given view.
export type DevicesTarget =
  | { device: string; iface?: number }
  | { discovered: true }
  | { fleet: Partial<FleetView> }

// devicesHref is the address of a place on the Devices tab. It keeps
// what the current address says about everything else (the time
// range), and replaces whatever it says about the Devices tab.
export function devicesHref(target: DevicesTarget): string {
  const sp = new URLSearchParams(typeof window === 'undefined' ? '' : window.location.search)
  for (const p of DEVICES_TAB_PARAMS) sp.delete(p)
  sp.set('tab', 'devices')
  if ('device' in target) {
    sp.set('device', target.device)
    if (target.iface !== undefined) sp.set(DEVICE_IFACE_PARAM, String(target.iface))
  } else if ('discovered' in target) sp.set('discovered', '1')
  else applyFleetView(sp, target.fleet)
  return hrefFor(sp)
}

/* --------------------------------- CSV --------------------------------- */

export const FLEET_CSV_COLUMNS = [
  'name',
  'address',
  'location',
  'vendor',
  'model',
  'state',
  'last_heard',
  'flows',
  'bytes',
  'packets',
  'interfaces',
  'loss_pct',
  'seq_gaps',
  'datagrams',
  'loss_by_source',
  'open_alerts',
  'worst_alert_severity',
  'last_snmp_walk',
] as const

// csvText keeps a text cell from being read as a formula when the file
// is opened in a spreadsheet (CSV injection): a device chooses its own
// sysName and sysLocation. The same rule as the server's flow export
// (cmd/api/flows_export.go): control characters are dropped, ';'
// becomes ',' (some locales split cells at it), and a value whose first
// non-space character is = + - or @ gets a leading apostrophe.
export function csvText(s: string): string {
  let clean = ''
  for (const ch of s) {
    const code = ch.codePointAt(0) ?? 0
    if (code < 0x20 || code === 0x7f) continue
    clean += ch === ';' ? ',' : ch
  }
  return /^ *[=+\-@]/.test(clean) ? `'${clean}` : clean
}

function csvField(s: string): string {
  return /[",\r\n]/.test(s) || s !== s.trim() ? `"${s.replace(/"/g, '""')}"` : s
}

// Times in the file are RFC 3339 in UTC, as in the flow export, so the
// file reads the same whatever zone the page shows; empty when there
// is none.
function csvTime(iso: string | undefined): string {
  if (!iso || isEpoch(iso)) return ''
  return new Date(iso).toISOString()
}

// The loss cells of a CSV row: loss_pct, seq_gaps, datagrams,
// loss_by_source.
function csvLossCells(l: FleetLoss | null | undefined): string[] {
  if (!l) return ['', '', '', '']
  return [
    l.loss_pct.toFixed(4),
    String(l.seq_gaps),
    String(l.datagrams),
    csvText(
      l.sources
        .map((s) => `${s.source} ${fmtLossPct(s.loss_pct)} (${s.seq_gaps} gaps / ${s.datagrams} datagrams)`)
        .join(' | '),
    ),
  ]
}

// fleetCSV renders rows as a CSV file: a header row, then one row per
// device, in the order given, then one row per unlisted sender, which
// has an address, a state saying what it is, and loss figures only.
// Numbers are plain decimals. A figure that could not be loaded is an
// empty cell, never a zero.
export function fleetCSV(rows: FleetRow[], unlisted: UnlistedLoss[] = []): string {
  const lines = [FLEET_CSV_COLUMNS.join(',')]
  for (const r of rows) {
    const d = r.device
    const a = r.alerts
    const cells = [
      csvText(d.sys_name),
      d.exporter,
      csvText(d.sys_location),
      csvText(r.vendor),
      csvText(r.model),
      DEVICE_STATE_LABEL[r.state.kind],
      csvTime(d.last_heard),
      String(d.flows),
      String(d.bytes),
      String(d.packets),
      String(d.iface_count),
      ...csvLossCells(r.loss),
      a === undefined ? '' : String(a?.total ?? 0),
      a ? a.worst.severity : '',
      csvTime(d.last_walked),
    ]
    lines.push(cells.map(csvField).join(','))
  }
  for (const u of unlisted) {
    const cells = [
      '',
      csvText(u.exporter),
      '',
      ...['', ''],
      UNLISTED_STATE_LABEL,
      ...['', '', '', '', ''],
      ...csvLossCells(u.loss),
      ...['', '', ''],
    ]
    lines.push(cells.map(csvField).join(','))
  }
  return lines.join('\r\n') + '\r\n'
}

/* -------------------------------- Links -------------------------------- */

// isPlainClick tells an ordinary left click, which the page handles
// itself, from one the browser should handle (new tab, new window,
// download).
export function isPlainClick(e: {
  button: number
  metaKey: boolean
  ctrlKey: boolean
  shiftKey: boolean
  altKey: boolean
}): boolean {
  return e.button === 0 && !e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey
}
