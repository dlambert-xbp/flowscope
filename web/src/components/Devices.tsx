import { keepPreviousData, useQuery, useQueryClient } from '@tanstack/react-query'
import { Fragment, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { HttpError, IFACE_PEAK_TITLE, api, fmt, isEpoch, labelExporter, labelInterface } from '../api'
import { snmpFreshSeconds } from '../lib/snmpFresh'
import type {
  BGPPeerRow,
  Device,
  DeviceInventory,
  DeviceResource,
  DeviceResourceKind,
  ExporterHealthRow,
  InterfaceRow,
} from '../api'
import { useTheme } from '../theme'
import { InterfaceChart } from './InterfaceChart'
import { TimeseriesChart, resolveColor } from './TimeseriesChart'
import { FlowsTopN, FlowsInvestigate } from './Flows'
import { DeviceAnomalies } from './AnomalyContext'
import { alertsSearch, openAlerts } from '../lib/alertLinks'
import { NeighborsTable } from './NeighborsTable'
import type { Filter } from '../filters'
import {
  freshnessRefMs,
  rangeLabel,
  rangeSeconds,
  toApi,
  useLiveInterval,
  useTimeRange,
  type TimeRange,
} from '../timeRange'
import { DataTable, Th, isRowClick, useTableSort, type SortColumns } from './sortable'
import { formatModel } from '../lib/oidModels'
import { DEVICE_STATE_LABEL, deviceState } from '../lib/deviceState'
import { useAppChoice } from './ui/appConfirm'
import { getConfig } from '../config'
import { DiscoveredPanel, DiscoveredRailEntry, useDiscovered } from './Discovered'
import { FleetTable } from './FleetTable'
import { DEVICE_IFACE_PARAM, isPlainClick } from '../lib/fleet'
import {
  DEVICE_LOG_Q_PARAM,
  DEVICE_LOG_SEV_PARAM,
  DEVICE_SUB_PARAM,
  readDeviceSub,
  withDeviceSub,
} from '../lib/deviceLogs'
import { LogsTab } from './DeviceLogs'
import { isSearchArrival } from '../lib/search'
import { TopologyPanel, TopologyRailEntry } from './Topology'
import {
  DEFAULT_TOPO_STATE,
  readTopoState,
  topologyHref,
  withTopoState,
  type TopoState,
  type TraceQuery,
} from '../lib/topology'
import { lagMemberNames, lagOf } from '../lib/lagMembers'
import {
  healthRows,
  isSensorFault,
  powerIsState,
  powerStateRows,
  readingUnit,
  sensorPointValue,
} from '../lib/sensorRows'
import { sensorDisplay, temperatureUnitOf } from '../lib/temperature'
import { memoryExcludesCache, memoryPressureComponents } from '../lib/memoryRollup'
import {
  UNCATEGORIZED_LABEL,
  groupDevices,
  loadCollapsedGroups,
  normalizeLocation,
  saveCollapsedGroups,
  type DeviceGroup,
} from '../lib/deviceGroups'
const DEVICE_IFACE_COLS: SortColumns<InterfaceRow> = {
  interface: (r) => labelInterface(r).primary,
  in_latest: (r) => r.in_bps_latest,
  out_latest: (r) => r.out_bps_latest,
  in_peak: (r) => r.in_bps_peak,
  out_peak: (r) => r.out_bps_peak,
  last_seen: (r) => r.last_seen,
}

// BGP_PEER_COLS sorts a VRF's peer table by what each column shows. A
// peer with no AFI/SAFI, no description or no recorded state change
// has no value there, so it sorts last either way.
const BGP_PEER_COLS: SortColumns<BGPPeerRow> = {
  peer: (p) => p.peer_addr,
  remote_asn: (p) => p.peer_asn,
  state: (p) => p.state,
  afi_safi: (p) => (p.afi || p.safi ? `${p.afi || '?'}/${p.safi || '?'}` : null),
  description: (p) => p.peer_description || null,
  last_change: (p) => (isEpoch(p.last_change_at) ? null : new Date(p.last_change_at).getTime()),
}

const RAIL_WIDTH_KEY = 'flowscope.devices.railWidth'
const RAIL_WIDTH_DEFAULT = 280
const RAIL_WIDTH_MIN = 220
const RAIL_WIDTH_MAX = 480
// The device list folds down to a strip this wide that holds only the
// button unfolding it. Folding leaves the saved width above alone, so
// unfolding brings the rail back at the width the operator dragged it to.
const RAIL_COLLAPSED_KEY = 'flowscope.devices.railCollapsed'
const RAIL_COLLAPSED_WIDTH = 36
// RAIL_BODY_ID names the device list the rail's fold button controls.
const RAIL_BODY_ID = 'devices-rail-body'
// How many devices a rail group lists before its "show all" control.
const RAIL_GROUP_ROWS = 50
const NO_HEALTH_ROWS: ExporterHealthRow[] = []

// URL param holding the currently selected exporter on the Devices
// tab. Named "device" rather than "exporter" so it doesn't collide
// with the Flows-tab filter chip (which is also "exporter") — they
// can both live in the URL without trampling each other when the
// operator deep-links across tabs.
const DEVICE_PARAM = 'device'

function readDeviceFromURL(): string | null {
  if (typeof window === 'undefined') return null
  return new URLSearchParams(window.location.search).get(DEVICE_PARAM)
}

function writeDeviceToURL(exporter: string | null) {
  if (typeof window === 'undefined') return
  const sp = new URLSearchParams(window.location.search)
  if (exporter) {
    sp.set(DEVICE_PARAM, exporter)
  } else {
    sp.delete(DEVICE_PARAM)
  }
  // ?iface= names an interface of the device it arrived with: picking
  // another device, or none, drops it.
  sp.delete(DEVICE_IFACE_PARAM)
  // The Logs filter was typed for the device it was typed on. The
  // sub-tab itself (?dsub=logs) stays while a device is selected, so
  // picking another device from Logs shows that device's logs.
  sp.delete(DEVICE_LOG_SEV_PARAM)
  sp.delete(DEVICE_LOG_Q_PARAM)
  if (!exporter) sp.delete(DEVICE_SUB_PARAM)
  const qs = sp.toString()
  const next = qs ? `${window.location.pathname}?${qs}` : window.location.pathname
  if (window.location.pathname + window.location.search !== next) {
    window.history.replaceState({}, '', next)
  }
}

// ?iface=<ifindex> beside ?device= opens the device on its Interfaces
// sub-tab with that interface's chart open. The header search writes
// it; null when absent or not an ifindex.
function readIfaceFromURL(): number | null {
  if (typeof window === 'undefined') return null
  const v = new URLSearchParams(window.location.search).get(DEVICE_IFACE_PARAM)
  if (v === null || !/^\d{1,10}$/.test(v)) return null
  const n = Number(v)
  return n <= 0xffffffff ? n : null
}

// IfaceFocus is one request to show an interface of the selected
// device. Requests are told apart by identity, not by ifindex.
type IfaceFocus = { ifindex: number }

function readIfaceFocus(): IfaceFocus | null {
  const ifindex = readIfaceFromURL()
  return ifindex === null ? null : { ifindex }
}

// ?dsub=logs beside ?device= opens the device on its Logs sub-tab, so
// a reload or a shared link lands there with its filter (?dlsev=,
// ?dlq=). It is the only sub-tab in the address. Leaving Logs takes
// all three out.
function readLogsSubFromURL(): boolean {
  if (typeof window === 'undefined') return false
  return readDeviceSub(window.location.search) === 'logs'
}

function writeLogsSubToURL(on: boolean) {
  if (typeof window === 'undefined') return
  const next = window.location.pathname + withDeviceSub(window.location.search, on ? 'logs' : null)
  if (window.location.pathname + window.location.search !== next) {
    window.history.replaceState({}, '', next)
  }
}

function clearIfaceFromURL() {
  if (typeof window === 'undefined') return
  const sp = new URLSearchParams(window.location.search)
  if (!sp.has(DEVICE_IFACE_PARAM)) return
  sp.delete(DEVICE_IFACE_PARAM)
  const qs = sp.toString()
  window.history.replaceState({}, '', qs ? `${window.location.pathname}?${qs}` : window.location.pathname)
}

// ?discovered=1 shows the Discovered inbox in place of a device's
// detail, so a reload or a shared link lands on it.
const DISCOVERED_PARAM = 'discovered'

function readDiscoveredFromURL(): boolean {
  if (typeof window === 'undefined') return false
  return new URLSearchParams(window.location.search).get(DISCOVERED_PARAM) === '1'
}

function writeDiscoveredToURL(open: boolean) {
  if (typeof window === 'undefined') return
  const sp = new URLSearchParams(window.location.search)
  if (open) sp.set(DISCOVERED_PARAM, '1')
  else sp.delete(DISCOVERED_PARAM)
  const qs = sp.toString()
  const next = qs ? `${window.location.pathname}?${qs}` : window.location.pathname
  if (window.location.pathname + window.location.search !== next) {
    window.history.replaceState({}, '', next)
  }
}

// The Topology pane keeps its whole state in the address (lib/topology
// names the parameters), so a reload or a shared link shows the same
// map or trace.
function writeTopoToURL(state: TopoState) {
  if (typeof window === 'undefined') return
  const qs = withTopoState(window.location.search, state)
  const next = qs ? `${window.location.pathname}?${qs}` : window.location.pathname
  if (window.location.pathname + window.location.search !== next) {
    window.history.replaceState({}, '', next)
  }
}

function useResizableWidth(key: string, def: number, min: number, max: number) {
  const [width, setWidth] = useState<number>(() => {
    try {
      const saved = Number(localStorage.getItem(key))
      if (Number.isFinite(saved) && saved >= min && saved <= max) return saved
    } catch {
      // localStorage unavailable (private mode, SSR) — fall through to default
    }
    return def
  })
  useEffect(() => {
    try {
      localStorage.setItem(key, String(width))
    } catch {
      // ignore
    }
  }, [key, width])
  const onMouseDown = (e: React.MouseEvent) => {
    e.preventDefault()
    const startX = e.clientX
    const startW = width
    const onMove = (ev: MouseEvent) => {
      const next = Math.max(min, Math.min(max, startW + (ev.clientX - startX)))
      setWidth(next)
    }
    const onUp = () => {
      document.removeEventListener('mousemove', onMove)
      document.removeEventListener('mouseup', onUp)
      document.body.style.cursor = ''
      document.body.style.userSelect = ''
    }
    document.addEventListener('mousemove', onMove)
    document.addEventListener('mouseup', onUp)
    document.body.style.cursor = 'col-resize'
    document.body.style.userSelect = 'none'
  }
  return { width, onMouseDown }
}

// useRailCollapsed remembers whether the operator folded the device
// list away: "1" folded, "0" open. Open by default.
function useRailCollapsed() {
  const [collapsed, setCollapsed] = useState<boolean>(() => {
    try {
      return localStorage.getItem(RAIL_COLLAPSED_KEY) === '1'
    } catch {
      // localStorage unavailable (private mode, SSR) — start open
      return false
    }
  })
  useEffect(() => {
    try {
      localStorage.setItem(RAIL_COLLAPSED_KEY, collapsed ? '1' : '0')
    } catch {
      // ignore
    }
  }, [collapsed])
  return [collapsed, setCollapsed] as const
}

// TwoLine renders a primary value with a smaller, faint secondary
// underneath. Used everywhere the SNMP enrichment exposes a
// human-friendly name plus a stable identifier (sys_name + IP, or
// if_descr + if_alias). The wrapper applies `truncate` so wide
// values don't blow out narrow cells.
function TwoLine({
  primary,
  secondary,
  primaryClass = 'font-mono',
  secondaryClass = 'font-mono italic text-faint',
}: {
  primary: ReactNode
  secondary?: ReactNode
  primaryClass?: string
  secondaryClass?: string
}) {
  return (
    <div className="min-w-0 max-w-full">
      <div className={`${primaryClass} truncate`}>{primary}</div>
      {secondary && (
        <div className={`${secondaryClass} text-[10.5px] truncate`}>{secondary}</div>
      )}
    </div>
  )
}

// Devices tab — directory of exporters seen in flows on the left; on
// the right the fleet table of every device, until one is selected,
// then the feature view of that exporter with its sub-tabs (Summary /
// Interfaces / Neighbors / BGP / Logs / Flows). The Discovered inbox and the
// Topology pane take the right side when the address asks for them:
// topology first, then the inbox, then a device, then the fleet table.
export function Devices({
  range,
  rangeKey,
  onInvestigate,
  onTrace,
}: {
  range: TimeRange
  rangeKey: unknown
  // onInvestigate hands chips off to the host shell which navigates
  // to Flows → Investigate. Threaded through Feature so the per-device
  // surfaces (Interfaces tab, etc.) can launch an investigation
  // without owning tab state.
  onInvestigate?: (chips: Filter[]) => void
  // onTrace opens Topology → Trace for a flow, from the drill-down
  // drawer of the per-device Flows sub-tab.
  onTrace?: (q: TraceQuery) => void
}) {
  const apiRange = toApi(range)
  const list = useQuery({
    queryKey: ['devices', rangeKey],
    queryFn: () => api.devices(apiRange),
    refetchInterval: useLiveInterval(5000),
    placeholderData: keepPreviousData,
  })
  // Per-(exporter, source) freshness powers the source badges in the
  // left rail. We only need the rows themselves — last_seen drives the
  // active/stale decision, which is independent of the window length.
  const health = useQuery({
    queryKey: ['health-exporters', rangeKey],
    queryFn: () => api.healthExporters(apiRange),
    refetchInterval: useLiveInterval(10_000),
    placeholderData: keepPreviousData,
  })
  const devices = list.data?.devices ?? []
  // Device state is aged against the server's clock, from the same
  // response as the last_heard times.
  const serverTime = list.data?.server_time
  const serverNowMs = serverTime ? new Date(serverTime).getTime() : Date.now()
  const healthRows = health.data?.rows ?? []
  // Selected exporter lives in the URL (?device=<ip>) so a refresh or
  // a shared link restores the same detail view. The local mirror is
  // kept in sync via popstate (back/forward) and via the click handler
  // below, which writes the URL synchronously before any fetch fires
  // — render-on-state-change rule.
  const [selected, setSelectedState] = useState<string | null>(() => readDeviceFromURL())
  // Whether the Discovered inbox is showing instead of a device or the
  // fleet table.
  const [discoveredOpen, setDiscoveredOpenState] = useState<boolean>(() => readDiscoveredFromURL())
  // The interface ?iface= asks the selected device to show. The header
  // search arriving makes a new object, so picking the same interface
  // twice shows it again. Any other reason to read the address again
  // (back/forward, a device forgotten) keeps the object while the
  // interface is the same, and so leaves the list where it is.
  const [ifaceFocus, setIfaceFocus] = useState<IfaceFocus | null>(() => readIfaceFocus())
  // The Topology pane: showing when topo.view is set, in place of
  // everything else on the right.
  const [topo, setTopoState] = useState<TopoState>(() => readTopoState())
  useEffect(() => {
    const onPop = (e: PopStateEvent) => {
      setSelectedState(readDeviceFromURL())
      setDiscoveredOpenState(readDiscoveredFromURL())
      setTopoState(readTopoState())
      const next = readIfaceFocus()
      const asked = isSearchArrival(e)
      setIfaceFocus((prev) => (!asked && prev && next && prev.ifindex === next.ifindex ? prev : next))
    }
    window.addEventListener('popstate', onPop)
    return () => window.removeEventListener('popstate', onPop)
  }, [])
  const setSelected = useCallback((exporter: string | null) => {
    setSelectedState(exporter)
    // writeDeviceToURL drops ?iface= with the device it belonged to.
    setIfaceFocus(null)
    writeDeviceToURL(exporter)
  }, [])
  const clearIfaceFocus = useCallback(() => {
    setIfaceFocus(null)
    clearIfaceFromURL()
  }, [])
  const setDiscoveredOpen = useCallback((open: boolean) => {
    setDiscoveredOpenState(open)
    writeDiscoveredToURL(open)
  }, [])
  // State first, then the address: the pane redraws in the same paint
  // as the click.
  const setTopo = useCallback((next: TopoState) => {
    setTopoState(next)
    writeTopoToURL(next)
  }, [])
  // Leaving the pane takes all of its parameters out of the address,
  // the traced flow with them.
  const closeTopo = useCallback(() => {
    setTopoState(DEFAULT_TOPO_STATE)
    writeTopoToURL(DEFAULT_TOPO_STATE)
  }, [])
  // Clicking a device leaves the inbox and the topology.
  const selectDevice = useCallback(
    (exporter: string) => {
      closeTopo()
      setDiscoveredOpen(false)
      setSelected(exporter)
    },
    [closeTopo, setDiscoveredOpen, setSelected],
  )
  const openDiscovered = useCallback(() => {
    closeTopo()
    setDiscoveredOpen(true)
  }, [closeTopo, setDiscoveredOpen])
  // openTopology shows the map: centred on focus when one is given (a
  // device's "Show in topology"), the whole network
  // otherwise. The device and the inbox leave the address, so it names
  // one place.
  const openTopology = useCallback(
    (focus?: string) => {
      setDiscoveredOpen(false)
      setSelected(null)
      // Already open (the address is its state): keep the reach, the
      // toggle and the traced flow, and go to the map.
      const prev = readTopoState()
      setTopo(
        prev.view === null
          ? { ...DEFAULT_TOPO_STATE, view: 'map', focus: focus ?? null }
          : { ...prev, view: 'map', focus: focus ?? prev.focus },
      )
    },
    [setDiscoveredOpen, setSelected, setTopo],
  )
  const topoOpen = topo.view !== null
  // With no device selected and the inbox closed, the tab shows the
  // fleet table: every device, not one picked for the operator.
  const openFleet = useCallback(() => {
    closeTopo()
    setDiscoveredOpen(false)
    setSelected(null)
  }, [closeTopo, setDiscoveredOpen, setSelected])

  const rail = useResizableWidth(
    RAIL_WIDTH_KEY,
    RAIL_WIDTH_DEFAULT,
    RAIL_WIDTH_MIN,
    RAIL_WIDTH_MAX,
  )
  // Folding the rail only narrows its column: the Directory stays
  // mounted, so its filter text and folder state survive, and the
  // selection, ?device= and the saved width are untouched.
  const [railCollapsed, setRailCollapsed] = useRailCollapsed()

  return (
    <div
      className="grid h-full"
      style={{
        gridTemplateColumns: `${railCollapsed ? RAIL_COLLAPSED_WIDTH : rail.width}px 1fr`,
      }}
    >
      <Directory
        devices={devices}
        health={healthRows}
        selected={topoOpen || discoveredOpen ? null : selected}
        onSelect={selectDevice}
        discoveredOpen={!topoOpen && discoveredOpen}
        onOpenDiscovered={openDiscovered}
        topologyOpen={topoOpen}
        onOpenTopology={() => openTopology()}
        fleetOpen={!topoOpen && !discoveredOpen && selected === null}
        onOpenFleet={openFleet}
        loading={list.isLoading}
        error={list.error}
        healthError={health.error}
        range={range}
        serverNowMs={serverNowMs}
        onResizeStart={rail.onMouseDown}
        railCollapsed={railCollapsed}
        onRailCollapsedChange={setRailCollapsed}
      />
      {topoOpen ? (
        <TopologyPanel
          state={topo}
          onChange={setTopo}
          range={range}
          rangeKey={rangeKey}
          onOpenDevice={selectDevice}
        />
      ) : discoveredOpen ? (
        <DiscoveredPanel />
      ) : selected === null ? (
        <FleetTable
          devices={devices}
          loading={list.isLoading}
          error={list.error}
          serverNowMs={serverNowMs}
          health={healthRows}
          healthLoading={health.isLoading}
          healthError={health.error}
          range={range}
          onSelect={selectDevice}
        />
      ) : (
        <Feature
          exporter={selected}
          range={range}
          rangeKey={rangeKey}
          serverNowMs={serverNowMs}
          onInvestigate={onInvestigate}
          onTrace={onTrace}
          onShowTopology={openTopology}
          onOpenDevice={selectDevice}
          onBack={openFleet}
          ifaceFocus={ifaceFocus}
          onLeaveIface={clearIfaceFocus}
        />
      )}
    </div>
  )
}

/* --------------------------- Source badges --------------------------- */

// SourceKind enumerates the data-collection sources we badge in the
// directory. NetFlow v5 and v9 share the NETFLOW badge; IPFIX has its
// own, because that is the name the operator configured on the device.
type SourceKind = 'snmp' | 'sflow' | 'gnmi' | 'netflow' | 'ipfix'

// FRESH_SECONDS is the window in which a flow source is considered
// "active" for its badge: flow sources send every few seconds while
// there is traffic. SNMP is judged against the device's own walk
// interval instead (snmpFreshSeconds), which can be 15 minutes.
const FRESH_SECONDS = 300

function sourceKindFor(s: string): SourceKind | null {
  switch (s) {
    case 'sflow':
      return 'sflow'
    case 'gnmi':
      return 'gnmi'
    case 'netflow_v5':
    case 'netflow_v9':
      return 'netflow'
    case 'ipfix':
      return 'ipfix'
    default:
      return null
  }
}

// activeSourcesFor returns the set of active sources for one exporter.
// SNMP is active when last_walked is non-epoch and no older than two
// of the device's walk intervals (snmpFreshSeconds). Each flow source is active when at least one
// ExporterHealthRow for that exporter+source has last_seen inside the
// freshness window. last_walked is the latest poll whatever the page
// range, so it is measured from now; flow rows are windowed, so they
// are measured from refMs (the range end when pinned).
function activeSourcesFor(
  d: Device,
  health: ExporterHealthRow[],
  refMs: number,
): Set<SourceKind> {
  const out = new Set<SourceKind>()
  if (!isEpoch(d.last_walked) && secondsSince(d.last_walked) < snmpFreshSeconds(d.snmp_interval_sec)) {
    out.add('snmp')
  }
  for (const r of health) {
    if (r.exporter !== d.exporter) continue
    if (secondsSince(r.last_seen, refMs) >= FRESH_SECONDS) continue
    const k = sourceKindFor(r.source)
    if (k) out.add(k)
  }
  return out
}

const BADGE_ORDER: SourceKind[] = ['snmp', 'sflow', 'gnmi', 'netflow', 'ipfix']

const BADGE_TONE: Record<SourceKind, string> = {
  // SNMP is enrichment, not data — accent tone to differentiate it from
  // the flow-source pills.
  snmp: 'bg-accent-wash text-accent border-accent/40',
  // Counter-truth sources (sflow, gnmi) share the ok tone — both yield
  // authoritative bytes/sec rather than flow-derived approximations.
  sflow: 'bg-ok-wash text-ok border-ok/40',
  gnmi: 'bg-ok-wash text-ok border-ok/40',
  // NetFlow and IPFIX are flow-derived estimates: each has its own hue
  // (yellow, the chart blue) so the two tell apart, and neither is a state colour.
  netflow: 'bg-src-netflow-wash text-src-netflow border-src-netflow/40',
  ipfix: 'bg-src-ipfix-wash text-src-ipfix border-src-ipfix/40',
}

const BADGE_LABEL: Record<SourceKind, string> = {
  snmp: 'SNMP',
  sflow: 'SFLOW',
  gnmi: 'GNMI',
  netflow: 'NETFLOW',
  ipfix: 'IPFIX',
}

function SourceBadges({ sources }: { sources: Set<SourceKind> }) {
  const visible = BADGE_ORDER.filter((k) => sources.has(k))
  if (visible.length === 0) return null
  return (
    <div className="flex gap-1 mt-0.5">
      {visible.map((k) => (
        <span
          key={k}
          className={`font-mono text-[9.5px] leading-none uppercase tracking-[0.06em] px-1 py-px border ${BADGE_TONE[k]}`}
          data-testid={`source-badge-${k}`}
        >
          {BADGE_LABEL[k]}
        </span>
      ))}
    </div>
  )
}

/* ----------------------------- Directory ----------------------------- */

function Directory({
  devices,
  health,
  selected,
  onSelect,
  discoveredOpen,
  onOpenDiscovered,
  topologyOpen,
  onOpenTopology,
  fleetOpen,
  onOpenFleet,
  loading,
  error,
  healthError,
  range,
  serverNowMs,
  onResizeStart,
  railCollapsed,
  onRailCollapsedChange,
}: {
  devices: Device[]
  health: ExporterHealthRow[]
  selected: string | null
  onSelect: (e: string) => void
  // The Discovered inbox entry at the top of the rail.
  discoveredOpen: boolean
  onOpenDiscovered: () => void
  // The Topology entry beside it.
  topologyOpen: boolean
  onOpenTopology: () => void
  // The "All devices" entry: the fleet table, shown when no device is
  // selected.
  fleetOpen: boolean
  onOpenFleet: () => void
  loading: boolean
  error: Error | null
  healthError: Error | null
  range: TimeRange
  serverNowMs: number
  onResizeStart: (e: React.MouseEvent) => void
  // railCollapsed folds the rail to a strip holding only the button
  // that unfolds it.
  railCollapsed: boolean
  onRailCollapsedChange: (collapsed: boolean) => void
}) {
  const refMs = freshnessRefMs(range)
  const [filter, setFilter] = useState('')
  // Free-text filter matches the exporter IP, the SNMP sys_name, and
  // the sys_location (case-insensitive) so an operator can find a
  // device whether they remember the IP, the hostname, or the site
  // they put it at. Empty filter passes everything through.
  const needle = filter.trim().toLowerCase()
  const filtered = devices.filter((d) => {
    if (needle === '') return true
    if (d.exporter.toLowerCase().includes(needle)) return true
    if (d.sys_name && d.sys_name.toLowerCase().includes(needle)) return true
    if (d.sys_location && d.sys_location.toLowerCase().includes(needle)) return true
    return false
  })
  const groups = groupDevices(filtered)
  // Each row reads only its own device's loss rows: scanning the whole
  // list per row is devices × rows on every refresh.
  const healthByExporter = useMemo(() => {
    const out = new Map<string, ExporterHealthRow[]>()
    for (const r of health) {
      const list = out.get(r.exporter)
      if (list) list.push(r)
      else out.set(r.exporter, [r])
    }
    return out
  }, [health])
  // Groups the operator asked to see in full. A group lists its first
  // RAIL_GROUP_ROWS devices until then, so a site with hundreds of
  // devices does not put hundreds of rows in the rail; the filter box
  // above still searches every device.
  const [shownInFull, setShownInFull] = useState<Set<string>>(() => new Set())
  const toggleShowAll = useCallback((name: string) => {
    setShownInFull((prev) => {
      const next = new Set(prev)
      if (next.has(name)) next.delete(name)
      else next.add(name)
      return next
    })
  }, [])

  // Collapsed-group state is persisted in localStorage so the
  // operator's "I always close the lab folder" preference survives
  // refreshes. Default is "everything expanded" — we only ever
  // persist the collapsed set, so a brand-new folder for a brand-new
  // site shows up open.
  //
  // On first mount, if the selected device's group is collapsed in
  // persistence we drop it from the working set so the selection is
  // visible without the operator having to click. After that initial
  // hydration we leave the set alone — the operator can still
  // collapse the selected device's folder explicitly if they want.
  const [collapsed, setCollapsed] = useState<Set<string>>(() => {
    const persisted = loadCollapsedGroups()
    if (!selected) return persisted
    // Walk the device list once to find the selected device and the
    // name of the group it belongs to, then unset that name in the
    // persisted set if present. We don't depend on the `groups` const
    // because lazy initializers can't see render-scope locals.
    for (const d of devices) {
      if (d.exporter !== selected) continue
      const groupName = normalizeLocation(d.sys_location) ?? UNCATEGORIZED_LABEL
      if (persisted.has(groupName)) {
        const next = new Set(persisted)
        next.delete(groupName)
        return next
      }
      break
    }
    return persisted
  })
  useEffect(() => {
    saveCollapsedGroups(collapsed)
  }, [collapsed])
  // Senders waiting under Discovered, for the dot on the folded rail,
  // where the Discovered entry and its count are not shown. The same
  // cache entry as that entry reads.
  const pendingSenders = useDiscovered('pending', 0).data?.pending_total ?? 0

  // Cross-tab navigation (Neighbors → click a neighbor) can change
  // the selection to a device in a collapsed group after mount; the
  // lazy initializer above only handles first-paint. Watch for the
  // selected device's group name to change and pull it out of the
  // collapsed set when it does. One frame of flicker is acceptable —
  // common-path selection clicks already happen on visible rows.
  const selectedGroupName = selected
    ? groups.find((g) => g.devices.some((d) => d.exporter === selected))?.name
    : undefined
  useEffect(() => {
    if (!selectedGroupName) return
    setCollapsed((prev) => {
      if (!prev.has(selectedGroupName)) return prev
      const next = new Set(prev)
      next.delete(selectedGroupName)
      return next
    })
  }, [selectedGroupName])

  // When a filter is active, any group with matches force-expands so
  // the operator can see what they searched for without one extra
  // click per folder.
  const filterActive = needle !== ''

  const toggleGroup = useCallback((name: string) => {
    // Render-on-state-change rule: state flips immediately on click,
    // before any side effects (the localStorage write below is in an
    // effect, not in the handler).
    setCollapsed((prev) => {
      const next = new Set(prev)
      if (next.has(name)) {
        next.delete(name)
      } else {
        next.add(name)
      }
      return next
    })
  }, [])

  return (
    <aside
      data-testid="devices-rail"
      data-collapsed={railCollapsed ? 'true' : 'false'}
      className="relative border-r border-line bg-surface flex flex-col overflow-hidden"
    >
      {/* Folded, this header is the whole strip. The fold button stays
          one element in both states (only the input before it comes
          and goes), so keyboard focus stays on it as the rail folds
          and unfolds. */}
      <div
        className={
          railCollapsed
            ? 'py-3 border-b border-line flex justify-center'
            : 'p-3 border-b border-line flex items-center gap-2'
        }
      >
        {!railCollapsed && (
          <input
            placeholder="filter exporters…"
            aria-label="Filter the device list by name, address or location"
            data-testid="devices-rail-filter"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
            className="flex-1 min-w-0 h-7 px-2 bg-ink border border-line text-[12.5px] outline-none focus:border-accent"
          />
        )}
        <button
          type="button"
          onClick={() => onRailCollapsedChange(!railCollapsed)}
          title={
            railCollapsed
              ? error || healthError
                ? 'Expand device list (it has an error to show)'
                : pendingSenders > 0
                  ? 'Expand device list (senders are waiting under Discovered)'
                  : 'Expand device list'
              : 'Collapse device list'
          }
          aria-label={railCollapsed ? 'Expand device list' : 'Collapse device list'}
          aria-expanded={!railCollapsed}
          aria-controls={railCollapsed ? undefined : RAIL_BODY_ID}
          data-testid={railCollapsed ? 'devices-rail-expand' : 'devices-rail-collapse'}
          className="relative h-7 w-7 shrink-0 flex items-center justify-center border border-line bg-ink font-mono text-[11px] text-faint hover:text-text focus-visible:text-text focus-visible:border-accent"
        >
          <span aria-hidden>{railCollapsed ? '»' : '«'}</span>
          {railCollapsed && (error || healthError) && (
            <span aria-hidden className="absolute top-0.5 right-0.5 h-1.5 w-1.5 rounded-full bg-crit" data-testid="devices-rail-error-dot" />
          )}
          {railCollapsed && pendingSenders > 0 && (
            <span aria-hidden className="absolute top-0.5 left-0.5 h-1.5 w-1.5 rounded-full bg-warn" data-testid="devices-rail-pending-dot" />
          )}
        </button>
      </div>
      {!railCollapsed && (
        <div id={RAIL_BODY_ID} className="overflow-auto">
          <button
            type="button"
            onClick={onOpenFleet}
            data-testid="devices-rail-fleet"
            aria-pressed={fleetOpen}
            title="Every device in one table"
            className={`w-full text-left px-3 py-2 border-b border-line flex items-center gap-2 font-mono text-[12px] hover:bg-hover ${
              fleetOpen ? 'bg-accent-wash' : ''
            }`}
          >
            <span>All devices</span>
            <span className="ml-auto text-faint text-[10.5px] tabular">
              {loading || (error && devices.length === 0) ? '' : fmt.num(devices.length)}
            </span>
          </button>
          {/* Topology is about every device, so it sits under "All
              devices" and not under the inbox. */}
          <TopologyRailEntry active={topologyOpen} onOpen={onOpenTopology} />
          <DiscoveredRailEntry active={discoveredOpen} onOpen={onOpenDiscovered} />
          <div className="px-3 py-2 text-[10px] uppercase tracking-[0.16em] font-mono text-faint flex justify-between">
            <span>exporters</span>
            <span>
              {loading ? '…' : error && devices.length === 0 ? '—' : `${filtered.length}/${devices.length}`}
            </span>
          </div>
          {/* A failed list fetch must never read as "no exporters". Rows
              from the last good fetch (if any) stay below for navigation. */}
          {error && (
            <div className="px-3 py-2 text-[12px] font-mono text-crit break-words">
              error · {error.message}
              {devices.length > 0 && <span className="text-faint"> · showing last loaded list</span>}
            </div>
          )}
          {healthError && (
            <div className="px-3 py-2 text-[11px] font-mono text-crit break-words">
              source badges unavailable · {healthError.message}
            </div>
          )}
          {filtered.length === 0 && !loading && (devices.length > 0 || !error) && (
            <div data-testid="devices-empty" className="px-3 py-6 text-[12px] font-mono text-dim">
              {devices.length === 0
                ? 'no exporters seen in window'
                : 'no matches'}
            </div>
          )}
          {groups.map((g) => {
            // Filter forces a group open when it has matches so the
            // operator never has to expand a folder to see what they
            // typed. Otherwise respect the persisted collapsed set —
            // the initial state of which already excludes the selected
            // device's group, so the highlight is visible on mount.
            const isCollapsed = !filterActive && collapsed.has(g.name)
            return (
              <DirectoryGroup
                key={g.slug}
                group={g}
                collapsed={isCollapsed}
                onToggle={() => toggleGroup(g.name)}
                selected={selected}
                onSelect={onSelect}
                seconds={rangeSeconds(range)}
                showAll={shownInFull.has(g.name)}
                onToggleShowAll={() => toggleShowAll(g.name)}
                health={healthByExporter}
                refMs={refMs}
                serverNowMs={serverNowMs}
              />
            )
          })}
        </div>
      )}
      {/* Folded, the strip has a fixed width: no drag handle. */}
      {!railCollapsed && (
        <div
          role="separator"
          aria-label="Resize directory"
          aria-orientation="vertical"
          onMouseDown={onResizeStart}
          className="absolute top-0 right-0 h-full w-1.5 -mr-[3px] cursor-col-resize z-10 group"
        >
          <div className="h-full w-px ml-auto bg-line group-hover:bg-accent group-active:bg-accent transition-colors" />
        </div>
      )}
    </aside>
  )
}

// DirectoryGroup is one collapsible folder in the left-rail directory.
// Header shows caret + location name + count badge; click anywhere on
// the header to toggle. Selection / hover styling on rows is
// unchanged from the flat-list era so existing Playwright selectors
// (data-testid="device-row") and operator muscle memory keep working.
function DirectoryGroup({
  group,
  collapsed,
  onToggle,
  showAll,
  onToggleShowAll,
  selected,
  onSelect,
  seconds,
  health,
  refMs,
  serverNowMs,
}: {
  group: DeviceGroup
  collapsed: boolean
  onToggle: () => void
  // showAll lists every device of a group larger than RAIL_GROUP_ROWS.
  showAll: boolean
  onToggleShowAll: () => void
  selected: string | null
  onSelect: (exporter: string) => void
  seconds: number
  // Loss rows by exporter.
  health: Map<string, ExporterHealthRow[]>
  refMs: number
  serverNowMs: number
}) {
  const capped = group.devices.length > RAIL_GROUP_ROWS
  let listed = group.devices
  if (capped && !showAll) {
    listed = group.devices.slice(0, RAIL_GROUP_ROWS)
    // The selected device stays in view when it is past the cut.
    const sel = selected ? group.devices.find((d) => d.exporter === selected) : undefined
    if (sel && !listed.includes(sel)) listed = [...listed, sel]
  }
  return (
    <div data-testid={`devices-group-${group.slug}`}>
      <button
        type="button"
        onClick={onToggle}
        aria-expanded={!collapsed}
        title={group.name}
        data-testid={`devices-group-header-${group.slug}`}
        className="w-full text-left px-3 py-1.5 border-b border-line-soft bg-ink hover:bg-hover flex items-center gap-2"
      >
        <span
          aria-hidden
          className="font-mono text-[10px] text-faint w-3 shrink-0 text-center"
        >
          {collapsed ? '▸' : '▾'}
        </span>
        <span
          className={`font-mono text-[11px] uppercase tracking-[0.08em] truncate min-w-0 flex-1 ${
            group.isUncategorized ? 'text-faint' : 'text-dim'
          }`}
        >
          {group.name}
        </span>
        <span className="ml-auto font-mono text-[10.5px] text-faint tabular shrink-0">
          {group.devices.length}
        </span>
      </button>
      {!collapsed &&
        listed.map((d) => (
          <DirectoryRow
            key={d.exporter}
            d={d}
            active={d.exporter === selected}
            onSelect={() => onSelect(d.exporter)}
            seconds={seconds}
            health={health.get(d.exporter) ?? NO_HEALTH_ROWS}
            refMs={refMs}
            serverNowMs={serverNowMs}
          />
        ))}
      {!collapsed && capped && (
        <button
          type="button"
          onClick={onToggleShowAll}
          aria-expanded={showAll}
          data-testid={`devices-group-show-all-${group.slug}`}
          className="w-full text-left px-3 py-1.5 border-b border-line-soft font-mono text-[11px] text-accent hover:bg-hover"
        >
          {showAll
            ? `show first ${RAIL_GROUP_ROWS}`
            : `show all ${fmt.num(group.devices.length)}`}
        </button>
      )}
    </div>
  )
}

function DirectoryRow({
  d,
  active,
  onSelect,
  seconds,
  health,
  refMs,
  serverNowMs,
}: {
  d: Device
  active: boolean
  onSelect: () => void
  seconds: number
  health: ExporterHealthRow[]
  refMs: number
  serverNowMs: number
}) {
  // sources is the set of fresh data-collection sources for this
  // device (SNMP and per-flow-source). The green dot lights up when
  // any source is fresh — flows OR SNMP, per operator request — so an
  // SNMP-only device that's actively polled looks just as "alive" as a
  // device pumping NetFlow. Badges below the hostname mirror the set
  // so the operator can tell at a glance what we're collecting.
  const sources = activeSourcesFor(d, health, refMs)
  const anyActive = sources.size > 0
  // With no fresh source the dot follows the shared device state: down
  // is red, never heard from is neutral, and heard from within the
  // reporting window but past the sources' freshness is amber.
  const state = deviceState(d.last_heard, serverNowMs)
  const dot = anyActive
    ? 'bg-ok'
    : state.kind === 'snmp_only'
      ? 'bg-faint'
      : state.kind === 'reporting'
        ? 'bg-warn'
        : 'bg-crit'
  const lbl = labelExporter(d)
  return (
    <button
      onClick={onSelect}
      data-testid="device-row"
      className={`w-full text-left px-3 py-2 border-b border-line-soft flex items-start gap-3 hover:bg-hover ${
        active ? 'bg-accent-wash' : ''
      }`}
    >
      <span
        className={`w-1.5 h-1.5 rounded-full ${dot} shrink-0 mt-1.5`}
        title={
          anyActive
            ? `active · ${[...sources].map((s) => s.toUpperCase()).join(' · ')}`
            : state.kind === 'down' && d.last_heard
              ? `${DEVICE_STATE_LABEL.down} · last heard ${fmt.time(d.last_heard)}`
              : state.kind === 'snmp_only'
                ? `${DEVICE_STATE_LABEL.snmp_only} · never heard from`
                : undefined
        }
      />
      <div className="min-w-0 flex-1">
        <div className="font-mono text-[12.5px] truncate">{lbl.primary}</div>
        <SourceBadges sources={sources} />
        {lbl.secondary && (
          <div className="font-mono text-[10.5px] text-faint truncate mt-0.5">{lbl.secondary}</div>
        )}
      </div>
      <span className="ml-auto font-mono text-[10.5px] text-faint shrink-0 tabular mt-0.5">
        {isEpoch(d.last_seen) ? '—' : fmt.bps((d.bytes * 8) / Math.max(1, seconds))}
      </span>
    </button>
  )
}

/* ----------------------------- Feature view ----------------------------- */

type SubTab = 'summary' | 'interfaces' | 'flows' | 'neighbors' | 'bgp' | 'logs'

function Feature({
  exporter,
  range,
  rangeKey,
  serverNowMs,
  onInvestigate,
  onTrace,
  onShowTopology,
  onOpenDevice,
  onBack,
  ifaceFocus,
  onLeaveIface,
}: {
  exporter: string | null
  range: TimeRange
  rangeKey: unknown
  serverNowMs: number
  onInvestigate?: (chips: Filter[]) => void
  onTrace?: (q: TraceQuery) => void
  // onShowTopology opens the topology map centred on a device.
  onShowTopology: (exporter: string) => void
  // onOpenDevice opens another device's page.
  onOpenDevice: (exporter: string) => void
  // onBack returns to the fleet table.
  onBack: () => void
  // ifaceFocus is the interface ?iface= asks for; onLeaveIface drops
  // it once the operator moves to another sub-tab.
  ifaceFocus: IfaceFocus | null
  onLeaveIface: () => void
}) {
  // An interface asked for wins over ?dsub=logs.
  const [sub, setSub] = useState<SubTab>(() =>
    ifaceFocus ? 'interfaces' : readLogsSubFromURL() ? 'logs' : 'summary',
  )
  // A new request for an interface (the header search, while a device
  // is already open) switches to the Interfaces sub-tab in the same
  // render, not one paint later.
  const [seenFocus, setSeenFocus] = useState(ifaceFocus)
  if (ifaceFocus !== seenFocus) {
    setSeenFocus(ifaceFocus)
    if (ifaceFocus) setSub('interfaces')
  }
  // Shown on Interfaces because an interface was asked for, the
  // address must not still say Logs.
  useEffect(() => {
    if (ifaceFocus) writeLogsSubToURL(false)
  }, [ifaceFocus])
  // Back/forward, or anything else that announces a new address: go to
  // Logs when it says so, and leave Logs when it no longer does. The
  // other sub-tabs are not in the address and stay as they are.
  useEffect(() => {
    const onPop = () => {
      const logs = readLogsSubFromURL() && readIfaceFromURL() === null
      setSub((prev) => (logs ? 'logs' : prev === 'logs' ? 'summary' : prev))
    }
    window.addEventListener('popstate', onPop)
    return () => window.removeEventListener('popstate', onPop)
  }, [])
  const changeSub = (next: SubTab) => {
    setSub(next)
    if (next !== 'interfaces' && ifaceFocus) onLeaveIface()
    // Only Logs is in the address; leaving it takes its filter along.
    writeLogsSubToURL(next === 'logs')
  }
  // Reuse the same query key FeatureHeader uses so TanStack dedupes —
  // we just want the SNMP sys_name, if it's been walked, to label the
  // exporter chip when the operator deep-links into Flows.
  const inv = useQuery({
    queryKey: ['device-inventory', exporter ?? ''],
    queryFn: () => api.deviceInventory(exporter as string),
    enabled: !!exporter,
    refetchInterval: useLiveInterval(30_000),
  })
  if (!exporter) {
    return (
      <div className="p-8 text-dim font-mono text-[13px]">
        Select an exporter from the directory.
      </div>
    )
  }
  // Always non-empty: falls back to the IP, so the chip never flashes
  // an empty label on click while the inventory query is in flight.
  const exporterLabel = inv.data?.sys_name || exporter
  return (
    <article className="overflow-auto">
      <FeatureHeader
        exporter={exporter}
        range={range}
        rangeKey={rangeKey}
        serverNowMs={serverNowMs}
        onBack={onBack}
      />
      <SubTabs active={sub} onChange={changeSub} />
      <div>
        {sub === 'summary' && <SummaryTab exporter={exporter} range={range} rangeKey={rangeKey} />}
        {sub === 'interfaces' && (
          <InterfacesTab
            exporter={exporter}
            exporterLabel={exporterLabel}
            range={range}
            rangeKey={rangeKey}
            onInvestigate={onInvestigate}
            focus={ifaceFocus}
          />
        )}
        {sub === 'flows' && (
          <FlowsTab
            exporter={exporter}
            exporterLabel={exporterLabel}
            range={range}
            rangeKey={rangeKey}
            onTrace={onTrace}
          />
        )}
        {sub === 'neighbors' && (
          <NeighborsTab exporter={exporter} onShowTopology={onShowTopology} onOpenDevice={onOpenDevice} />
        )}
        {sub === 'bgp' && <BGPTab exporter={exporter} />}
        {/* Keyed by device: another device starts with no filter, no
            older pages and nothing expanded. Mounted only as the active
            sub-tab, so nothing asks for logs anywhere else. */}
        {sub === 'logs' && (
          <LogsTab key={exporter} exporter={exporter} range={range} rangeKey={rangeKey} />
        )}
      </div>
    </article>
  )
}

function FeatureHeader({
  exporter,
  range,
  rangeKey,
  serverNowMs,
  onBack,
}: {
  exporter: string
  range: TimeRange
  rangeKey: unknown
  serverNowMs: number
  onBack: () => void
}) {
  const apiRange = toApi(range)
  const q = useQuery({
    queryKey: ['device', exporter, rangeKey],
    queryFn: () => api.device(exporter, apiRange),
    refetchInterval: useLiveInterval(5000),
    // Keep the previous window while a new range loads; never show
    // another exporter's data under this one.
    placeholderData: (prev, prevQuery) =>
      prevQuery?.queryKey[1] === exporter ? prev : undefined,
  })
  const inv = useQuery({
    queryKey: ['device-inventory', exporter],
    // 404 is expected before the snmp service has walked this exporter;
    // api.deviceInventory resolves it to null so the UI shows the "no SNMP
    // yet" copy. Any other failure is an error and is shown as one.
    queryFn: () => api.deviceInventory(exporter),
    refetchInterval: useLiveInterval(30_000),
  })
  const d = q.data
  const i = inv.data ?? undefined
  // discovered = no flow records inside the active time window, so
  // the flow-derived first/last seen times have nothing to show.
  const discovered = d ? isEpoch(d.last_seen) : false
  // The status is the shared device state (lib/deviceState), the same
  // as on Overview: from last_heard, whatever the selected range.
  const state = d ? deviceState(d.last_heard, serverNowMs) : undefined
  // A failed or in-flight fetch is never "down". 404 = the api has no
  // record of this address.
  const notFound = q.error instanceof HttpError && q.error.status === 404
  const status = q.error
    ? notFound
      ? 'not found'
      : 'fetch error'
    : !state
      ? 'loading'
      : DEVICE_STATE_LABEL[state.kind]
  const tone = q.error
    ? notFound
      ? 'text-faint'
      : 'text-crit'
    : state?.kind === 'reporting'
      ? 'text-ok'
      : state?.kind === 'down'
        ? 'text-crit'
        : 'text-faint'
  const headline = i?.sys_name || exporter
  return (
    <header className="px-6 pt-6 pb-4 border-b border-line bg-surface">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[10.5px] uppercase tracking-[0.1em] font-semibold text-dim mb-1">
        <button
          type="button"
          onClick={onBack}
          data-testid="device-back"
          title="Back to the table of every device"
          className="font-mono text-[10.5px] uppercase tracking-[0.1em] text-accent hover:underline"
        >
          ← all devices
        </button>
        <span className={tone} title={q.error?.message}>● {status}</span>
        {q.error && !notFound && (
          <span className="font-mono text-[10.5px] text-crit normal-case tracking-[0.02em] truncate max-w-[60ch]">
            {q.error.message}
          </span>
        )}
        <span className="font-mono text-[10.5px] text-faint normal-case tracking-[0.02em]">
          last seen {d && !discovered ? fmt.clock(d.last_seen) : '—'}
        </span>
        <WalkNowButton exporter={exporter} />
        <DeviceAlertsLink exporter={exporter} />
        {i && (
          <span className="font-mono text-[10.5px] text-faint normal-case tracking-[0.02em]">
            snmp {fmt.clock(i.polled_at)}
          </span>
        )}
        {/* Keyed by exporter so a refusal shown for one device does not
            follow the operator to the next. */}
        {!notFound && <ForgetDeviceButton key={exporter} exporter={exporter} name={headline} />}
      </div>
      <h1 className="font-mono text-[26px] font-semibold tracking-tight text-text leading-[1.1]">
        {headline}
        {i?.sys_name && (
          <span className="font-mono text-[14px] font-normal text-faint ml-3">
            {exporter}
          </span>
        )}
      </h1>
      <p className="text-[13.5px] text-dim mt-1.5 max-w-[78ch] leading-[1.5]">
        {inv.error ? (
          <span className="text-crit font-mono text-[12px]">
            SNMP inventory unavailable · {inv.error.message}
          </span>
        ) : inv.isLoading ? (
          <span className="text-faint">loading SNMP inventory…</span>
        ) : i ? (
          <>
            <span className="text-text">{shortDescr(i.sys_descr)}</span>
            {i.sys_location && (
              <>
                {' · '}
                <span>{i.sys_location}</span>
              </>
            )}
            {' · uptime '}
            <span className="text-text">{formatUptime(i.sys_uptime_ms)}</span>
            {d?.iface_count ? (
              <>
                {' · '}
                <span className="text-text font-medium">
                  {fmt.num(d.iface_count)} interface{d.iface_count === 1 ? '' : 's'}
                </span>
              </>
            ) : null}
            .
          </>
        ) : (
          <>
            Exporter inferred from observed flow records. SNMP has not yet walked
            this device — the snmp service polls every 60s once an exporter
            shows up in flows.
          </>
        )}
      </p>
      <SpecRow d={d} i={i} range={range} />
    </header>
  )
}

// DeviceAlertsLink is "N open alerts" on a device's header, a link to
// the Alerts tab narrowed to this device (?alerts_device=). The count
// is of the open and acknowledged alerts, from the list Overview and
// the fleet table already poll; the link is there with none, since the
// device's closed alerts are on the other side of it too.
function DeviceAlertsLink({ exporter }: { exporter: string }) {
  const q = useQuery({
    queryKey: ['alerts', 'list', 'unresolved'],
    queryFn: () => api.alerts(),
    refetchInterval: 5000,
  })
  const n = q.data ? q.data.alerts.filter((a) => a.exporter === exporter).length : null
  const href = window.location.pathname + alertsSearch(window.location.search, { device: exporter })
  return (
    <a
      href={href}
      data-testid="device-alerts-link"
      data-count={n ?? ''}
      title="The alerts about this device, in the Alerts tab"
      onClick={(e) => {
        if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return
        e.preventDefault()
        openAlerts({ device: exporter })
      }}
      className={`font-mono text-[10.5px] normal-case tracking-[0.02em] hover:underline ${
        n ? 'text-crit' : 'text-accent'
      }`}
    >
      {n === null ? 'alerts' : n === 0 ? 'no open alerts' : `${fmt.num(n)} open alert${n === 1 ? '' : 's'}`} →
    </a>
  )
}

// WalkNowButton enqueues an operator-triggered SNMP walk for this
// exporter and animates the queued → walking → fresh transition next
// to "last seen" in the FeatureHeader. The backend already supports
// POST /api/devices/{exporter}/snmp/walk; this just exposes it where
// an operator staring at a device would expect it (instead of buried
// in Settings → SNMP).
//
// State machine:
//   idle    → button reads "walk now"
//   queued  → button reads "queued · scanning"; ~30s window during
//             which we proactively re-fetch inventory + resources so
//             the new polled_at appears as soon as the walk lands.
//   error   → button reads "walk failed", auto-resets in 4s
function WalkNowButton({ exporter }: { exporter: string }) {
  const qc = useQueryClient()
  const [state, setState] = useState<'idle' | 'queued' | 'error'>('idle')
  const [errMsg, setErrMsg] = useState<string>('')
  const runWalk = async () => {
    setState('queued')
    setErrMsg('')
    try {
      await api.requestSnmpWalk(exporter)
    } catch (err) {
      setErrMsg(err instanceof Error ? err.message : String(err))
      setState('error')
      setTimeout(() => setState('idle'), 8000)
      return
    }
    // Trigger a few invalidations spaced over ~30s so the fresh
    // polled_at, inventory, and resource samples flow into the UI as
    // soon as the snmp service finishes the walk.
    const refresh = () => {
      qc.invalidateQueries({ queryKey: ['device-inventory', exporter] })
      qc.invalidateQueries({ queryKey: ['device-resources', exporter] })
    }
    const t1 = setTimeout(refresh, 5_000)
    const t2 = setTimeout(refresh, 15_000)
    const t3 = setTimeout(() => {
      refresh()
      setState('idle')
    }, 30_000)
    // Best-effort cleanup; if the user navigates away the stale
    // timers just no-op against an unmounted React tree.
    return () => {
      clearTimeout(t1)
      clearTimeout(t2)
      clearTimeout(t3)
    }
  }
  const label =
    state === 'queued'
      ? 'queued · scanning'
      : state === 'error'
        ? 'walk failed'
        : 'walk now'
  const tone =
    state === 'queued'
      ? 'border-accent text-accent'
      : state === 'error'
        ? 'border-crit text-crit'
        : 'border-line text-dim hover:border-accent hover:text-text'
  return (
    <button
      type="button"
      onClick={runWalk}
      disabled={state === 'queued'}
      aria-label="Trigger an SNMP walk on this exporter"
      title={state === 'error' && errMsg ? errMsg : undefined}
      data-testid="walk-now-button"
      className={`font-mono text-[10px] uppercase tracking-[0.1em] px-2 py-0.5 border ${tone} disabled:cursor-wait`}
    >
      {label}
    </button>
  )
}

// ForgetDeviceButton removes a device that is gone for good: the api
// deletes its SNMP credential (so walks stop), and hides it from the
// Devices list until it is heard from again or a credential is bound
// to it. Flow history is kept, but the flow screens leave it out for as
// long as the device is hidden. It asks first, in the app's own dialog.
//
// The dialog has two ways to go ahead. "Forget" lasts until the device
// sends again, so the server refuses it for one that is still
// reporting. "Forget and ignore" also ignores the device: ingest drops
// what it sends and it stays out of the list until someone stops
// ignoring it under Discovered, so it works on a live device too.
//
// On success the device leaves the cached lists at once and the
// selection clears, so the page goes to the fleet table, without the
// device and without waiting for a refetch. A refusal (409: the device
// is still reporting) or a
// failure is shown beside the button in the server's words.
function ForgetDeviceButton({ exporter, name }: { exporter: string; name: string }) {
  const qc = useQueryClient()
  const choose = useAppChoice()
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  // In approval mode a forgotten device that sends again is pending,
  // not listed, and the dialog says so. The Discovered list carries the
  // current mode; until it loads, the mode the page loaded with stands.
  const approval = (useDiscovered('pending', 0).data?.mode ?? getConfig().new_devices) === 'approval'
  const run = async () => {
    setErr('')
    const choice = await choose({
      title: `Forget ${name}?`,
      body: (
        <>
          FlowScope deletes this device's SNMP credential, stops walking it, and removes it from the
          Devices list. Its flow history is kept, but is left out of Overview and Flows until the
          device is back.
          <br />
          <br />
          {approval
            ? 'If it sends flows or counters again it waits under Devices → Discovered until you add it. Adding an SNMP credential for it brings it back.'
            : 'It comes back by itself if it sends flows or counters again, or when you add an SNMP credential for it.'}
          <br />
          <br />
          Forget and ignore also stops storing what it sends, so it stays gone even if it is still
          sending. You can stop ignoring it later under Devices → Discovered.
        </>
      ),
      confirmLabel: 'Forget this device',
      altLabel: 'Forget and ignore',
      tone: 'crit',
    })
    if (choice === 'cancel') return
    setBusy(true)
    try {
      await api.forgetDevice(exporter, { ignore: choice === 'alt' })
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e))
      setBusy(false)
      return
    }
    // A list fetched before the forget must not put the device back.
    await qc.cancelQueries({ queryKey: ['devices'] })
    qc.setQueriesData<{ count: number; devices: Device[]; window: string }>(
      { queryKey: ['devices'] },
      (old) => {
        if (!old || !Array.isArray(old.devices)) return old
        const devices = old.devices.filter((d) => d.exporter !== exporter)
        return { ...old, devices, count: devices.length }
      },
    )
    // Clear ?device= and tell the page, which then shows the fleet
    // table. Only if this device is still the one selected: the
    // operator may have clicked another while the request was out.
    if (readDeviceFromURL() === exporter) {
      writeDeviceToURL(null)
      window.dispatchEvent(new PopStateEvent('popstate'))
    }
    // Everything, not only the device lists: the Overview and Flows
    // queries leave a hidden device out, and on a frozen time range
    // nothing else would refetch them.
    void qc.invalidateQueries()
  }
  return (
    <>
      <button
        type="button"
        onClick={run}
        disabled={busy}
        data-testid="forget-device-button"
        title={
          approval
            ? 'Remove this device from FlowScope: delete its SNMP credential and hide it until it reports again and is added'
            : 'Remove this device from FlowScope: delete its SNMP credential and hide it until it reports again'
        }
        className="ml-auto font-mono text-[10px] uppercase tracking-[0.1em] px-2 py-0.5 border border-line text-dim hover:border-crit hover:text-crit disabled:cursor-wait"
      >
        {busy ? 'forgetting…' : 'forget this device'}
      </button>
      {err && (
        <span
          role="alert"
          data-testid="forget-device-error"
          className="basis-full font-mono text-[11px] text-crit normal-case tracking-[0.02em] font-normal"
        >
          {err}
        </span>
      )}
    </>
  )
}

