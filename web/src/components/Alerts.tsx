import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect, useState, type ReactNode } from 'react'
import { api, fmt, HttpError } from '../api'
import type { Alert, AlertSummary } from '../api'
import {
  bySeverity,
  readAlertView,
  severityCounts,
  SEVERITY_FILTERS,
  withAlertView,
  type AlertState,
  type AlertView,
  type SeverityFilter,
} from '../lib/alertFilter'
import { AlertDetail } from './AlertDetail'

type StateFilter = AlertState

const SEVERITY_LABEL: Record<SeverityFilter, string> = {
  all: 'All',
  critical: 'Critical',
  warning: 'Warning',
  info: 'Info',
}

// What the list says when it has nothing to show.
const STATE_PHRASE: Record<StateFilter, string> = {
  open: 'are open',
  acknowledged: 'are acknowledged',
  closed: 'were closed in the last 24 hours',
}

// Alerts tab — summary stats up top, filter tabs (Open / Acknowledged
// / Closed 24h) with a severity filter beside them, and a list of
// alerts each rendered as its own "story" with severity, scope,
// runbook, and ack/close actions.
//
// The state and the severity are in the address (lib/alertFilter.ts).
// The api returns every alert in a state, so the severity filter is
// applied here and its counts are of the list on screen.
export function Alerts() {
  const [view, setViewState] = useState<AlertView>(() => readAlertView(window.location.search))
  // Back and forward restore the view the address names.
  useEffect(() => {
    const onPop = () => setViewState(readAlertView(window.location.search))
    window.addEventListener('popstate', onPop)
    return () => window.removeEventListener('popstate', onPop)
  }, [])
  // Render on state change: the view flips first, the address follows.
  const setView = (next: AlertView) => {
    setViewState(next)
    const search = withAlertView(window.location.search, next)
    if (search !== window.location.search) {
      window.history.replaceState(window.history.state, '', window.location.pathname + search + window.location.hash)
    }
  }
  const state = view.state
  const setState = (s: StateFilter) => setView({ ...view, state: s })
  // Selected alert for the detail modal. Setting this is the
  // synchronous state flip the click handler does *before* the fetch
  // — that's what makes the modal feel immediate (memory:
  // render-on-state-change).
  const [selected, setSelected] = useState<Alert | null>(null)

  // Alerts are not time-windowed, so they poll on a plain interval
  // rather than useLiveInterval: pinning a fixed range on another tab
  // must not freeze the alert list. Every alert-derived key starts
  // with 'alerts' so one invalidateQueries({ queryKey: ['alerts'] })
  // refreshes the list, summary, badge, Overview rail, and detail.
  const summary = useQuery({
    queryKey: ['alerts', 'summary'],
    queryFn: () => api.alertSummary(),
    refetchInterval: 5000,
  })
  const list = useQuery({
    queryKey: ['alerts', 'list', state],
    queryFn: () => api.alerts(state),
    refetchInterval: 5000,
  })
  const counts = summary.data
  const totalOpen = counts ? counts.open_critical + counts.open_warning + counts.open_info : 0
  const all = list.data?.alerts ?? []
  const shown = bySeverity(all, view.sev)

  return (
    <div>
      <SummaryBar counts={counts} view={view} onView={setView} />
      <FilterTabs
        active={state}
        onChange={setState}
        openCount={totalOpen}
        ackCount={counts?.acknowledged ?? 0}
        closedCount={counts?.closed_last_24h ?? 0}
        sev={view.sev}
        onSev={(sev) => setView({ ...view, sev })}
        sevCounts={list.data ? severityCounts(all) : null}
      />
      <List
        alerts={shown}
        view={view}
        hidden={all.length - shown.length}
        onShowAll={() => setView({ ...view, sev: 'all' })}
        loading={list.isLoading}
        error={list.error as Error | undefined}
        onSelect={setSelected}
      />
      <AlertDetail
        open={selected !== null}
        alert={selected}
        onClose={() => setSelected(null)}
      />
    </div>
  )
}

/* ----------------------------- Summary stats ----------------------------- */

