import { keepPreviousData, useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect, useState } from 'react'
import { api, fmt } from '../api'
import type { DiscoveredDecision, DiscoveredSender, DiscoveredState } from '../api'
import { getConfig } from '../config'
import { useAppConfirm } from './ui/appConfirm'

// The Discovered inbox: senders that are not devices. In approval mode
// ("new devices" in Settings → General) a sender that starts sending
// waits here as pending until an operator adds or ignores it; its data
// is stored meanwhile. Ignored senders, in either mode, are listed
// under the ignored filter, where an ignore can be withdrawn.

// One page of the list. A production install can have thousands of
// senders waiting; the totals say how many there are in all.
const PAGE = 100

const SETTINGS_HREF = '?tab=settings&s=general'

// useDiscovered is one page of the inbox. Every page carries both
// totals and the current mode, so the rail entry and the panel read
// the same cache entry for the first pending page.
export function useDiscovered(state: DiscoveredState, offset: number) {
  return useQuery({
    queryKey: ['discovered', state, offset],
    queryFn: () => api.discovered(state, PAGE, offset),
    refetchInterval: 15_000,
    placeholderData: keepPreviousData,
  })
}

// DiscoveredRailEntry is the Devices rail's way into the inbox. It is
// shown only when there is something behind it: senders pending or
// ignored, or approval mode (where the empty inbox says so). If the
// list cannot be read, the mode the page loaded with decides, so a
// failed fetch does not take the entry away in approval mode.
export function DiscoveredRailEntry({ active, onOpen }: { active: boolean; onOpen: () => void }) {
  const q = useDiscovered('pending', 0)
  const mode = q.data?.mode ?? getConfig().new_devices
  const pending = q.data?.pending_total ?? 0
  const ignored = q.data?.ignored_total ?? 0
  if (!active && mode !== 'approval' && pending === 0 && ignored === 0) return null
  return (
    <button
      type="button"
      onClick={onOpen}
      data-testid="devices-discovered-entry"
      aria-pressed={active}
      title="Senders that are not devices: waiting for approval, or ignored"
      className={`w-full text-left px-3 py-2 border-b border-line flex items-center gap-2 font-mono text-[12px] hover:bg-hover ${
        active ? 'bg-accent-wash' : ''
      }`}
    >
      <span>Discovered</span>
      {q.error && !q.data ? (
        <span className="ml-auto text-crit text-[10.5px]" data-testid="devices-discovered-error">
          error
        </span>
      ) : (
        pending > 0 && (
          <span
            data-testid="devices-discovered-count"
            className="ml-auto px-1.5 border border-warn/40 bg-warn/10 text-warn text-[10.5px] tabular"
          >
            {fmt.compact(pending)}
          </span>
        )
      )}
    </button>
  )
}

function ago(iso: string | null | undefined, nowMs: number): string {
  if (!iso) return '—'
  const t = new Date(iso).getTime()
  if (Number.isNaN(t)) return '—'
  const s = Math.max(0, Math.round((nowMs - t) / 1000))
  if (s < 90) return `${s}s ago`
  if (s < 90 * 60) return `${Math.round(s / 60)}m ago`
  if (s < 36 * 3600) return `${Math.round(s / 3600)}h ago`
  return `${Math.round(s / 86400)}d ago`
}

const ACTION_VERB: Record<'add' | 'ignore' | 'clear', string> = {
  add: 'add',
  ignore: 'ignore',
  clear: 'stop ignoring',
}

