import { useQuery } from '@tanstack/react-query'
import { useEffect, useMemo, useState } from 'react'
import { api, fmt, isEpoch, saveFile } from '../api'
import type { Device, ExporterHealthRow } from '../api'
import { rangeLabel, type TimeRange } from '../timeRange'
import { DEVICE_STATE_LABEL, countDeviceStates, type DeviceState } from '../lib/deviceState'
import {
  DEFAULT_FLEET_VIEW,
  FLEET_COLUMNS,
  FLEET_PAGE_SIZE,
  FLEET_STATE_FILTERS,
  FLEET_VENDOR_UNKNOWN,
  buildFleetRows,
  countFleetRefinements,
  devicesHref,
  filterFleet,
  filterUnlisted,
  fleetCSV,
  fleetModel,
  fleetName,
  fleetVendors,
  fmtLossPct,
  formatAgo,
  isPlainClick,
  pageCount,
  readFleetView,
  sortFleet,
  unlistedLoss,
  writeFleetView,
  type FleetRow,
  type FleetSortKey,
  type FleetStateFilter,
  type FleetView,
  type UnlistedLoss,
} from '../lib/fleet'
import { DataTable, Th } from './sortable'

const STATE_TONE: Record<DeviceState['kind'], { dot: string; text: string }> = {
  reporting: { dot: 'bg-ok', text: 'text-dim' },
  down: { dot: 'bg-crit', text: 'text-crit' },
  snmp_only: { dot: 'bg-faint', text: 'text-faint' },
}

const STATE_FILTER_LABEL: Record<FleetStateFilter, string> = {
  all: 'all',
  ...DEVICE_STATE_LABEL,
}

// stateText names a row's state and when the device was last heard
// from. A pinned range does not refetch, so "Ns ago" would go stale
// there: it shows the time itself.
function stateText(state: DeviceState, lastHeard: string | undefined, pinned: boolean): string {
  const label = DEVICE_STATE_LABEL[state.kind]
  if (state.kind === 'snmp_only' || !lastHeard) return label
  if (!pinned) return `${label} · ${formatAgo(state.since)}`
  return `${label} · ${state.kind === 'down' ? fmt.time(lastHeard) : fmt.clock(lastHeard)}`
}

function lossTone(pct: number): string {
  return pct >= 5 ? 'text-crit' : pct >= 0.5 ? 'text-warn' : 'text-ok'
}

// csvFileName names the export after the moment it was made, in UTC,
// in the form the flow export uses.
function csvFileName(at: Date): string {
  const p = (n: number) => String(n).padStart(2, '0')
  const stamp =
    `${at.getUTCFullYear()}${p(at.getUTCMonth() + 1)}${p(at.getUTCDate())}` +
    `T${p(at.getUTCHours())}${p(at.getUTCMinutes())}${p(at.getUTCSeconds())}Z`
  return `flowscope-devices-${stamp}.csv`
}

// viewIsDefault: nothing filtered, the default order, the first page.
function viewIsDefault(v: FleetView): boolean {
  return (
    v.q === '' &&
    v.state === 'all' &&
    v.vendor === '' &&
    !v.alerting &&
    !v.loss &&
    !v.attention &&
    v.sort === null &&
    v.page === 1
  )
}

// One segment of the state group. The segments overlap by a pixel so
// they share a border; the pressed one (and the one under the pointer)
// is raised above its neighbours, or the next segment would paint over
// its right edge. The same height as the text input beside the group,
// and one line whatever the width.
const segmentBtn = (on: boolean) =>
  `relative inline-flex items-center shrink-0 whitespace-nowrap font-mono text-[11px] leading-none px-2 h-7 border ${
    on
      ? 'z-10 border-accent text-accent bg-accent-wash'
      : 'border-line text-dim hover:z-10 hover:border-accent hover:text-text'
  }`

