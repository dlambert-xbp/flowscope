import { useQuery } from '@tanstack/react-query'
import { useEffect, useRef, useState } from 'react'
import { HttpError, api, fmt } from '../api'
import type { DeviceLog } from '../api'
import { rangeLabel, rangeSeconds, toApi, useLiveInterval, type TimeRange } from '../timeRange'
import {
  DEFAULT_DEVICE_LOG_VIEW,
  DEVICE_LOG_Q_MAX,
  SEVERITY_CHOICES,
  cutQuery,
  deviceClockDiffers,
  displayText,
  isLongMessage,
  mergeLogs,
  readDeviceLogView,
  severityOf,
  withDeviceLogView,
  type DeviceLogView,
} from '../lib/deviceLogs'

// Rows asked for per page, the api's default.
const PAGE_ROWS = 200
// How long the text filter waits after the last keystroke before it is
// applied: one request per pause in typing, not one per key.
const FILTER_DEBOUNCE_MS = 300
// The api narrows a longer range to its most recent 168 hours.
const MAX_RANGE_SECONDS = 168 * 3600

// Paged is the list once the operator has asked for older messages: a
// copy of every row shown so far, and where the next older page
// starts. It belongs to one range and filter (key) and is dropped when
// either changes. The first page is copied in, not referred to, so a
// later refetch of it cannot move rows out from under the older pages.
type Paged = { key: string; rows: DeviceLog[]; nextBefore: string; hasMore: boolean }

function writeViewToURL(view: DeviceLogView) {
  const next = window.location.pathname + withDeviceLogView(window.location.search, view)
  if (window.location.pathname + window.location.search !== next) {
    window.history.replaceState({}, '', next)
  }
}

// A blank text filter is no filter.
const applied = (text: string) => (text.trim() === '' ? '' : text)

function errorText(e: unknown): string {
  if (e instanceof HttpError && e.status === 404) return 'this device is not listed'
  return e instanceof Error ? e.message : String(e)
}