function SpecRow({ d, i, range }: { d?: Device; i?: DeviceInventory; range: TimeRange }) {
  const seconds = Math.max(1, rangeSeconds(range))
  const winLabel = rangeLabel(range)
  const cells: { k: string; v: string; mono?: boolean }[] = [
    { k: 'address', v: d?.exporter ?? '—', mono: true },
    { k: 'model', v: i ? formatModel(i.sys_object_id, i.sys_descr) : '—' },
    { k: 'snmp ifaces', v: i ? fmt.num(i.iface_count) : '—', mono: true },
    { k: 'known ifaces', v: d ? fmt.num(d.iface_count) : '—', mono: true },
    { k: `volume · ${winLabel}`, v: d ? fmt.bytes(d.bytes) : '—' },
    { k: 'avg rate', v: d ? fmt.bps((d.bytes * 8) / seconds) : '—' },
  ]
  return (
    <div className="grid grid-cols-3 md:grid-cols-6 mt-4 border-t border-l border-line">
      {cells.map((c, i) => (
        <div
          key={i}
          className="px-3 py-2.5 border-r border-b border-line min-w-0 overflow-hidden"
        >
          <div className="text-[10px] uppercase tracking-[0.1em] text-faint font-semibold mb-0.5">
            {c.k}
          </div>
          <div
            title={c.v}
            className={`text-[14px] tabular text-text truncate ${c.mono ? 'font-mono' : ''}`}
          >
            {c.v}
          </div>
        </div>
      ))}
    </div>
  )
}