// DiscoveredPanel is the inbox itself: pending senders with Add /
// Ignore per row and for a selection, or ignored senders with "stop
// ignoring".
export function DiscoveredPanel() {
  const qc = useQueryClient()
  const confirm = useAppConfirm()
  const [state, setState] = useState<DiscoveredState>('pending')
  const [offset, setOffset] = useState(0)
  const q = useDiscovered(state, offset)
  const [selected, setSelected] = useState<Set<string>>(new Set())
  // Senders a decision has been sent for and not yet refetched: they
  // leave the table on the click, not when the request returns.
  const [gone, setGone] = useState<Set<string>>(new Set())
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const [failures, setFailures] = useState<DiscoveredDecision['results']>([])

  const data = q.data
  // keepPreviousData can hand back the other filter's page for a
  // moment; rows are shown only once they are the ones asked for.
  const current = data && data.state === state ? data : undefined
  const rows = (current?.rows ?? []).filter((r) => !gone.has(r.exporter))
  const nowMs = data ? new Date(data.server_time).getTime() : Date.now()
  const mode = data?.mode ?? getConfig().new_devices
  const total = current ? Math.max(0, current.total - gone.size) : 0
  const picked = rows.filter((r) => selected.has(r.exporter)).map((r) => r.exporter)
  const allPicked = rows.length > 0 && picked.length === rows.length

  // Deciding every sender on a later page leaves it empty while earlier
  // pages are still full: step back to the last page that has rows.
  const emptyLaterPage = !!current && !q.isPlaceholderData && current.rows.length === 0 && offset > 0
  const lastPageOffset = current ? Math.max(0, Math.floor((current.total - 1) / PAGE) * PAGE) : 0
  useEffect(() => {
    if (emptyLaterPage) setOffset(Math.min(offset - PAGE, lastPageOffset))
  }, [emptyLaterPage, lastPageOffset, offset])

  const show = (next: DiscoveredState) => {
    setState(next)
    setOffset(0)
    setSelected(new Set())
    setErr('')
    setFailures([])
  }

  const decide = async (action: 'add' | 'ignore' | 'clear', exporters: string[]) => {
    if (exporters.length === 0 || busy) return
    if (action === 'ignore') {
      const what = exporters.length === 1 ? exporters[0] : `${exporters.length} senders`
      const ok = await confirm({
        title: `Ignore ${what}?`,
        body: (
          <>
            FlowScope stops storing what {exporters.length === 1 ? 'it sends' : 'they send'} (within about 30 seconds)
            and stops walking {exporters.length === 1 ? 'it' : 'them'} over SNMP. Nothing already stored is deleted.
            <br />
            <br />
            You can stop ignoring {exporters.length === 1 ? 'it' : 'them'} later from the ignored filter; what was
            sent in between is not recovered.
          </>
        ),
        confirmLabel: exporters.length === 1 ? 'Ignore this sender' : `Ignore ${exporters.length} senders`,
        tone: 'warn',
      })
      if (!ok) return
    }
    // The rows leave the table now; a failure puts them back, still
    // selected if they were, so the same selection can be retried.
    const wasPicked = exporters.filter((e) => selected.has(e))
    setErr('')
    setFailures([])
    setBusy(true)
    setGone((prev) => new Set([...prev, ...exporters]))
    setSelected((prev) => {
      const next = new Set(prev)
      for (const e of exporters) next.delete(e)
      return next
    })
    let failed: DiscoveredDecision['results'] = []
    try {
      const res = await api.decideDiscovered(action, exporters)
      failed = res.results.filter((r) => !r.ok)
    } catch (e) {
      setErr(`could not ${ACTION_VERB[action]}: ${e instanceof Error ? e.message : String(e)}`)
      failed = exporters.map((exporter) => ({ exporter, ok: false }))
      setSelected((prev) => new Set([...prev, ...wasPicked]))
    }
    setFailures(failed.filter((f) => f.error))
    // Refetch before un-hiding, so a sender that was decided does not
    // flash back in from the page fetched before the decision.
    await qc.invalidateQueries({ queryKey: ['discovered'] })
    setGone(new Set())
    setBusy(false)
    // Everything else too, not only the device lists: the Overview and
    // Flows queries leave a hidden sender out, and on a frozen time
    // range nothing else would refetch them.
    void qc.invalidateQueries({ predicate: (q) => q.queryKey[0] !== 'discovered' })
  }

  const toggle = (exporter: string) =>
    setSelected((prev) => {
      const next = new Set(prev)
      if (next.has(exporter)) next.delete(exporter)
      else next.add(exporter)
      return next
    })

  const filterBtn = (id: DiscoveredState, label: string, n: number | undefined) => (
    <button
      type="button"
      onClick={() => show(id)}
      aria-pressed={state === id}
      data-testid={`discovered-filter-${id}`}
      className={`font-mono text-[11px] uppercase tracking-[0.08em] px-2.5 py-1 border ${
        state === id ? 'border-accent text-accent bg-accent-wash' : 'border-line text-dim hover:text-text'
      }`}
    >
      {label}
      <span className="ml-1.5 tabular" data-testid={`discovered-total-${id}`}>
        {n === undefined ? '…' : fmt.num(n)}
      </span>
    </button>
  )
  const actionBtn = 'font-mono text-[10.5px] uppercase tracking-[0.08em] px-2 py-0.5 border disabled:opacity-50 disabled:cursor-wait'

  return (
    <section className="p-5 overflow-auto" data-testid="discovered-panel">
      <h2 className="text-[18px] font-semibold">Discovered</h2>
      <p className="text-[12.5px] text-dim mt-1 max-w-[80ch]" data-testid="discovered-mode" data-mode={mode}>
        {mode === 'approval'
          ? 'New devices require approval: a sender that starts sending waits here until you add or ignore it. Its data is stored while it waits, and shows on Overview and Flows once you add it.'
          : 'New devices are added automatically, so nothing waits for approval. Ignored senders are listed here.'}{' '}
        <a href={SETTINGS_HREF} className="text-accent hover:underline" data-testid="discovered-settings-link">
          Settings → General → new devices
        </a>
      </p>

      <div className="flex flex-wrap items-center gap-2 mt-4">
        {filterBtn('pending', 'pending', data?.pending_total)}
        {filterBtn('ignored', 'ignored', data?.ignored_total)}
        {state === 'pending' && rows.length > 0 && (
          <span className="ml-auto flex items-center gap-2 font-mono text-[11px] text-dim">
            <span data-testid="discovered-selected-count">{picked.length} selected</span>
            <button
              type="button"
              disabled={busy || picked.length === 0}
              onClick={() => void decide('add', picked)}
              data-testid="discovered-bulk-add"
              className={`${actionBtn} border-accent text-accent hover:bg-accent-wash`}
            >
              add selected
            </button>
            <button
              type="button"
              disabled={busy || picked.length === 0}
              onClick={() => void decide('ignore', picked)}
              data-testid="discovered-bulk-ignore"
              className={`${actionBtn} border-line text-dim hover:border-warn hover:text-warn`}
            >
              ignore selected
            </button>
          </span>
        )}
      </div>

      {q.error && (
        <div role="alert" className="mt-3 font-mono text-[12px] text-crit break-words" data-testid="discovered-load-error">
          could not load the list · {q.error.message}
          {data && <span className="text-faint"> · showing the last loaded list</span>}
        </div>
      )}
      {err && (
        <div role="alert" className="mt-3 font-mono text-[12px] text-crit break-words" data-testid="discovered-error">
          {err}
        </div>
      )}
      {failures.length > 0 && (
        <ul role="alert" className="mt-3 font-mono text-[12px] text-crit" data-testid="discovered-failures">
          {failures.map((f) => (
            <li key={f.exporter}>
              {f.exporter} · {f.error}
            </li>
          ))}
        </ul>
      )}

      {current && !q.isPlaceholderData && rows.length === 0 && offset === 0 && !busy && (
        <div className="mt-6 text-[12.5px] text-dim max-w-[70ch]" data-testid="discovered-empty">
          {state === 'ignored' ? (
            'No senders are ignored.'
          ) : mode === 'approval' ? (
            <>
              No senders are waiting. New devices require approval, so the next address that starts sending
              flows or counters will appear here. To add senders automatically instead, change "new devices"
              in <a href={SETTINGS_HREF} className="text-accent hover:underline">Settings → General</a>.
            </>
          ) : (
            <>
              Nothing waits here: new devices are added automatically. To decide which senders become
              devices, set "new devices" to "require approval" in{' '}
              <a href={SETTINGS_HREF} className="text-accent hover:underline">Settings → General</a>.
            </>
          )}
        </div>
      )}
      {!data && q.isLoading && <div className="mt-6 font-mono text-[12px] text-faint">loading…</div>}

      {rows.length > 0 && (
        <table className="mt-3 w-full text-[12.5px] border-collapse" data-testid="discovered-table">
          <thead>
            <tr className="text-left font-mono text-[10px] uppercase tracking-[0.1em] text-faint border-b border-line">
              {state === 'pending' && (
                <th className="py-1.5 pr-2 w-6">
                  <input
                    type="checkbox"
                    aria-label="Select every sender on this page"
                    checked={allPicked}
                    onChange={() => setSelected(allPicked ? new Set() : new Set(rows.map((r) => r.exporter)))}
                    data-testid="discovered-select-all"
                  />
                </th>
              )}
              <th className="py-1.5 pr-4">address</th>
              <th className="py-1.5 pr-4">sends</th>
              <th className="py-1.5 pr-4">last heard</th>
              <th className="py-1.5 pr-4 text-right">flow rows · 5 min</th>
              {state === 'ignored' && <th className="py-1.5 pr-4">ignored by</th>}
              {state === 'ignored' && <th className="py-1.5 pr-4">ignored</th>}
              <th className="py-1.5" />
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <DiscoveredRow
                key={r.exporter}
                r={r}
                nowMs={nowMs}
                busy={busy}
                checked={selected.has(r.exporter)}
                onToggle={() => toggle(r.exporter)}
                onDecide={(action) => void decide(action, [r.exporter])}
                actionBtn={actionBtn}
              />
            ))}
          </tbody>
        </table>
      )}

      {current && (current.total > PAGE || offset > 0) && (
        <div className="mt-3 flex items-center gap-3 font-mono text-[11px] text-dim" data-testid="discovered-pager">
          <span>
            {rows.length === 0 ? '0' : `${fmt.num(offset + 1)}–${fmt.num(offset + rows.length)}`} of {fmt.num(total)}
          </span>
          <button
            type="button"
            disabled={offset === 0}
            onClick={() => {
              setSelected(new Set())
              setOffset(Math.max(0, offset - PAGE))
            }}
            data-testid="discovered-prev"
            className={`${actionBtn} border-line`}
          >
            previous
          </button>
          <button
            type="button"
            disabled={offset + PAGE >= current.total}
            onClick={() => {
              setSelected(new Set())
              setOffset(offset + PAGE)
            }}
            data-testid="discovered-next"
            className={`${actionBtn} border-line`}
          >
            next
          </button>
        </div>
      )}
    </section>
  )
}

