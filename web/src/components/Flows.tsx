import { useQuery } from '@tanstack/react-query'
import { compareDeviceName } from '../lib/deviceGroups'
import {
  Fragment,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from 'react'
import { api, fmt } from '../api'
import type {
  Anomaly,
  FlowsListDir,
  FlowsListResponse,
  FlowsListSort,
  RecentFlow,
  SNMPInterface,
  TopASN,
  TopInterface,
  TopTalker,
  TopService,
  TopProtocol,
  TopConversation,
  TopNSort,
  TimeRangeArg,
} from '../api'
import { labelExporter, labelInterface } from '../api'
import { useFilters, toQuery, keyLabelFor, FILTER_KEYS, type Filter, type FilterKey } from '../filters'
import { rangeLabel, toApi, useLiveInterval, useTimeRange, type TimeRange } from '../timeRange'
import { investigateRange, type AnomalyPair } from '../lib/anomalies'
import {
  flipRedirect,
  groupLagMembers,
  ifaceName,
  lagOf,
  lagRedirect,
  redirectNote,
  type IfaceFlowsSeen,
} from '../lib/lagMembers'
import { ServiceLabel, useServiceName } from './ServiceLabel'
import { LiveTail } from './LiveTail'
import { Anomalies } from './Anomalies'
import { InvestigateAnomalies } from './AnomalyContext'
import { FlowDrawer, type FlowDrillDown } from './FlowDrawer'
import type { TraceQuery } from '../lib/topology'
import { Hostname, useReverseDNS } from './Hostname'
import { FilterTrigger } from './FilterTrigger'
import { ColumnResizer, DataTable, Th, isRowClick, useResizable } from './sortable'
import { useAppConfirm } from './ui/appConfirm'

// Flows tab — page chrome:
//   Live tail (collapsible, expanded by default)
//   Filter bar (URL-synced filter chips)
//   Tab bar (Talkers / Services / Protocols / Conversations)
//     + sort selector (bytes / packets / flows)
//     + top-N selector (10 / 25 / 50, default 25)
//   Active panel
//
// Click any value (talker src, talker dst, service port, protocol,
// full 5-tuple) to add or replace a filter chip; chips re-narrow
// every panel's query and persist in the URL.

type TabId = 'talkers' | 'services' | 'protocols' | 'conversations' | 'interfaces' | 'asn'

// Tab order is also tab-rendering order. Interfaces lands before ASN
// because counter-sample interfaces are an operator-routine signal —
// ASN is more situational.
const TAB_LABELS: Record<TabId, string> = {
  talkers: 'Top talkers',
  services: 'Top services',
  protocols: 'Top protocols',
  conversations: 'Top conversations',
  interfaces: 'Top interfaces',
  asn: 'Top ASN',
}

const TOP_N_OPTIONS = [10, 25, 50] as const
const SORT_OPTIONS: { id: TopNSort; label: string }[] = [
  { id: 'bytes', label: 'bytes' },
  { id: 'packets', label: 'packets' },
  { id: 'flows', label: 'flows' },
]

// FlowSubTab is the views nested inside the Flows tab. Each is a
// separate sub-page. Top-N, Live tail and Investigate share the
// URL-synced filter chips via useFilters — switching between them
// doesn't drop the operator's narrowing. Anomalies lists findings, not
// flows, so it has no chips of its own; a row there hands its pair to
// Investigate as chips.
type FlowSubTab = 'top' | 'live' | 'investigate' | 'anomalies'

const FLOW_SUBTAB_PARAM = 'fs'
const VALID_SUBTABS: ReadonlySet<FlowSubTab> = new Set<FlowSubTab>([
  'top',
  'live',
  'investigate',
  'anomalies',
])

function readSubTabFromURL(): FlowSubTab {
  if (typeof window === 'undefined') return 'top'
  const v = new URLSearchParams(window.location.search).get(FLOW_SUBTAB_PARAM)
  return v && VALID_SUBTABS.has(v as FlowSubTab) ? (v as FlowSubTab) : 'top'
}

function writeSubTabToURL(next: FlowSubTab) {
  if (typeof window === 'undefined') return
  const sp = new URLSearchParams(window.location.search)
  if (next === 'top') sp.delete(FLOW_SUBTAB_PARAM)
  else sp.set(FLOW_SUBTAB_PARAM, next)
  const qs = sp.toString()
  const href = qs ? `${window.location.pathname}?${qs}` : window.location.pathname
  if (window.location.pathname + window.location.search !== href) {
    window.history.replaceState({}, '', href)
  }
}

// FilterAPI is the shape returned by useFilters() — passed down from
// Flows() so the parent owns the chip set and child sub-views read
// the same source. Lifted because LiveTail reads and pushes chips
// too, and a sub-tab switch must not remount the underlying state.
export type FilterAPI = {
  filters: Filter[]
  add: (f: Filter) => void
  remove: (key: FilterKey, value?: string) => void
  clear: () => void
}

// Flows is the parent surface — a sub-tab bar (Top-N / Live tail /
// Investigate / Anomalies) plus the active sub-view. Filter chips live
// at the parent level so they carry across switches without remounting.
// The three flow sub-views narrow by the chips. Top-N and Investigate
// also follow the page time range; Live tail does not — it is always
// the newest matching flows — so its filter bar says so in place of
// the range. Anomalies follows neither: it has a window of its own.
export function Flows({
  range,
  rangeKey,
  onTrace,
}: {
  range: TimeRange
  rangeKey: unknown
  // onTrace opens Devices → Topology → Trace for a flow; the
  // drill-down drawer offers it when it knows both ends.
  onTrace?: (q: TraceQuery) => void
}) {
  const [sub, setSubState] = useState<FlowSubTab>(() => readSubTabFromURL())
  useEffect(() => {
    const onPop = () => setSubState(readSubTabFromURL())
    window.addEventListener('popstate', onPop)
    return () => window.removeEventListener('popstate', onPop)
  }, [])
  const setSub = useCallback((next: FlowSubTab) => {
    setSubState(next)
    writeSubTabToURL(next)
  }, [])
  const filterApi = useFilters()
  const { set: setPageRange } = useTimeRange()
  // An anomaly's "investigate →": its pair becomes the only chips, the
  // page range moves to the time of the anomaly, and Investigate opens.
  // All of it is state set in this handler, so Investigate mounts with
  // the chips and the range already in place.
  const { clear: clearChips, add: addChip } = filterApi
  const investigateAnomaly = useCallback(
    (pair: AnomalyPair, anomaly: Anomaly, nowMs: number) => {
      clearChips()
      addChip({ key: 'src_addr', value: pair.src })
      addChip({ key: 'dst_addr', value: pair.dst })
      const at = investigateRange(anomaly, nowMs)
      if (at) setPageRange(at)
      setSub('investigate')
    },
    [clearChips, addChip, setPageRange, setSub],
  )
  return (
    <div>
      <FlowSubTabs active={sub} onChange={setSub} />
      {sub === 'top' && (
        <FlowsTopN range={range} rangeKey={rangeKey} filterApi={filterApi} onTrace={onTrace} />
      )}
      {sub === 'live' && (
        <>
          {/* Clicking a value in a row adds a chip and stays here: the
              tail narrows in place. The bar above it is where those
              chips are seen and removed. */}
          <FilterBar
            filters={filterApi.filters}
            onAdd={filterApi.add}
            onRemove={filterApi.remove}
            onClear={filterApi.clear}
            range={range}
            windowNote="newest flows, not the page range"
          />
          <LiveTail
            storageKey="flowscope.liveTab.collapsed"
            filters={filterApi.filters}
            onAdd={filterApi.add}
          />
        </>
      )}
      {sub === 'investigate' && (
        <FlowsInvestigate range={range} rangeKey={rangeKey} filterApi={filterApi} onTrace={onTrace} />
      )}
      {sub === 'anomalies' && <Anomalies onInvestigate={investigateAnomaly} />}
    </div>
  )
}

function FlowSubTabs({
  active,
  onChange,
}: {
  active: FlowSubTab
  onChange: (s: FlowSubTab) => void
}) {
  return (
    <div className="flex border-b border-line bg-ink">
      <FlowSubTabBtn id="top" active={active} onChange={onChange}>Top-N</FlowSubTabBtn>
      <FlowSubTabBtn id="live" active={active} onChange={onChange}>Live tail</FlowSubTabBtn>
      <FlowSubTabBtn id="investigate" active={active} onChange={onChange}>Investigate</FlowSubTabBtn>
      <FlowSubTabBtn id="anomalies" active={active} onChange={onChange}>Anomalies</FlowSubTabBtn>
    </div>
  )
}

function FlowSubTabBtn({
  id,
  active,
  onChange,
  children,
}: {
  id: FlowSubTab
  active: FlowSubTab
  onChange: (s: FlowSubTab) => void
  children: ReactNode
}) {
  const selected = id === active
  return (
    <button
      type="button"
      onClick={() => onChange(id)}
      data-testid={`flows-subtab-${id}`}
      className={`relative px-4 py-2.5 text-[13px] border-r border-line ${
        selected ? 'text-text' : 'text-dim hover:text-text hover:bg-surface'
      }`}
    >
      {children}
      {selected && <span className="absolute left-0 right-0 -bottom-px h-0.5 bg-accent" />}
    </button>
  )
}

// FlowsTopN is the Top-N analysis surface: filter chips on top, then
// Top talkers / services / protocols / conversations / interfaces /
// ASN tabs with a sort + page-size selector.
//
// filterApi may be passed by the parent (Flows page lifts state so
// LiveTail and sub-tabs share one chip set). If absent, falls back
// to an internal useFilters — local when lockedExporter is set, so
// chips on the Devices → Flows sub-tab don't leak into the global
// Flows-tab URL state.
//
// When lockedExporter is set (Devices → Flows sub-tab), the exporter
// dimension is hidden from the filter builder and every API query is
// forced to scope to the locked exporter regardless of chip state.
export function FlowsTopN({
  range,
  rangeKey,
  lockedExporter,
  lockedExporterLabel,
  filterApi,
  onTrace,
}: {
  range: TimeRange
  rangeKey: unknown
  lockedExporter?: string
  lockedExporterLabel?: string
  filterApi?: FilterAPI
  onTrace?: (q: TraceQuery) => void
}) {
  // Internal useFilters fires when filterApi isn't supplied (Devices
  // → Flows sub-tab path). Calling the hook unconditionally keeps the
  // hook order stable across renders.
  // Force local mode when filterApi is passed in so the unused internal
  // hook doesn't trample the parent's URL writes.
  const internal = useFilters({ local: !!lockedExporter || !!filterApi })
  const f = filterApi ?? internal
  const add = lockedExporter
    ? (filt: Filter) => {
        if (filt.key === 'exporter') return
        f.add(filt)
      }
    : f.add
  const visibleFilters = lockedExporter
    ? f.filters.filter((x) => x.key !== 'exporter')
    : f.filters
  const qs = toQuery(visibleFilters)
  if (lockedExporter) qs.set('exporter', lockedExporter)
  const apiRange = toApi(range)
  const [tab, setTab] = useState<TabId>('talkers')
  const [sortBy, setSortBy] = useState<TopNSort>('bytes')
  const [topN, setTopN] = useState<number>(25)
  const [drill, setDrill] = useState<FlowDrillDown | null>(null)
  return (
    <div>
      <FilterBar
        filters={visibleFilters}
        onAdd={add}
        onRemove={f.remove}
        onClear={f.clear}
        range={range}
        excludeKeys={lockedExporter ? EXPORTER_ONLY : undefined}
        lockedExporter={lockedExporter}
        lockedNote={
          lockedExporter
            ? { label: 'scoped to', value: lockedExporterLabel || lockedExporter }
            : undefined
        }
      />
      <TabBar
        tab={tab}
        onChangeTab={setTab}
        sortBy={sortBy}
        onChangeSort={setSortBy}
        topN={topN}
        onChangeTopN={setTopN}
      />
      <ActivePanel
        tab={tab}
        qs={qs}
        range={apiRange}
        rangeKey={rangeKey}
        sortBy={sortBy}
        topN={topN}
        onAdd={add}
        onRemove={f.remove}
        onDrill={setDrill}
      />
      <FlowDrawer
        drill={drill}
        pageFilters={qs}
        range={apiRange}
        onClose={() => setDrill(null)}
        onTrace={onTrace}
      />
    </div>
  )
}

const EXPORTER_ONLY: FilterKey[] = ['exporter']

// FlowsInvestigate renders the paginated, sortable flow table.
// URL-synced filter chips share state with FlowsTopN via the lifted
// FilterAPI in the Flows() parent. When lockedExporter is set
// (Devices → Flows sub-tab), filter state is local and the exporter
// is always pinned to the selected device — so the empty-filter
// prompt is suppressed (the locked exporter is itself a narrowing)
// and the table renders immediately.
export function FlowsInvestigate({
  range,
  rangeKey,
  lockedExporter,
  lockedExporterLabel,
  filterApi,
  onTrace,
}: {
  range: TimeRange
  rangeKey: unknown
  lockedExporter?: string
  lockedExporterLabel?: string
  filterApi?: FilterAPI
  onTrace?: (q: TraceQuery) => void
}) {
  // Force local mode when filterApi is passed in so the unused internal
  // hook doesn't trample the parent's URL writes.
  const internal = useFilters({ local: !!lockedExporter || !!filterApi })
  const f = filterApi ?? internal
  const add = lockedExporter
    ? (filt: Filter) => {
        if (filt.key === 'exporter') return
        f.add(filt)
      }
    : f.add
  const visibleFilters = lockedExporter
    ? f.filters.filter((x) => x.key !== 'exporter')
    : f.filters
  const qs = toQuery(visibleFilters)
  if (lockedExporter) qs.set('exporter', lockedExporter)
  const apiRange = toApi(range)
  const [drill, setDrill] = useState<FlowDrillDown | null>(null)
  const showEmptyPrompt = !lockedExporter && visibleFilters.length === 0
  return (
    <div>
      <FilterBar
        filters={visibleFilters}
        onAdd={add}
        onRemove={f.remove}
        onClear={f.clear}
        range={range}
        excludeKeys={lockedExporter ? EXPORTER_ONLY : undefined}
        lockedExporter={lockedExporter}
        lockedNote={
          lockedExporter
            ? { label: 'scoped to', value: lockedExporterLabel || lockedExporter }
            : undefined
        }
      />
      {showEmptyPrompt ? (
        <div className="px-6 py-10 text-center text-[13px] font-mono text-dim">
          Add a filter above to investigate matching flows.{' '}
          <span className="text-faint">
            Investigation is filter-driven — narrow by exporter (name or IP), 5-tuple, ASN, or interface.
          </span>
        </div>
      ) : (
        <>
          {/* A hint, when the filters name a device or an address that
              anomalies were seen for in this range. */}
          <InvestigateAnomalies
            filters={visibleFilters}
            locked={lockedExporter ? { exporter: lockedExporter, label: lockedExporterLabel } : undefined}
            range={range}
            rangeKey={rangeKey}
          />
          <Investigate
            qs={qs}
            range={apiRange}
            rangeKey={rangeKey}
            onAdd={add}
            onDrill={setDrill}
          />
        </>
      )}
      <FlowDrawer
        drill={drill}
        pageFilters={qs}
        range={apiRange}
        onClose={() => setDrill(null)}
        onTrace={onTrace}
      />
    </div>
  )
}

/* ----------------------------- Filter bar ----------------------------- */

// FilterBar layout:
//   Row 1 — prominent inputs: Device + Interface. These are the two
//           dimensions the operator usually knows by name. Hidden on
//           the Devices → Flows sub-tab where exporter is locked
//           (the locked-note chip in row 2 carries that context).
//   Row 2 — active chips strip with "+ More filters" overflow for
//           src/dst IP, ports, proto, ASN, raw ifindex.
function FilterBar({
  filters,
  onAdd,
  onRemove,
  onClear,
  range,
  windowNote,
  excludeKeys,
  lockedExporter,
  lockedNote,
}: {
  filters: Filter[]
  onAdd: (f: Filter) => void
  onRemove: (key: FilterKey, value?: string) => void
  onClear: () => void
  range: TimeRange
  // windowNote replaces the page range in the window chip, for a view
  // that does not follow it (Live tail). range still feeds the
  // interface picker's "carried flows" marks.
  windowNote?: string
  // excludeKeys hides dimensions from the FilterBuilder (e.g. when an
  // exporter is locked by parent context — the dropdown shouldn't
  // offer to add another exporter filter).
  excludeKeys?: FilterKey[]
  // lockedExporter pins the exporter IP for the InterfacePicker so
  // the operator can filter an interface by name even on a locked
  // (Devices → Flows) view where there is no exporter chip to read.
  lockedExporter?: string
  // lockedNote renders a neutral "scoped to <X>" chip next to the
  // window chip so the operator can see the active locked context.
  lockedNote?: { label: string; value: string }
}) {
  const has = filters.length > 0
  const [building, setBuilding] = useState(false)
  const showDeviceInput = !excludeKeys?.some((k) => k === 'exporter')
  const exporterChip = filters.find((f) => f.key === 'exporter')
  const activeExporter = lockedExporter ?? exporterChip?.value
  // "+ More filters" intentionally hides exporter (Device input above
  // already covers it). Raw ifindex stays available as a power-user
  // fallback for cases where the operator only knows the number.
  const overflowExcludeKeys: FilterKey[] = [
    ...(excludeKeys ?? []),
    ...(showDeviceInput ? (['exporter'] as FilterKey[]) : []),
  ]
  return (
    <div className="border-b border-line bg-surface">
      {/* Row 1 — Device + Interface (the two name-based primaries) */}
      <div className="flex items-center gap-4 px-4 py-3 border-b border-line-soft flex-wrap">
        {showDeviceInput && (
          <DeviceInput
            current={exporterChip}
            onSubmit={onAdd}
            onClear={() => onRemove('exporter')}
          />
        )}
        <InterfacePicker
          exporter={activeExporter}
          exporterName={
            exporterChip?.label ??
            (lockedExporter ? lockedNote?.value : undefined)
          }
          existing={filters}
          range={toApi(range)}
          onSubmit={onAdd}
          onClear={(k) => onRemove(k)}
        />
      </div>
      <LagRedirectNote exporter={activeExporter} filters={filters} onAdd={onAdd} />
      {/* Row 2 — chips strip + "+ More" + clear */}
      <div className="flex items-center gap-2 px-4 py-2 flex-wrap">
        <span className="text-[10.5px] uppercase tracking-[0.1em] text-faint font-semibold mr-1">
          Filters
        </span>
        <Chip neutral>window · {windowNote ?? rangeLabel(range)}</Chip>
        {lockedNote && (
          <Chip neutral>
            <span className="text-faint">{lockedNote.label} ·</span>{' '}
            <span className="text-text">{lockedNote.value}</span>
          </Chip>
        )}
        {filters.map((f) => (
          <Chip key={`${f.key}_${f.value}`} onRemove={() => onRemove(f.key, f.value)}>
            <span className="text-faint">{f.keyLabel ?? keyLabelFor(f.key)} ·</span>{' '}
            {f.label ?? f.value}
          </Chip>
        ))}
        <button
          onClick={() => setBuilding((b) => !b)}
          aria-expanded={building}
          aria-controls="filter-builder"
          className="font-mono text-[11px] inline-flex items-center gap-1.5 px-2 py-1 border border-line text-dim hover:border-accent hover:text-text"
        >
          <span aria-hidden className="text-accent">+</span>
          More filters
        </button>
        {has && (
          <button
            className="font-mono text-[11px] text-dim hover:text-text px-2 py-1 border border-line"
            onClick={onClear}
          >
            clear all
          </button>
        )}
        {!has && !building && (
          <span className="ml-auto font-mono text-[11px] text-faint italic">
            click any row, or use the inputs above
          </span>
        )}
      </div>
      {building && (
        <FilterBuilder
          existing={filters}
          excludeKeys={overflowExcludeKeys}
          onAdd={(f) => {
            onAdd(f)
            setBuilding(false)
          }}
          onCancel={() => setBuilding(false)}
        />
      )}
    </div>
  )
}

/* ----------------------------- Device input ----------------------------- */

// DeviceInput is the prominent Device field. Resolves a typed name
// (sys_name fuzzy match) to the exporter IP, chips it, and renders
// as a confirmed selection (with × to clear) once set. The chip
// also appears in the row-2 strip — this input is the discovery
// surface, the chip is the persistent representation.
function DeviceInput({
  current,
  onSubmit,
  onClear,
}: {
  current?: Filter
  onSubmit: (f: Filter) => void
  onClear: () => void
}) {
  const [text, setText] = useState('')
  const [open, setOpen] = useState(false)
  const devices = useQuery({
    queryKey: ['devices', 'filter-bar'],
    queryFn: () => api.devices(86_400),
    refetchInterval: false,
    staleTime: 60_000,
  })
  // By name, not in the api's order (busiest first), so a device is
  // where the operator looks for it.
  const rows = useMemo(() => [...(devices.data?.devices ?? [])].sort(compareDeviceName), [devices.data])
  const t = text.trim().toLowerCase()
  // Every match is listed and the list scrolls: a cap here hides
  // devices the operator can only reach by already knowing their name.
  const matches = t
    ? rows.filter(
        (d) =>
          (d.sys_name && d.sys_name.toLowerCase().includes(t)) ||
          d.exporter.toLowerCase().includes(t),
      )
    : rows
  const submit = (d: { exporter: string; sys_name: string }) => {
    onSubmit({
      key: 'exporter',
      value: d.exporter,
      label: d.sys_name || d.exporter,
    })
    setText('')
    setOpen(false)
  }
  // Confirmed-selection mode: a chip-like read-only display with ×.
  // Reads "Device · troy-leaf-01" so the operator can see the dimension
  // at a glance without scanning the row-2 chip strip.
  if (current) {
    return (
      <div className="flex items-center gap-2 min-w-0">
        <span className="text-[10.5px] uppercase tracking-[0.1em] text-faint font-semibold">
          Device
        </span>
        <span className="font-mono text-[12px] inline-flex items-center gap-2 pl-2 pr-1 py-1 border border-accent/40 bg-accent-wash text-text">
          <span className="truncate max-w-[220px]">{current.label ?? current.value}</span>
          <button
            type="button"
            onClick={onClear}
            aria-label="clear device"
            className="text-faint hover:text-crit text-[12px] leading-none px-1"
          >
            ×
          </button>
        </span>
      </div>
    )
  }
  return (
    <div className="relative flex items-center gap-2">
      <span className="text-[10.5px] uppercase tracking-[0.1em] text-faint font-semibold">
        Device
      </span>
      <input
        value={text}
        onChange={(e) => {
          setText(e.target.value)
          setOpen(true)
        }}
        onFocus={() => setOpen(true)}
        onBlur={() => window.setTimeout(() => setOpen(false), 150)}
        onKeyDown={(e) => {
          if (e.key === 'Enter') {
            if (matches.length > 0) submit(matches[0])
          } else if (e.key === 'Escape') {
            setOpen(false)
          }
        }}
        placeholder="device name or IP"
        data-testid="filter-device-input"
        className="font-mono text-[12px] bg-ink border border-line text-text px-2 py-1 outline-none focus:border-accent w-[240px]"
      />
      {open && matches.length > 0 && (
        <ul className="absolute z-20 top-full left-[60px] mt-1 max-h-[280px] overflow-auto bg-ink border border-line shadow-lg min-w-[260px]">
          {matches.map((d) => (
            <li key={d.exporter}>
              <button
                type="button"
                onMouseDown={(e) => {
                  e.preventDefault()
                  submit(d)
                }}
                className="block w-full text-left px-3 py-1.5 font-mono text-[12px] hover:bg-surface"
              >
                <div className="text-text truncate">{d.sys_name || d.exporter}</div>
                {d.sys_name && (
                  <div className="text-faint text-[10.5px] italic truncate">
                    {d.exporter}
                  </div>
                )}
              </button>
            </li>
          ))}
        </ul>
      )}
    </div>
  )
}

/* ----------------------------- Interface picker ----------------------------- */

// IfaceKey is the filter key an interface is chipped under: the
// interface the flow entered by (in) or left by (out).
type IfaceKey = 'input_ifindex' | 'output_ifindex'

const IFACE_KEY_LABELS: Record<IfaceKey, string> = {
  input_ifindex: 'in iface',
  output_ifindex: 'out iface',
}

const IFACE_DIR_WORD: Record<IfaceKey, string> = {
  input_ifindex: 'in',
  output_ifindex: 'out',
}

// IFACE_FLOWS_LIMIT is the most interfaces /api/top/interfaces returns.
// A reply this long may have left quieter interfaces out, so only a
// shorter one proves an interface it does not list had no flows.
const IFACE_FLOWS_LIMIT = 200

const SFLOW_INTERNAL_IFINDEX = 0x3fffffff

// useExporterIfaceFlows is one exporter's flow totals per interface and
// direction over the range, busiest first. The picker uses it to put
// the interfaces that carry flows first and to mark the ones that
// carry none; the empty Investigate table uses it to say why. A device
// reports a LAG member's traffic under its port-channel, and sub-
// interfaces and SVIs under their own ifindex, so the physical port an
// operator reaches for often has no flows of its own.
function useExporterIfaceFlows(exporter: string | undefined, range: TimeRangeArg, enabled: boolean) {
  const rangeKey =
    typeof range === 'object' ? `${range.from.toISOString()}/${range.to.toISOString()}` : String(range)
  const q = useQuery({
    queryKey: ['exporter-iface-flows', exporter ?? '', rangeKey],
    queryFn: () =>
      api.topInterfaces(new URLSearchParams({ exporter: exporter! }), range, IFACE_FLOWS_LIMIT, 'bytes'),
    enabled: !!exporter && enabled,
    staleTime: 30_000,
    refetchInterval: false,
  })
  const rows = q.error ? undefined : q.data?.rows
  return {
    rows,
    byIfindex: new Map((rows ?? []).map((r) => [r.ifindex, r])),
    // complete: an interface missing from rows had no flows at all.
    complete: rows !== undefined && rows.length < IFACE_FLOWS_LIMIT,
  }
}

function ifaceDirBytes(r: TopInterface | undefined, dir: IfaceKey): number {
  if (!r) return 0
  return dir === 'input_ifindex' ? r.in_bytes : r.out_bytes
}

function ifaceDirFlows(r: TopInterface | undefined, dir: IfaceKey): number {
  if (!r) return 0
  return dir === 'input_ifindex' ? r.in_flows : r.out_flows
}

// ifaceFlowsSeen is what the per-interface totals prove about one
// direction, in the form the port-channel helpers read. An empty reply
// proves nothing about any one port: the device has no flows to show
// at all.
function ifaceFlowsSeen(
  seen: { rows: TopInterface[] | undefined; byIfindex: Map<number, TopInterface>; complete: boolean },
  direction: IfaceKey,
): IfaceFlowsSeen {
  return {
    known: seen.rows !== undefined && seen.rows.length > 0,
    complete: seen.complete,
    flowsOf: (ifindex) => {
      const r = seen.byIfindex.get(ifindex)
      return r ? ifaceDirFlows(r, direction) : undefined
    },
  }
}

// LagRedirectNote says, under the Device and Interface inputs, that the
// interface filter names a port-channel because the operator picked
// one of its members, and offers the member itself. It reads the
// member from the chip (Filter.via) and shows nothing unless the
// device's interfaces confirm the membership.
function LagRedirectNote({
  exporter,
  filters,
  onAdd,
}: {
  exporter?: string
  filters: Filter[]
  onAdd: (f: Filter) => void
}) {
  const chips = filters.filter(
    (f): f is Filter & { key: IfaceKey; via: string } =>
      (f.key === 'input_ifindex' || f.key === 'output_ifindex') && !!f.via,
  )
  const inv = useQuery({
    queryKey: ['device-inventory', exporter ?? ''],
    queryFn: () => api.deviceInventory(exporter!),
    enabled: !!exporter && chips.length > 0,
    staleTime: 60_000,
    refetchInterval: false,
  })
  const notes = chips.flatMap((chip) => {
    const note = redirectNote(Number(chip.value), Number(chip.via), inv.data?.interfaces)
    return note ? [{ chip, note }] : []
  })
  if (notes.length === 0) return null
  return (
    <>
      {notes.map(({ chip, note }) => (
        <div
          key={chip.key}
          className="flex items-baseline gap-3 px-4 py-2 border-b border-line-soft bg-accent-wash font-mono text-[11.5px] text-dim"
          data-testid="lag-redirect-note"
          data-direction={IFACE_DIR_WORD[chip.key]}
        >
          <span>
            <span className="text-text">{note.member.name}</span> is a member of{' '}
            <span className="text-text">{note.lag.name}</span>; showing{' '}
            <span className="text-text">{note.lag.name}</span>
          </span>
          <button
            type="button"
            data-testid="lag-redirect-show-member"
            onClick={() =>
              onAdd({
                key: chip.key,
                value: String(note.member.ifindex),
                label: note.member.name,
                keyLabel: IFACE_KEY_LABELS[chip.key],
              })
            }
            className="text-accent hover:underline"
          >
            show {note.member.name} itself
          </button>
        </div>
      ))}
    </>
  )
}

// InterfacePicker is the prominent Interface field. It resolves an
// interface name (if_descr or if_alias substring match) against the
// SNMP-walked inventory of the selected exporter and chips the
// resulting ifindex. The chip's label is the human name, so the URL
// round-trip ("_l_output_ifindex=Gi1/0/24") keeps the chip readable
// after a hard refresh. Disabled until an exporter is selected —
// interfaces are not globally addressable; "Gi1/0/24" is meaningful
// only in the context of a specific device.
//
// The list puts the interfaces that carried flows in the chosen
// direction first, busiest first, and marks the ones that carried
// none, so the first pick is not a port whose traffic the device
// reports under another interface.
function InterfacePicker({
  exporter,
  exporterName,
  existing,
  range,
  onSubmit,
  onClear,
}: {
  exporter?: string
  exporterName?: string
  existing: Filter[]
  range: TimeRangeArg
  onSubmit: (f: Filter) => void
  onClear: (k: FilterKey) => void
}) {
  const [text, setText] = useState('')
  // Direction of the next pick. Default to output (egress) — the more
  // common spike-investigation lens. Operator can flip to ingress
  // before submit.
  const [pickDirection, setPickDirection] = useState<IfaceKey>('output_ifindex')
  const [open, setOpen] = useState(false)
  const inv = useQuery({
    queryKey: ['device-inventory', exporter ?? ''],
    queryFn: () => api.deviceInventory(exporter!),
    enabled: !!exporter,
    staleTime: 60_000,
    refetchInterval: false,
  })
  const ifaces = inv.data?.interfaces ?? []
  // The totals are needed while the list is open, and while a chip
  // swapped for a port-channel is set: flipping its direction is
  // decided from them (chooseDirection).
  const swapped = existing.some((x) => (x.key === 'input_ifindex' || x.key === 'output_ifindex') && !!x.via)
  const seen = useExporterIfaceFlows(exporter, range, open || swapped)
  const t = text.trim().toLowerCase()
  // The in/out toggle shows the direction of the interface chip when
  // exactly one is set, and flipping it moves that chip to the other
  // direction: the same interface, matched as ingress instead of
  // egress or the reverse. With neither set it picks the direction of
  // the next pick; with both (rare) it picks which chip shows here.
  // A chip for the shown direction replaces the input (confirmed-
  // selection mode); without one, the input is editable.
  const inChip = existing.find((x) => x.key === 'input_ifindex')
  const outChip = existing.find((x) => x.key === 'output_ifindex')
  const chipped: IfaceKey | null =
    inChip && !outChip ? 'input_ifindex' : outChip && !inChip ? 'output_ifindex' : null
  const direction: IfaceKey = chipped ?? pickDirection
  const directionChip = direction === 'input_ifindex' ? inChip : outChip
  // An interface named exactly comes first, so Enter on a typed name
  // picks that interface whatever its traffic. Then the interfaces with
  // flows in this direction, busiest first; the rest keep SNMP order
  // (the sort is stable).
  const isExact = (i: { ifindex: number; if_descr: string }) =>
    t !== '' && (i.if_descr.toLowerCase() === t || String(i.ifindex) === t)
  const matches = (
    t
      ? ifaces.filter(
          (i) =>
            (i.if_descr && i.if_descr.toLowerCase().includes(t)) ||
            (i.if_alias && i.if_alias.toLowerCase().includes(t)) ||
            String(i.ifindex) === t,
        )
      : [...ifaces]
  )
    .sort(
      (a, b) =>
        Number(isExact(b)) - Number(isExact(a)) ||
        ifaceDirBytes(seen.byIfindex.get(b.ifindex), direction) -
          ifaceDirBytes(seen.byIfindex.get(a.ifindex), direction),
    )
  // Members with no flows of their own this way are listed under their
  // port-channel, where their traffic is. A member that carries flows,
  // or that was named exactly, keeps its place.
  const rows = groupLagMembers(
    matches,
    (i) => isExact(i) || ifaceDirFlows(seen.byIfindex.get(i.ifindex), direction) > 0,
  )
  const flowsSeen = ifaceFlowsSeen(seen, direction)
  const chooseDirection = (next: IfaceKey) => {
    setPickDirection(next)
    if (chipped && chipped !== next && directionChip) {
      // Both are updates to the one chip list, so they land in a
      // single render and a single URL write.
      onClear(chipped)
      const plain: Filter = {
        key: next,
        value: directionChip.value,
        label: directionChip.label,
        keyLabel: IFACE_KEY_LABELS[next],
      }
      if (!directionChip.via) {
        onSubmit(plain)
        return
      }
      // A chip swapped for a port-channel was swapped for one direction.
      // The member may carry flows of its own the other way, so the
      // swap is decided again for the direction flipped to, from what is
      // loaded now.
      const flipped = flipRedirect(
        Number(directionChip.value),
        Number(directionChip.via),
        inv.data?.interfaces,
        ifaceFlowsSeen(seen, next),
      )
      onSubmit(
        flipped.show === 'member'
          ? {
              key: next,
              value: String(flipped.member.ifindex),
              label: flipped.member.name,
              keyLabel: IFACE_KEY_LABELS[next],
            }
          : flipped.noted
            ? { ...plain, via: directionChip.via }
            : plain,
      )
    }
  }
  const clearChip = () => {
    // Keep the toggle on this direction once its chip goes.
    setPickDirection(direction)
    onClear(direction)
  }
  const submit = (i: SNMPInterface) => {
    // A member proven to have no flows of its own this way is swapped
    // for its port-channel, where the device reports them. The chip
    // remembers the member, so the filter bar can say so and offer the
    // member itself. Decided from what is already loaded: nothing is
    // awaited between the click and the chip.
    const lag = lagRedirect(i, flowsSeen)
    onSubmit(
      lag
        ? {
            key: direction,
            value: String(lag.ifindex),
            label: lag.name,
            keyLabel: IFACE_KEY_LABELS[direction],
            via: String(i.ifindex),
          }
        : {
            key: direction,
            value: String(i.ifindex),
            label: ifaceName(i),
            keyLabel: IFACE_KEY_LABELS[direction],
          },
    )
    setText('')
    setOpen(false)
  }
  const labelText = exporter
    ? exporterName
      ? `interface name (on ${exporterName})`
      : 'interface name (e.g. Gi1/0/24)'
    : 'pick a device first'
  return (
    <div className="relative flex items-center gap-2 flex-1 min-w-[280px]">
      <span className="text-[10.5px] uppercase tracking-[0.1em] text-faint font-semibold">
        Interface
      </span>
      <div className="inline-flex border border-line overflow-hidden">
        <DirectionToggle
          active={direction === 'input_ifindex'}
          onClick={() => chooseDirection('input_ifindex')}
          disabled={!exporter}
          testId="filter-iface-dir-in"
        >
          in
        </DirectionToggle>
        <DirectionToggle
          active={direction === 'output_ifindex'}
          onClick={() => chooseDirection('output_ifindex')}
          disabled={!exporter}
          testId="filter-iface-dir-out"
        >
          out
        </DirectionToggle>
      </div>
      {directionChip ? (
        <span className="font-mono text-[12px] inline-flex items-center gap-2 pl-2 pr-1 py-1 border border-accent/40 bg-accent-wash text-text">
          <span className="truncate max-w-[200px]">
            {directionChip.label ?? directionChip.value}
          </span>
          <button
            type="button"
            onClick={clearChip}
            aria-label="clear interface"
            className="text-faint hover:text-crit text-[12px] leading-none px-1"
          >
            ×
          </button>
        </span>
      ) : (
        <input
          value={text}
          onChange={(e) => {
            setText(e.target.value)
            setOpen(true)
          }}
          onFocus={() => exporter && setOpen(true)}
          onBlur={() => window.setTimeout(() => setOpen(false), 150)}
          onKeyDown={(e) => {
            if (e.key === 'Enter' && rows.length > 0) submit(rows[0].iface)
            else if (e.key === 'Escape') setOpen(false)
          }}
          disabled={!exporter}
          placeholder={labelText}
          data-testid="filter-interface-input"
          className="font-mono text-[12px] bg-ink border border-line text-text px-2 py-1 outline-none focus:border-accent w-[260px] disabled:bg-surface disabled:text-faint disabled:cursor-not-allowed"
        />
      )}
      {open && rows.length > 0 && !directionChip && (
        <ul className="absolute z-20 top-full left-[120px] mt-1 max-h-[320px] overflow-auto bg-ink border border-line shadow-lg min-w-[300px]">
          {rows.map(({ iface: i, under }) => {
            const lag = lagOf(i)
            return (
            <li key={i.ifindex}>
              <button
                type="button"
                data-testid={`iface-option-${i.ifindex}`}
                data-under-lag={under ? 'true' : undefined}
                onMouseDown={(e) => {
                  e.preventDefault()
                  submit(i)
                }}
                className={`block w-full text-left py-1.5 pr-3 font-mono text-[12px] hover:bg-surface ${under ? 'pl-7' : 'pl-3'}`}
              >
                <div className="flex items-baseline gap-2">
                  <span className="text-text truncate">
                    {i.if_descr || `ifindex ${i.ifindex}`}
                  </span>
                  <span className="text-faint text-[10.5px]">
                    ifindex {i.ifindex}
                  </span>
                  <IfaceFlowsNote
                    row={seen.byIfindex.get(i.ifindex)}
                    direction={direction}
                    // An empty reply marks nothing: the device has no
                    // flows to show at all (silent, or not a listed
                    // device), which is not a fact about any one port.
                    known={seen.rows !== undefined && seen.rows.length > 0}
                    complete={seen.complete}
                    ifindex={i.ifindex}
                  />
                </div>
                {lag && (
                  <div className="text-dim text-[10.5px] truncate" data-testid={`iface-option-lag-${i.ifindex}`}>
                    member of {lag.name}
                  </div>
                )}
                {i.if_alias && (
                  <div className="text-faint text-[10.5px] italic truncate">
                    {i.if_alias}
                  </div>
                )}
              </button>
            </li>
            )
          })}
        </ul>
      )}
    </div>
  )
}

// IfaceFlowsNote is the right-hand note on a picker row: the bytes the
// interface carried in the chosen direction, or that it carried no
// flows that way (and what it carried the other way, if anything).
// Nothing while the totals load or fail, and nothing for an interface
// a full-length reply may simply have left out.
function IfaceFlowsNote({
  row,
  direction,
  known,
  complete,
  ifindex,
}: {
  row: TopInterface | undefined
  direction: IfaceKey
  known: boolean
  complete: boolean
  ifindex: number
}) {
  if (!known) return null
  const word = IFACE_DIR_WORD[direction]
  const here = ifaceDirFlows(row, direction)
  if (here > 0) {
    return (
      <span className="ml-auto text-dim text-[10.5px] whitespace-nowrap" data-testid={`iface-option-flows-${ifindex}`}>
        {fmt.bytes(ifaceDirBytes(row, direction))} {word}
      </span>
    )
  }
  if (!row && !complete) return null
  const other: IfaceKey = direction === 'input_ifindex' ? 'output_ifindex' : 'input_ifindex'
  const there = ifaceDirFlows(row, other)
  return (
    <span className="ml-auto text-faint text-[10.5px] whitespace-nowrap" data-testid={`iface-option-noflows-${ifindex}`}>
      no flows {word}
      {there > 0 && ` · ${fmt.bytes(ifaceDirBytes(row, other))} ${IFACE_DIR_WORD[other]}`}
    </span>
  )
}

// NoFlowsForInterface explains an empty Investigate table when an
// interface chip is the reason: the device reported no flows on that
// interface in that direction. It offers the interfaces that did carry
// flows that way. It renders nothing when the interface has flows (so
// another chip emptied the table) or the totals are unknown. For an
// interface the totals may have left out it says only what is known
// without them: the port-channel it is a member of, if any. When the
// device has no flows to show on any interface it says that instead,
// and does not blame the interface.
function NoFlowsForInterface({
  qs,
  range,
  onAdd,
}: {
  qs: URLSearchParams
  range: TimeRangeArg
  onAdd: (f: Filter) => void
}) {
  const exporter = qs.get('exporter') ?? undefined
  const inIf = qs.get('input_ifindex')
  const outIf = qs.get('output_ifindex')
  // With both chips set there is no single interface to blame.
  const direction: IfaceKey | null = outIf && !inIf ? 'output_ifindex' : inIf && !outIf ? 'input_ifindex' : null
  const ifindex = Number(direction === 'output_ifindex' ? outIf : inIf)
  const active = !!exporter && direction !== null && Number.isInteger(ifindex)
  const seen = useExporterIfaceFlows(exporter, range, active)
  const inv = useQuery({
    queryKey: ['device-inventory', exporter ?? ''],
    queryFn: () => api.deviceInventory(exporter!),
    enabled: active,
    staleTime: 60_000,
    refetchInterval: false,
  })
  if (!active || direction === null || seen.rows === undefined) return null
  // No interface of this device has flows to show, so the interface
  // chip is not the reason. The flow screens leave out a sender that is
  // not a listed device, and a link or chip can still name one.
  if (seen.rows.length === 0) {
    return (
      <div className="mt-3 text-[12px] font-mono text-dim" data-testid="investigate-noflows-device">
        <div>
          No flows from <span className="text-text">{exporter}</span> are shown for the window, on any
          interface.
        </div>
        <div className="mt-1 text-faint">
          Either it sent none, or it is not a listed device: flows from a forgotten or ignored sender, or
          one still waiting under Devices → Discovered, are left out here.
        </div>
      </div>
    )
  }
  const row = seen.byIfindex.get(ifindex)
  if (ifaceDirFlows(row, direction) > 0) return null
  const names = new Map((inv.data?.interfaces ?? []).map((i) => [i.ifindex, i.if_descr]))
  const name = names.get(ifindex) || row?.if_descr || `ifindex ${ifindex}`
  // The port-channel this interface is a member of, when SNMP read it.
  const lag = lagOf((inv.data?.interfaces ?? []).find((i) => i.ifindex === ifindex))
  const lagPick = lag && (
    <button
      type="button"
      data-testid="investigate-noflows-lag-pick"
      onClick={() =>
        onAdd({
          key: direction,
          value: String(lag.ifindex),
          label: lag.name,
          keyLabel: IFACE_KEY_LABELS[direction],
          via: String(ifindex),
        })
      }
      className="text-accent hover:underline"
    >
      show {lag.name}
    </button>
  )
  if (!row && !seen.complete) {
    // A full-length reply may have left this interface out, so nothing
    // here proves it carried no flows. That it is a member of a
    // port-channel is known all the same, and is the likeliest reason
    // for an empty table on a device with this many interfaces.
    if (!lag) return null
    return (
      <div className="mt-3 text-[12px] font-mono text-faint" data-testid="investigate-lag-hint">
        <span className="text-text">{name}</span> is a member of <span className="text-text">{lag.name}</span>,
        and a device usually reports a member's flows under its port-channel. {lagPick}
      </div>
    )
  }
  const word = IFACE_DIR_WORD[direction]
  const other: IfaceKey = direction === 'input_ifindex' ? 'output_ifindex' : 'input_ifindex'
  const there = ifaceDirFlows(row, other)
  // 0x3FFFFFFF is sFlow's "internal interface" (the device's own CPU),
  // not a port to offer.
  const busy = seen.rows
    .filter((r) => r.ifindex !== SFLOW_INTERNAL_IFINDEX && ifaceDirFlows(r, direction) > 0)
    .slice(0, 6)
  return (
    <div className="mt-3 text-[12px] font-mono text-dim" data-testid="investigate-noflows-iface">
      <div>
        This device reported no flows going <span className="text-text">{word}</span> of{' '}
        <span className="text-text">{name}</span> in the window
        {there > 0 && (
          <>
            {' '}
            (it has {fmt.num(there)} going {IFACE_DIR_WORD[other]}: flip the in/out toggle)
          </>
        )}
        .
      </div>
      {lag ? (
        <div className="mt-1 text-faint" data-testid="investigate-noflows-lag">
          {name} is a member of <span className="text-text">{lag.name}</span>, and a device usually reports
          a member's flows under its port-channel. {lagPick}
        </div>
      ) : (
        <div className="mt-1 text-faint">
          A port in a port-channel is usually reported under the port-channel, and routed traffic under
          its VLAN or sub-interface.
        </div>
      )}
      {busy.length > 0 && (
        <div className="mt-3 flex items-center justify-center gap-2 flex-wrap">
          <span className="text-faint">interfaces with flows {word}:</span>
          {busy.map((r) => (
            <button
              key={r.ifindex}
              type="button"
              data-testid={`investigate-noflows-pick-${r.ifindex}`}
              onClick={() =>
                onAdd({
                  key: direction,
                  value: String(r.ifindex),
                  label: r.if_descr || names.get(r.ifindex) || `ifindex ${r.ifindex}`,
                  keyLabel: IFACE_KEY_LABELS[direction],
                })
              }
              className="px-2 py-1 border border-line hover:border-accent hover:text-text"
            >
              {r.if_descr || names.get(r.ifindex) || `ifindex ${r.ifindex}`}
              <span className="text-faint"> · {fmt.bytes(ifaceDirBytes(r, direction))}</span>
            </button>
          ))}
        </div>
      )}
    </div>
  )
}

function DirectionToggle({
  active,
  onClick,
  disabled,
  testId,
  children,
}: {
  active: boolean
  onClick: () => void
  disabled?: boolean
  testId: string
  children: ReactNode
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      disabled={disabled}
      aria-pressed={active}
      data-testid={testId}
      className={`font-mono text-[11px] px-2 py-1 ${
        active
          ? 'bg-accent-wash text-text'
          : 'bg-ink text-dim hover:text-text'
      } disabled:opacity-50 disabled:cursor-not-allowed`}
    >
      {children}
    </button>
  )
}

/* ----------------------------- Filter builder ----------------------------- */

// FilterBuilder is the cold-start filter form. Lets the operator
// type a value for any FilterKey without having to first see it on
// screen. Validates per-key (IP, port number, ifindex) and submits
// a Filter through onAdd. Pre-populates the value if the same key
// already has a chip — adding the form's value replaces that chip
// (one-value-per-key invariant in useFilters).
function FilterBuilder({
  existing,
  excludeKeys,
  onAdd,
  onCancel,
}: {
  existing: Filter[]
  // excludeKeys removes dimensions from the dropdown — used when the
  // caller pins a dimension externally (e.g. a device-scoped view
  // that already forces exporter).
  excludeKeys?: FilterKey[]
  onAdd: (f: Filter) => void
  onCancel: () => void
}) {
  const excluded = new Set<FilterKey>(excludeKeys ?? [])
  const availableKeys = FILTER_KEYS.filter((k) => !excluded.has(k))
  const defaultKey: FilterKey = availableKeys[0] ?? 'src_addr'
  const [key, setKey] = useState<FilterKey>(defaultKey)
  const [value, setValue] = useState<string>('')
  const [label, setLabel] = useState<string>('')
  const [error, setError] = useState<string | null>(null)
  // Loaded so the exporter key can resolve a hostname like
  // "troy-flex-internet-01" to the underlying IP at submit time. Cheap
  // — the App shell already fetches this, TanStack dedupes the cache.
  const devices = useQuery({
    queryKey: ['devices', 'filter-builder'],
    queryFn: () => api.devices(86_400),
    refetchInterval: false,
    staleTime: 60_000,
  })
  const placeholder = PLACEHOLDERS[key]
  const submit = () => {
    const v = value.trim()
    if (!v) {
      setError('value required')
      return
    }
    // Exporter: accept either an IP literal or a hostname. Match by
    // sys_name (case-insensitive, exact) against the devices list and
    // resolve to the canonical IP so the SQL filter still uses the
    // exporter column unchanged. The chip's label keeps the human
    // name so the operator never sees the IP unless they typed one.
    if (key === 'exporter' && !looksLikeIP(v)) {
      const needle = v.toLowerCase()
      const rows = devices.data?.devices ?? []
      const match = rows.find(
        (d) => d.sys_name && d.sys_name.toLowerCase() === needle,
      )
      if (!match) {
        const partials = rows.filter(
          (d) => d.sys_name && d.sys_name.toLowerCase().includes(needle),
        )
        if (partials.length === 1) {
          // One unambiguous prefix/substring match — accept it.
          const f: Filter = {
            key,
            value: partials[0].exporter,
            label: partials[0].sys_name || partials[0].exporter,
          }
          onAdd(f)
          setValue('')
          setLabel('')
          setError(null)
          return
        }
        if (partials.length > 1) {
          setError(`ambiguous — ${partials.length} exporters match`)
          return
        }
        setError('no exporter with that name')
        return
      }
      const f: Filter = {
        key,
        value: match.exporter,
        label: match.sys_name || match.exporter,
      }
      const lbl = label.trim()
      if (lbl && lbl !== match.exporter) f.label = lbl
      onAdd(f)
      setValue('')
      setLabel('')
      setError(null)
      return
    }
    const validationError = validateValue(key, v)
    if (validationError) {
      setError(validationError)
      return
    }
    const f: Filter = { key, value: v }
    // When filtering by exporter IP, also try to attach the human
    // hostname as the chip label so the chip reads as a name even
    // though the underlying value is an IP.
    if (key === 'exporter' && !label.trim()) {
      const match = (devices.data?.devices ?? []).find((d) => d.exporter === v)
      if (match && match.sys_name) f.label = match.sys_name
    }
    const lbl = label.trim()
    if (lbl && lbl !== v) f.label = lbl
    onAdd(f)
    setValue('')
    setLabel('')
    setError(null)
  }
  // Show a hint when the chosen key already has a chip so the
  // operator knows submitting will replace it.
  const replaces = existing.find((e) => e.key === key)
  return (
    <div
      id="filter-builder"
      className="px-4 py-3 border-t border-line-soft bg-ink flex items-center gap-2 flex-wrap"
    >
      <span className="text-[10.5px] uppercase tracking-[0.1em] text-faint font-semibold mr-1">
        New filter
      </span>
      <select
        value={key}
        onChange={(e) => {
          setKey(e.target.value as FilterKey)
          setError(null)
        }}
        className="font-mono text-[12px] bg-surface border border-line text-text px-2 py-1 outline-none focus:border-accent"
      >
        {availableKeys.map((k) => (
          <option key={k} value={k}>
            {keyLabelFor(k)}
          </option>
        ))}
      </select>
      <input
        value={value}
        onChange={(e) => {
          setValue(e.target.value)
          setError(null)
        }}
        onKeyDown={(e) => {
          if (e.key === 'Enter') submit()
          else if (e.key === 'Escape') onCancel()
        }}
        placeholder={placeholder}
        className="font-mono text-[12px] bg-surface border border-line text-text px-2 py-1 outline-none focus:border-accent w-[220px]"
        autoFocus
      />
      <input
        value={label}
        onChange={(e) => setLabel(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === 'Enter') submit()
          else if (e.key === 'Escape') onCancel()
        }}
        placeholder="display label (optional)"
        className="font-mono text-[12px] bg-surface border border-line text-dim placeholder:text-faint px-2 py-1 outline-none focus:border-accent w-[180px]"
      />
      <button
        onClick={submit}
        className="font-mono text-[11px] px-2.5 py-1 border border-accent bg-accent-wash text-text hover:bg-accent hover:text-ink"
      >
        add
      </button>
      <button
        onClick={onCancel}
        className="font-mono text-[11px] px-2.5 py-1 border border-line text-dim hover:text-text"
      >
        cancel
      </button>
      {error && (
        <span className="font-mono text-[11px] text-crit">· {error}</span>
      )}
      {!error && replaces && (
        <span className="font-mono text-[11px] text-faint italic">
          replaces {keyLabelFor(replaces.key)} · {replaces.label ?? replaces.value}
        </span>
      )}
    </div>
  )
}