function SubTabs({ active, onChange }: { active: SubTab; onChange: (s: SubTab) => void }) {
  return (
    <div className="flex border-b border-line bg-ink">
      <Tab id="summary" active={active} onChange={onChange}>Summary</Tab>
      <Tab id="interfaces" active={active} onChange={onChange}>Interfaces</Tab>
      <Tab id="neighbors" active={active} onChange={onChange}>Neighbors</Tab>
      <Tab id="bgp" active={active} onChange={onChange}>BGP</Tab>
      <Tab id="logs" active={active} onChange={onChange}>Logs</Tab>
      <Tab id="flows" active={active} onChange={onChange}>Flows</Tab>
    </div>
  )
}

// NeighborsTab is the Devices → Neighbors sub-tab: the per-device
// adjacency list with one row per LLDP/CDP neighbor. The local
// "Section" wrapper keeps the panel chrome consistent with the
// Summary tab's sections.
function NeighborsTab({
  exporter,
  onShowTopology,
  onOpenDevice,
}: {
  exporter: string
  onShowTopology: (exporter: string) => void
  onOpenDevice: (exporter: string) => void
}) {
  return (
    <div className="px-6 py-5 space-y-5">
      <Section title="Neighbors" sub="per-port adjacency" right="SOURCE · SNMP">
        {/* A real link, so it opens in a new tab too; a plain click
            stays in the page. */}
        <a
          href={topologyHref({ focus: exporter })}
          data-testid="neighbors-show-topology"
          onClick={(e) => {
            if (!isPlainClick(e)) return
            e.preventDefault()
            onShowTopology(exporter)
          }}
          className="inline-block mb-2 font-mono text-[11px] px-2 py-1 border border-line text-dim hover:border-accent hover:text-text"
        >
          Show in topology →
        </a>
        <NeighborsTable exporter={exporter} onOpenDevice={onOpenDevice} />
      </Section>
    </div>
  )
}

