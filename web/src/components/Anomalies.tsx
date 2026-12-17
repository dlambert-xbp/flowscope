import { useQuery } from '@tanstack/react-query'
import { useEffect, useState } from 'react'
import { api, fmt } from '../api'
import type { Anomaly } from '../api'
import {
  ANOMALY_RANGES,
  ANOMALY_RANGE_HOURS,
  ANOMALY_RANGE_PHRASE,
  anomalyMagnitude,
  anomalyPair,
  anomalySeconds,
  durationText,
  ratioText,
  readAnomalyDevice,
  readAnomalyRange,
  withAnomalyDevice,
  withAnomalyRange,
  type AnomalyPair,
  type AnomalyRange,
} from '../lib/anomalies'
import { AlertDetail } from './AlertDetail'

// How many rows the list asks for. A window that holds more says so
// under the table rather than paging: the newest are the ones a person
// troubleshooting wants, and a narrower window shows the rest.
const PAGE = 200

// Anomalies is the Flows → Anomalies view: the alerts whose rule has
// the class "anomaly". They are worth a look while troubleshooting but
// nobody is paged for them, so they are listed here and not in the
// Alerts tab, open and ended alike, over a window of their own (kept
// in the address, see lib/anomalies.ts) rather than the page range:
// the question is "what was unusual lately", whatever the charts show.
//
// The list can be narrowed to one device (?anomalies_device=, also in
// the address): that is where the links from a device's page, an
// alert's detail and Investigate land. The device shows as a chip and
// removing the chip shows every device again.
//
// onInvestigate hands a row's pair to Flows → Investigate; the parent
// owns the filter chips and the sub-view.
export function Anomalies({
  onInvestigate,
}: {
  onInvestigate: (pair: AnomalyPair, anomaly: Anomaly, nowMs: number) => void
}) {
  const [range, setRangeState] = useState<AnomalyRange>(() => readAnomalyRange(window.location.search))
  const [device, setDeviceState] = useState<string>(() => readAnomalyDevice(window.location.search))
  // Back and forward restore the window and the device the address
  // names, and so does a link that lands here while the list is
  // already showing.
  useEffect(() => {
    const onPop = () => {
      setRangeState(readAnomalyRange(window.location.search))
      setDeviceState(readAnomalyDevice(window.location.search))
    }
    window.addEventListener('popstate', onPop)
    return () => window.removeEventListener('popstate', onPop)
  }, [])
  const writeSearch = (search: string) => {
    if (search !== window.location.search) {
      window.history.replaceState(window.history.state, '', window.location.pathname + search + window.location.hash)
    }
  }
  // Render on state change: the window flips first, the address follows.
  const setRange = (next: AnomalyRange) => {
    setRangeState(next)
    writeSearch(withAnomalyRange(window.location.search, next))
  }
  // Set from a row's device or cleared from the chip. State first, the
  // address after, like the window.
  const setDevice = (next: string) => {
    setDeviceState(next)
    writeSearch(withAnomalyDevice(window.location.search, next))
  }
  // The row whose detail is open. Set on click, before any fetch.
  const [selected, setSelected] = useState<Anomaly | null>(null)

  // Keyed under 'alerts' like every other alert-derived query, so
  // anything that invalidates ['alerts'] refreshes this list too. The
  // detail opened from a row is read-only: it has no acknowledge or
  // close, so nothing in this view changes the list itself. A plain
  // interval, not the page's live interval: this list has its own
  // window, and a fixed page range must not freeze it.
  const q = useQuery({
    queryKey: ['alerts', 'anomalies', range, device],
    queryFn: () => api.anomalies({ hours: ANOMALY_RANGE_HOURS[range], exporter: device || undefined, limit: PAGE }),
    refetchInterval: 30_000,
  })
  const rows = q.data?.anomalies ?? []
  // The server's clock, so "ongoing · 3 h" does not depend on the
  // browser's. It moves on with every refetch.
  const serverNow = q.data ? Date.parse(q.data.server_time) : NaN
  const nowMs = Number.isFinite(serverNow) ? serverNow : Date.now()

  return (
    <div data-testid="anomalies-view">
      <div className="flex flex-wrap items-center gap-x-4 gap-y-2 px-6 py-3 border-b border-line bg-ink">
        <p className="text-[12.5px] text-dim max-w-[90ch]">
          Unusual traffic worth a look while troubleshooting. Anomalies are not alerts: they are not listed in the
          Alerts tab and notify nobody. Which rules report here is set per rule in Settings → Per-device rules.
        </p>
        {device && (
          <span
            data-testid="anomalies-device-chip"
            className="inline-flex items-center gap-1.5 font-mono text-[11px] px-2 h-7 border border-accent text-accent bg-accent-wash"
          >
            <span className="text-dim">device ·</span> {device}
            <button
              type="button"
              onClick={() => setDevice('')}
              aria-label={`Show anomalies on every device, not only ${device}`}
              title="Show every device"
              data-testid="anomalies-device-clear"
              className="text-dim hover:text-text"
            >
              ✕
            </button>
          </span>
        )}
        <div role="group" aria-label="Window" className="ml-auto flex items-center gap-2">
          <span className="font-mono text-[10px] uppercase tracking-[0.1em] text-faint">window</span>
          <div className="flex">
            {ANOMALY_RANGES.map((r) => {
              const on = r === range
              return (
                <button
                  key={r}
                  type="button"
                  onClick={() => setRange(r)}
                  aria-pressed={on}
                  data-testid={`anomalies-range-${r}`}
                  className={`relative inline-flex items-center shrink-0 whitespace-nowrap font-mono text-[11px] leading-none px-2 h-7 border -ml-px first:ml-0 ${
                    on
                      ? 'z-10 border-accent text-accent bg-accent-wash'
                      : 'border-line text-dim hover:z-10 hover:border-accent hover:text-text'
                  }`}
                >
                  {r}
                </button>
              )
            })}
          </div>
        </div>
      </div>

      <Body
        range={range}
        device={device}
        rows={rows}
        total={q.data?.total ?? 0}
        // No answer yet for this window: not the same as an empty one.
        loading={q.isLoading || (!q.data && !q.error)}
        error={q.error as Error | null}
        nowMs={nowMs}
        onSelect={setSelected}
        onDevice={setDevice}
        onInvestigate={onInvestigate}
      />

      <AlertDetail open={selected !== null} alert={selected} isAnomaly onClose={() => setSelected(null)} />
    </div>
  )
}