const PLACEHOLDERS: Record<FilterKey, string> = {
  exporter: 'exporter name or IP',
  src_addr: 'source IP',
  dst_addr: 'destination IP',
  src_port: 'source port (1–65535)',
  dst_port: 'destination port',
  proto: 'protocol number (6=TCP, 17=UDP)',
  input_ifindex: 'input ifindex',
  output_ifindex: 'output ifindex',
  src_as: 'source ASN (e.g. 13335)',
  dst_as: 'destination ASN',
}

// looksLikeIP returns true when value parses as an IPv4 or IPv6
// literal (or at least the chars that could ever appear in one). The
// FilterBuilder uses this to decide whether to treat an exporter
// filter value as a hostname (resolve via devices list) or an IP
// (use directly). Loose by design — exact validity is enforced by
// validateValue.
function looksLikeIP(v: string): boolean {
  return /^[0-9a-fA-F:.]+$/.test(v) && /[.:]/.test(v)
}

function validateValue(key: FilterKey, value: string): string | null {
  switch (key) {
    case 'exporter':
    case 'src_addr':
    case 'dst_addr':
      return /^[0-9a-fA-F:.]+$/.test(value) ? null : 'expected an IP address'
    case 'src_port':
    case 'dst_port': {
      const n = Number(value)
      if (!Number.isInteger(n) || n < 1 || n > 65535) return 'port 1–65535'
      return null
    }
    case 'proto': {
      const n = Number(value)
      if (!Number.isInteger(n) || n < 0 || n > 255) return 'proto 0–255'
      return null
    }
    case 'input_ifindex':
    case 'output_ifindex':
    case 'src_as':
    case 'dst_as': {
      const n = Number(value)
      if (!Number.isInteger(n) || n < 0) return 'non-negative integer'
      return null
    }
  }
}