/* ----------------------------- BGP tab ----------------------------- */

// BGPTab renders the per-device BGP peer list grouped by VRF. Reads
// from /api/devices/{exporter}/bgp which the snmp service backs with
// bgp_peers (BGP4-MIB walks today; cbgpPeer3 / jnxBgpM2 walks coming
// in a follow-up — until then the only non-default VRFs operators
// see come from the mock client in dev). Each VRF is a Section with
// a small "n peers · u up · d down" subtitle so the operator can
// scan health at a glance before opening the table.
function BGPTab({ exporter }: { exporter: string }) {
  const q = useQuery({
    queryKey: ['device-bgp', exporter],
    queryFn: () => api.deviceBGP(exporter),
    refetchInterval: useLiveInterval(15_000),
  })
  if (q.isLoading) {
    return <div className="px-6 py-8 text-dim font-mono text-[12px]">loading…</div>
  }
  if (q.isError) {
    return (
      <div className="px-6 py-8 text-crit font-mono text-[12px]">
        failed to load bgp: {String((q.error as Error).message)}
      </div>
    )
  }
  const groups = q.data?.vrfs ?? []
  if (groups.length === 0) {
    return (
      <div className="px-6 py-8 text-dim font-mono text-[12.5px]">
        No BGP peers observed in the last 24h. Either this device doesn't run BGP, the SNMP
        walk hasn't covered it yet, or the BGP4-MIB / cbgpPeer3 tables are empty.
      </div>
    )
  }
  return (
    <div className="px-6 py-5 space-y-5">
      {groups.map((g) => (
        <Section
          key={g.vrf}
          title={`VRF · ${g.vrf}`}
          sub={`${g.peer_count} peer${g.peer_count === 1 ? '' : 's'} · ${g.up_count} up · ${g.down_count} down`}
          right="SOURCE · SNMP"
        >
          <BGPPeersTable peers={g.peers} />
        </Section>
      ))}
    </div>
  )
}