function Body({
  range,
  device,
  rows,
  total,
  loading,
  error,
  nowMs,
  onSelect,
  onDevice,
  onInvestigate,
}: {
  range: AnomalyRange
  device: string
  rows: Anomaly[]
  total: number
  loading: boolean
  error: Error | null
  nowMs: number
  onSelect: (a: Anomaly) => void
  onDevice: (exporter: string) => void
  onInvestigate: (pair: AnomalyPair, anomaly: Anomaly, nowMs: number) => void
}) {
  if (loading) {
    return (
      <div data-testid="anomalies-loading" className="px-6 py-6 text-faint font-mono text-[12px]">
        loading…
      </div>
    )
  }
  // A failed request with nothing to show is an error, never "no
  // anomalies": that would read as all clear when nothing was checked.
  // That holds for a refresh that failed after an empty answer too.
  if (error && rows.length === 0) {
    return (
      <div data-testid="anomalies-error" role="alert" className="px-6 py-6 text-crit font-mono text-[12px]">
        anomalies failed to load · {error.message}
        <span className="block mt-1 text-dim">This is not an all-clear: the list could not be read.</span>
      </div>
    )
  }
  if (rows.length === 0) {
    return (
      <div data-testid="anomalies-empty" className="px-6 py-12 text-center text-[13px] font-mono text-dim">
        no anomalies {device ? `on ${device} ` : ''}in {ANOMALY_RANGE_PHRASE[range]}
      </div>
    )
  }
  return (
    <div className="px-6 pb-6">
      {error && (
        <div data-testid="anomalies-stale" role="alert" className="mt-3 text-crit font-mono text-[12px]">
          could not refresh · {error.message} · showing the last list that loaded
        </div>
      )}
      <table className="mt-3 w-full text-[12.5px] border-collapse" data-testid="anomalies-table">
        <thead>
          <tr className="text-left font-mono text-[10px] uppercase tracking-[0.1em] text-faint border-b border-line">
            <th className="py-1.5 pr-4">when</th>
            <th className="py-1.5 pr-4">what</th>
            <th className="py-1.5 pr-4">by how much</th>
            <th className="py-1.5 pr-4">rule</th>
            <th className="py-1.5" />
          </tr>
        </thead>
        <tbody>
          {rows.map((a) => (
            <Row
              key={a.id}
              anomaly={a}
              nowMs={nowMs}
              // Already narrowed to the one device: naming it on every row
              // would say nothing.
              showDevice={device === ''}
              onSelect={onSelect}
              onDevice={onDevice}
              onInvestigate={onInvestigate}
            />
          ))}
        </tbody>
      </table>
      {total > rows.length && (
        <div data-testid="anomalies-more" className="mt-3 font-mono text-[11.5px] text-dim">
          showing the newest {fmt.num(rows.length)} of {fmt.num(total)} · choose a shorter window to see fewer at a time
        </div>
      )}
    </div>
  )
}