// LogsTab is the Devices → Logs sub-tab: the syslog messages ingest
// received from this device in the page's time range, newest first by
// the time they arrived.
//
// It asks the api only while it is mounted, and it is mounted only as
// the active sub-tab. The severity and text filters live in the
// address (?dlsev=, ?dlq=). Devices mounts it with key={exporter}, so
// another device starts with no filter, no older pages and nothing
// expanded.
//
// Everything a device sent (message, app, hostname) is drawn as text
// and nothing else: no markup, no links, no class or style made from
// it.
export function LogsTab({
  exporter,
  range,
  rangeKey,
}: {
  exporter: string
  range: TimeRange
  rangeKey: unknown
}) {
  const [severity, setSeverity] = useState<number | null>(
    () => readDeviceLogView(window.location.search).severity,
  )
  // qInput is what is in the box, q what the list is filtered by: q
  // follows qInput after a pause in typing.
  const [qInput, setQInput] = useState<string>(() => readDeviceLogView(window.location.search).q)
  const [q, setQ] = useState<string>(() => applied(readDeviceLogView(window.location.search).q))
  const pending = useRef<ReturnType<typeof setTimeout> | null>(null)
  const cancelPending = () => {
    if (pending.current !== null) {
      clearTimeout(pending.current)
      pending.current = null
    }
  }
  useEffect(() => cancelPending, [])
  // Back/forward, or anything else that announces a new address.
  useEffect(() => {
    const onPop = () => {
      cancelPending()
      const v = readDeviceLogView(window.location.search)
      setSeverity(v.severity)
      setQInput(v.q)
      setQ(applied(v.q))
    }
    window.addEventListener('popstate', onPop)
    return () => window.removeEventListener('popstate', onPop)
  }, [])

  const applyNow = (sev: number | null, text: string) => {
    cancelPending()
    setSeverity(sev)
    setQInput(text)
    setQ(applied(text))
    writeViewToURL({ severity: sev, q: applied(text) })
  }
  const onSeverity = (sev: number | null) => applyNow(sev, qInput)
  const onType = (raw: string) => {
    const text = cutQuery(raw)
    setQInput(text)
    cancelPending()
    // A change of severity cancels this timer and applies the text
    // itself, so the severity captured here is still the current one
    // whenever the timer fires.
    pending.current = setTimeout(() => {
      pending.current = null
      setQ(applied(text))
      writeViewToURL({ severity, q: applied(text) })
    }, FILTER_DEBOUNCE_MS)
  }
  const clearFilters = () => applyNow(DEFAULT_DEVICE_LOG_VIEW.severity, DEFAULT_DEVICE_LOG_VIEW.q)
  const filtersOn = severity !== null || q !== ''

  const apiRange = toApi(range)
  const live = useLiveInterval(15_000)
  // key names the range and filter a list belongs to.
  const key = JSON.stringify([rangeKey, severity, q])
  const keyRef = useRef(key)
  useEffect(() => {
    keyRef.current = key
  }, [key])

  const [paged, setPaged] = useState<Paged | null>(null)
  const [olderBusy, setOlderBusy] = useState(false)
  const [olderError, setOlderError] = useState('')
  // loadSeq tells an answer that is still wanted from one the operator
  // has since turned away from.
  const loadSeq = useRef(0)
  // A new range or filter starts from its first page, in this render.
  const [seenKey, setSeenKey] = useState(key)
  if (seenKey !== key) {
    setSeenKey(key)
    setPaged(null)
    setOlderBusy(false)
    setOlderError('')
  }
  const pagedNow = paged !== null && paged.key === key ? paged : null

  const first = useQuery({
    queryKey: ['device-logs', exporter, rangeKey, severity, q],
    queryFn: () =>
      api.deviceLogs(exporter, apiRange, {
        severity: severity ?? undefined,
        q: q || undefined,
        limit: PAGE_ROWS,
      }),
    // New messages would push rows from the first page into the second
    // while older pages hang below it, so polling stops once any older
    // page is asked for.
    refetchInterval: pagedNow ? false : live,
    // Keep the rows on screen while a new range or filter loads; never
    // show another device's under this one.
    placeholderData: (prev, prevQuery) => (prevQuery?.queryKey[1] === exporter ? prev : undefined),
  })
  // stale: the rows on screen answer the previous range or filter.
  const stale = !pagedNow && first.isPlaceholderData
  const rows = pagedNow ? pagedNow.rows : (first.data?.logs ?? [])
  const hasMore = pagedNow ? pagedNow.hasMore : !!first.data?.has_more && !!first.data.next_before
  const error = pagedNow ? null : first.error
  const loading = !pagedNow && (first.isLoading || (stale && rows.length === 0))

  const loadOlder = async () => {
    if (olderBusy) return
    const base: Paged | null =
      pagedNow ??
      (first.data && !first.isPlaceholderData
        ? {
            key,
            rows: first.data.logs,
            nextBefore: first.data.next_before,
            hasMore: first.data.has_more,
          }
        : null)
    if (!base || !base.hasMore || !base.nextBefore) return
    setOlderBusy(true)
    setOlderError('')
    setPaged(base)
    const seq = ++loadSeq.current
    const wanted = () => loadSeq.current === seq && keyRef.current === base.key
    try {
      const page = await api.deviceLogs(exporter, apiRange, {
        severity: severity ?? undefined,
        q: q || undefined,
        limit: PAGE_ROWS,
        before: base.nextBefore,
      })
      if (!wanted()) return
      setPaged({
        key: base.key,
        rows: mergeLogs(base.rows, page.logs),
        nextBefore: page.next_before,
        hasMore: page.has_more && page.next_before !== '',
      })
      setOlderBusy(false)
    } catch (e) {
      if (!wanted()) return
      setOlderError(errorText(e))
      setOlderBusy(false)
    }
  }
  const backToNewest = () => {
    loadSeq.current++
    setPaged(null)
    setOlderBusy(false)
    setOlderError('')
    void first.refetch()
  }

  const [expanded, setExpanded] = useState<Set<string>>(() => new Set())
  const toggleExpanded = (id: string) =>
    setExpanded((prev) => {
      const next = new Set(prev)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })

  const winLabel = rangeLabel(range)
  const narrowed = rangeSeconds(range) > MAX_RANGE_SECONDS

  return (
    <div className="px-6 py-5" data-testid="device-logs">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-2 pb-2 border-b border-line">
        <span className="text-[11px] uppercase tracking-[0.1em] text-dim font-semibold">Logs</span>
        <span className="font-mono text-[11px] text-faint">
          syslog received from this device · newest first · {winLabel}
        </span>
        <div className="ml-auto flex flex-wrap items-center gap-2">
          <select
            aria-label="Show messages of this severity or worse"
            data-testid="device-logs-severity"
            value={severity === null ? '' : String(severity)}
            onChange={(e) => onSeverity(e.target.value === '' ? null : Number(e.target.value))}
            className="h-7 px-2 bg-ink border border-line font-mono text-[12px] text-text outline-none focus:border-accent"
          >
            <option value="">all severities</option>
            {SEVERITY_CHOICES.map((c) => (
              <option key={c.severity} value={c.severity}>
                {c.label}
              </option>
            ))}
            {/* An address may ask for "debug or worse", which is every
                message; it is listed only then, so the box shows what
                the address says. */}
            {severity === 7 && <option value="7">debug or worse</option>}
          </select>
          <input
            type="text"
            aria-label="Show messages whose text or app contains this"
            placeholder="filter message or app"
            data-testid="device-logs-filter"
            maxLength={DEVICE_LOG_Q_MAX}
            value={qInput}
            onChange={(e) => onType(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter') applyNow(severity, qInput)
            }}
            className="h-7 w-[220px] px-2 bg-ink border border-line font-mono text-[12px] text-text outline-none focus:border-accent"
          />
          {(severity !== null || qInput !== '') && (
            <button
              type="button"
              onClick={clearFilters}
              data-testid="device-logs-clear"
              className="h-7 px-2 border border-line font-mono text-[11px] text-dim hover:border-accent hover:text-text"
            >
              clear filters
            </button>
          )}
        </div>
      </div>

      {narrowed && (
        <div className="pt-2 font-mono text-[11px] text-dim" data-testid="device-logs-narrowed">
          this range is longer than 7 days · logs are listed for its most recent 7 days
        </div>
      )}
      {pagedNow && (
        <div className="pt-2 flex flex-wrap items-baseline gap-3 font-mono text-[11px] text-dim" data-testid="device-logs-paused">
          <span>live updates paused while older messages are loaded</span>
          <button
            type="button"
            onClick={backToNewest}
            data-testid="device-logs-newest"
            className="text-accent hover:underline"
          >
            back to newest
          </button>
        </div>
      )}

      {/* A failed fetch must never read as "no logs": the error is
          shown, and the empty states below are not. Rows from the last
          good fetch of this same range and filter stay on screen. */}
      {error && (
        <div
          role="alert"
          data-testid="device-logs-error"
          className="py-3 text-crit font-mono text-[12px] break-words"
        >
          could not load logs · {errorText(error)}
          {rows.length > 0 && <span className="text-faint"> · showing the last loaded messages</span>}
        </div>
      )}

      {loading ? (
        <div className="py-6 text-dim font-mono text-[12px]" data-testid="device-logs-loading">
          loading…
        </div>
      ) : rows.length === 0 ? (
        error ? null : filtersOn ? (
          <div className="py-8 font-mono text-[12.5px] text-dim" data-testid="device-logs-empty-filtered">
            <span>No messages match these filters in this range.</span>{' '}
            <button
              type="button"
              onClick={clearFilters}
              data-testid="device-logs-empty-clear"
              className="text-accent hover:underline"
            >
              clear filters
            </button>
          </div>
        ) : (
          <div className="py-8 max-w-[78ch]" data-testid="device-logs-empty">
            <p className="font-mono text-[12.5px] text-dim">No logs from this device in this range.</p>
            <p className="mt-2 text-[12.5px] text-faint leading-[1.5]" data-testid="device-logs-hint">
              The device must be configured to send syslog to this server's address on UDP port 514
              (the port your deployment maps to the ingest service), from the same address it sends
              flows from.
            </p>
          </div>
        )
      ) : (
        <>
          <table
            className={`w-full table-fixed ${stale ? 'opacity-60' : ''}`}
            aria-busy={stale}
            data-testid="device-logs-table"
          >
            <colgroup>
              <col style={{ width: '200px' }} />
              <col style={{ width: '100px' }} />
              <col style={{ width: '150px' }} />
              <col />
            </colgroup>
            <thead>
              <tr>
                <th scope="col">received</th>
                <th scope="col">severity</th>
                <th scope="col">app</th>
                <th scope="col">message</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((l) => (
                <LogRow
                  key={l.id}
                  log={l}
                  open={expanded.has(l.id)}
                  onToggle={() => toggleExpanded(l.id)}
                />
              ))}
            </tbody>
          </table>
          <div className="pt-3 flex flex-wrap items-baseline gap-3 font-mono text-[11px] text-dim">
            <span data-testid="device-logs-count">
              {fmt.num(rows.length)} message{rows.length === 1 ? '' : 's'}
            </span>
            {stale ? (
              <span className="text-faint">loading…</span>
            ) : hasMore ? (
              <button
                type="button"
                onClick={loadOlder}
                disabled={olderBusy}
                data-testid="device-logs-older"
                className="px-2 py-0.5 border border-line text-text hover:border-accent disabled:text-faint disabled:cursor-wait"
              >
                {olderBusy ? 'loading…' : olderError ? 'retry loading older' : 'load older'}
              </button>
            ) : (
              <span className="text-faint" data-testid="device-logs-end">
                end of range
              </span>
            )}
            {olderError && (
              <span role="alert" className="text-crit break-words" data-testid="device-logs-older-error">
                could not load older messages · {olderError}
              </span>
            )}
          </div>
        </>
      )}
    </div>
  )
}

