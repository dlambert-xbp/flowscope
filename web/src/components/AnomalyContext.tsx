import { useQuery } from '@tanstack/react-query'
import { useMemo } from 'react'
import { api, fmt } from '../api'
import type { Alert, Anomaly } from '../api'
import {
  CONTEXT_ROWS,
  alertAnomalyWindow,
  contextList,
  contextRatio,
  contextSubject,
  contextView,
  countText,
  investigateLookup,
  matchesInvestigate,
  openAnomalies,
  rangeReaching,
  type ChipLike,
  type ContextList,
} from '../lib/anomalyContext'
import { rangeSeconds, type TimeRange } from '../timeRange'

// Anomalies shown where troubleshooting happens: under an alert, on a
// device's page and above Investigate. Each is a short answer to "was
// anything unusual here around then" with a link to Flows → Anomalies
// for the rest. An anomaly is still not an alert: none of these counts
// towards the Alerts tab or its badge.

// Every lookup is keyed under 'alerts' like the list itself, so what
// refreshes alert-derived data refreshes these too.
const KEY = ['alerts', 'anomalies'] as const

/* ----------------------------- shared rows ----------------------------- */

// ContextBody is the inside of a section: its rows and the link, or
// why there are none. Which of those it is, a failed lookup included,
// is contextView's decision.
function ContextBody({
  testid,
  list,
  loading,
  error,
  empty,
  linkLabel,
  onOpen,
}: {
  testid: string
  list: ContextList<Anomaly> | null
  loading: boolean
  error: Error | null
  empty: string
  linkLabel: string
  onOpen: () => void
}) {
  const view = contextView(list, loading, error !== null)
  if (view === 'error') {
    return (
      <div data-testid={`${testid}-error`} role="alert" className="px-6 py-4 text-crit font-mono text-[12px]">
        anomalies could not be looked up · {error?.message}
      </div>
    )
  }
  if (view === 'loading') {
    return (
      <div data-testid={`${testid}-loading`} className="px-6 py-4 text-faint font-mono text-[12px]">
        loading…
      </div>
    )
  }
  if (view === 'empty') {
    return (
      <div data-testid={`${testid}-empty`} className="px-6 py-4 text-faint font-mono text-[12px]">
        {empty}
      </div>
    )
  }
  if (view === 'hidden' || !list) return null
  return (
    <div data-testid={`${testid}-list`}>
      <div className="flex items-baseline gap-3 px-6 pt-3 font-mono text-[12px]">
        <span className="text-text" data-testid={`${testid}-count`}>
          {countText(list.count)}
        </span>
        <button
          type="button"
          onClick={onOpen}
          data-testid={`${testid}-link`}
          className="ml-auto text-[11.5px] text-accent hover:text-text"
        >
          {linkLabel} →
        </button>
      </div>
      <ul className="px-6 py-2">
        {list.rows.map((a) => {
          const ratio = contextRatio(a)
          return (
            <li
              key={a.id}
              data-testid={`${testid}-row`}
              data-anomaly-id={a.id}
              className="grid grid-cols-[max-content_minmax(0,1fr)_max-content] gap-x-4 py-1 font-mono text-[12px] border-b border-line-soft last:border-b-0"
            >
              <span className="text-dim tabular whitespace-nowrap" title={a.opened_at}>
                {fmt.time(a.opened_at)}
              </span>
              <span className="text-text truncate" title={a.title}>
                {contextSubject(a)}
              </span>
              <span className={ratio ? 'text-warn' : 'text-faint'} title={ratio ? 'times the baseline' : undefined}>
                {ratio || (a.active ? 'ongoing' : '—')}
              </span>
            </li>
          )
        })}
      </ul>
      {list.more > 0 && (
        <div data-testid={`${testid}-more`} className="px-6 pb-3 font-mono text-[11.5px] text-dim">
          +{fmt.num(list.more)} more
        </div>
      )}
      {view === 'stale' && (
        <div data-testid={`${testid}-stale`} role="alert" className="px-6 pb-3 text-crit font-mono text-[11.5px]">
          could not refresh · {error?.message}
        </div>
      )}
    </div>
  )
}

/* ----------------------------- under an alert ----------------------------- */