function BGPPeersTable({ peers }: { peers: BGPPeerRow[] }) {
  // Until the operator sorts by a column: Established at the bottom so
  // non-Established peers (the actionable rows) read first. Within each
  // group, sort by peer_addr for stability.
  const byState = useMemo(
    () =>
      [...peers].sort((a, b) => {
        const ae = a.state === 'established' ? 1 : 0
        const be = b.state === 'established' ? 1 : 0
        if (ae !== be) return ae - be
        return a.peer_addr.localeCompare(b.peer_addr)
      }),
    [peers],
  )
  const { sortedRows, thProps } = useTableSort(byState, BGP_PEER_COLS)
  // One table per VRF, all under one id: a column width set on one
  // VRF's table is the width every VRF's table opens with.
  return (
    <DataTable id="devices-bgp-peers" className="w-full text-[12px] font-mono">
      <thead>
        <tr className="text-faint text-[10.5px] uppercase tracking-[0.06em] border-b border-line">
          <Th {...thProps('peer')}>peer</Th>
          <Th {...thProps('remote_asn')}>remote ASN</Th>
          <Th {...thProps('state')}>state</Th>
          <Th {...thProps('afi_safi')}>afi/safi</Th>
          <Th {...thProps('description')}>description</Th>
          <Th {...thProps('last_change')}>last change</Th>
        </tr>
      </thead>
      <tbody>
        {sortedRows.map((p) => (
          <tr key={`${p.vrf}_${p.peer_addr}`} className="border-b border-line/50 align-top">
            <td className="py-1.5 pr-3 text-text">{p.peer_addr}</td>
            <td className="py-1.5 pr-3 text-dim">AS{p.peer_asn}</td>
            <td className="py-1.5 pr-3">
              <span
                className={`inline-block px-1.5 py-px border text-[10.5px] uppercase tracking-[0.06em] ${
                  p.state === 'established'
                    ? 'border-ok text-ok'
                    : p.state === 'idle'
                    ? 'border-crit text-crit'
                    : 'border-warn text-warn'
                }`}
              >
                {p.state}
              </span>
            </td>
            <td className="py-1.5 pr-3 text-faint">
              {p.afi || '?'}/{p.safi || '?'}
            </td>
            <td className="py-1.5 pr-3 text-dim">{p.peer_description || '—'}</td>
            <td className="py-1.5 pr-3 text-faint">
              {isEpoch(p.last_change_at) ? '—' : fmt.time(p.last_change_at)}
            </td>
          </tr>
        ))}
      </tbody>
    </DataTable>
  )
}

function Tab({
  id,
  active,
  onChange,
  children,
}: {
  id: SubTab
  active: SubTab
  onChange: (s: SubTab) => void
  children: ReactNode
}) {
  const selected = id === active
  return (
    <button
      onClick={() => onChange(id)}
      data-testid={`devices-subtab-${id}`}
      className={`relative px-4 py-2.5 text-[13px] border-r border-line ${
        selected ? 'text-text' : 'text-dim hover:text-text hover:bg-surface'
      }`}
    >
      {children}
      {selected && <span className="absolute left-0 right-0 -bottom-px h-0.5 bg-accent" />}
    </button>
  )
}

/* ----------------------------- Summary tab ----------------------------- */

function SummaryTab({
  exporter,
}: {
  exporter: string
  range: TimeRange
  rangeKey: unknown
}) {
  // Subtitle reflects the actual version that walked this device on
  // the last poll. Falls back to a neutral 'snmp' when the row was
  // written before migration 000016 added the column.
  const inv = useQuery({
    queryKey: ['device-inventory', exporter],
    queryFn: () => api.deviceInventory(exporter),
    refetchInterval: useLiveInterval(30_000),
  })
  const v = inv.data?.snmp_version
  const sub = v ? `snmp · ${v}` : 'snmp'
  return (
    <div className="px-6 py-5 space-y-5">
      <Section title="Inventory" sub={sub} right="SOURCE · SNMP">
        <InventoryPanel exporter={exporter} />
      </Section>
      <Section title="Health" sub="cpu · memory · storage · last 24h" right="SOURCE · SNMP">
        <ResourcesPanel exporter={exporter} />
      </Section>
      {/* Unusual traffic seen on this device. Not alerts: none of these
          is in the Alerts tab or notified anyone. */}
      <Section title="Anomalies" sub="last 24h" right="SOURCE · FLOWS">
        <DeviceAnomalies exporter={exporter} />
      </Section>
    </div>
  )
}

