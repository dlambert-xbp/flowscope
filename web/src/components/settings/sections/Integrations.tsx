import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Fragment, useState } from 'react'
import { api, type Webhook } from '../../../api'
import { DataTable, Th, useTableSort, type SortColumns } from '../../sortable'
import { useAppConfirm } from '../../ui/appConfirm'
import { SectionHeader } from '../Shell'
import { Btn, Empty, Field, LoadError, RowError, Section, StyleScope, Tag } from '../shared'

const KINDS: Webhook['kind'][] = ['slack', 'teams', 'pagerduty', 'http']
const SEVERITIES = ['critical', 'warning', 'info']

// filterLabel is the filter column's text, which it also sorts by.
const filterLabel = (w: Webhook) => (w.severity_filter ?? []).join(' · ') || 'all'

const WEBHOOK_COLS: SortColumns<Webhook> = {
  name: (w) => w.name,
  kind: (w) => w.kind,
  url: (w) => w.url,
  filter: filterLabel,
  state: (w) => (w.enabled ? 'enabled' : 'disabled'),
}

const NO_WEBHOOKS: Webhook[] = []

export function Integrations() {
  const list = useQuery({
    queryKey: ['webhooks'],
    queryFn: () => api.listWebhooks(),
  })
  const [editing, setEditing] = useState<Webhook | 'new' | null>(null)
  // Rows only from a successful fetch. Listing webhooks is write-tier
  // (their URLs embed secrets), so a read-only token gets a 403 here,
  // which must not read as "no integrations".
  const rows = list.error ? undefined : list.data?.rows
  // In the API's order until the operator sorts by a column.
  const { sortedRows, thProps } = useTableSort(rows ?? NO_WEBHOOKS, WEBHOOK_COLS)

  return (
    <div>
      <SectionHeader
        eyebrow="Integrations"
        title="Outbound webhooks"
        subtitle="Where the alert engine posts state transitions. One row per channel; severity filter chooses which alerts reach it."
        actions={
          <Btn tone="accent" size="md" onClick={() => setEditing('new')}>
            + webhook
          </Btn>
        }
      />
      <StyleScope />
      <Section
        eyebrow={`Webhooks · ${rows ? (list.data?.count ?? rows.length) : '—'}`}
        hint="secrets sealed under FLOWSCOPE_SNMP_KEY"
      >
        {editing && (
          <WebhookForm
            initial={editing === 'new' ? null : editing}
            onClose={() => setEditing(null)}
          />
        )}
        {list.isLoading && <div className="text-dim text-[12px] font-mono">loading…</div>}
        {list.error && <LoadError what="webhooks" error={list.error} need="write" />}
        {rows && rows.length === 0 && !editing && (
          <Empty>no integrations · click "new webhook" to wire one</Empty>
        )}
        {rows && rows.length > 0 && (
          <div className="border border-line">
            <DataTable id="settings-webhooks" className="w-full">
              <thead>
                {/* font-mono here: the header cells inherit it. */}
                <tr className="border-b border-line bg-raise font-mono">
                  <Th {...thProps('name')}>name</Th>
                  <Th {...thProps('kind')}>kind</Th>
                  <Th {...thProps('url')}>url</Th>
                  <Th {...thProps('filter')}>filter</Th>
                  <Th {...thProps('state')}>state</Th>
                  <Th />
                </tr>
              </thead>
              <tbody>
                {sortedRows.map((w) => (
                  <Row key={w.id} w={w} onEdit={() => setEditing(w)} />
                ))}
              </tbody>
            </DataTable>
          </div>
        )}
      </Section>
    </div>
  )
}

function Row({ w, onEdit }: { w: Webhook; onEdit: () => void }) {
  const qc = useQueryClient()
  const confirm = useAppConfirm()
  const del = useMutation({
    mutationFn: () => api.deleteWebhook(w.id),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['webhooks'] }),
  })
  return (
    <Fragment>
      <tr className="border-b border-line/60 hover:bg-surface">
        <td className="px-3 py-1.5 text-[12.5px] text-text">{w.name}</td>
        <td className="px-3 py-1.5"><Tag tone="accent">{w.kind}</Tag></td>
        <td className="px-3 py-1.5 text-[12px] font-mono text-dim truncate max-w-[40ch]" title={w.url}>{w.url}</td>
        <td className="px-3 py-1.5 text-[12px] font-mono text-faint">
          {filterLabel(w)}
        </td>
        <td className="px-3 py-1.5">
          {w.enabled ? <Tag tone="ok">enabled</Tag> : <Tag tone="warn">disabled</Tag>}
        </td>
        <td className="px-3 py-1.5">
          <div className="flex justify-end gap-2">
            <Btn onClick={onEdit}>edit</Btn>
            <Btn
              tone="crit"
              disabled={del.isPending}
              onClick={async () => {
                const ok = await confirm({
                  title: `Delete webhook "${w.name}"?`,
                  confirmLabel: 'Delete',
                  tone: 'crit',
                })
                if (ok) del.mutate()
              }}
            >
              {del.isPending ? 'deleting…' : 'delete'}
            </Btn>
          </div>
        </td>
      </tr>
      {del.error && (
        <RowError colSpan={6} error={del.error} need="write" onDismiss={() => del.reset()} />
      )}
    </Fragment>
  )
}