// Each tile is also the way to its list: "critical · open" shows the
// open critical alerts, "closed · 24h" everything closed.
function SummaryBar({
  counts,
  view,
  onView,
}: {
  counts?: AlertSummary
  view: AlertView
  onView: (v: AlertView) => void
}) {
  const tiles: { id: string; label: string; value: number; tone: 'crit' | 'warn' | 'info' | 'ok'; to: AlertView }[] = [
    { id: 'critical', label: 'critical · open', value: counts?.open_critical ?? 0, tone: 'crit', to: { state: 'open', sev: 'critical' } },
    { id: 'warning', label: 'warning · open', value: counts?.open_warning ?? 0, tone: 'warn', to: { state: 'open', sev: 'warning' } },
    { id: 'info', label: 'info · open', value: counts?.open_info ?? 0, tone: 'info', to: { state: 'open', sev: 'info' } },
    { id: 'closed', label: 'closed · 24h', value: counts?.closed_last_24h ?? 0, tone: 'ok', to: { state: 'closed', sev: 'all' } },
  ]
  return (
    <div className="grid grid-cols-2 md:grid-cols-4 border-b border-line">
      {tiles.map((t, i) => {
        const wash =
          t.tone === 'crit'
            ? 'bg-crit-wash'
            : t.tone === 'warn'
              ? 'bg-warn-wash'
              : t.tone === 'info'
                ? ''
                : 'bg-ok-wash'
        const valueColor =
          t.tone === 'crit'
            ? 'text-crit'
            : t.tone === 'warn'
              ? 'text-warn'
              : t.tone === 'info'
                ? 'text-accent'
                : 'text-ok'
        const visible = t.tone === 'info' ? '' : t.value > 0 ? wash : ''
        const on = view.state === t.to.state && view.sev === t.to.sev
        return (
          <button
            key={i}
            type="button"
            onClick={() => onView(t.to)}
            aria-pressed={on}
            title={`Show ${t.label.replace(' · ', ', ')}`}
            data-testid={`alerts-tile-${t.id}`}
            className={`relative text-left px-4 py-3.5 border-r border-line last:border-r-0 hover:brightness-95 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-accent ${visible}`}
          >
            <div className="text-[10px] uppercase tracking-[0.1em] font-mono font-semibold text-faint mb-1.5">
              {t.label}
            </div>
            <div
              className={`font-mono text-[24px] tabular leading-[1.1] tracking-[-0.02em] ${
                t.value > 0 ? valueColor : 'text-text'
              }`}
            >
              {fmt.num(t.value)}
            </div>
            {on && <span className="absolute left-0 right-0 bottom-0 h-0.5 bg-accent" aria-hidden />}
          </button>
        )
      })}
    </div>
  )
}

/* ----------------------------- Filter tabs ----------------------------- */

function FilterTabs({
  active,
  onChange,
  openCount,
  ackCount,
  closedCount,
  sev,
  onSev,
  sevCounts,
}: {
  active: StateFilter
  onChange: (s: StateFilter) => void
  openCount: number
  ackCount: number
  closedCount: number
  sev: SeverityFilter
  onSev: (s: SeverityFilter) => void
  // How many alerts of the list on screen each severity has; null
  // until the list has loaded.
  sevCounts: Record<SeverityFilter, number> | null
}) {
  return (
    <div className="flex flex-wrap items-stretch border-b border-line bg-ink">
      <Tab id="open" active={active} onChange={onChange} count={openCount}>
        Open
      </Tab>
      <Tab id="acknowledged" active={active} onChange={onChange} count={ackCount}>
        Acknowledged
      </Tab>
      <Tab id="closed" active={active} onChange={onChange} count={closedCount}>
        Closed · 24h
      </Tab>
      <div
        role="group"
        aria-label="Severity"
        className="ml-auto flex items-center gap-2 px-4 py-1.5"
        data-testid="alerts-severity"
      >
        <span className="font-mono text-[10px] uppercase tracking-[0.1em] text-faint">severity</span>
        <div className="flex">
          {SEVERITY_FILTERS.map((s) => {
            const on = s === sev
            return (
              <button
                key={s}
                type="button"
                onClick={() => onSev(s)}
                aria-pressed={on}
                data-testid={`alerts-sev-${s}`}
                className={`relative inline-flex items-center shrink-0 whitespace-nowrap font-mono text-[11px] leading-none px-2 h-7 border -ml-px first:ml-0 ${
                  on
                    ? 'z-10 border-accent text-accent bg-accent-wash'
                    : 'border-line text-dim hover:z-10 hover:border-accent hover:text-text'
                }`}
              >
                {SEVERITY_LABEL[s]}
                <span className="ml-1.5 text-faint tabular" data-testid={`alerts-sev-${s}-count`}>
                  {sevCounts ? fmt.num(sevCounts[s]) : '—'}
                </span>
              </button>
            )
          })}
        </div>
      </div>
    </div>
  )
}