function InventoryPanel({ exporter }: { exporter: string }) {
  const q = useQuery({
    queryKey: ['device-inventory', exporter],
    queryFn: () => api.deviceInventory(exporter),
    refetchInterval: useLiveInterval(30_000),
  })
  if (q.isLoading) return <p className="text-dim font-mono text-[12px]">loading…</p>
  if (q.error) {
    return (
      <p className="text-crit font-mono text-[12px]">
        SNMP inventory unavailable · {q.error.message}
      </p>
    )
  }
  const i = q.data
  if (!i) {
    return (
      <p className="text-dim font-mono text-[12px]">
        no SNMP data yet · the snmp service polls every 60s after the
        exporter first appears in flows · check{' '}
        <code className="bg-raise px-1 text-text">FLOWSCOPE_SNMP_COMMUNITY</code> on the snmp service if a real network is reachable
      </p>
    )
  }
  const cells: { k: string; v: string; mono?: boolean }[] = [
    { k: 'hostname', v: i.sys_name || '—' },
    { k: 'description', v: shortDescr(i.sys_descr) },
    { k: 'object id', v: i.sys_object_id || '—', mono: true },
    { k: 'uptime', v: formatUptime(i.sys_uptime_ms) },
    { k: 'location', v: i.sys_location || '—' },
    { k: 'contact', v: i.sys_contact || '—' },
    { k: 'last poll', v: fmt.clock(i.polled_at), mono: true },
    { k: 'poll status', v: i.poll_status, mono: true },
  ]
  return (
    <div className="grid grid-cols-2 md:grid-cols-4 border-l border-t border-line">
      {cells.map((c, idx) => (
        <div
          key={idx}
          className="px-3 py-2.5 border-r border-b border-line min-w-0 overflow-hidden"
        >
          <div className="text-[10px] uppercase tracking-[0.1em] text-faint font-semibold mb-0.5">
            {c.k}
          </div>
          <div
            title={c.v}
            className={`text-[13px] text-text leading-[1.3] truncate ${c.mono ? 'font-mono' : ''}`}
          >
            {c.v}
          </div>
        </div>
      ))}
    </div>
  )
}

// ResourcesPanel renders one tile per (kind, component) returned from
// /api/devices/{exporter}/resources, grouped by kind so CPU rows sit
// next to other CPU rows. Tile = headline number, secondary context
// (bytes for memory/storage), tiny sparkline. Range follows the
// global TimeRange so a brush on one chart re-narrows every panel
// (including this one); refetch cadence pauses entirely in fixed
// mode so the dashboard reads as a true snapshot until the operator
// switches preset or hits refresh.
function ResourcesPanel({ exporter }: { exporter: string }) {
  const { range, queryKey: rangeKey } = useTimeRange()
  const apiRange = toApi(range)
  const q = useQuery({
    queryKey: ['device-resources', exporter, rangeKey],
    queryFn: () => api.deviceResources(exporter, apiRange),
    refetchInterval: useLiveInterval(15_000),
    // Keep the previous window while a new range loads; never show
    // another exporter's data under this one.
    placeholderData: (prev, prevQuery) =>
      prevQuery?.queryKey[1] === exporter ? prev : undefined,
  })
  // Selected kind is what the operator clicked to expand into a
  // multi-series chart. One rollup tile per kind; click to expand,
  // click again or × close to collapse. Stored as the kind enum
  // because each kind has at most one rollup tile in the grid.
  const [selected, setSelected] = useState<DeviceResourceKind | null>(null)
  if (q.isLoading) {
    return <p className="text-dim font-mono text-[12px]">loading…</p>
  }
  if (q.error) {
    return (
      <p className="text-crit font-mono text-[12px]">
        error · {(q.error as Error).message}
      </p>
    )
  }
  const rows = q.data?.rows ?? []
  if (rows.length === 0) {
    return (
      <p className="text-dim font-mono text-[12px]">
        no SNMP resource data yet · the snmp service walks HOST-RESOURCES-MIB
        and CISCO-PROCESS / MEMORY-POOL MIBs on the same cadence as inventory
      </p>
    )
  }
  // Group rows by kind so the rollup tile can aggregate across
  // components (CPU0 + CPU1 → "Overall CPU", Inlet + Hotspot →
  // "Overall Temperature", etc.).
  // An optic's own readings (light levels, laser bias) are not the
  // device's health and are left out; "power" is the power supplies.
  const health = healthRows(rows)
  const groups: Partial<Record<DeviceResourceKind, DeviceResource[]>> = {}
  for (const r of health.rows) {
    const g = groups[r.kind] ?? []
    g.push(r)
    groups[r.kind] = g
  }
  const order: DeviceResourceKind[] = [
    'cpu',
    'memory',
    'storage',
    'temperature',
    'fan',
    'power',
    'voltage',
    'current',
  ]
  const presentKinds = order.filter((k) => groups[k] && groups[k]!.length > 0)
  const selectedComps = selected ? groups[selected] : undefined
  return (
    <div className="space-y-3">
      <div className="grid grid-cols-2 md:grid-cols-3 lg:grid-cols-4 gap-2">
        {presentKinds.map((kind) => (
          <RollupTile
            key={kind}
            kind={kind}
            comps={groups[kind]!}
            active={selected === kind}
            onClick={() =>
              setSelected((s) => (s === kind ? null : kind))
            }
          />
        ))}
      </div>
      {selected && selectedComps && selectedComps.length > 0 && (
        <ExpandedKindChart
          kind={selected}
          comps={selectedComps}
          onClose={() => setSelected(null)}
        />
      )}
      {health.optics > 0 && (
        <p className="font-mono text-[10.5px] text-faint" data-testid="resources-optics-note">
          {health.optics} optic {health.optics === 1 ? 'reading' : 'readings'} (transceiver light levels,
          bias, temperature and voltage) not counted here
        </p>
      )}
    </div>
  )
}

// RollupTile renders one tile per kind, summarising every component
// of that kind into a single headline number. Sparkline shows the
// aggregated metric over time (max temp, min fan rpm, etc.). Click
// to expand into a multi-series chart showing each component as a
// separate line.
function RollupTile({
  kind,
  comps,
  active,
  onClick,
}: {
  kind: DeviceResourceKind
  comps: DeviceResource[]
  active: boolean
  onClick: () => void
}) {
  // Memory is judged on the rows that mean "short of memory"; the
  // expanded chart still draws every row.
  const head = kind === 'memory' ? memoryPressureComponents(comps) : comps
  const rollup = rollupOf(kind, head, kind === 'memory' && memoryExcludesCache(comps))
  const sparkline = aggregateSparkline(kind, head)
  const fixedRange = isUtilizationKind(kind)
  const ageS = comps.reduce(
    (lo, c) => Math.min(lo, secondsSince(c.latest_ts)),
    Infinity,
  )
  return (
    <button
      type="button"
      onClick={onClick}
      aria-pressed={active}
      data-testid={`resource-tile-${kind}`}
      title={active ? 'Collapse' : `Expand ${kind} chart`}
      className={`text-left border bg-ink px-3 py-2.5 min-w-0 hover:border-accent ${
        active ? 'border-accent' : 'border-line'
      }`}
    >
      <div className="font-mono text-[11px] text-dim flex items-center gap-1.5">
        <span className="uppercase tracking-[0.08em]">{kind}</span>
        <span className="text-faint">·</span>
        <span className="text-faint truncate" data-testid="resource-tile-context">{rollup.context}</span>
        <span className="ml-auto text-faint" aria-hidden>
          {active ? '▾' : '▸'}
        </span>
      </div>
      <div className="flex items-baseline gap-2 mt-1">
        <span
          className={`font-mono text-[20px] tabular leading-none ${rollup.tone.text}`}
          data-testid="resource-tile-value"
        >
          {rollup.headline}
          {rollup.unit && (
            <span className="text-[12px] text-faint">{rollup.unit}</span>
          )}
        </span>
      </div>
      <div className="mt-1.5">
        <Sparkline
          points={sparkline.values}
          stroke={rollup.tone.stroke}
          fixedRange={fixedRange}
        />
      </div>
      <div className="font-mono text-[10px] text-faint mt-1">
        {Number.isFinite(ageS)
          ? ageS < 60
            ? `polled ${ageS.toFixed(0)}s ago`
            : ageS < 3600
              ? `polled ${(ageS / 60).toFixed(0)}m ago`
              : `polled ${(ageS / 3600).toFixed(0)}h ago`
          : 'never polled'}
      </div>
    </button>
  )
}

// ExpandedKindChart renders every component of a kind as its own
// series on a single time-series chart. Operator picked option (B):
// one chart, legend lists each component (e.g. Inlet + Hotspot for
// temperature, PSU 1 + PSU 2 for power). Drag-to-zoom works the
// same as everywhere else.
function ExpandedKindChart({
  kind,
  comps,
  onClose,
}: {
  kind: DeviceResourceKind
  comps: DeviceResource[]
  onClose: () => void
}) {
  // Re-render on a theme switch so the palette below is read again.
  useTheme()
  // A power supply's state is drawn from its 0 (OK) / 100 (FAULT)
  // field and named in words.
  const supplyState = kind === 'power' && powerIsState(comps)
  const usesNumeric = !isUtilizationKind(kind) && !supplyState
  // Pick the longest component as the timestamp source. Components
  // from the same walk should agree on timestamps, but a sensor that
  // came online mid-window will have fewer points; the chart aligns
  // by index so taking the longest gives the most informative axis.
  const xRef = comps.reduce(
    (acc, c) => (c.points.length > acc.points.length ? c : acc),
    comps[0],
  )
  const xs = xRef.points.map((p) =>
    Math.floor(new Date(p.ts).getTime() / 1000),
  )
  const decimals = kind === 'fan' ? 0 : 1
  // A faulted sensor has no reading: its unit is 'fault', so the unit
  // comes from a sensor that has one, and its faulted points are gaps.
  const shown = sensorDisplay(kind, readingUnit(comps), temperatureUnitOf(getConfig().temperature_unit))
  const unitSuffix = shown.unit ? ` ${shown.unit}` : ''
  const yFormat = (v: number) => {
    if (supplyState) return v >= 50 ? 'FAULT' : 'OK'
    if (!usesNumeric) return `${v.toFixed(0)}%`
    return `${v.toFixed(decimals)}${unitSuffix}`
  }
  const palette = MULTI_SERIES_PALETTE.map((name, i) =>
    resolveColor(name, MULTI_SERIES_FALLBACKS[i]),
  )
  const series = comps.map((c, i) => ({
    label: c.component,
    color: palette[i % palette.length],
    values: c.points.map((p) =>
      usesNumeric ? shown.convert(sensorPointValue(p)) : p.value_percent,
    ),
    format: yFormat,
  }))
  return (
    <div className="mt-1 border border-line bg-surface">
      <div className="flex items-baseline gap-3 px-4 py-2 border-b border-line">
        <span className="text-[11px] uppercase tracking-[0.1em] text-dim font-semibold">
          {kind}
        </span>
        <span className="font-mono text-[10.5px] text-faint">
          {comps.length} {comps.length === 1 ? 'component' : 'components'}
          {' · '}
          via {Array.from(new Set(comps.map((c) => c.source))).join(', ')}
        </span>
        <button
          type="button"
          onClick={onClose}
          className="ml-auto font-mono text-[10.5px] text-dim hover:text-text"
          aria-label="Close expanded chart"
        >
          × close
        </button>
      </div>
      <div className="px-4 py-3">
        <TimeseriesChart
          xs={xs}
          series={series}
          height={220}
          yMin={usesNumeric ? undefined : 0}
          yMax={usesNumeric ? undefined : 100}
          yFormat={yFormat}
          emptyLabel="no readings in this window"
        />
        <MultiSeriesLegend
          series={series}
          comps={comps}
          latest={(c) =>
            supplyState
              ? c.latest_percent >= 50
                ? 'FAULT'
                : 'OK'
              : usesNumeric
                ? isSensorFault(c)
                  ? 'FAULT'
                  : `${shown.convert(c.latest_numeric).toFixed(decimals)}${unitSuffix}`
                : `${c.latest_percent.toFixed(0)}%`
          }
        />
      </div>
    </div>
  )
}

// MultiSeriesLegend lists each plotted component with its colour
// swatch + last reading. Keeps the chart legend honest when a device
// has 4–8 sensors of the same kind and the lines blur together.
function MultiSeriesLegend({
  series,
  comps,
  latest,
}: {
  series: { label: string; color: string }[]
  comps: DeviceResource[]
  // A component's newest reading as it is shown.
  latest: (c: DeviceResource) => string
}) {
  return (
    <div className="mt-2 grid grid-cols-2 md:grid-cols-3 lg:grid-cols-4 gap-x-4 gap-y-1 font-mono text-[11px] text-dim">
      {series.map((s, i) => {
        const shownLatest = latest(comps[i])
        return (
          <span key={s.label} className="flex items-center gap-2 min-w-0" data-testid="resource-legend-row">
            <span
              className="inline-block w-3 h-0.5 shrink-0"
              style={{ backgroundColor: s.color }}
            />
            <span className="truncate">{s.label}</span>
            <span className="ml-auto text-text tabular shrink-0">{shownLatest}</span>
          </span>
        )
      })}
    </div>
  )
}