function Chip({
  children,
  neutral,
  onRemove,
}: {
  children: ReactNode
  neutral?: boolean
  onRemove?: () => void
}) {
  if (neutral) {
    return (
      <span className="font-mono text-[11px] px-2 py-1 border border-line text-dim">
        {children}
      </span>
    )
  }
  return (
    <span className="font-mono text-[11px] inline-flex items-center gap-1.5 pl-2 pr-1 py-1 border border-accent/40 bg-accent-wash text-text">
      <span>{children}</span>
      {onRemove && (
        <button
          onClick={onRemove}
          className="text-faint hover:text-crit text-[12px] leading-none px-1"
          aria-label="remove filter"
        >
          ×
        </button>
      )}
    </span>
  )
}

/* ----------------------------- Tab bar ----------------------------- */

function TabBar({
  tab,
  onChangeTab,
  sortBy,
  onChangeSort,
  topN,
  onChangeTopN,
}: {
  tab: TabId
  onChangeTab: (t: TabId) => void
  sortBy: TopNSort
  onChangeSort: (s: TopNSort) => void
  topN: number
  onChangeTopN: (n: number) => void
}) {
  return (
    <div className="flex items-center border-b border-line bg-ink">
      {(Object.keys(TAB_LABELS) as TabId[]).map((id) => (
        <Tab key={id} id={id} active={tab} onChange={onChangeTab}>
          {TAB_LABELS[id]}
        </Tab>
      ))}
      <div className="ml-auto flex items-center gap-3 px-4 py-2">
        <Selector
          label="sort"
          value={sortBy}
          onChange={(v) => onChangeSort(v as TopNSort)}
          options={SORT_OPTIONS.map((o) => ({ value: o.id, label: o.label }))}
        />
        <Selector
          label="show"
          value={String(topN)}
          onChange={(v) => onChangeTopN(Number(v))}
          options={TOP_N_OPTIONS.map((n) => ({ value: String(n), label: String(n) }))}
        />
      </div>
    </div>
  )
}