function DiscoveredRow({
  r,
  nowMs,
  busy,
  checked,
  onToggle,
  onDecide,
  actionBtn,
}: {
  r: DiscoveredSender
  nowMs: number
  busy: boolean
  checked: boolean
  onToggle: () => void
  onDecide: (action: 'add' | 'ignore' | 'clear') => void
  actionBtn: string
}) {
  return (
    <tr className="border-b border-line-soft" data-testid="discovered-row" data-exporter={r.exporter}>
      {r.state === 'pending' && (
        <td className="py-1.5 pr-2">
          <input
            type="checkbox"
            aria-label={`Select ${r.exporter}`}
            checked={checked}
            onChange={onToggle}
            data-testid="discovered-select"
          />
        </td>
      )}
      <td className="py-1.5 pr-4 font-mono" data-testid="discovered-address">
        {r.exporter}
      </td>
      <td className="py-1.5 pr-4 font-mono text-dim" data-testid="discovered-sources">
        {r.sources.length > 0 ? r.sources.join(' · ') : '—'}
      </td>
      <td className="py-1.5 pr-4 font-mono text-dim" title={r.last_heard ?? 'not heard from in the last 30 days'}>
        {ago(r.last_heard, nowMs)}
      </td>
      <td className="py-1.5 pr-4 font-mono text-right tabular">{fmt.num(r.flows_5m)}</td>
      {r.state === 'ignored' && (
        <td className="py-1.5 pr-4 font-mono text-dim" data-testid="discovered-ignored-by">
          {r.decided_by || '—'}
        </td>
      )}
      {r.state === 'ignored' && (
        <td className="py-1.5 pr-4 font-mono text-dim" title={r.decided_at}>
          {ago(r.decided_at, nowMs)}
        </td>
      )}
      <td className="py-1.5 text-right whitespace-nowrap">
        {r.state === 'pending' ? (
          <>
            <button
              type="button"
              disabled={busy}
              onClick={() => onDecide('add')}
              data-testid="discovered-add"
              className={`${actionBtn} border-accent text-accent hover:bg-accent-wash`}
            >
              add
            </button>
            <button
              type="button"
              disabled={busy}
              onClick={() => onDecide('ignore')}
              data-testid="discovered-ignore"
              className={`${actionBtn} ml-1.5 border-line text-dim hover:border-warn hover:text-warn`}
            >
              ignore
            </button>
          </>
        ) : (
          <button
            type="button"
            disabled={busy}
            onClick={() => onDecide('clear')}
            data-testid="discovered-clear"
            className={`${actionBtn} border-line text-dim hover:border-accent hover:text-accent`}
          >
            stop ignoring
          </button>
        )}
      </td>
    </tr>
  )
}
