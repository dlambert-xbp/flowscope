import { useQuery } from '@tanstack/react-query'
import { useMemo, useState } from 'react'
import { api, type AuditEntry } from '../../../api'
import { DataTable, Th, useTableSort, type SortColumns } from '../../sortable'
import { SectionHeader } from '../Shell'
import { Empty, Field, LoadError, Section, StyleScope, Tag } from '../shared'

const RESOURCES = [
  '',
  'custom_service',
  'api_token',
  'exporter_allowlist',
  'app_setting',
  'alert_rule_setting',
  'webhook',
  'oidc_config',
  'snmp_credential',
] as const

const ACTIONS = ['', 'create', 'update', 'delete'] as const

// An event with the id its row is keyed and expanded by. Events carry
// no id of their own, so it is built from the fields that tell them
// apart, with a count for exact repeats. Unlike the row's position, it
// stays with the event through sorting and through the refetch that
// puts newer events on top.
type AuditItem = { id: string; e: AuditEntry }

function auditItems(rows: AuditEntry[]): AuditItem[] {
  const seen = new Map<string, number>()
  return rows.map((e) => {
    const base = [e.ts, e.action, e.resource, e.target, e.actor, e.request_id ?? '', e.source_ip ?? ''].join('\u0001')
    const n = seen.get(base) ?? 0
    seen.set(base, n + 1)
    return { id: n === 0 ? base : `${base}\u0001${n}`, e }
  })
}

// epochMs is an api timestamp as a sort value; a missing or
// unparseable one is null, which sorts last.
function epochMs(iso: string | null | undefined): number | null {
  const ms = iso ? Date.parse(iso) : NaN
  return Number.isNaN(ms) ? null : ms
}

// Sort values for the event list, each the value its column shows.
const AUDIT_COLS: SortColumns<AuditItem> = {
  when: ({ e }) => epochMs(e.ts),
  action: ({ e }) => e.action,
  resource: ({ e }) => e.resource,
  target: ({ e }) => e.target,
  actor: ({ e }) => e.actor,
  source: ({ e }) => e.source_ip || null,
}

export function Audit() {
  const [resource, setResource] = useState<typeof RESOURCES[number]>('')
  const [action, setAction] = useState<typeof ACTIONS[number]>('')
  const [actor, setActor] = useState('')

  const data = useQuery({
    queryKey: ['audit', resource, action, actor],
    queryFn: () => api.listAudit({ resource, action, actor, limit: 200 }),
    refetchInterval: 15_000,
  })

  // The id (see auditItems) of the expanded event, if any.
  const [expanded, setExpanded] = useState<string | null>(null)
  // Rows only from a successful fetch: a 403 (non-admin token) must not
  // read as "Events · 0 · no audit events match".
  const rows = data.error ? undefined : data.data?.rows
  const items = useMemo(() => auditItems(rows ?? []), [rows])
  const { sortedRows, thProps } = useTableSort(items, AUDIT_COLS)

  return (
    <div>
      <SectionHeader
        eyebrow="Audit"
        title="Settings change log"
        subtitle="Append-only ledger. Every settings mutation lands here with the before/after row, the actor, and the request id. TTL'd at 365 days."
      />
      <StyleScope />

      <Section eyebrow="Filters">
        <div className="flex flex-wrap items-end gap-3">
          <Field label="resource">
            <select
              value={resource}
              onChange={(e) => setResource(e.target.value as typeof RESOURCES[number])}
              className="s-input"
            >
              {RESOURCES.map((r) => (
                <option key={r} value={r}>{r || 'any'}</option>
              ))}
            </select>
          </Field>
          <Field label="action">
            <select
              value={action}
              onChange={(e) => setAction(e.target.value as typeof ACTIONS[number])}
              className="s-input"
            >
              {ACTIONS.map((a) => (
                <option key={a} value={a}>{a || 'any'}</option>
              ))}
            </select>
          </Field>
          <Field label="actor">
            <input
              value={actor}
              onChange={(e) => setActor(e.target.value)}
              placeholder="any"
              className="s-input"
            />
          </Field>
        </div>
      </Section>

      <Section eyebrow={`Events · ${rows ? (data.data?.count ?? rows.length) : '—'}`}>
        {data.isLoading && <div className="text-dim text-[12px] font-mono">loading…</div>}
        {data.error && <LoadError what="audit log" error={data.error} need="admin" />}
        {rows && rows.length === 0 && (
          <Empty>no audit events match · try clearing filters</Empty>
        )}
        {rows && rows.length > 0 && (
          <div className="border border-line">
            <DataTable id="settings-audit" className="w-full">
              <thead>
                {/* font-mono here: the header cells inherit it. */}
                <tr className="border-b border-line bg-raise font-mono">
                  <Th />
                  <Th {...thProps('when')}>when</Th>
                  <Th {...thProps('action')}>action</Th>
                  <Th {...thProps('resource')}>resource</Th>
                  <Th {...thProps('target')}>target</Th>
                  <Th {...thProps('actor')}>actor</Th>
                  <Th {...thProps('source')}>source</Th>
                </tr>
              </thead>
              <tbody>
                {sortedRows.map(({ id, e }) => (
                  <Row
                    key={id}
                    e={e}
                    expanded={expanded === id}
                    onToggle={() => setExpanded(expanded === id ? null : id)}
                  />
                ))}
              </tbody>
            </DataTable>
          </div>
        )}
      </Section>
    </div>
  )
}