function Tab({
  id,
  active,
  onChange,
  children,
}: {
  id: TabId
  active: TabId
  onChange: (t: TabId) => void
  children: ReactNode
}) {
  const selected = id === active
  return (
    <button
      onClick={() => onChange(id)}
      className={`relative px-4 py-2.5 text-[13px] border-r border-line ${
        selected ? 'text-text' : 'text-dim hover:text-text hover:bg-surface'
      }`}
    >
      {children}
      {selected && <span className="absolute left-0 right-0 -bottom-px h-0.5 bg-accent" />}
    </button>
  )
}

function Selector({
  label,
  value,
  onChange,
  options,
}: {
  label: string
  value: string
  onChange: (v: string) => void
  options: { value: string; label: string }[]
}) {
  return (
    <label className="flex items-center gap-1.5 font-mono text-[11px] text-faint">
      <span className="uppercase tracking-[0.1em]">{label}</span>
      <select
        value={value}
        onChange={(e) => onChange(e.target.value)}
        className="bg-ink border border-line text-text px-1.5 py-0.5 text-[11.5px] outline-none focus:border-accent"
      >
        {options.map((o) => (
          <option key={o.value} value={o.value}>
            {o.label}
          </option>
        ))}
      </select>
    </label>
  )
}

/* ----------------------------- Active panel ----------------------------- */