// Palette names (CSS vars) and their hard-coded fallbacks, resolved
// at call time so theme switches re-pick the right hex. The five
// entries cover most real devices (≤4–5 sensors per kind); a sixth+
// sensor of the same kind cycles back to accent. Series 2–4 are
// categorical colours of their own, not ok / warn / crit: a sensor's
// line should not read as healthy or alarming because of its slot.
const MULTI_SERIES_PALETTE = [
  '--color-accent',
  '--color-series-2',
  '--color-series-3',
  '--color-series-4',
  '--color-faint',
] as const
const MULTI_SERIES_FALLBACKS = ['#ff5b1f', '#4a98fe', '#0fb4ab', '#a966dd', '#87888b'] as const

// rollupOf computes the per-kind headline number plus context label
// + tone. Each kind has its own "what does overall mean" rule:
//   cpu / memory / storage / temperature → max
//   fan                                  → min (slowest = alarm)
//   voltage / current                    → average (min–max in context)
//   power (state-overloaded)             → count of FAULT vs OK
function rollupOf(
  kind: DeviceResourceKind,
  comps: DeviceResource[],
  cacheExcluded = false,
): {
  headline: string
  unit: string
  context: string
  tone: { text: string; stroke: string }
} {
  // A power supply's state is a special case: value_percent is 0 (OK)
  // or 100 (FAULT). Measured power (watts, an optic's milliwatts) is a
  // sensor reading and is rolled up below like voltage and current.
  if (kind === 'power' && powerIsState(comps)) {
    const supplies = powerStateRows(comps)
    const faults = supplies.filter((c) => c.latest_percent >= 50).length
    const total = supplies.length
    if (faults === 0) {
      return {
        headline: 'ALL OK',
        unit: '',
        context: `${total} ${total === 1 ? 'supply' : 'supplies'}`,
        tone: { text: 'text-ok', stroke: 'var(--color-ok-mark, var(--color-ok, #5a9c5f))' },
      }
    }
    return {
      headline: `${faults} FAULT`,
      unit: '',
      context: `${faults} of ${total} faulted`,
      tone: { text: 'text-crit', stroke: 'var(--color-crit-mark, var(--color-crit, #ed424f))' },
    }
  }

  if (isUtilizationKind(kind)) {
    const values = comps.map((c) => c.latest_percent)
    const agg = Math.max(...values)
    return {
      headline: agg.toFixed(0),
      unit: '%',
      context: cacheExcluded
        ? 'in use, cache excluded'
        : comps.length === 1
          ? truncate(comps[0].component, 28)
          : `max of ${comps.length}`,
      tone: utilizationToneAt(agg),
    }
  }

  // Sensor kinds. A sensor that reports itself broken has no reading
  // and outranks every reading: the tile says how many are faulted,
  // as it does for power supplies.
  const faulted = comps.filter(isSensorFault).length
  if (faulted > 0) {
    return {
      headline: `${faulted} FAULT`,
      unit: '',
      context: comps.length === 1 ? truncate(comps[0].component, 28) : `${faulted} of ${comps.length} faulted`,
      tone: { text: 'text-crit', stroke: 'var(--color-crit-mark, var(--color-crit, #ed424f))' },
    }
  }
  // Readings are judged as stored (a temperature in Celsius) and
  // shown through `shown`, which converts a temperature to the unit
  // the site chose.
  const values = comps.map((c) => c.latest_numeric)
  const decimals = kind === 'fan' ? 0 : 1
  const shown = sensorDisplay(kind, readingUnit(comps), temperatureUnitOf(getConfig().temperature_unit))
  const unit = shown.unit
  let agg: number
  let contextLabel: string
  switch (kind) {
    case 'temperature':
      agg = Math.max(...values)
      contextLabel =
        comps.length === 1
          ? truncate(comps[0].component, 28)
          : `max of ${comps.length}`
      break
    case 'fan':
      agg = Math.min(...values)
      contextLabel =
        comps.length === 1
          ? truncate(comps[0].component, 28)
          : `slowest of ${comps.length}`
      break
    case 'voltage':
    case 'current':
    case 'power': {
      agg = values.reduce((a, b) => a + b, 0) / values.length
      if (comps.length === 1) {
        contextLabel = truncate(comps[0].component, 28)
      } else {
        const lo = Math.min(...values)
        const hi = Math.max(...values)
        contextLabel = `${lo.toFixed(decimals)}–${hi.toFixed(decimals)}${unit ? ` ${unit}` : ''}`
      }
      break
    }
    default:
      agg = values[0] ?? 0
      contextLabel = truncate(comps[0]?.component ?? '', 28)
  }
  return {
    headline: shown.convert(agg).toFixed(decimals),
    unit: unit ? ` ${unit}` : '',
    context: contextLabel,
    tone: sensorToneFor(kind, agg),
  }
}

// aggregateSparkline produces the tile sparkline series: one
// number per timestamp, aggregated across components with the same
// reducer as the headline. Aligned by point index (all components of
// a kind come from the same walk, so polled_at agrees by index).
function aggregateSparkline(
  kind: DeviceResourceKind,
  comps: DeviceResource[],
): { xs: number[]; values: number[] } {
  const minLen = comps.reduce(
    (n, c) => Math.min(n, c.points.length),
    Number.POSITIVE_INFINITY,
  )
  if (!Number.isFinite(minLen) || minLen === 0) {
    return { xs: [], values: [] }
  }
  const powerState = kind === 'power' && powerIsState(comps)
  const rows = powerState ? powerStateRows(comps) : comps
  const reducer = reducerFor(kind, powerState)
  const usesNumeric = !isUtilizationKind(kind) && !powerState
  const xs: number[] = []
  const values: number[] = []
  for (let i = 0; i < minLen; i++) {
    // A faulted sensor's point has no reading and is left out; a tick
    // with no reading at all is left out of the sparkline.
    const valsAtI = rows
      .map((c) => (usesNumeric ? sensorPointValue(c.points[i]) : c.points[i].value_percent))
      .filter((v) => Number.isFinite(v))
    if (valsAtI.length === 0) continue
    values.push(reducer(valsAtI))
    xs.push(Math.floor(new Date(comps[0].points[i].ts).getTime() / 1000))
  }
  return { xs, values }
}

function reducerFor(kind: DeviceResourceKind, powerState: boolean): (xs: number[]) => number {
  const mean = (xs: number[]) => (xs.length === 0 ? 0 : xs.reduce((a, b) => a + b, 0) / xs.length)
  // Measured power is averaged, as its headline is; supply states
  // take the worst.
  if (kind === 'power' && !powerState) return mean
  switch (kind) {
    case 'fan':
      return (xs) => (xs.length === 0 ? 0 : Math.min(...xs))
    case 'voltage':
    case 'current':
      return (xs) => (xs.length === 0 ? 0 : xs.reduce((a, b) => a + b, 0) / xs.length)
    case 'cpu':
    case 'memory':
    case 'storage':
    case 'temperature':
    case 'power':
    default:
      return (xs) => (xs.length === 0 ? 0 : Math.max(...xs))
  }
}

function utilizationToneAt(pct: number): { text: string; stroke: string } {
  if (pct >= 80) return { text: 'text-crit', stroke: 'var(--color-crit-mark, var(--color-crit, #ed424f))' }
  if (pct >= 60) return { text: 'text-warn', stroke: 'var(--color-warn-mark, var(--color-warn, #d4a017))' }
  return { text: 'text-text', stroke: 'var(--color-accent, #ff5b1f)' }
}

function sensorToneFor(
  kind: DeviceResourceKind,
  value: number,
): { text: string; stroke: string } {
  if (kind === 'temperature') {
    if (value >= 75) return { text: 'text-crit', stroke: 'var(--color-crit-mark, var(--color-crit, #ed424f))' }
    if (value >= 60) return { text: 'text-warn', stroke: 'var(--color-warn-mark, var(--color-warn, #d4a017))' }
  }
  return { text: 'text-text', stroke: 'var(--color-accent, #ff5b1f)' }
}

function truncate(s: string, n: number): string {
  if (s.length <= n) return s
  return s.slice(0, n - 1) + '…'
}

function isUtilizationKind(k: DeviceResourceKind): boolean {
  return k === 'cpu' || k === 'memory' || k === 'storage'
}

// Sparkline draws a polyline of values in inline SVG. When
// `fixedRange` is true the Y axis is clamped to [0, 100] (utilization
// metrics) so tiles read on a common scale; when false the axis
// auto-ranges with a small headroom (sensor metrics like 28–47 °C)
// so subtle variation is still visible. Last point gets a small dot
// so the eye lands on "now".
function Sparkline({
  points,
  stroke,
  fixedRange,
}: {
  points: number[]
  stroke: string
  fixedRange?: boolean
}) {
  const w = 100
  const h = 22
  if (points.length === 0) {
    return (
      <svg viewBox={`0 0 ${w} ${h}`} className="w-full h-[22px]" preserveAspectRatio="none">
        <line x1={0} y1={h - 1} x2={w} y2={h - 1} stroke="var(--color-line, #2a2d32)" />
      </svg>
    )
  }
  let lo = 0
  let hi = 100
  if (!fixedRange) {
    lo = Math.min(...points)
    hi = Math.max(...points)
    if (hi === lo) {
      // Constant series — synthesize a band so the line doesn't sit
      // exactly on the bottom edge and disappear.
      hi = lo + 1
    } else {
      const pad = (hi - lo) * 0.1
      lo -= pad
      hi += pad
    }
  }
  const project = (v: number) => {
    const t = (v - lo) / (hi - lo)
    return h - Math.max(0, Math.min(1, t)) * (h - 2) - 1
  }
  if (points.length === 1) {
    const y = project(points[0])
    return (
      <svg viewBox={`0 0 ${w} ${h}`} className="w-full h-[22px]" preserveAspectRatio="none">
        <line x1={0} y1={y} x2={w} y2={y} stroke={stroke} strokeWidth={1} />
        <circle cx={w - 1} cy={y} r={1.5} fill={stroke} />
      </svg>
    )
  }
  const stepX = w / (points.length - 1)
  const path = points
    .map((p, i) => {
      const x = i * stepX
      const y = project(p)
      return `${i === 0 ? 'M' : 'L'} ${x.toFixed(2)} ${y.toFixed(2)}`
    })
    .join(' ')
  const lastY = project(points[points.length - 1])
  return (
    <svg viewBox={`0 0 ${w} ${h}`} className="w-full h-[22px]" preserveAspectRatio="none">
      <path d={path} fill="none" stroke={stroke} strokeWidth={1} />
      <circle cx={w - 0.5} cy={lastY} r={1.5} fill={stroke} />
    </svg>
  )
}

function Section({
  title,
  sub,
  right,
  children,
}: {
  title: string
  sub?: string
  right?: string
  children: ReactNode
}) {
  return (
    <section>
      <div className="flex items-baseline gap-3 pb-2 border-b border-line">
        <span className="text-[11px] uppercase tracking-[0.1em] text-dim font-semibold">{title}</span>
        {sub && <span className="font-mono text-[11px] text-faint">{sub}</span>}
        {right && (
          <span className="ml-auto font-mono text-[10px] tracking-[0.06em] text-accent">{right}</span>
        )}
      </div>
      <div className="pt-2">{children}</div>
    </section>
  )
}

/* ----------------------------- Interfaces tab ----------------------------- */