function Tab({
  id,
  active,
  onChange,
  count,
  children,
}: {
  id: StateFilter
  active: StateFilter
  onChange: (s: StateFilter) => void
  count: number
  children: ReactNode
}) {
  const selected = id === active
  return (
    <button
      onClick={() => onChange(id)}
      aria-pressed={selected}
      data-testid={`alerts-state-${id}`}
      className={`relative px-4 py-2.5 text-[13px] border-r border-line ${
        selected ? 'text-text' : 'text-dim hover:text-text hover:bg-surface'
      }`}
    >
      {children}
      <span className="ml-2 font-mono text-[11px] text-faint tabular">{count}</span>
      {selected && <span className="absolute left-0 right-0 -bottom-px h-0.5 bg-accent" />}
    </button>
  )
}

/* ----------------------------- Alert list ----------------------------- */

function List({
  alerts,
  view,
  hidden,
  onShowAll,
  loading,
  error,
  onSelect,
}: {
  alerts: Alert[]
  view: AlertView
  // Alerts in this state that the severity filter is leaving out.
  hidden: number
  onShowAll: () => void
  loading: boolean
  error?: Error
  onSelect: (a: Alert) => void
}) {
  if (loading) {
    return <div className="px-6 py-6 text-faint font-mono text-[12px]">loading…</div>
  }
  if (error) {
    return (
      <div className="px-6 py-6 text-crit font-mono text-[12px]">error · {error.message}</div>
    )
  }
  if (alerts.length === 0 && view.sev !== 'all') {
    return (
      <div data-testid="alerts-empty-filtered" className="px-6 py-12 text-center text-[13px] font-mono text-dim">
        no {view.sev} alerts {STATE_PHRASE[view.state]}
        {hidden > 0 && (
          <>
            {' · '}
            <button
              type="button"
              onClick={onShowAll}
              className="text-accent underline underline-offset-2 hover:text-text"
              data-testid="alerts-show-all-severities"
            >
              show all {fmt.num(hidden)} of other severities
            </button>
          </>
        )}
      </div>
    )
  }
  if (alerts.length === 0) {
    return (
      <div data-testid="alerts-empty" className="px-6 py-12 text-center text-[13px] font-mono text-dim">
        no alerts · drive synth to populate flows, then wait for rule conditions
      </div>
    )
  }
  return (
    <ul data-testid="alerts-list">
      {alerts.map((a) => (
        <Row key={a.id} alert={a} onSelect={onSelect} />
      ))}
    </ul>
  )
}