function ActivePanel({
  tab,
  qs,
  range,
  rangeKey,
  sortBy,
  topN,
  onAdd,
  onRemove,
  onDrill,
}: {
  tab: TabId
  qs: URLSearchParams
  range: TimeRangeArg
  rangeKey: unknown
  sortBy: TopNSort
  topN: number
  onAdd: (f: Filter) => void
  // onRemove lets the Top interfaces [in]/[out] pivots swap a chip for
  // the other direction rather than add to it.
  onRemove: FilterAPI['remove']
  onDrill: (d: FlowDrillDown) => void
}) {
  return (
    <Panel title={TAB_LABELS[tab]} sub={subtitleFor(tab, sortBy)} right="SOURCE · FLOWS">
      {tab === 'talkers' && (
        <TalkersList
          qs={qs}
          onAdd={onAdd}
          onDrill={onDrill}
          range={range}
          rangeKey={rangeKey}
          sortBy={sortBy}
          topN={topN}
        />
      )}
      {tab === 'services' && (
        <ServicesList
          qs={qs}
          onAdd={onAdd}
          onDrill={onDrill}
          range={range}
          rangeKey={rangeKey}
          sortBy={sortBy}
          topN={topN}
        />
      )}
      {tab === 'protocols' && (
        <ProtocolsList
          qs={qs}
          onAdd={onAdd}
          onDrill={onDrill}
          range={range}
          rangeKey={rangeKey}
          sortBy={sortBy}
          topN={topN}
        />
      )}
      {tab === 'asn' && (
        <ASNList
          qs={qs}
          onAdd={onAdd}
          onDrill={onDrill}
          range={range}
          rangeKey={rangeKey}
          sortBy={sortBy}
          topN={topN}
        />
      )}
      {tab === 'conversations' && (
        <ConversationsList
          qs={qs}
          onAdd={onAdd}
          onDrill={onDrill}
          range={range}
          rangeKey={rangeKey}
          sortBy={sortBy}
          topN={topN}
        />
      )}
      {tab === 'interfaces' && (
        <InterfacesList
          qs={qs}
          onAdd={onAdd}
          onRemove={onRemove}
          onDrill={onDrill}
          range={range}
          rangeKey={rangeKey}
          sortBy={sortBy}
          topN={topN}
        />
      )}
    </Panel>
  )
}

function subtitleFor(tab: TabId, sortBy: TopNSort): string {
  const by = `by ${sortBy}`
  switch (tab) {
    case 'talkers':
      return `src → dst · ${by}`
    case 'services':
      return `dst port · ${by}`
    case 'protocols':
      return `share of ${sortBy} total`
    case 'conversations':
      return `5-tuple · ${by}`
    case 'asn':
      return `src AS → dst AS · ${by}`
    case 'interfaces':
      return `per exporter ifindex · in + out · ${by}`
  }
}

/* ----------------------------- Panel chrome ----------------------------- */

function Panel({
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
    <section className="border-b border-line">
      <div className="flex items-baseline gap-3 px-4 py-3 border-b border-line">
        <span className="text-[11px] uppercase tracking-[0.1em] text-dim font-semibold">{title}</span>
        {sub && <span className="font-mono text-[11px] text-faint">{sub}</span>}
        {right && (
          <span className="ml-auto font-mono text-[10px] tracking-[0.06em] text-accent">{right}</span>
        )}
      </div>
      <div>{children}</div>
    </section>
  )
}

/* ----------------------------- Per-panel lists ----------------------------- */

type ListBase = {
  qs: URLSearchParams
  onAdd: (f: Filter) => void
  onDrill: (d: FlowDrillDown) => void
  range: TimeRangeArg
  rangeKey: unknown
  sortBy: TopNSort
  topN: number
}

function TalkersList({ qs, onAdd, onDrill, range, rangeKey, sortBy, topN }: ListBase) {
  const q = useQuery({
    queryKey: ['top-talkers', qs.toString(), rangeKey, sortBy, topN],
    queryFn: () => api.topTalkers(qs, range, topN, sortBy),
    refetchInterval: useLiveInterval(10_000),
    // Keep rows on screen across range / N changes only; a new filter
    // or sort metric is a different question, so show loading instead.
    placeholderData: (prev, prevQuery) =>
      prevQuery?.queryKey[1] === qs.toString() && prevQuery?.queryKey[3] === sortBy
        ? prev
        : undefined,
  })
  return (
    <ListShell loading={q.isLoading} empty={!q.data?.rows.length} error={q.error as Error | undefined}>
      <Rows
        rows={q.data?.rows ?? []}
        keyOf={(r) => `${r.src_addr}>${r.dst_addr}`}
        renderLeft={(r: TopTalker) => <TalkerLeft r={r} onAdd={onAdd} />}
        valueOf={(r) => valueOfRow(sortBy, r)}
        renderRight={(r) => formatValue(sortBy, valueOfRow(sortBy, r))}
        drillFor={(r) => ({
          title: `${r.src_addr} → ${r.dst_addr}`,
          subtitle: 'src→dst pair',
          filters: [
            { key: 'src_addr', value: r.src_addr },
            { key: 'dst_addr', value: r.dst_addr },
          ],
        })}
        onDrill={onDrill}
        sortBy={sortBy}
      />
    </ListShell>
  )
}

// TalkerLeft renders one row of the Top talkers panel. Lifted out of
// renderLeft so it can call useReverseDNS — the same query <Hostname>
// already fires for these IPs, so TanStack dedupes and we get the
// rDNS string for free to use as the chip label. Falls back to the
// IP when no PTR resolves so the chip never flashes empty on click.
function TalkerLeft({ r, onAdd }: { r: TopTalker; onAdd: (f: Filter) => void }) {
  const srcRDNS = useReverseDNS(r.src_addr)?.hostname
  const dstRDNS = useReverseDNS(r.dst_addr)?.hostname
  return (
    <span className="font-mono text-[12px]">
      <FilterTrigger value={r.src_addr} onAdd={onAdd} k="src_addr" label={srcRDNS || undefined}>
        {r.src_addr}
      </FilterTrigger>
      <Hostname ip={r.src_addr} />{' '}
      <span className="text-faint">→</span>{' '}
      <FilterTrigger value={r.dst_addr} onAdd={onAdd} k="dst_addr" label={dstRDNS || undefined}>
        {r.dst_addr}
      </FilterTrigger>
      <Hostname ip={r.dst_addr} />
    </span>
  )
}

function ServicesList({ qs, onAdd, onDrill, range, rangeKey, sortBy, topN }: ListBase) {
  const q = useQuery({
    queryKey: ['top-services', qs.toString(), rangeKey, sortBy, topN],
    queryFn: () => api.topServices(qs, range, topN, sortBy),
    refetchInterval: useLiveInterval(10_000),
    // Keep rows on screen across range / N changes only; a new filter
    // or sort metric is a different question, so show loading instead.
    placeholderData: (prev, prevQuery) =>
      prevQuery?.queryKey[1] === qs.toString() && prevQuery?.queryKey[3] === sortBy
        ? prev
        : undefined,
  })
  return (
    <ListShell loading={q.isLoading} empty={!q.data?.rows.length} error={q.error as Error | undefined}>
      <Rows
        rows={q.data?.rows ?? []}
        keyOf={(r) => `${r.dst_port}_${r.proto}`}
        renderLeft={(r: TopService) => <TopServiceLeft r={r} onAdd={onAdd} />}
        valueOf={(r) => valueOfRow(sortBy, r)}
        renderRight={(r) => formatValue(sortBy, valueOfRow(sortBy, r))}
        drillFor={(r) => ({
          title: `${fmt.proto(r.proto)} port ${r.dst_port}`,
          subtitle: 'service',
          filters: [
            { key: 'dst_port', value: String(r.dst_port) },
            { key: 'proto', value: String(r.proto), label: fmt.proto(r.proto) },
          ],
        })}
        onDrill={onDrill}
        sortBy={sortBy}
      />
    </ListShell>
  )
}

function ProtocolsList({ qs, onAdd, onDrill, range, rangeKey, sortBy, topN }: ListBase) {
  const q = useQuery({
    queryKey: ['top-protocols', qs.toString(), rangeKey, sortBy],
    queryFn: () => api.topProtocols(qs, range, sortBy),
    refetchInterval: useLiveInterval(10_000),
    // Keep rows on screen across range / N changes only; a new filter
    // or sort metric is a different question, so show loading instead.
    placeholderData: (prev, prevQuery) =>
      prevQuery?.queryKey[1] === qs.toString() && prevQuery?.queryKey[3] === sortBy
        ? prev
        : undefined,
  })
  // Protocols return all rows already sorted by the chosen dimension
  // server-side; we still slice to topN client-side so the visual
  // density matches Talkers / Services / Conversations.
  const rows = (q.data?.rows ?? []).slice(0, topN)
  const total = rows.reduce((a, r) => a + valueOfRow(sortBy, r), 0)
  return (
    <ListShell loading={q.isLoading} empty={!rows.length} error={q.error as Error | undefined}>
      <Rows
        rows={rows}
        keyOf={(r) => String(r.proto)}
        renderLeft={(r: TopProtocol) => (
          <span className="font-mono text-[12px]">
            <FilterTrigger k="proto" value={String(r.proto)} onAdd={onAdd} label={fmt.proto(r.proto)}>
              <span className="text-text">{fmt.proto(r.proto)}</span>
            </FilterTrigger>{' '}
            <span className="text-faint">· {r.proto}</span>
          </span>
        )}
        valueOf={(r) => valueOfRow(sortBy, r)}
        renderRight={(r) => {
          const v = valueOfRow(sortBy, r)
          return total > 0 ? `${((v / total) * 100).toFixed(1)}%` : '—'
        }}
        drillFor={(r) => ({
          title: `protocol ${fmt.proto(r.proto)}`,
          subtitle: `IP proto ${r.proto}`,
          filters: [
            { key: 'proto', value: String(r.proto), label: fmt.proto(r.proto) },
          ],
        })}
        onDrill={onDrill}
        sortBy={sortBy}
      />
    </ListShell>
  )
}