function WebhookForm({ initial, onClose }: { initial: Webhook | null; onClose: () => void }) {
  const isEdit = !!initial
  const [w, setW] = useState<Partial<Webhook>>(
    initial ?? {
      name: '',
      kind: 'slack',
      url: '',
      enabled: true,
      severity_filter: ['critical', 'warning'],
      header_template: {},
    },
  )
  const [error, setError] = useState<string | null>(null)
  const qc = useQueryClient()
  const save = useMutation({
    mutationFn: () => api.putWebhook(w),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['webhooks'] })
      onClose()
    },
    onError: (err: Error) => setError(err.message),
  })

  const toggleSev = (s: string) => {
    const set = new Set(w.severity_filter ?? [])
    set.has(s) ? set.delete(s) : set.add(s)
    setW({ ...w, severity_filter: Array.from(set) })
  }

  return (
    <div className="border border-accent/40 bg-accent-wash px-4 py-4 mb-4">
      <div className="flex items-baseline gap-3 mb-3">
        <span className="text-[11px] uppercase tracking-[0.1em] text-accent font-semibold">
          {isEdit ? 'Edit webhook' : 'New webhook'}
        </span>
        <button onClick={onClose} className="ml-auto font-mono text-[11px] text-dim hover:text-text">cancel</button>
      </div>
      <div className="grid grid-cols-1 md:grid-cols-4 gap-3">
        <Field label="name">
          <input
            value={w.name ?? ''}
            onChange={(e) => setW({ ...w, name: e.target.value })}
            placeholder="netops-slack"
            className="s-input"
          />
        </Field>
        <Field label="kind">
          <select
            value={w.kind ?? 'slack'}
            onChange={(e) => setW({ ...w, kind: e.target.value as Webhook['kind'] })}
            className="s-input"
          >
            {KINDS.map((k) => <option key={k} value={k}>{k}</option>)}
          </select>
        </Field>
        <div className="md:col-span-2">
          <Field label="url" hint={kindHint(w.kind ?? 'slack')}>
            <input
              value={w.url ?? ''}
              onChange={(e) => setW({ ...w, url: e.target.value })}
              placeholder="https://hooks.slack.com/services/T…/B…/…"
              className="s-input"
            />
          </Field>
        </div>
        <Field label={`secret ${w.has_secret ? '· (set; blank = preserve)' : ''}`}>
          <input
            type="password"
            value={w.secret ?? ''}
            onChange={(e) => setW({ ...w, secret: e.target.value })}
            placeholder={w.has_secret ? '••••••••' : '(optional)'}
            className="s-input"
          />
        </Field>
        <Field label="enabled">
          <select
            value={w.enabled ? 'on' : 'off'}
            onChange={(e) => setW({ ...w, enabled: e.target.value === 'on' })}
            className="s-input"
          >
            <option value="on">enabled</option>
            <option value="off">disabled</option>
          </select>
        </Field>
        <div className="md:col-span-2">
          <Field label="severity filter" hint="alerts at any selected severity reach this channel">
            <div className="flex items-center gap-2">
              {SEVERITIES.map((s) => {
                const active = (w.severity_filter ?? []).includes(s)
                return (
                  <button
                    key={s}
                    type="button"
                    onClick={() => toggleSev(s)}
                    className={`px-2.5 py-1 font-mono text-[11px] uppercase border ${
                      active
                        ? `${s === 'critical' ? 's-tag s-tag--crit' : s === 'warning' ? 's-tag s-tag--warn' : 's-tag s-tag--accent'}`
                        : 'border-line text-dim hover:text-text'
                    }`}
                  >
                    {s}
                  </button>
                )
              })}
            </div>
          </Field>
        </div>
      </div>

      {error && <div className="mt-3 text-crit font-mono text-[12px]">{error}</div>}

      <div className="flex items-center gap-3 mt-4">
        <Btn tone="accent" size="md" disabled={save.isPending || !w.name || !w.url} onClick={() => { setError(null); save.mutate() }}>
          {save.isPending ? 'saving…' : 'save'}
        </Btn>
        <Btn size="md" onClick={onClose}>cancel</Btn>
        {(w.kind === 'slack' || w.kind === 'teams') && (
          <span className="ml-auto font-mono text-[10.5px] text-faint">
            slack / teams just need the incoming-webhook URL · no secret
          </span>
        )}
      </div>
    </div>
  )
}

function kindHint(kind: Webhook['kind']): string {
  switch (kind) {
    case 'slack': return 'incoming-webhook URL from your Slack app'
    case 'teams': return 'connector URL from the Microsoft Teams channel'
    case 'pagerduty': return 'PagerDuty Events API v2 endpoint · routing key in secret'
    case 'http': return 'arbitrary HTTPS endpoint · use header_template for auth'
    default: return ''
  }
}