function Row({ alert, onSelect }: { alert: Alert; onSelect: (a: Alert) => void }) {
  const qc = useQueryClient()
  const [error, setError] = useState<string | null>(null)
  // A 409 means the row is stale: the alert was already acknowledged
  // or closed (by someone else, or by the engine). Say so in the row
  // and refresh the list so it shows the current state. The message
  // makes no claim about the refresh, so it stays true after it.
  const onActionError = (e: Error) => {
    if (e instanceof HttpError && e.status === 409) {
      setError('already acknowledged or closed elsewhere')
      void qc.invalidateQueries({ queryKey: ['alerts'] })
      return
    }
    setError(e.message)
  }
  // Every alert-derived query (list, summary, tab badge, Overview
  // rail, detail) is keyed under ['alerts', ...], so one prefix
  // invalidation covers them all.
  const ack = useMutation({
    mutationFn: () => api.ackAlert(alert.id),
    onMutate: () => setError(null),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['alerts'] }),
    onError: onActionError,
  })
  const close = useMutation({
    mutationFn: () => api.closeAlert(alert.id),
    onMutate: () => setError(null),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['alerts'] }),
    onError: onActionError,
  })

  const sevColor =
    alert.severity === 'critical'
      ? 'text-crit'
      : alert.severity === 'warning'
        ? 'text-warn'
        : 'text-accent'
  const sevBar =
    alert.severity === 'critical'
      ? 'bg-crit'
      : alert.severity === 'warning'
        ? 'bg-warn'
        : 'bg-accent'

  // Click on the row content opens the detail modal. Per the
  // render-on-state-change rule the parent flips state synchronously
  // here — the AlertDetail component shows skeleton placeholders
  // while the GET /api/alerts/{id} fetch resolves. Action buttons
  // (ack / close) are siblings, so clicks on them don't trigger the
  // modal because the listener is on the content button only.
  return (
    <li className="relative border-b border-line" data-testid="alert-row" data-severity={alert.severity}>
      <div className={`absolute left-0 top-0 bottom-0 w-[3px] ${sevBar}`} aria-hidden />
      <div className="grid grid-cols-[1fr_auto] gap-4 pl-7 pr-6 py-4">
        <button
          type="button"
          onClick={() => onSelect(alert)}
          aria-label={`Open detail for alert: ${alert.title}`}
          data-testid="alert-row-open"
          className="min-w-0 text-left hover:bg-ink/40 -mx-2 px-2 -my-1 py-1 rounded-sm cursor-pointer"
        >
          <div className="flex items-baseline gap-3 mb-1">
            <span className={`font-mono text-[10px] uppercase tracking-[0.18em] font-semibold ${sevColor}`}>
              {alert.severity}
            </span>
            <span className="font-mono text-[10.5px] text-faint">
              {alert.state === 'acknowledged' ? '· acked' : alert.state === 'closed' ? '· closed' : '· active'}
            </span>
            <span className="font-mono text-[10.5px] text-faint ml-auto tabular">
              opened {fmt.clock(alert.opened_at)} · {since(alert.opened_at)}
            </span>
          </div>
          <div className="text-[15px] font-medium text-text leading-[1.3]">{alert.title}</div>
          <p className="text-[13px] text-dim mt-1.5 max-w-[78ch] leading-[1.5]">{alert.body}</p>
          <div className="flex items-center gap-4 mt-3 font-mono text-[11px] text-faint">
            <span>
              <span className="text-faint">scope ·</span>{' '}
              <span className="text-dim">{alert.scope_display || alert.scope}</span>
            </span>
            <span>
              <span className="text-faint">rule ·</span>{' '}
              <span className="text-dim">{alert.rule_id}</span>
            </span>
            {alert.runbook && (
              <span>
                <span className="text-faint">runbook ·</span>{' '}
                <span className="text-accent">{alert.runbook}</span>
              </span>
            )}
            {alert.state === 'acknowledged' && (
              <span>
                <span className="text-faint">by ·</span>{' '}
                <span className="text-dim">{alert.actor}</span>
              </span>
            )}
          </div>
        </button>
        <div className="flex flex-col gap-1.5 shrink-0">
          {alert.state !== 'acknowledged' && alert.state !== 'closed' && (
            <Button onClick={() => ack.mutate()} disabled={ack.isPending}>
              ack
            </Button>
          )}
          {alert.state !== 'closed' && (
            <Button onClick={() => close.mutate()} disabled={close.isPending} ghost>
              close
            </Button>
          )}
          {error && (
            <div className="max-w-[24ch] text-crit font-mono text-[11px]" role="alert">
              {error}
            </div>
          )}
        </div>
      </div>
    </li>
  )
}

function Button({
  children,
  onClick,
  disabled,
  ghost,
}: {
  children: ReactNode
  onClick: () => void
  disabled?: boolean
  ghost?: boolean
}) {
  return (
    <button
      onClick={onClick}
      disabled={disabled}
      className={`font-mono text-[11px] uppercase tracking-[0.06em] px-3 py-1 border ${
        ghost
          ? 'border-line text-dim hover:text-text hover:border-text'
          : 'border-accent text-accent hover:bg-accent-wash'
      } disabled:opacity-50 disabled:cursor-not-allowed`}
    >
      {children}
    </button>
  )
}

/* ----------------------------- helpers ----------------------------- */

function since(iso: string): string {
  const t = new Date(iso).getTime()
  if (Number.isNaN(t)) return ''
  const sec = Math.max(0, (Date.now() - t) / 1000)
  if (sec < 60) return `${Math.floor(sec)}s ago`
  if (sec < 3600) return `${Math.floor(sec / 60)}m ${Math.floor(sec % 60)}s ago`
  if (sec < 86400) return `${Math.floor(sec / 3600)}h ${Math.floor((sec % 3600) / 60)}m ago`
  return `${Math.floor(sec / 86400)}d ago`
}