function LogRow({ log, open, onToggle }: { log: DeviceLog; open: boolean; onToggle: () => void }) {
  const sev = severityOf(log.severity)
  const message = displayText(log.message)
  const app = displayText(log.app)
  const host = displayText(log.hostname)
  const procid = displayText(log.procid)
  const long = isLongMessage(message)
  const deviceClock = deviceClockDiffers(log.received_at, log.device_time, log.format)
    ? `device clock: ${fmt.time(log.device_time)}`
    : ''
  const under = [deviceClock, host].filter((s) => s !== '').join(' · ')
  return (
    <tr className="align-top" data-testid="device-logs-row" data-severity={log.severity}>
      <td className="n">
        <div className="text-dim truncate" title="when ingest received it">
          {fmt.time(log.received_at)}
        </div>
        {under && (
          <div
            className="text-[10.5px] text-faint truncate"
            title={
              deviceClock
                ? `${under}\nthe device's own timestamp, more than 2 s from when the message arrived; one sent without a zone is read as UTC, and is not shown when it is a whole zone offset away`
                : under
            }
            data-testid="device-logs-row-detail"
          >
            {under}
          </div>
        )}
      </td>
      <td className={`n ${sev.tone}`} data-testid="device-logs-row-severity">
        {sev.word}
      </td>
      <td className="n">
        {app ? (
          <div className="truncate text-dim" title={procid ? `${app}[${procid}]` : app}>
            {app}
          </div>
        ) : (
          <span className="text-faint">—</span>
        )}
      </td>
      <td className="min-w-0">
        <div
          data-testid="device-logs-row-message"
          className={`min-w-0 font-mono text-[12px] text-text whitespace-pre-wrap [overflow-wrap:anywhere] ${
            long && !open ? 'line-clamp-3' : ''
          }`}
        >
          {message}
        </div>
        {(long || log.truncated) && (
          <div className="mt-0.5 flex items-baseline gap-3 font-mono text-[10.5px]">
            {long && (
              <button
                type="button"
                onClick={onToggle}
                aria-expanded={open}
                data-testid={`device-logs-expand-${log.id}`}
                className="text-accent hover:underline"
              >
                {open ? 'less' : 'more'}
              </button>
            )}
            {log.truncated && (
              <span
                className="text-faint"
                title="the device sent a longer message; ingest keeps the first 2048 bytes"
                data-testid="device-logs-row-truncated"
              >
                cut at 2048 bytes
              </span>
            )}
          </div>
        )}
      </td>
    </tr>
  )
}