function ASNList({ qs, onAdd, onDrill, range, rangeKey, sortBy, topN }: ListBase) {
  const q = useQuery({
    queryKey: ['top-asn', qs.toString(), rangeKey, sortBy, topN],
    queryFn: () => api.topASN(qs, range, topN, sortBy),
    refetchInterval: useLiveInterval(10_000),
    // Keep rows on screen across range / N changes only; a new filter
    // or sort metric is a different question, so show loading instead.
    placeholderData: (prev, prevQuery) =>
      prevQuery?.queryKey[1] === qs.toString() && prevQuery?.queryKey[3] === sortBy
        ? prev
        : undefined,
  })
  const rows = (q.data?.rows ?? []).filter((r) => r.src_as !== 0 || r.dst_as !== 0)
  const dropped = (q.data?.rows.length ?? 0) - rows.length
  return (
    <ListShell loading={q.isLoading} empty={!rows.length} error={q.error as Error | undefined}>
      <Rows
        rows={rows}
        keyOf={(r: TopASN) => `${r.src_as}>${r.dst_as}`}
        renderLeft={(r) => (
          <span className="font-mono text-[12px] text-text">
            {r.src_as !== 0 ? (
              <FilterTrigger
                k="src_as"
                value={String(r.src_as)}
                onAdd={onAdd}
                label={`AS${r.src_as}`}
                keyLabel="src AS"
              >
                AS{r.src_as}
              </FilterTrigger>
            ) : (
              <span className="text-faint">AS—</span>
            )}{' '}
            <span className="text-faint">→</span>{' '}
            {r.dst_as !== 0 ? (
              <FilterTrigger
                k="dst_as"
                value={String(r.dst_as)}
                onAdd={onAdd}
                label={`AS${r.dst_as}`}
                keyLabel="dst AS"
              >
                AS{r.dst_as}
              </FilterTrigger>
            ) : (
              <span className="text-faint">AS—</span>
            )}
            {dropped > 0 && r === rows[0] && (
              <span className="ml-3 font-mono text-[10.5px] text-faint italic">
                · {dropped} unknown AS row{dropped === 1 ? '' : 's'} hidden
              </span>
            )}
          </span>
        )}
        valueOf={(r) => valueOfRow(sortBy, r)}
        renderRight={(r) => formatValue(sortBy, valueOfRow(sortBy, r))}
        drillFor={(r) => {
          const filters: Filter[] = []
          if (r.src_as !== 0) {
            filters.push({
              key: 'src_as',
              value: String(r.src_as),
              label: `AS${r.src_as}`,
            })
          }
          if (r.dst_as !== 0) {
            filters.push({
              key: 'dst_as',
              value: String(r.dst_as),
              label: `AS${r.dst_as}`,
            })
          }
          return {
            title:
              r.src_as && r.dst_as
                ? `AS${r.src_as} → AS${r.dst_as}`
                : r.src_as
                  ? `AS${r.src_as} → unknown`
                  : `unknown → AS${r.dst_as}`,
            subtitle: 'src AS → dst AS',
            filters,
          }
        }}
        onDrill={onDrill}
        sortBy={sortBy}
      />
    </ListShell>
  )
}

function ConversationsList({ qs, onAdd, onDrill, range, rangeKey, sortBy, topN }: ListBase) {
  const q = useQuery({
    queryKey: ['top-conversations', qs.toString(), rangeKey, sortBy, topN],
    queryFn: () => api.topConversations(qs, range, topN, sortBy),
    refetchInterval: useLiveInterval(10_000),
    // Keep rows on screen across range / N changes only; a new filter
    // or sort metric is a different question, so show loading instead.
    placeholderData: (prev, prevQuery) =>
      prevQuery?.queryKey[1] === qs.toString() && prevQuery?.queryKey[3] === sortBy
        ? prev
        : undefined,
  })
  return (
    <ListShell loading={q.isLoading} empty={!q.data?.rows.length} error={q.error as Error | undefined}>
      <Rows
        rows={q.data?.rows ?? []}
        keyOf={(r) => `${r.src_addr}_${r.src_port}_${r.dst_addr}_${r.dst_port}_${r.proto}`}
        renderLeft={(r: TopConversation) => <ConversationLeft r={r} onAdd={onAdd} />}
        valueOf={(r) => valueOfRow(sortBy, r)}
        renderRight={(r) => formatValue(sortBy, valueOfRow(sortBy, r))}
        drillFor={(r) => ({
          title: `${r.src_addr}:${r.src_port} → ${r.dst_addr}:${r.dst_port}`,
          subtitle: `5-tuple · ${fmt.proto(r.proto)}`,
          filters: [
            { key: 'src_addr', value: r.src_addr },
            { key: 'src_port', value: String(r.src_port) },
            { key: 'dst_addr', value: r.dst_addr },
            { key: 'dst_port', value: String(r.dst_port) },
            { key: 'proto', value: String(r.proto), label: fmt.proto(r.proto) },
          ],
        })}
        onDrill={onDrill}
        sortBy={sortBy}
      />
    </ListShell>
  )
}

function InterfacesList({
  qs,
  onAdd,
  onRemove,
  onDrill,
  range,
  rangeKey,
  sortBy,
  topN,
}: ListBase & { onRemove: FilterAPI['remove'] }) {
  const q = useQuery({
    queryKey: ['top-interfaces', qs.toString(), rangeKey, sortBy, topN],
    queryFn: () => api.topInterfaces(qs, range, topN, sortBy),
    refetchInterval: useLiveInterval(10_000),
    // Keep rows on screen across range / N changes only; a new filter
    // or sort metric is a different question, so show loading instead.
    placeholderData: (prev, prevQuery) =>
      prevQuery?.queryKey[1] === qs.toString() && prevQuery?.queryKey[3] === sortBy
        ? prev
        : undefined,
  })
  return (
    <ListShell loading={q.isLoading} empty={!q.data?.rows.length} error={q.error as Error | undefined}>
      <Rows
        rows={q.data?.rows ?? []}
        keyOf={(r: TopInterface) => `${r.exporter}_${r.ifindex}`}
        renderLeft={(r) => <InterfaceLeft r={r} qs={qs} onAdd={onAdd} onRemove={onRemove} />}
        valueOf={(r) => valueOfRow(sortBy, r)}
        renderRight={(r) => <InterfaceRight r={r} sortBy={sortBy} />}
        drillFor={(r) => {
          // Default drill = traffic exiting this interface on this
          // exporter (the most operator-intuitive read of "this
          // interface's traffic"). Operator can pivot to ingress with
          // the dedicated "in" trigger on the left side.
          const exp = labelExporter(r)
          const ifLbl = labelInterface(r)
          return {
            title: `${exp.primary} · ${ifLbl.primary}`,
            subtitle: 'egress on this interface',
            filters: [
              { key: 'exporter', value: r.exporter, label: r.sys_name || undefined },
              {
                key: 'output_ifindex',
                value: String(r.ifindex),
                label: r.if_descr || `ifindex ${r.ifindex}`,
              },
            ],
          }
        }}
        onDrill={onDrill}
        sortBy={sortBy}
      />
    </ListShell>
  )
}

// InterfaceLeft renders the exporter + interface identity and the two
// FilterTriggers that pivot the rest of the page to ingress-only or
// egress-only traffic on this ifindex. Stacked label on top mirrors
// the Devices tab's TwoLine pattern.
function InterfaceLeft({
  r,
  qs,
  onAdd,
  onRemove,
}: {
  r: TopInterface
  // qs is the filter set the panel's rows answer to.
  qs: URLSearchParams
  onAdd: (f: Filter) => void
  onRemove: FilterAPI['remove']
}) {
  const exp = labelExporter(r)
  const ifLbl = labelInterface(r)
  const ifValue = String(r.ifindex)
  const ifLabel = r.if_descr || `ifindex ${r.ifindex}`
  // An ifindex only identifies an interface per exporter (ifindex 1
  // exists on every device), so the [in]/[out] pivots also pin this
  // row's exporter — the same pair the row's drill-down applies.
  // With that exporter pinned, a chip for the other direction holding
  // this ifindex names this same interface, and traffic that both
  // entered and left by it is almost always none: the pivot moves that
  // chip to this direction instead of adding a second. A chip for
  // another interface stays, so [in] here beside an out-iface chip
  // still narrows to traffic crossing between the two. The updates
  // all land in one render, so the URL is written once.
  const addIface = (f: Filter) => {
    const other: FilterKey = f.key === 'input_ifindex' ? 'output_ifindex' : 'input_ifindex'
    if (qs.get(other) === ifValue) onRemove(other, ifValue)
    onAdd({ key: 'exporter', value: r.exporter, label: r.sys_name || undefined })
    onAdd(f)
  }
  return (
    <span className="font-mono text-[12px] inline-flex items-baseline gap-2 min-w-0">
      <FilterTrigger k="exporter" value={r.exporter} onAdd={onAdd} label={r.sys_name || undefined}>
        <span className="text-text truncate">{exp.primary}</span>
      </FilterTrigger>
      <span className="text-faint shrink-0">·</span>
      <span className="text-text truncate">{ifLbl.primary}</span>
      <span className="text-faint shrink-0">
        ifindex {r.ifindex}
      </span>
      <span className="ml-1 shrink-0 inline-flex items-baseline gap-1">
        <FilterTrigger
          k="input_ifindex"
          value={ifValue}
          onAdd={addIface}
          label={ifLabel}
          keyLabel="in iface"
        >
          <span className="text-faint hover:text-accent">[in]</span>
        </FilterTrigger>
        <FilterTrigger
          k="output_ifindex"
          value={ifValue}
          onAdd={addIface}
          label={ifLabel}
          keyLabel="out iface"
        >
          <span className="text-faint hover:text-accent">[out]</span>
        </FilterTrigger>
      </span>
    </span>
  )
}

// InterfaceRight shows the directional split for the active sort
// dimension. "← 1.2 MiB · → 800 KiB" reads naturally: arrow into
// the interface is ingress, arrow out is egress. Total (used for the
// row's progress bar) lives in the Rows component via valueOf.
function InterfaceRight({ r, sortBy }: { r: TopInterface; sortBy: TopNSort }) {
  const inV =
    sortBy === 'packets' ? r.in_packets : sortBy === 'flows' ? r.in_flows : r.in_bytes
  const outV =
    sortBy === 'packets' ? r.out_packets : sortBy === 'flows' ? r.out_flows : r.out_bytes
  return (
    <span className="font-mono text-[12px] tabular text-text inline-flex items-baseline gap-2">
      <span>
        <span className="text-faint">←</span> {formatValue(sortBy, inV)}
      </span>
      <span className="text-faint">·</span>
      <span>
        <span className="text-faint">→</span> {formatValue(sortBy, outV)}
      </span>
    </span>
  )
}

// ConversationLeft renders one row of the Top conversations panel.
// Same rationale as TalkerLeft — useReverseDNS dedupes against the
// <Hostname> queries already in flight, so we get rDNS strings to
// label src/dst chips for free.
function ConversationLeft({ r, onAdd }: { r: TopConversation; onAdd: (f: Filter) => void }) {
  const srcRDNS = useReverseDNS(r.src_addr)?.hostname
  const dstRDNS = useReverseDNS(r.dst_addr)?.hostname
  return (
    <span className="font-mono text-[12px] text-text">
      <FilterTrigger k="src_addr" value={r.src_addr} onAdd={onAdd} label={srcRDNS || undefined}>
        {r.src_addr}
      </FilterTrigger>
      :{r.src_port}
      <Hostname ip={r.src_addr} />{' '}
      <span className="text-faint">→</span>{' '}
      <FilterTrigger k="dst_addr" value={r.dst_addr} onAdd={onAdd} label={dstRDNS || undefined}>
        {r.dst_addr}
      </FilterTrigger>
      :{r.dst_port}
      <Hostname ip={r.dst_addr} />{' '}
      <FilterTrigger k="proto" value={String(r.proto)} onAdd={onAdd} label={fmt.proto(r.proto)}>
        <span className="text-faint">· {fmt.proto(r.proto)}</span>
      </FilterTrigger>
    </span>
  )
}

/* ----------------------------- Generic list ----------------------------- */

function ListShell({
  loading,
  empty,
  error,
  children,
}: {
  loading: boolean
  empty: boolean
  error?: Error
  children: ReactNode
}) {
  if (loading) {
    return <div className="px-4 py-6 text-faint font-mono text-[12px]">loading…</div>
  }
  if (error) {
    return (
      <div className="px-4 py-6 text-crit font-mono text-[12px]">
        error · {error.message}
      </div>
    )
  }
  if (empty) {
    return (
      <div className="px-4 py-8 text-center text-[12px] font-mono text-dim">
        no data in window · drive synth or wait for exporter traffic
      </div>
    )
  }
  return <>{children}</>
}

function Rows<T>({
  rows,
  keyOf,
  renderLeft,
  renderRight,
  valueOf,
  drillFor,
  onDrill,
  sortBy: _sortBy,
}: {
  rows: T[]
  keyOf: (r: T) => string
  renderLeft: (r: T) => ReactNode
  renderRight: (r: T) => ReactNode
  valueOf: (r: T) => number
  drillFor?: (r: T) => FlowDrillDown
  onDrill?: (d: FlowDrillDown) => void
  sortBy: TopNSort
}) {
  const total = rows.reduce((a, r) => a + valueOf(r), 0)
  return (
    <ul>
      {rows.map((r) => {
        const v = valueOf(r)
        const pct = total > 0 ? (v / total) * 100 : 0
        const drill = drillFor?.(r)
        return (
          <li
            key={keyOf(r)}
            onClick={
              drill && onDrill
                ? (e) => {
                    if (isRowClick(e)) onDrill(drill)
                  }
                : undefined
            }
            className={`px-4 py-2 border-b border-line-soft hover:bg-surface group ${drill && onDrill ? 'cursor-pointer' : ''}`}
          >
            <div className="flex items-baseline justify-between gap-3">
              <div className="min-w-0 truncate">{renderLeft(r)}</div>
              <div className="flex items-center gap-3 shrink-0">
                <div className="font-mono text-[12px] tabular text-text">{renderRight(r)}</div>
                {drill && onDrill && (
                  <button
                    type="button"
                    onClick={() => onDrill(drill)}
                    className="font-mono text-[10.5px] tracking-[0.06em] text-accent opacity-0 group-hover:opacity-100 focus-visible:opacity-100 hover:underline"
                  >
                    inspect →
                  </button>
                )}
              </div>
            </div>
            <div className="mt-1.5 h-0.5 bg-line w-full overflow-hidden">
              <div className="h-full bg-accent" style={{ width: `${Math.min(100, Math.max(0, pct))}%` }} />
            </div>
          </li>
        )
      })}
    </ul>
  )
}