function Row({ e, expanded, onToggle }: { e: AuditEntry; expanded: boolean; onToggle: () => void }) {
  const tone = e.action === 'delete' ? 'crit' : e.action === 'update' ? 'warn' : 'accent'
  const ts = e.ts.slice(0, 19).replace('T', ' ')
  return (
    <>
      <tr
        className="border-b border-line/60 hover:bg-surface cursor-pointer"
        onClick={onToggle}
      >
        <td className="px-2 py-1.5 text-faint w-[16px] text-center font-mono text-[11px]">
          {expanded ? '▾' : '▸'}
        </td>
        <td className="px-3 py-1.5 text-[11.5px] font-mono text-faint">{ts}</td>
        <td className="px-3 py-1.5"><Tag tone={tone}>{e.action}</Tag></td>
        <td className="px-3 py-1.5 text-[12px] font-mono text-dim">{e.resource}</td>
        <td className="px-3 py-1.5 text-[12px] font-mono text-text truncate max-w-[34ch]" title={e.target}>{e.target}</td>
        <td className="px-3 py-1.5 text-[12px] text-text">{e.actor}</td>
        <td className="px-3 py-1.5 text-[11px] font-mono text-faint">{e.source_ip}</td>
      </tr>
      {expanded && (
        <tr>
          <td colSpan={7} className="bg-raise px-4 py-3 text-[11.5px] font-mono">
            {e.before_json && <Diff label="before" body={e.before_json} />}
            {e.after_json && <Diff label="after" body={e.after_json} />}
            {e.request_id && (
              <div className="mt-2 text-faint">request_id · {e.request_id}</div>
            )}
          </td>
        </tr>
      )}
    </>
  )
}

function Diff({ label, body }: { label: string; body: string }) {
  let parsed: unknown = null
  try { parsed = JSON.parse(body) } catch { /* leave null */ }
  const keyCount = parsed && typeof parsed === 'object' && !Array.isArray(parsed)
    ? Object.keys(parsed as object).length
    : null
  const bytes = body.length
  return (
    <div className="mb-2">
      <div className="text-faint mb-1">
        {label}
        {keyCount !== null && <span className="ml-2">· {keyCount} keys · {bytes} bytes</span>}
      </div>
      <pre className="bg-ink border border-line px-2 py-1 overflow-auto whitespace-pre-wrap break-all max-h-[280px]">
        {prettyJSON(body)}
      </pre>
    </div>
  )
}

function prettyJSON(s: string): string {
  if (!s) return ''
  try {
    return JSON.stringify(JSON.parse(s), null, 2)
  } catch {
    return s
  }
}