// RefineToggle is one "show only" refinement: a checkbox-like toggle,
// lighter than the state segments it narrows, with how many devices of
// the whole fleet it matches on its own (null: not known).
function RefineToggle({
  on,
  onToggle,
  label,
  count,
  title,
  testId,
}: {
  on: boolean
  onToggle: () => void
  label: string
  count: number | null
  title: string
  testId: string
}) {
  return (
    <button
      type="button"
      aria-pressed={on}
      onClick={onToggle}
      data-testid={testId}
      title={title}
      className={`inline-flex items-center gap-1.5 whitespace-nowrap font-mono text-[11px] leading-none h-7 px-1.5 hover:text-text ${
        on ? 'text-text' : 'text-dim'
      }`}
    >
      <span
        aria-hidden="true"
        className={`inline-block shrink-0 w-2.5 h-2.5 border ${on ? 'bg-accent border-accent' : 'border-line'}`}
      />
      {label}
      <span className="text-faint tabular" data-testid={`${testId}-count`}>
        {count === null ? '—' : fmt.num(count)}
      </span>
    </button>
  )
}

// FleetTable is the Devices tab with no device selected: every listed
// device in one table, with the per-device traffic, loss and alert
// figures. The whole list is loaded (/api/devices returns it in one
// response); filtering and sorting run over all of it in the browser,
// and one page of FLEET_PAGE_SIZE rows is rendered at a time. The
// filters, the sort and the page live in the URL (lib/fleet), so a
// link from Overview, a reload or a shared link lands on the same view.
export function FleetTable({
  devices,
  loading,
  error,
  serverNowMs,
  health,
  healthLoading,
  healthError,
  range,
  onSelect,
}: {
  devices: Device[]
  loading: boolean
  error: Error | null
  serverNowMs: number
  // Per-(exporter, source) loss rows for the selected range.
  health: ExporterHealthRow[]
  healthLoading: boolean
  healthError: Error | null
  range: TimeRange
  onSelect: (exporter: string) => void
}) {
  // Opened and acknowledged alerts. The same key and fetch as Overview,
  // so the two share one cache entry. Alerts aren't time-windowed; keep
  // polling under a pinned range.
  const alerts = useQuery({
    queryKey: ['alerts', 'list', 'unresolved'],
    queryFn: () => api.alerts(),
    refetchInterval: 5000,
  })
  const pinned = range.kind === 'absolute'
  // Figures that failed to load, or have not loaded yet, are unknown to
  // the rows ("—"), never zero: a failed refetch must not leave the
  // last good ones on screen as if current.
  const lossKnown = !healthError && !healthLoading
  const alertsKnown = !alerts.error && alerts.data !== undefined
  const alertList = alerts.data?.alerts
  const rows = useMemo(
    () =>
      buildFleetRows({
        devices,
        nowMs: serverNowMs,
        health: lossKnown ? health : undefined,
        alerts: alertsKnown ? alertList : undefined,
        pinned,
      }),
    [devices, serverNowMs, health, lossKnown, alertList, alertsKnown, pinned],
  )

  const [view, setViewState] = useState<FleetView>(() => readFleetView())
  useEffect(() => {
    const onPop = () => setViewState(readFleetView())
    window.addEventListener('popstate', onPop)
    return () => window.removeEventListener('popstate', onPop)
  }, [])
  // The view changes on screen first, then in the URL. Any change other
  // than turning the page goes back to the first page.
  const setView = (patch: Partial<FleetView>) => {
    const next = { ...view, page: 1, ...patch }
    setViewState(next)
    writeFleetView(next)
  }
  // With no column chosen the table is by name, A to Z, and the name
  // header says so; narrowed to the devices that need attention it is
  // worst first, which is no column's order.
  const shownSort: FleetSortKey | null = view.sort ?? (view.attention ? null : 'name')
  const shownDir = view.sort ? view.dir : 'asc'
  const toggleSort = (key: string) => {
    const k = key as FleetSortKey
    setView({
      sort: k,
      dir: shownSort === k ? (shownDir === 'asc' ? 'desc' : 'asc') : FLEET_COLUMNS[k].first,
    })
  }

  const filtered = useMemo(() => filterFleet(rows, view), [rows, view])
  const sorted = useMemo(
    () => sortFleet(filtered, view.sort, view.dir, view.attention),
    [filtered, view.sort, view.dir, view.attention],
  )
  const pages = pageCount(sorted.length)
  // A page past the end (a filter narrowed the list, or the link is
  // old) shows the last page there is.
  const page = Math.min(view.page, pages)
  const start = (page - 1) * FLEET_PAGE_SIZE
  const visible = sorted.slice(start, start + FLEET_PAGE_SIZE)
  const counts = useMemo(() => countDeviceStates(devices, serverNowMs), [devices, serverNowMs])
  // What each "show only" refinement would match on its own, over the
  // whole fleet rather than the rows filtered to.
  const refine = useMemo(() => countFleetRefinements(rows), [rows])
  // The vendors present, for the vendor filter. A vendor a link names
  // that no device is of is still listed, so the filter shows what it
  // is set to.
  const vendors = useMemo(() => {
    const present = fleetVendors(rows)
    return view.vendor === '' || present.some((v) => v.vendor === view.vendor)
      ? present
      : [...present, { vendor: view.vendor, count: 0 }]
  }, [rows, view.vendor])
  // Senders with datagram counts that are not listed devices, under the
  // same filters. Not worked out until the device list is in: before
  // that every sender would look unlisted.
  const unlisted = useMemo(
    () =>
      lossKnown && !loading && !error
        ? filterUnlisted(unlistedLoss(devices, health), view)
        : [],
    [devices, health, lossKnown, loading, error, view],
  )

  const [exported, setExported] = useState<{ devices: number; unlisted: number } | null>(null)
  const exportCSV = () => {
    setExported({ devices: sorted.length, unlisted: unlisted.length })
    saveFile(
      new Blob([fleetCSV(sorted, unlisted)], { type: 'text/csv;charset=utf-8' }),
      csvFileName(new Date()),
    )
  }

  const th = (key: FleetSortKey) => ({
    sortKey: key,
    active: shownSort === key,
    dir: shownDir,
    onToggle: toggleSort,
  })

  // A failed list fetch with nothing loaded before it is an error, not
  // an empty fleet.
  const failed = !!error && devices.length === 0
  return (
    <section data-testid="fleet-table" className="overflow-auto min-w-0">
      <header className="px-6 pt-5 pb-3 border-b border-line bg-surface">
        <div className="flex flex-wrap items-baseline gap-x-3 gap-y-1">
          <h1 className="font-mono text-[18px] font-semibold tracking-tight text-text">
            All devices
          </h1>
          <span className="font-mono text-[11px] text-faint">
            state {pinned ? 'when loaded' : 'now'} · traffic, loss and interfaces over{' '}
            {rangeLabel(range)}
          </span>
        </div>
        <div className="mt-3 flex flex-wrap items-center gap-2">
          <input
            type="search"
            value={view.q}
            onChange={(e) => setView({ q: e.target.value })}
            placeholder="filter by name, address, location or model…"
            aria-label="Filter devices by name, address, location, vendor or model"
            data-testid="fleet-filter-text"
            className="h-7 w-[280px] max-w-full px-2 bg-ink border border-line text-[12.5px] outline-none focus:border-accent"
          />
          <div className="flex" role="group" aria-label="Filter by state" data-testid="fleet-state-group">
            {FLEET_STATE_FILTERS.map((s) => (
              <button
                key={s}
                type="button"
                aria-pressed={view.state === s}
                onClick={() => setView({ state: s })}
                data-testid={`fleet-state-${s}`}
                className={`${segmentBtn(view.state === s)} -ml-px first:ml-0`}
              >
                {STATE_FILTER_LABEL[s]}
                <span className="ml-1.5 text-faint tabular">
                  {loading || failed ? '—' : fmt.num(s === 'all' ? devices.length : counts[s])}
                </span>
              </button>
            ))}
          </div>
          <span className="ml-auto flex items-center gap-2">
            {exported !== null && (
              <span role="status" data-testid="fleet-export-status" className="font-mono text-[11px] text-faint">
                exported {fmt.num(exported.devices)} {exported.devices === 1 ? 'device' : 'devices'}
                {exported.unlisted > 0 &&
                  ` and ${fmt.num(exported.unlisted)} ${exported.unlisted === 1 ? 'sender' : 'senders'} not listed as devices`}
              </span>
            )}
            <button
              type="button"
              onClick={exportCSV}
              disabled={loading || failed || (sorted.length === 0 && unlisted.length === 0)}
              data-testid="fleet-export-csv"
              title="Download every device matching these filters, in this order, as CSV; senders with loss that are not listed as devices follow"
              className="font-mono text-[11px] tracking-[0.06em] px-2 h-7 border border-line text-dim hover:text-text hover:border-accent disabled:opacity-60 disabled:cursor-not-allowed"
            >
              export csv
            </button>
          </span>
        </div>
        {/* Refinements of the row above: lighter, and counted over the
            whole fleet. */}
        <div
          className="mt-2 flex flex-wrap items-center gap-x-2 gap-y-1"
          role="group"
          aria-label="Show only"
          data-testid="fleet-refinements"
        >
          <span className="font-mono text-[11px] text-faint">show only</span>
          <RefineToggle
            on={view.alerting}
            onToggle={() => setView({ alerting: !view.alerting })}
            label="alerting"
            count={loading || failed ? null : refine.alerting}
            title="Only devices with an open or acknowledged alert"
            testId="fleet-toggle-alerting"
          />
          <RefineToggle
            on={view.loss}
            onToggle={() => setView({ loss: !view.loss })}
            label="with loss"
            count={loading || failed ? null : refine.loss}
            title="Only devices with sequence gaps in the selected range"
            testId="fleet-toggle-loss"
          />
          <RefineToggle
            on={view.attention}
            onToggle={() => setView({ attention: !view.attention })}
            label="needs attention"
            count={loading || failed ? null : refine.attention}
            title="Only devices that are down, have an open or acknowledged alert, or have sequence gaps"
            testId="fleet-toggle-attention"
          />
          <select
            value={view.vendor}
            onChange={(e) => setView({ vendor: e.target.value })}
            aria-label="Filter by vendor"
            data-testid="fleet-vendor-filter"
            title="Only devices of one vendor, as named by the sysObjectID SNMP read"
            className={`font-mono text-[11px] h-7 px-1.5 bg-ink border outline-none focus:border-accent ${
              view.vendor ? 'border-accent text-accent' : 'border-line text-dim'
            }`}
          >
            <option value="">all vendors</option>
            {vendors.map((v) => (
              <option key={v.vendor} value={v.vendor} data-testid="fleet-vendor-option">
                {(v.vendor === FLEET_VENDOR_UNKNOWN ? 'unknown vendor' : v.vendor) +
                  (loading || failed ? '' : ` · ${fmt.num(v.count)}`)}
              </option>
            ))}
          </select>
          {!viewIsDefault(view) && (
            <button
              type="button"
              onClick={() => setView(DEFAULT_FLEET_VIEW)}
              data-testid="fleet-reset"
              title="Clear the filters and go back to the default order: devices that need attention first, then by bytes"
              className="font-mono text-[11px] px-2 h-7 text-accent hover:underline"
            >
              reset view
            </button>
          )}
        </div>
      </header>

      {/* A failed fetch is said out loud, next to whatever it leaves
          stale or blank. */}
      {error && (
        <div data-testid="fleet-error" role="alert" className="px-6 py-3 text-[12px] font-mono text-crit break-words border-b border-line-soft">
          devices: {error.message}
          {devices.length > 0 && <span className="text-faint"> · showing the last loaded list</span>}
        </div>
      )}
      {healthError && !failed && (
        <div data-testid="fleet-loss-error" role="alert" className="px-6 py-2 text-[12px] font-mono text-crit break-words border-b border-line-soft">
          loss and sequence gaps unavailable: {healthError.message}
        </div>
      )}
      {alerts.error && !failed && (
        <div data-testid="fleet-alerts-error" role="alert" className="px-6 py-2 text-[12px] font-mono text-crit break-words border-b border-line-soft">
          alerts unavailable: {alerts.error.message}
        </div>
      )}

      {loading ? (
        <div data-testid="fleet-loading" className="px-6 py-6 text-faint font-mono text-[12px]">
          loading…
        </div>
      ) : failed ? null : devices.length === 0 ? (
        <div data-testid="fleet-empty" className="px-6 py-10 text-center text-[12px] font-mono text-dim">
          no devices known
        </div>
      ) : (
        <>
          <div className="px-6 py-2 flex flex-wrap items-center gap-3 font-mono text-[11px] text-dim border-b border-line-soft">
            <span data-testid="fleet-count">
              {sorted.length === 0 ? (
                '0'
              ) : (
                <span data-testid="fleet-range">
                  {fmt.num(start + 1)}–{fmt.num(start + visible.length)}
                </span>
              )}{' '}
              of <span data-testid="fleet-filtered-count">{fmt.num(sorted.length)}</span>
              {sorted.length === rows.length ? (
                ' devices'
              ) : (
                <>
                  {' '}
                  matching · <span data-testid="fleet-total-count">{fmt.num(rows.length)}</span> devices
                  in all
                </>
              )}
            </span>
            {pages > 1 && (
              <span className="flex items-center gap-2" data-testid="fleet-pager">
                <button
                  type="button"
                  disabled={page <= 1}
                  onClick={() => setView({ page: page - 1 })}
                  data-testid="fleet-prev"
                  className="px-2 py-0.5 border border-line hover:border-accent hover:text-text disabled:opacity-50 disabled:cursor-not-allowed"
                >
                  previous
                </button>
                <span data-testid="fleet-page">
                  page {fmt.num(page)} of {fmt.num(pages)}
                </span>
                <button
                  type="button"
                  disabled={page >= pages}
                  onClick={() => setView({ page: page + 1 })}
                  data-testid="fleet-next"
                  className="px-2 py-0.5 border border-line hover:border-accent hover:text-text disabled:opacity-50 disabled:cursor-not-allowed"
                >
                  next
                </button>
              </span>
            )}
          </div>
          {sorted.length === 0 ? (
            <div data-testid="fleet-no-match" className="px-6 py-10 text-center text-[12px] font-mono text-dim">
              no devices match these filters
              {(view.loss || view.attention) && !lossKnown && ' · loss could not be checked'}
              {(view.alerting || view.attention) && !alertsKnown && ' · alerts could not be checked'}
            </div>
          ) : (
            // Thirteen columns: "dense" halves the padding between them
            // (index.css), which is what pays for the model column.
            <DataTable id="devices-fleet" className="w-full dense">
              <thead>
                <tr>
                  <Th {...th('name')}>name</Th>
                  <Th
                    {...th('model')}
                    title="Vendor and model, from the sysObjectID and sysDescr SNMP last read"
                  >
                    model
                  </Th>
                  <Th {...th('address')}>address</Th>
                  <Th {...th('location')}>location</Th>
                  <Th {...th('state')}>state</Th>
                  <Th {...th('flows')} align="r">flows</Th>
                  <Th {...th('bytes')} align="r">bytes</Th>
                  <Th {...th('packets')} align="r">packets</Th>
                  <Th
                    {...th('interfaces')}
                    align="r"
                    title="Interfaces that sent counter samples in the selected range"
                  >
                    ifaces
                  </Th>
                  <Th
                    {...th('loss')}
                    align="r"
                    title="Datagrams missed, as a share of datagrams sent, over the selected range and all of the device's sources"
                  >
                    loss
                  </Th>
                  <Th {...th('seq_gaps')} align="r" title="Datagrams missed, by sequence number">
                    gaps
                  </Th>
                  <Th {...th('alerts')} align="r" title="Open and acknowledged alerts about the device">
                    alerts
                  </Th>
                  <Th {...th('last_walked')} align="r" title="When SNMP last walked the device">
                    walk
                  </Th>
                </tr>
              </thead>
              <tbody>
                {visible.map((r) => (
                  <FleetTableRow
                    key={r.device.exporter}
                    r={r}
                    pinned={pinned}
                    serverNowMs={serverNowMs}
                    onSelect={onSelect}
                  />
                ))}
              </tbody>
            </DataTable>
          )}
          {unlisted.length > 0 && <UnlistedSenders unlisted={unlisted} />}
        </>
      )}
    </section>
  )
}