// AlertAnomalies lists the anomalies seen on an alert's device around
// the time of the alert. It renders nothing for an alert that is not
// about one device. isAnomaly says the alert is itself an anomaly (its
// detail was opened from the Anomalies list): it is then left out of
// its own section, which reads "other anomalies".
//
// onNavigate runs before the link leaves, so the caller can close the
// detail: the link may land on the view the detail is open over.
export function AlertAnomalies({
  alert,
  isAnomaly,
  onNavigate,
}: {
  alert: Alert
  isAnomaly?: boolean
  onNavigate?: () => void
}) {
  const exporter = alert.exporter ?? ''
  const closed = alert.state === 'closed'
  const openedAt = alert.first_opened_at || alert.opened_at
  // last_active_at moves with every heartbeat while the alert is open
  // and is only read once it is closed.
  const endedAt = closed ? alert.last_active_at : ''
  // Worked out once per alert and state, not on every render: an open
  // alert's window ends an hour from now, and a window that moved with
  // the clock would be a new query each time.
  const span = useMemo(
    () =>
      alertAnomalyWindow(
        { state: closed ? 'closed' : 'opened', opened_at: openedAt, last_active_at: endedAt },
        Date.now(),
      ),
    [alert.id, closed, openedAt, endedAt],
  )
  const from = span?.from.toISOString() ?? ''
  const to = span?.to.toISOString() ?? ''
  const q = useQuery({
    queryKey: [...KEY, 'around', alert.id, exporter, from, to],
    // One more than the section shows, in case this alert is among them.
    queryFn: () => api.anomalies({ from: span!.from, to: span!.to, exporter, limit: CONTEXT_ROWS + 1 }),
    enabled: exporter !== '' && span !== null,
    refetchInterval: 30_000,
    refetchOnWindowFocus: false,
  })
  if (exporter === '' || span === null) return null
  const list = q.data ? contextList(q.data.anomalies, q.data.total, isAnomaly ? alert.id : undefined) : null
  return (
    <div data-testid="alert-anomalies">
      <ContextBody
        testid="alert-anomalies"
        list={list}
        loading={q.isLoading}
        error={q.error as Error | null}
        empty={
          isAnomaly
            ? 'no other anomalies on this device within an hour of this one'
            : 'no anomalies on this device within an hour of this alert'
        }
        linkLabel="this device in Flows → Anomalies"
        onOpen={() => {
          onNavigate?.()
          openAnomalies({ device: exporter, range: rangeReaching(span.from.getTime(), Date.now()) })
        }}
      />
    </div>
  )
}

/* ----------------------------- on a device's page ----------------------------- */

// DeviceAnomalies is the device page's "Anomalies · last 24h": how
// many there were on this device and the newest of them. A window of
// its own, not the page range, like the Anomalies list it links to.
export function DeviceAnomalies({ exporter }: { exporter: string }) {
  const q = useQuery({
    queryKey: [...KEY, 'device', exporter],
    queryFn: () => api.anomalies({ hours: 24, exporter, limit: CONTEXT_ROWS }),
    refetchInterval: 30_000,
  })
  const list = q.data ? contextList(q.data.anomalies, q.data.total) : null
  return (
    <div data-testid="device-anomalies" className="-mx-6">
      <ContextBody
        testid="device-anomalies"
        list={list}
        loading={q.isLoading}
        error={q.error as Error | null}
        empty="no anomalies on this device in the last 24 hours"
        linkLabel="view in Flows → Anomalies"
        onOpen={() => openAnomalies({ device: exporter, range: '24h' })}
      />
    </div>
  )
}

/* ----------------------------- above Investigate ----------------------------- */

// The most rows asked for when the count has to be made here (see
// InvestigateAnomalies); the api's page limit.
const MATCH_PAGE = 500

// InvestigateAnomalies is the one line above Investigate's results
// when its filters name a device or an address and anomalies were seen
// for them in the page's time range. It is a hint and never in the
// way: nothing is rendered while it loads, when there are none, or
// when the lookup fails.
//
// With an address filter the count is made here from the rows, not
// taken from the api's total: the api matches an address as source or
// destination, and a src chip means source only.
export function InvestigateAnomalies({
  filters,
  locked,
  range,
  rangeKey,
}: {
  filters: readonly ChipLike[]
  locked?: { exporter: string; label?: string }
  range: TimeRange
  rangeKey: unknown
}) {
  const lookup = investigateLookup(filters, locked)
  const byAddr = !!lookup?.addr
  const q = useQuery({
    queryKey: [...KEY, 'investigate', rangeKey, lookup?.exporter ?? '', lookup?.src ?? '', lookup?.dst ?? ''],
    queryFn: async () => {
      // The window is read when the lookup runs, so a trailing range
      // ends now, like the flow table's.
      const to = range.kind === 'absolute' ? range.to : new Date()
      const from = range.kind === 'absolute' ? range.from : new Date(to.getTime() - rangeSeconds(range) * 1000)
      const res = await api.anomalies({
        from,
        to,
        exporter: lookup?.exporter,
        addr: lookup?.addr,
        limit: byAddr ? MATCH_PAGE : 1,
      })
      return { res, fromMs: from.getTime() }
    },
    enabled: lookup !== null,
    // Like the flow table under it: studied, not watched.
    refetchInterval: false,
    refetchOnWindowFocus: false,
    retry: false,
  })
  if (!lookup || !q.data || q.error) return null
  const { res, fromMs } = q.data
  const n = byAddr ? res.anomalies.filter((a) => matchesInvestigate(a, lookup)).length : res.total
  if (n === 0) return null
  // More than one page of candidates: the count is of the page only.
  const atLeast = byAddr && res.total > res.anomalies.length
  return (
    <div
      data-testid="investigate-anomalies"
      className="flex items-baseline gap-2 px-6 py-2 border-b border-line bg-warn-wash font-mono text-[12px] text-dim"
    >
      <span className="text-warn" data-testid="investigate-anomalies-count">
        {atLeast ? `${fmt.num(n)}+ anomalies` : countText(n)}
      </span>
      <span>
        in this range for <span className="text-text">{lookup.subject}</span>
      </span>
      <button
        type="button"
        onClick={() => openAnomalies({ device: lookup.exporter, range: rangeReaching(fromMs, Date.now()) })}
        data-testid="investigate-anomalies-link"
        className="text-accent hover:text-text"
      >
        view →
      </button>
    </div>
  )
}