/* ----------------------------- Sort helpers ----------------------------- */

type Sortable = { bytes: number; packets?: number; flows?: number }

function valueOfRow(sortBy: TopNSort, r: Sortable): number {
  switch (sortBy) {
    case 'packets':
      return r.packets ?? 0
    case 'flows':
      return r.flows ?? 0
    default:
      return r.bytes
  }
}

function formatValue(sortBy: TopNSort, v: number): string {
  switch (sortBy) {
    case 'packets':
      return `${fmt.num(v)} pkts`
    case 'flows':
      return `${fmt.num(v)} flows`
    default:
      return fmt.bytes(v)
  }
}

/* ----------------------------- TopServiceLeft ----------------------------- */

// TopServiceLeft renders one row of the Top services panel. Lifted
// out of the renderLeft callback so we can call useServiceName here
// — the resolver uses the same /api/services/lookup path the rest of
// the app uses, so custom services land here without a UI change.
function TopServiceLeft({ r, onAdd }: { r: TopService; onAdd: (f: Filter) => void }) {
  const lookup = useServiceName(r.proto, r.dst_port)
  const labelText = lookup.data?.found
    ? lookup.data.primary.name
    : `port ${r.dst_port}`
  return (
    <span className="font-mono text-[12px]">
      <FilterTrigger
        k="dst_port"
        value={String(r.dst_port)}
        onAdd={onAdd}
        label={labelText}
        keyLabel="service"
      >
        <span className="text-text">
          <ServiceLabel proto={r.proto} port={r.dst_port} />
        </span>
      </FilterTrigger>{' '}
      <span className="text-faint">·</span>{' '}
      <FilterTrigger
        k="proto"
        value={String(r.proto)}
        onAdd={onAdd}
        label={fmt.proto(r.proto)}
      >
        <span className="text-faint">{fmt.proto(r.proto)}</span>
      </FilterTrigger>{' '}
      <span className="text-faint">{r.dst_port}</span>
    </span>
  )
}

/* ----------------------------- Investigate ----------------------------- */

const PAGE_SIZE_OPTIONS = [50, 100, 200] as const
const COLLAPSE_KEY = 'flowscope.investigate.collapsed'

// A first click on time, packets or bytes sorts newest / largest
// first; on any other column, A→Z (lowest first). A second click flips
// it.
const DESC_FIRST: ReadonlySet<FlowsListSort> = new Set<FlowsListSort>([
  'observed',
  'packets',
  'bytes',
])

// EXPORT_CONFIRM_ROWS is the size above which an export asks first: a
// file that large is hundreds of megabytes and more than a spreadsheet
// opens.
const EXPORT_CONFIRM_ROWS = 1_000_000

// EXPORT_ROW_BYTES is roughly what one flow takes in the CSV file; the
// size shown is an estimate and says so.
const EXPORT_ROW_BYTES = 150

// exportSizeText is the approximate size of a CSV file of rows flows,
// in decimal units as a file manager shows them.
function exportSizeText(rows: number): string {
  const bytes = rows * EXPORT_ROW_BYTES
  if (bytes < 1e6) return `about ${Math.max(1, Math.round(bytes / 1e3))} KB`
  if (bytes < 1e9) {
    const mb = bytes / 1e6
    return `about ${mb.toFixed(mb < 10 ? 1 : 0)} MB`
  }
  const gb = bytes / 1e9
  return `about ${gb.toFixed(gb < 100 ? 1 : 0)} GB`
}

// exportRowsText says what an export of rows flows holds.
function exportRowsText(rows: number): string {
  if (rows === 0) return 'no matching rows · the file holds the header only'
  return `${fmt.num(rows)} ${rows === 1 ? 'row' : 'rows'} · ${exportSizeText(rows)}`
}

// A refused export is reported by whichever ExportCSV is on screen. The
// request belongs to the page, not to the component that started it
// (api.startFlowsExport), so the answer can arrive after that component
// has gone: the reason is then kept for the next one to show.
let showExportRefusal: ((message: string) => void) | null = null
let unshownExportRefusal: string | null = null

function exportRefused(message: string) {
  if (showExportRefusal) showExportRefusal(message)
  else unshownExportRefusal = message
}

// EXPORT_STARTED_TEXT is the note once the request is with the browser.
// The download is not in the browser's list yet: it appears when the
// api sends its headers, which for a large export is some seconds on.
const EXPORT_STARTED_TEXT =
  'export started · the browser lists the download, and its progress, once the server answers'

type ExportState =
  | { kind: 'idle' }
  // Asking the api how many rows match.
  | { kind: 'counting' }
  // Over EXPORT_CONFIRM_ROWS: the confirm dialog is open.
  | { kind: 'confirming'; rows: number }
  // The count failed. The download is still on offer.
  | { kind: 'uncounted'; message: string }
  // The request is with the browser, which saves the file when the api
  // answers. rows is null when it was started without a count.
  | { kind: 'started'; rows: number | null }
  // The api answered the download request with a refusal.
  | { kind: 'refused'; message: string }

// ExportCSV downloads every row the Investigate table pages through,
// for the same filters, window and order, as one CSV file, however many
// rows that is.
//
// The file is a download of the browser's own (api.startFlowsExport),
// so it never passes through this page's memory and its progress shows
// in the browser's download list, not here. That also means this page
// is told nothing once the download has begun, so it asks first: a
// count of the matching rows says what is about to be downloaded, shows
// a bad filter as a message, and above EXPORT_CONFIRM_ROWS waits for a
// yes. If the api turns the download itself down (another export is
// running, say), its reason is shown here (exportRefused).
//
// An export, once started, does not depend on this component: leaving
// the view or starting another export does not cancel it.
function ExportCSV({
  qs,
  range,
  sort,
  dir,
}: {
  qs: URLSearchParams
  range: TimeRangeArg
  sort: FlowsListSort
  dir: FlowsListDir
}) {
  const confirm = useAppConfirm()
  const [state, setState] = useState<ExportState>({ kind: 'idle' })
  // shape names the rows an export covers: filters, window and order.
  const shape = `${qs.toString()}|${JSON.stringify(range)}|${sort}|${dir}`
  const shapeRef = useRef(shape)
  // counting is the count request in flight, if any.
  const counting = useRef<AbortController | null>(null)
  // The note describes an export of the view as it was. When the view
  // changes, a count still running is dropped and the note goes. An
  // export already started carries on.
  useEffect(() => {
    if (shapeRef.current === shape) return // mounting: nothing to clear
    shapeRef.current = shape
    counting.current?.abort()
    counting.current = null
    setState({ kind: 'idle' })
  }, [shape])
  useEffect(() => () => counting.current?.abort(), [])
  // Refusals come here while this is on screen, with one that arrived
  // while nothing was.
  useEffect(() => {
    const show = (message: string) => setState({ kind: 'refused', message })
    showExportRefusal = show
    if (unshownExportRefusal !== null) {
      show(unshownExportRefusal)
      unshownExportRefusal = null
    }
    return () => {
      if (showExportRefusal === show) showExportRefusal = null
    }
  }, [])

  const start = (rows: number | null) => {
    api.startFlowsExport(qs, range, { sort, dir }, exportRefused)
    setState({ kind: 'started', rows })
  }
  const run = async () => {
    const ranWith = shape
    const ctl = new AbortController()
    counting.current?.abort()
    counting.current = ctl
    setState({ kind: 'counting' })
    let rows: number
    try {
      rows = await api.flowsExportCount(qs, range, ctl.signal)
    } catch (e) {
      if (ctl.signal.aborted) return
      setState({ kind: 'uncounted', message: (e as Error).message })
      return
    } finally {
      if (counting.current === ctl) counting.current = null
    }
    if (ctl.signal.aborted) return
    if (rows > EXPORT_CONFIRM_ROWS) {
      setState({ kind: 'confirming', rows })
      const ok = await confirm({
        title: `Export ${fmt.num(rows)} rows?`,
        body: (
          <>
            The file will hold {fmt.num(rows)} rows, {exportSizeText(rows)}. That is more than a
            spreadsheet opens, and it can take a while to download. Narrow the filters or the time
            range for a smaller file.
          </>
        ),
        confirmLabel: 'download',
        tone: 'warn',
      })
      // The view changed under the dialog: that count is for other rows.
      if (shapeRef.current !== ranWith) return
      if (!ok) {
        setState({ kind: 'idle' })
        return
      }
    }
    start(rows)
  }

  const busy = state.kind === 'counting' || state.kind === 'confirming'
  return (
    <div className="flex items-center gap-2">
      {state.kind === 'confirming' && (
        <span role="status" data-testid="flows-export-status" className="font-mono text-[11px] text-warn">
          {exportRowsText(state.rows)}
        </span>
      )}
      {state.kind === 'started' && (
        <span role="status" data-testid="flows-export-status" className="font-mono text-[11px] text-faint">
          {state.rows !== null && `${exportRowsText(state.rows)} · `}
          {EXPORT_STARTED_TEXT}
        </span>
      )}
      {state.kind === 'uncounted' && (
        <>
          <span role="status" data-testid="flows-export-status" className="font-mono text-[11px] text-warn">
            could not count the rows · {state.message}
          </span>
          <button
            type="button"
            onClick={() => start(null)}
            data-testid="flows-export-anyway"
            title="Start the download without knowing its size"
            className="font-mono text-[11px] tracking-[0.06em] px-2 py-0.5 border border-warn text-warn hover:bg-warn/10"
          >
            download anyway
          </button>
        </>
      )}
      {state.kind === 'refused' && (
        <span role="status" data-testid="flows-export-status" className="font-mono text-[11px] text-crit">
          export refused · {state.message}
        </span>
      )}
      <button
        type="button"
        onClick={run}
        disabled={busy}
        data-testid="flows-export-csv"
        title="Download every row matching these filters in this window, in this order, as CSV. There is no row limit; the size is shown first."
        className="font-mono text-[11px] tracking-[0.06em] px-2 py-0.5 border border-line text-dim hover:text-text hover:border-accent disabled:opacity-60 disabled:cursor-wait"
      >
        {state.kind === 'counting' ? 'counting…' : 'export csv'}
      </button>
    </div>
  )
}