function InterfacesTab({
  exporter,
  exporterLabel,
  range,
  rangeKey,
  onInvestigate,
  focus,
}: {
  exporter: string
  exporterLabel: string
  range: TimeRange
  rangeKey: unknown
  onInvestigate?: (chips: Filter[]) => void
  // focus is the interface ?iface= asks for (the header search): its
  // chart opens and its row is marked and scrolled to.
  focus: IfaceFocus | null
}) {
  // Multiple charts can be open at once. Stored as a Set keyed by
  // ifindex. Reset whenever the selected exporter changes — many
  // devices share interface names / ifindexes, so a "stale" open
  // chart from a previous device would silently show that other
  // device's data. A request for one interface opens its chart beside
  // those the operator already opened on this device.
  const [activeIfindexes, setActiveIfindexes] = useState<Set<number>>(
    () => new Set(focus ? [focus.ifindex] : []),
  )
  const chartsOf = useRef(exporter)
  useEffect(() => {
    if (chartsOf.current !== exporter) {
      chartsOf.current = exporter
      setActiveIfindexes(new Set(focus ? [focus.ifindex] : []))
      return
    }
    if (!focus) return
    setActiveIfindexes((prev) => (prev.has(focus.ifindex) ? prev : new Set(prev).add(focus.ifindex)))
  }, [exporter, focus])
  const toggleChart = (ifindex: number) => {
    setActiveIfindexes((prev) => {
      const next = new Set(prev)
      if (next.has(ifindex)) {
        next.delete(ifindex)
      } else {
        next.add(ifindex)
      }
      return next
    })
  }
  const apiRange = toApi(range)
  const winLabel = rangeLabel(range)
  const q = useQuery({
    queryKey: ['device-ifaces-full', exporter, rangeKey],
    queryFn: () => api.interfaces(apiRange, exporter),
    refetchInterval: useLiveInterval(5000),
    // Keep the previous window while a new range loads; never show
    // another exporter's data under this one.
    placeholderData: (prev, prevQuery) =>
      prevQuery?.queryKey[1] === exporter ? prev : undefined,
  })
  const ifaces = q.data?.interfaces ?? []
  // A device that sends no counter samples is listed from its flow
  // records; the rates are then estimates and the table says so.
  const ifacesFromFlows = ifaces.length > 0 && ifaces.every((i) => i.source === 'flows')
  // Port-channel membership comes from the SNMP walk, which the counter
  // list above does not carry. Same query as the device header, so it
  // is already loaded; a device SNMP has not walked has none to show.
  const inv = useQuery({
    queryKey: ['device-inventory', exporter],
    queryFn: () => api.deviceInventory(exporter),
    staleTime: 30_000,
    refetchInterval: false,
  })
  const snmpIfaces = inv.data?.interfaces
  const snmpByIfindex = new Map((snmpIfaces ?? []).map((s) => [s.ifindex, s]))
  // Default: sort by interface name asc — gives natural ABC order
  // (Ethernet1 < Ethernet2 < … < Ethernet10 < Port-Channel1 < …)
  // because useTableSort uses localeCompare(numeric: true).
  const { sortedRows, thProps } = useTableSort(ifaces, DEVICE_IFACE_COLS, {
    key: 'interface',
    dir: 'asc',
  })
  // Scroll to the asked-for interface once, when its row is first on
  // the page; later refreshes leave the scroll position alone.
  const focusIfindex = focus ? focus.ifindex : null
  const focusListed = focusIfindex !== null && ifaces.some((i) => i.ifindex === focusIfindex)
  const focusRow = useRef<HTMLTableRowElement>(null)
  useEffect(() => {
    if (focusListed) focusRow.current?.scrollIntoView({ block: 'center' })
  }, [focusListed, focus, exporter])
  // The list holds only interfaces with counter samples in the range;
  // the search finds every interface SNMP has named. Say so rather
  // than land on a list that silently lacks the one asked for.
  const focusMissing = focusIfindex !== null && !focusListed && !q.isLoading && !q.error
  // The pinned action column: "chart →" alone, or with "investigate →"
  // beside it (shown on hover or focus) when the tab can open Flows.
  const actionColPx = onInvestigate ? 176 : 80
  return (
    <div>
      {focusMissing && (
        <div
          className="flex items-baseline gap-3 px-4 py-3 border-b border-line bg-accent-wash font-mono text-[12px] text-dim"
          data-testid="device-iface-focus-missing"
        >
          <span>
            ifindex {focusIfindex} has no counter samples in {winLabel}, so it is not listed below
          </span>
          {onInvestigate && (
            <button
              type="button"
              className="ml-auto text-[10.5px] tracking-[0.06em] text-accent hover:underline"
              onClick={() =>
                onInvestigate([
                  { key: 'exporter', value: exporter, label: exporterLabel || undefined },
                  {
                    key: 'output_ifindex',
                    value: String(focusIfindex),
                    label: `ifindex ${focusIfindex}`,
                    keyLabel: 'out iface',
                  },
                ])
              }
            >
              investigate its flows →
            </button>
          )}
        </div>
      )}
      <div className="flex items-baseline gap-3 px-4 py-3 border-b border-line">
        <span className="text-[11px] uppercase tracking-[0.1em] text-dim font-semibold">
          All interfaces
        </span>
        <span className="font-mono text-[11px] text-faint">
          {q.isLoading
            ? 'loading…'
            : q.error && ifaces.length === 0
              ? winLabel
              : `${ifaces.length} active · ${winLabel}`}
        </span>
        <span
          className="ml-auto font-mono text-[10px] tracking-[0.06em] text-accent"
          data-testid="device-ifaces-source"
        >
          {ifacesFromFlows ? 'SOURCE · FLOWS · ESTIMATE' : 'SOURCE · COUNTERS'}
        </span>
      </div>
      {ifacesFromFlows && (
        <div
          className="px-4 py-2 font-mono text-[11px] text-dim border-b border-line-soft"
          data-testid="device-ifaces-flows-note"
        >
          this device sends no interface counters · rates are estimated from its flow records
        </div>
      )}
      {/* A failed fetch must never read as "no counter samples". Rows
          from the last good fetch (if any) stay so open charts survive
          a transient error. */}
      {q.error && (
        <div className="px-4 py-3 text-crit font-mono text-[12px] border-b border-line-soft">
          error · {q.error.message}
          {ifaces.length > 0 && <span className="text-faint"> · showing last loaded data</span>}
        </div>
      )}
      {q.isLoading ? (
        <div className="px-4 py-6 text-faint font-mono text-[12px]">loading…</div>
      ) : ifaces.length === 0 ? (
        !q.error && (
          <div className="px-4 py-8 text-center text-[12px] font-mono text-dim">
            no counter samples and no flow records that name an interface for this device in this range
          </div>
        )
      ) : (
        <DataTable id="devices-interfaces" className="w-full table-fixed" pinLast={actionColPx}>
          <colgroup>
            <col style={{ width: '34%' }} />
            <col />
            <col />
            <col />
            <col />
            <col style={{ width: '90px' }} />
            <col style={{ width: `${actionColPx}px` }} />
          </colgroup>
          <thead>
            <tr>
              <Th {...thProps('interface')}>interface</Th>
              <Th {...thProps('in_latest')} align="r">in (latest)</Th>
              <Th {...thProps('out_latest')} align="r">out (latest)</Th>
              <Th {...thProps('in_peak')} align="r" title={IFACE_PEAK_TITLE}>in peak</Th>
              <Th {...thProps('out_peak')} align="r" title={IFACE_PEAK_TITLE}>out peak</Th>
              <Th {...thProps('last_seen')} align="r">last seen</Th>
              <Th />
            </tr>
          </thead>
          <tbody>
            {sortedRows.map((i: InterfaceRow) => {
              const lbl = labelInterface(i)
              const isActive = activeIfindexes.has(i.ifindex)
              const ifaceChipLabel = i.if_descr || i.if_alias || `ifindex ${i.ifindex}`
              const lag = lagOf(snmpByIfindex.get(i.ifindex))
              const members = lagMemberNames(i.ifindex, snmpIfaces)
              // Under the name: which port-channel carries this port's
              // flows, or which ports a port-channel is made of.
              const lagNote = lag ? (
                <div
                  className="font-mono text-[10.5px] text-dim truncate"
                  data-testid={`device-iface-lag-${i.ifindex}`}
                  title={`member of ${lag.name}: a device usually reports a member's flows under its port-channel`}
                >
                  → {lag.name}
                </div>
              ) : members.length > 0 ? (
                <div
                  className="font-mono text-[10.5px] text-dim truncate"
                  data-testid={`device-iface-lag-members-${i.ifindex}`}
                  title={`members: ${members.join(', ')}`}
                >
                  members · {members.join(', ')}
                </div>
              ) : null
              const investigate = onInvestigate
                ? () =>
                    onInvestigate([
                      {
                        key: 'exporter',
                        value: exporter,
                        label: exporterLabel || undefined,
                      },
                      {
                        key: 'output_ifindex',
                        value: String(i.ifindex),
                        label: ifaceChipLabel,
                        keyLabel: 'out iface',
                      },
                    ])
                : undefined
              return (
                <Fragment key={i.ifindex}>
                  <tr
                    ref={i.ifindex === focusIfindex ? focusRow : undefined}
                    className={`hover:bg-surface group cursor-pointer ${i.ifindex === focusIfindex ? 'bg-accent-wash' : ''}`}
                    // A click on the row that is not on the interface
                    // name (which investigates it) or a button opens or
                    // closes its chart.
                    onClick={(e) => {
                      if (isRowClick(e)) toggleChart(i.ifindex)
                    }}
                    data-testid="device-iface-row"
                    data-ifindex={i.ifindex}
                    data-focused={i.ifindex === focusIfindex ? 'true' : undefined}
                  >
                    <td>
                      {investigate ? (
                        <button
                          type="button"
                          onClick={investigate}
                          title="filter & investigate this interface"
                          className="block w-full text-left hover:text-accent hover:underline decoration-dotted underline-offset-2"
                        >
                          <TwoLine primary={lbl.primary} secondary={lbl.secondary || undefined} />
                        </button>
                      ) : (
                        <TwoLine primary={lbl.primary} secondary={lbl.secondary || undefined} />
                      )}
                      {lagNote}
                    </td>
                    <td className="r n">{fmt.bps(i.in_bps_latest)}</td>
                    <td className="r n">{fmt.bps(i.out_bps_latest)}</td>
                    <td className="r n text-accent">{fmt.bps(i.in_bps_peak)}</td>
                    <td className="r n text-ok">{fmt.bps(i.out_bps_peak)}</td>
                    <td className="r n text-faint">{fmt.clock(i.last_seen)}</td>
                    <td className="r">
                      <div className="inline-flex items-center gap-3 whitespace-nowrap">
                        {investigate && (
                          <button
                            type="button"
                            onClick={investigate}
                            className="text-[10.5px] font-mono tracking-[0.06em] text-accent opacity-0 group-hover:opacity-100 focus-visible:opacity-100 hover:underline"
                          >
                            investigate →
                          </button>
                        )}
                        <button
                          type="button"
                          data-testid="device-iface-chart"
                          aria-expanded={isActive}
                          className={`text-[11px] font-mono ${isActive ? 'text-text' : 'text-accent hover:underline'}`}
                          onClick={() => toggleChart(i.ifindex)}
                        >
                          {isActive ? '× close' : 'chart →'}
                        </button>
                      </div>
                    </td>
                  </tr>
                  {isActive && (
                    <tr>
                      <td colSpan={7} style={{ padding: 0, borderBottom: 'none' }}>
                        <InterfaceChart exporter={exporter} ifindex={i.ifindex} range={range} />
                      </td>
                    </tr>
                  )}
                </Fragment>
              )
            })}
          </tbody>
        </DataTable>
      )}
    </div>
  )
}

/* ----------------------------- Flows tab ----------------------------- */

// FlowsTab on the Devices page reuses the Flows-page surfaces (Top-N
// + Investigate) with the exporter locked to the selected device.
// The "Live tail" sub-tab from the global Flows page is intentionally
// omitted here — the operator is in a device context, not a network-
// wide one, and live tail is filter-agnostic by design.
type DeviceFlowsSubTab = 'top' | 'investigate'

function FlowsTab({
  exporter,
  exporterLabel,
  range,
  rangeKey,
  onTrace,
}: {
  exporter: string
  exporterLabel: string
  range: TimeRange
  rangeKey: unknown
  onTrace?: (q: TraceQuery) => void
}) {
  const [sub, setSub] = useState<DeviceFlowsSubTab>('top')
  return (
    <div>
      <p className="px-4 py-2 text-[11.5px] text-dim border-b border-line bg-surface leading-[1.5]">
        Switches export flows for traffic they <span className="text-text">forward</span>, not just
        traffic addressed to themselves. Source and destination IPs here are endpoints elsewhere on
        the network — this device just observed the conversation.
      </p>
      <FlowsSubTabBar active={sub} onChange={setSub} />
      {sub === 'top' && (
        <FlowsTopN
          range={range}
          rangeKey={rangeKey}
          lockedExporter={exporter}
          lockedExporterLabel={exporterLabel}
          onTrace={onTrace}
        />
      )}
      {sub === 'investigate' && (
        <FlowsInvestigate
          range={range}
          rangeKey={rangeKey}
          lockedExporter={exporter}
          lockedExporterLabel={exporterLabel}
          onTrace={onTrace}
        />
      )}
    </div>
  )
}

function FlowsSubTabBar({
  active,
  onChange,
}: {
  active: DeviceFlowsSubTab
  onChange: (s: DeviceFlowsSubTab) => void
}) {
  return (
    <div className="flex border-b border-line bg-ink">
      <FlowsSubTabBtn id="top" active={active} onChange={onChange}>Top-N</FlowsSubTabBtn>
      <FlowsSubTabBtn id="investigate" active={active} onChange={onChange}>Investigate</FlowsSubTabBtn>
    </div>
  )
}

function FlowsSubTabBtn({
  id,
  active,
  onChange,
  children,
}: {
  id: DeviceFlowsSubTab
  active: DeviceFlowsSubTab
  onChange: (s: DeviceFlowsSubTab) => void
  children: ReactNode
}) {
  const selected = id === active
  return (
    <button
      type="button"
      onClick={() => onChange(id)}
      data-testid={`device-flows-subtab-${id}`}
      className={`relative px-4 py-2.5 text-[13px] border-r border-line ${
        selected ? 'text-text' : 'text-dim hover:text-text hover:bg-surface'
      }`}
    >
      {children}
      {selected && <span className="absolute left-0 right-0 -bottom-px h-0.5 bg-accent" />}
    </button>
  )
}

/* ----------------------------- Helpers ----------------------------- */

// secondsSince measures from refMs — now by default; pass
// freshnessRefMs(range) for flow-derived timestamps so a pinned range
// is judged against its end, not against now.
function secondsSince(iso: string, refMs: number = Date.now()): number {
  const t = new Date(iso).getTime()
  if (Number.isNaN(t)) return Infinity
  return Math.max(0, (refMs - t) / 1000)
}

// shortDescr trims sysDescr to its first line and a sane length so
// the dek and spec row don't blow out. Real network gear returns
// 200+ char strings full of carriage returns.
function shortDescr(s: string): string {
  if (!s) return '—'
  const firstLine = s.split(/[\r\n]/)[0].trim()
  if (firstLine.length > 80) return firstLine.slice(0, 77) + '…'
  return firstLine
}

// formatUptime turns ms-since-boot into "137d 4h 22m" form.
function formatUptime(ms: number): string {
  if (!ms) return '—'
  const sec = Math.floor(ms / 1000)
  const d = Math.floor(sec / 86400)
  const h = Math.floor((sec % 86400) / 3600)
  const m = Math.floor((sec % 3600) / 60)
  if (d > 0) return `${d}d ${h}h ${m}m`
  if (h > 0) return `${h}h ${m}m`
  return `${m}m`
}