function Row({
  anomaly: a,
  nowMs,
  showDevice,
  onSelect,
  onDevice,
  onInvestigate,
}: {
  anomaly: Anomaly
  nowMs: number
  showDevice: boolean
  onSelect: (a: Anomaly) => void
  onDevice: (exporter: string) => void
  onInvestigate: (pair: AnomalyPair, anomaly: Anomaly, nowMs: number) => void
}) {
  const pair = anomalyPair(a.labels)
  const mag = anomalyMagnitude(a.labels)
  const lasted = durationText(anomalySeconds(a, nowMs))
  return (
    <tr
      className="border-b border-line-soft align-top"
      data-testid="anomaly-row"
      data-anomaly-id={a.id}
      data-active={a.active ? 'true' : 'false'}
    >
      <td className="py-2 pr-4 font-mono whitespace-nowrap">
        <div title={a.opened_at}>{fmt.time(a.opened_at)}</div>
        <div className={a.active ? 'text-warn' : 'text-dim'} data-testid="anomaly-duration">
          {a.active ? `ongoing · ${lasted}` : `lasted ${lasted}`}
        </div>
      </td>
      <td className="py-2 pr-4 min-w-0">
        <div className="font-mono" data-testid="anomaly-scope">
          {pair ? `${pair.src} → ${pair.dst}` : a.scope_display || a.scope}
        </div>
        <button
          type="button"
          onClick={() => onSelect(a)}
          data-testid="anomaly-open"
          className="block text-left text-dim hover:text-accent hover:underline decoration-dotted underline-offset-2"
        >
          {a.title}
        </button>
        {/* The device it was seen on most, for an anomaly that names one.
            Clicking it narrows the list to that device. */}
        {showDevice && a.exporter && (
          <button
            type="button"
            onClick={() => onDevice(a.exporter ?? '')}
            title="Show only the anomalies seen on this device"
            data-testid="anomaly-device"
            className="block text-left font-mono text-[11.5px] text-faint hover:text-accent"
          >
            on {a.exporter}
          </button>
        )}
      </td>
      <td className="py-2 pr-4 font-mono whitespace-nowrap" data-testid="anomaly-magnitude">
        {mag ? (
          <>
            <div className="text-text">{mag.ratio !== null ? `${ratioText(mag.ratio)} the baseline` : '—'}</div>
            {(mag.bytesNow !== null || mag.baselineBytes !== null) && (
              <div className="text-dim">
                {fmt.bytes(mag.bytesNow)} now · {fmt.bytes(mag.baselineBytes)} baseline
              </div>
            )}
          </>
        ) : (
          <span className="text-faint" title="This rule does not report a baseline">
            —
          </span>
        )}
      </td>
      <td className="py-2 pr-4 font-mono text-dim" data-testid="anomaly-rule">
        {a.rule_id}
      </td>
      <td className="py-2 text-right whitespace-nowrap">
        {pair && (
          <button
            type="button"
            onClick={() => onInvestigate(pair, a, nowMs)}
            title="Open Investigate filtered to this source and destination, over the time of the anomaly"
            data-testid="anomaly-investigate"
            className="font-mono text-[11.5px] text-accent hover:text-text"
          >
            investigate →
          </button>
        )}
      </td>
    </tr>
  )
}