// Investigate is the bottom panel of the Flows tab. Paginated,
// server-sorted by any column (the src → dst column by either end),
// with resizable columns, and filtered through the same chip set as
// the Top panels above. Click any cell value to add or replace a chip
// — the page scrolls back to the top of Investigate after a chip
// change so you don't lose context to a stale page number.
function Investigate({
  qs,
  range,
  rangeKey,
  onAdd,
  onDrill,
}: {
  qs: URLSearchParams
  range: TimeRangeArg
  rangeKey: unknown
  onAdd: (f: Filter) => void
  onDrill: (d: FlowDrillDown) => void
}) {
  const [collapsed, setCollapsed] = useState<boolean>(() => {
    try {
      return localStorage.getItem(COLLAPSE_KEY) === '1'
    } catch {
      return false
    }
  })
  useEffect(() => {
    try {
      localStorage.setItem(COLLAPSE_KEY, collapsed ? '1' : '0')
    } catch {
      // ignore
    }
  }, [collapsed])
  const [pageSize, setPageSize] = useState<number>(50)
  const [page, setPage] = useState<number>(0)
  const [sort, setSort] = useState<FlowsListSort>('observed')
  const [dir, setDir] = useState<FlowsListDir>('desc')

  // Reset to page 0 whenever the underlying narrowing changes — paged
  // offset against a different result set is meaningless.
  const filterKey = qs.toString()
  useEffect(() => {
    setPage(0)
  }, [filterKey, rangeKey, pageSize, sort, dir])

  const offset = page * pageSize
  // Investigate is for studying — no auto-refresh, no window-focus
  // refetch. Operator triggers refresh by changing filters, sort,
  // page size, or hitting next/prev.
  const q = useQuery({
    queryKey: ['flows-list', filterKey, rangeKey, pageSize, offset, sort, dir],
    queryFn: () =>
      api.flowsList(qs, range, {
        limit: pageSize,
        offset,
        sort,
        dir,
      }),
    enabled: !collapsed,
    refetchOnWindowFocus: false,
    refetchInterval: false,
  })
  const data: FlowsListResponse | undefined = q.data
  const flows: RecentFlow[] = data?.flows ?? []
  const hasNext = flows.length === pageSize
  const showingFrom = flows.length === 0 ? 0 : offset + 1
  const showingTo = offset + flows.length
  const cycleSort = (k: FlowsListSort) => {
    if (k === sort) {
      setDir((d) => (d === 'asc' ? 'desc' : 'asc'))
    } else {
      setSort(k)
      setDir(DESC_FIRST.has(k) ? 'desc' : 'asc')
    }
  }
  const sorting = { active: sort, dir, onToggle: cycleSort }

  // j/k row navigation. The highlighted index is reset whenever the
  // result set changes shape (filters, page, sort) so we don't carry
  // a stale row pointer past results that no longer exist. Refs to
  // each <tr> let us call scrollIntoView when the highlight moves
  // off-screen — keyboard users shouldn't have to mouse to follow
  // their own cursor.
  //
  // viaKey tracks whether the last highlight change came from a j/k
  // keypress vs. a reset/clamp side-effect. Only key-driven moves
  // trigger scrollIntoView — otherwise the page would jump when the
  // operator changes filters or pages, which is jarring on a tab
  // dedicated to investigation.
  const [highlight, setHighlight] = useState(0)
  const viaKey = useRef(false)
  const rowRefs = useRef<Array<HTMLTableRowElement | null>>([])
  useEffect(() => {
    setHighlight(0)
    viaKey.current = false
    rowRefs.current = []
  }, [filterKey, rangeKey, pageSize, offset, sort, dir])
  // Clamp if flow count shrinks under the highlighted index between
  // refetches with the same shape — defensive, normally a no-op.
  useEffect(() => {
    if (flows.length === 0) {
      if (highlight !== 0) setHighlight(0)
    } else if (highlight >= flows.length) {
      setHighlight(flows.length - 1)
    }
  }, [flows.length, highlight])
  useEffect(() => {
    if (collapsed) return
    const onKey = (e: KeyboardEvent) => {
      // Don't hijack typing in inputs/textareas/contenteditable. The
      // filter builder, page-size selector, and search all live above
      // this table and the operator hits j/k constantly while typing.
      const ae = document.activeElement as HTMLElement | null
      if (ae) {
        const tag = ae.tagName
        if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') return
        if (ae.isContentEditable) return
      }
      // Bare j/k/Enter only — let modifiers (Cmd-Enter etc.) pass
      // through to the browser / other handlers.
      if (e.metaKey || e.ctrlKey || e.altKey) return
      if (flows.length === 0) return
      if (e.key === 'j') {
        e.preventDefault()
        viaKey.current = true
        setHighlight((h) => (h + 1) % flows.length)
      } else if (e.key === 'k') {
        e.preventDefault()
        viaKey.current = true
        setHighlight((h) => (h - 1 + flows.length) % flows.length)
      } else if (e.key === 'Enter') {
        // Enter on a focused control (a sort button, page button or
        // resize handle) activates that control, not the row.
        if (ae && ae.closest('button, a, [role="separator"]')) return
        const f = flows[highlight]
        if (!f) return
        e.preventDefault()
        onDrill({
          title: `${f.src_addr}:${f.src_port} → ${f.dst_addr}:${f.dst_port}`,
          subtitle: `5-tuple · ${fmt.proto(f.proto)}`,
          filters: [
            { key: 'src_addr', value: f.src_addr },
            { key: 'src_port', value: String(f.src_port) },
            { key: 'dst_addr', value: f.dst_addr },
            { key: 'dst_port', value: String(f.dst_port) },
            { key: 'proto', value: String(f.proto), label: fmt.proto(f.proto) },
          ],
        })
      }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [collapsed, flows, highlight, onDrill])
  useEffect(() => {
    if (!viaKey.current) return
    viaKey.current = false
    const row = rowRefs.current[highlight]
    if (row) row.scrollIntoView({ block: 'nearest' })
  }, [highlight])

  return (
    <section className="border-t border-line">
      <div className="flex items-center gap-3 px-4 py-3 border-b border-line bg-surface">
        <button
          type="button"
          onClick={() => setCollapsed((c) => !c)}
          aria-expanded={!collapsed}
          aria-controls="investigate-body"
          className="flex items-baseline gap-2 text-[11px] uppercase tracking-[0.1em] text-dim font-semibold hover:text-text"
        >
          <span
            aria-hidden
            className={`inline-block text-faint text-[9px] transition-transform ${collapsed ? '' : 'rotate-90'}`}
          >
            ▶
          </span>
          <span>Investigate</span>
        </button>
        <span className="font-mono text-[11px] text-faint">
          paginated · sortable · filtered by chips above
        </span>
        {!collapsed && (
          <div className="ml-auto flex items-center gap-3">
            <ExportCSV qs={qs} range={range} sort={sort} dir={dir} />
            <Selector
              label="rows"
              value={String(pageSize)}
              onChange={(v) => setPageSize(Number(v))}
              options={PAGE_SIZE_OPTIONS.map((n) => ({
                value: String(n),
                label: String(n),
              }))}
            />
          </div>
        )}
      </div>
      {!collapsed && (
        <div id="investigate-body">
          {q.isLoading ? (
            <div className="px-4 py-6 text-faint font-mono text-[12px]">loading…</div>
          ) : q.error ? (
            <div className="px-4 py-6 text-crit font-mono text-[12px]">
              error · {(q.error as Error).message}
            </div>
          ) : flows.length === 0 ? (
            <div className="px-4 py-8 text-center text-[12px] font-mono text-dim">
              no flows match these filters in the window
              <NoFlowsForInterface qs={qs} range={range} onAdd={onAdd} />
            </div>
          ) : (
            <DataTable id="flows-investigate" className="w-full table-fixed" pinLast={INSPECT_COL_PX}>
              <colgroup>
                <col style={{ width: '110px' }} />
                <col style={{ width: '240px' }} />
                <col />
                <col style={{ width: '70px' }} />
                <col style={{ width: '90px' }} />
                <col style={{ width: '90px' }} />
                <col style={{ width: '100px' }} />
                <col style={{ width: `${INSPECT_COL_PX}px` }} />
              </colgroup>
              <thead>
                <tr>
                  <ServerTh sorts={[{ key: 'observed', label: 'time' }]} {...sorting} />
                  <ServerTh sorts={[{ key: 'exporter', label: 'exporter' }]} {...sorting} />
                  <ServerTh
                    sorts={[
                      { key: 'src', label: 'src' },
                      { key: 'dst', label: 'dst' },
                    ]}
                    {...sorting}
                  />
                  <ServerTh sorts={[{ key: 'proto', label: 'proto' }]} {...sorting} />
                  <ServerTh
                    sorts={[
                      {
                        key: 'service',
                        label: 'service',
                        title: 'Sort by protocol, then destination port',
                      },
                    ]}
                    {...sorting}
                  />
                  <ServerTh sorts={[{ key: 'packets', label: 'packets' }]} align="r" {...sorting} />
                  <ServerTh sorts={[{ key: 'bytes', label: 'bytes' }]} align="r" {...sorting} />
                  <Th />
                </tr>
              </thead>
              <tbody>
                {flows.map((f, i) => (
                  <InvestigateRow
                    key={i}
                    f={f}
                    onAdd={onAdd}
                    onDrill={onDrill}
                    highlighted={i === highlight}
                    rowRef={(el) => {
                      rowRefs.current[i] = el
                    }}
                  />
                ))}
              </tbody>
            </DataTable>
          )}
          <div className="flex items-center gap-3 px-4 py-2.5 border-t border-line bg-ink">
            <span className="font-mono text-[11px] text-dim tabular">
              {flows.length === 0
                ? '0 rows'
                : `showing ${fmt.num(showingFrom)}–${fmt.num(showingTo)}`}
            </span>
            <span className="ml-auto flex items-center gap-2">
              <PageBtn disabled={page === 0} onClick={() => setPage((p) => Math.max(0, p - 1))}>
                ← prev
              </PageBtn>
              <span className="font-mono text-[11px] text-faint tabular">
                page {page + 1}
              </span>
              <PageBtn disabled={!hasNext} onClick={() => setPage((p) => p + 1)}>
                next →
              </PageBtn>
            </span>
          </div>
        </div>
      )}
    </section>
  )
}

// The width of the Investigate table's pinned "inspect →" column: the
// button on one line plus the cell padding.
const INSPECT_COL_PX = 92

// InvestigateRow renders one row of the Investigate flow list. A click
// anywhere on the row that is not on one of its filter values opens
// the flow, as its "inspect →" button does; the button stays for the
// keyboard, pinned to the right edge so it is in view however wide the
// table is.
// It is a component of its own so it can call useReverseDNS for
// src/dst (dedupes against the <Hostname> queries already firing in
// the same row) and useServiceName for the dst_port chip — populating
// the human label ("service · https") for the chip the trigger emits.
function InvestigateRow({
  f,
  onAdd,
  onDrill,
  highlighted,
  rowRef,
}: {
  f: RecentFlow
  onAdd: (filter: Filter) => void
  onDrill: (d: FlowDrillDown) => void
  highlighted: boolean
  rowRef: (el: HTMLTableRowElement | null) => void
}) {
  const srcRDNS = useReverseDNS(f.src_addr)?.hostname
  const dstRDNS = useReverseDNS(f.dst_addr)?.hostname
  const dstService = useServiceName(f.proto, f.dst_port)
  const dstPortLabel = dstService.data?.found ? dstService.data.primary.name : undefined
  const inspect = () =>
    onDrill({
      title: `${f.src_addr}:${f.src_port} → ${f.dst_addr}:${f.dst_port}`,
      subtitle: `5-tuple · ${fmt.proto(f.proto)}`,
      filters: [
        { key: 'src_addr', value: f.src_addr },
        { key: 'src_port', value: String(f.src_port) },
        { key: 'dst_addr', value: f.dst_addr },
        { key: 'dst_port', value: String(f.dst_port) },
        { key: 'proto', value: String(f.proto), label: fmt.proto(f.proto) },
      ],
    })
  return (
    <tr
      ref={rowRef}
      data-testid="investigate-row"
      onClick={(e) => {
        if (isRowClick(e)) inspect()
      }}
      className={`hover:bg-surface group cursor-pointer ${highlighted ? 'bg-accent-wash' : ''}`}
    >
      <td className="n text-faint">{fmt.clock(f.observed)}</td>
      <td className="overflow-hidden">
        <FilterTrigger
          k="exporter"
          value={f.exporter}
          onAdd={onAdd}
          label={f.exporter_name || f.exporter}
          block
        >
          <span
            className="font-mono"
            title={f.exporter_name || f.exporter}
          >
            {f.exporter_name || f.exporter}
          </span>
        </FilterTrigger>
        {f.exporter_name && (
          <div
            className="font-mono italic text-faint text-[10.5px] truncate"
            title={f.exporter}
          >
            {f.exporter}
          </div>
        )}
      </td>
      <td className="n truncate">
        <FilterTrigger k="src_addr" value={f.src_addr} onAdd={onAdd} label={srcRDNS || undefined}>
          {f.src_addr}
        </FilterTrigger>
        :
        <FilterTrigger
          k="src_port"
          value={String(f.src_port)}
          onAdd={onAdd}
        >
          {f.src_port}
        </FilterTrigger>
        <Hostname ip={f.src_addr} />{' '}
        <span className="text-faint">→</span>{' '}
        <FilterTrigger k="dst_addr" value={f.dst_addr} onAdd={onAdd} label={dstRDNS || undefined}>
          {f.dst_addr}
        </FilterTrigger>
        :
        <FilterTrigger
          k="dst_port"
          value={String(f.dst_port)}
          onAdd={onAdd}
          label={dstPortLabel}
          keyLabel={dstPortLabel ? 'service' : undefined}
        >
          {f.dst_port}
        </FilterTrigger>
        <Hostname ip={f.dst_addr} />
      </td>
      <td>
        <FilterTrigger
          k="proto"
          value={String(f.proto)}
          onAdd={onAdd}
          label={fmt.proto(f.proto)}
        >
          <span className="font-mono text-accent">{fmt.proto(f.proto)}</span>
        </FilterTrigger>
      </td>
      <td className="n text-dim">
        <ServiceLabel proto={f.proto} port={f.dst_port} fallback="—" />
      </td>
      <td className="r n">{fmt.num(f.packets)}</td>
      <td className="r n">{fmt.bytes(f.bytes)}</td>
      <td className="r">
        <button
          type="button"
          onClick={inspect}
          data-testid="investigate-inspect"
          className="font-mono text-[10.5px] tracking-[0.06em] text-accent whitespace-nowrap hover:underline"
        >
          inspect →
        </button>
      </td>
    </tr>
  )
}

// ServerSort is one sort button in an Investigate header cell: the
// order the server returns the rows in, and the button's text.
type ServerSort = { key: FlowsListSort; label: string; title?: string }

// ServerTh is a header cell of the server-sorted Investigate table. Each
// of sorts is a button (data-testid investigate-sort-<key>) ordering the
// rows by it; the src → dst column holds two, joined by an arrow. Inside
// a DataTable the cell also carries a column-resize handle.
function ServerTh({
  sorts,
  active,
  dir,
  onToggle,
  align,
}: {
  sorts: readonly ServerSort[]
  active: FlowsListSort
  dir: FlowsListDir
  onToggle: (k: FlowsListSort) => void
  align?: 'r'
}) {
  const resizable = useResizable()
  const sorted = sorts.some((s) => s.key === active)
  const className =
    [align === 'r' ? 'r' : '', resizable ? 'th-resizable' : ''].filter(Boolean).join(' ') ||
    undefined
  // A lone button fills its cell (.th-sort); side by side, each takes
  // only the width of its text.
  const fit = sorts.length > 1 ? { width: 'auto' } : undefined
  const buttons = sorts.map((s, i) => {
    const isActive = active === s.key
    return (
      <Fragment key={s.key}>
        {i > 0 && (
          <span aria-hidden className="mx-1.5">
            →
          </span>
        )}
        <button
          type="button"
          onClick={() => onToggle(s.key)}
          data-testid={`investigate-sort-${s.key}`}
          title={s.title}
          style={fit}
          className={`th-sort ${align === 'r' ? 'th-sort-r' : ''} ${isActive ? 'is-active' : ''}`}
        >
          <span>{s.label}</span>
          <span className="th-arrow" aria-hidden>
            {isActive ? (dir === 'asc' ? '▲' : '▼') : '↕'}
          </span>
        </button>
      </Fragment>
    )
  })
  return (
    <th
      className={className}
      aria-sort={sorted ? (dir === 'asc' ? 'ascending' : 'descending') : 'none'}
    >
      {/* Several buttons share a box that cuts them off at the cell
          once the columns are fixed (.th-multi in index.css). */}
      {sorts.length > 1 ? <span className="th-multi">{buttons}</span> : buttons}
      <ColumnResizer name={sorts[0]?.key} />
    </th>
  )
}

function PageBtn({
  disabled,
  onClick,
  children,
}: {
  disabled?: boolean
  onClick: () => void
  children: ReactNode
}) {
  return (
    <button
      type="button"
      disabled={disabled}
      onClick={onClick}
      className="font-mono text-[11px] px-2 py-1 border border-line text-text hover:border-accent disabled:text-faint disabled:hover:border-line disabled:cursor-not-allowed"
    >
      {children}
    </button>
  )
}