// UnlistedSenders is the loss of senders that are not listed devices,
// one line per sender and source, most loss first. sFlow loss is
// counted against the address a datagram came from; a device that
// reports another agent address is listed under that one, and its loss
// would otherwise show in no row above. At most FLEET_PAGE_SIZE
// senders are rendered until all are asked for.
function UnlistedSenders({ unlisted }: { unlisted: UnlistedLoss[] }) {
  const [showAll, setShowAll] = useState(false)
  const shown = showAll ? unlisted : unlisted.slice(0, FLEET_PAGE_SIZE)
  return (
    <div data-testid="fleet-unlisted" className="border-t border-line">
      <div className="px-6 py-2 font-mono text-[11px] text-dim border-b border-line-soft">
        <span data-testid="fleet-unlisted-count">
          loss from {fmt.num(unlisted.length)} {unlisted.length === 1 ? 'sender' : 'senders'} not
          listed as devices
        </span>
        <span className="text-faint">
          {' '}
          · datagrams from an address no device is listed under, usually a device that sends
          sFlow from another address than its agent address
        </span>
      </div>
      <table className="w-full">
        <thead>
          <tr>
            <th>address</th>
            <th>source</th>
            <th className="r">datagrams</th>
            <th className="r">seq gaps</th>
            <th className="r">loss</th>
          </tr>
        </thead>
        <tbody>
          {shown.flatMap((u) =>
            u.loss.sources.map((s) => (
              <tr key={`${u.exporter}|${s.source}`} data-testid="fleet-unlisted-row" data-exporter={u.exporter}>
                <td className="font-mono text-dim" data-testid="fleet-unlisted-address">
                  {u.exporter}
                </td>
                <td className="font-mono text-dim" data-testid="fleet-unlisted-source">
                  {s.source}
                </td>
                <td className="r n" data-testid="fleet-unlisted-datagrams">
                  {fmt.num(s.datagrams)}
                </td>
                <td
                  className={`r n ${s.seq_gaps > 0 ? 'text-warn' : 'text-faint'}`}
                  data-testid="fleet-unlisted-seq-gaps"
                >
                  {fmt.num(s.seq_gaps)}
                </td>
                <td className={`r n ${lossTone(s.loss_pct)}`} data-testid="fleet-unlisted-loss">
                  {fmtLossPct(s.loss_pct)}
                </td>
              </tr>
            )),
          )}
        </tbody>
      </table>
      {unlisted.length > FLEET_PAGE_SIZE && (
        <div className="px-6 py-2 font-mono text-[11px]">
          <button
            type="button"
            aria-expanded={showAll}
            onClick={() => setShowAll(!showAll)}
            data-testid="fleet-unlisted-show-all"
            className="text-accent hover:underline"
          >
            {showAll ? `show first ${fmt.num(FLEET_PAGE_SIZE)}` : `show all ${fmt.num(unlisted.length)}`}
          </button>
        </div>
      )}
    </div>
  )
}

function FleetTableRow({
  r,
  pinned,
  serverNowMs,
  onSelect,
}: {
  r: FleetRow
  pinned: boolean
  serverNowMs: number
  onSelect: (exporter: string) => void
}) {
  const d = r.device
  const tone = STATE_TONE[r.state.kind]
  const walked = isEpoch(d.last_walked) ? null : new Date(d.last_walked).getTime()
  const loss = r.loss
  const alerts = r.alerts
  const model = fleetModel(r)
  const descr = (d.sys_descr ?? '').trim()
  const alertTone = !alerts
    ? 'text-faint'
    : alerts.worst.severity === 'critical'
      ? 'text-crit'
      : alerts.worst.severity === 'warning'
        ? 'text-warn'
        : 'text-dim'
  return (
    <tr
      data-testid="fleet-row"
      data-exporter={d.exporter}
      className="hover:bg-surface cursor-pointer"
      onClick={(e) => {
        // A click the browser handles (the name link in a new tab)
        // leaves this tab where it is.
        if (isPlainClick(e)) onSelect(d.exporter)
      }}
    >
      <td className="whitespace-nowrap font-mono max-w-[220px] truncate">
        {/* The link makes the row reachable from the keyboard; its
            plain click is the row's. */}
        <a
          href={devicesHref({ device: d.exporter })}
          data-testid="fleet-name"
          title={fleetName(r)}
          className="hover:text-accent hover:underline"
          onClick={(e) => {
            if (isPlainClick(e)) e.preventDefault()
          }}
        >
          {d.sys_name || '—'}
        </a>
      </td>
      <td
        className={`whitespace-nowrap max-w-[200px] truncate ${model ? 'text-dim' : 'text-faint'}`}
        data-testid="fleet-model"
        title={
          descr ||
          (isEpoch(d.last_walked)
            ? 'SNMP has not walked this device'
            : d.sys_object_id
              ? `sysObjectID ${d.sys_object_id}`
              : 'the device reported no sysObjectID')
        }
      >
        {r.model ? (
          // When the cell is too narrow for both, the vendor gives way
          // first: the model is what tells two rows apart. The space
          // between them is the margin; the text node keeps the
          // cell's text "vendor model".
          <span className="flex">
            <span className="min-w-0 shrink-[9999] truncate">{r.vendor}</span>{' '}
            <span className="min-w-0 ml-[0.3em] truncate" data-testid="fleet-model-name">
              {r.model}
            </span>
          </span>
        ) : (
          model || '—'
        )}
      </td>
      <td className="whitespace-nowrap font-mono text-dim" data-testid="fleet-address">
        {d.exporter}
      </td>
      <td className="whitespace-nowrap text-dim max-w-[120px] truncate" data-testid="fleet-location" title={d.sys_location || undefined}>
        {d.sys_location.trim() || '—'}
      </td>
      <td
        className={`whitespace-nowrap n ${tone.text}`}
        data-testid="fleet-state"
        title={d.last_heard ? `last heard ${fmt.time(d.last_heard)}` : 'never heard from'}
      >
        <span className={`inline-block w-1.5 h-1.5 rounded-full mr-2 align-middle ${tone.dot}`} />
        {stateText(r.state, d.last_heard, pinned)}
      </td>
      <td className="whitespace-nowrap r n" data-testid="fleet-flows">
        {fmt.num(d.flows)}
      </td>
      <td className="whitespace-nowrap r n" data-testid="fleet-bytes" title={`${fmt.num(d.bytes)} bytes`}>
        {fmt.bytes(d.bytes)}
      </td>
      <td className="whitespace-nowrap r n" data-testid="fleet-packets" title={`${fmt.num(d.packets)} packets`}>
        {fmt.compact(d.packets)}
      </td>
      <td className="whitespace-nowrap r n" data-testid="fleet-interfaces">
        {fmt.num(d.iface_count)}
      </td>
      <td
        className={`whitespace-nowrap r n ${loss ? lossTone(loss.loss_pct) : 'text-faint'}`}
        data-testid="fleet-loss"
        title={
          loss
            ? loss.sources
                .map(
                  (s) =>
                    `${s.source}: ${fmtLossPct(s.loss_pct)} · ${fmt.num(s.seq_gaps)} gaps · ${fmt.num(s.datagrams)} datagrams`,
                )
                .join('\n')
            : loss === null
              ? 'no datagram counts for this device in the selected range'
              : 'loss unavailable'
        }
      >
        {loss ? fmtLossPct(loss.loss_pct) : '—'}
      </td>
      <td
        className={`whitespace-nowrap r n ${loss && loss.seq_gaps > 0 ? 'text-warn' : 'text-faint'}`}
        data-testid="fleet-seq-gaps"
      >
        {loss ? fmt.num(loss.seq_gaps) : '—'}
      </td>
      <td
        className={`whitespace-nowrap r n ${alertTone}`}
        data-testid="fleet-alerts"
        title={
          alerts
            ? (['critical', 'warning', 'info'] as const)
                .filter((s) => alerts.bySeverity[s] > 0)
                .map((s) => `${alerts.bySeverity[s]} ${s}`)
                .join(' · ') + (alerts.total === 1 ? ` · ${alerts.worst.title}` : '')
            : alerts === undefined
              ? 'alerts unavailable'
              : undefined
        }
      >
        {alerts === undefined ? '—' : fmt.num(alerts?.total ?? 0)}
      </td>
      <td
        className="r n text-dim"
        data-testid="fleet-last-walk"
        title={walked === null ? 'SNMP has not walked this device' : fmt.time(d.last_walked)}
      >
        {walked === null
          ? 'never'
          : pinned
            ? fmt.time(d.last_walked)
            : formatAgo(Math.max(0, (serverNowMs - walked) / 1000))}
      </td>
    </tr>
  )
}
