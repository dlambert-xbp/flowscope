import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Fragment, useState } from 'react'
import { api, type ExporterAllowlistEntry } from '../../../api'
import { DataTable, Th, useTableSort, type SortColumns } from '../../sortable'
import { useAppConfirm } from '../../ui/appConfirm'
import { SectionHeader } from '../Shell'
import { Banner, Btn, Empty, Field, LoadError, RowError, Section, StyleScope, Tag } from '../shared'

// Exporters: opt-in allowlist. Empty (zero rows) = ingest accepts
// every source. Adding any row flips the service to deny-by-default
// — the UI surfaces that flip explicitly so an operator doesn't
// silently break a working setup.

// Sort values for the allowlist, each the value its column shows.
const ALLOWLIST_COLS: SortColumns<ExporterAllowlistEntry> = {
  exporter: (e) => e.exporter,
  label: (e) => e.label || null,
  state: (e) => (e.enabled ? 'enabled' : 'disabled'),
  notes: (e) => e.notes || null,
  updated: (e) => epochMs(e.updated_at),
}

// epochMs is an api timestamp as a sort value; a missing or
// unparseable one is null, which sorts last.
function epochMs(iso: string | null | undefined): number | null {
  const ms = iso ? Date.parse(iso) : NaN
  return Number.isNaN(ms) ? null : ms
}

export function Exporters() {
  const list = useQuery({
    queryKey: ['allowlist'],
    queryFn: () => api.listAllowlist(),
  })
  const [editing, setEditing] = useState<ExporterAllowlistEntry | 'new' | null>(null)

  // The ingest mode is only known once the list has loaded. While it
  // loads, or after a failed fetch, claim neither mode: "Permissive
  // mode" on a 403 would be a false alarm, "deny-by-default" a false
  // reassurance.
  const rows = list.error ? undefined : list.data?.rows
  const acceptAll = rows !== undefined && rows.length === 0
  const denyByDefault = rows !== undefined && rows.length > 0
  const { sortedRows, thProps } = useTableSort(rows ?? [], ALLOWLIST_COLS)

  return (
    <div>
      <SectionHeader
        eyebrow="Exporters"
        title="Exporter allowlist"
        subtitle={
          acceptAll
            ? 'No allowlist configured. The ingest service accepts flows from every source. Adding the first entry switches to deny-by-default.'
            : denyByDefault
              ? 'Only sources on this list are ingested. Disable a row to mute a device during maintenance without losing its label.'
              : 'Controls which sources the ingest service accepts. Empty list = accept all; any entry switches to deny-by-default.'
        }
        actions={
          <Btn tone="accent" size="md" onClick={() => setEditing('new')} data-testid="allowlist-add">
            + exporter
          </Btn>
        }
      />
      <StyleScope />

      {acceptAll && (
        <div className="px-6 pt-4">
          <Banner tone="warn">
            <strong className="text-warn">Permissive mode.</strong> Anyone who can
            send a NetFlow/sFlow/IPFIX packet to your collectors will be ingested.
            Production deployments should add at least one explicit entry.
            <div className="mt-1.5 text-faint">
              Adding the first row enforces deny-by-default. Empty list = accept all.
            </div>
          </Banner>
        </div>
      )}
      {denyByDefault && (
        <div className="px-6 pt-4">
          <Banner tone="accent">
            <strong className="text-accent">Deny-by-default active.</strong> Only
            sources on this list are ingested; everything else is dropped at the
            UDP listener and counted as
            {' '}
            <span className="font-mono text-[12px]">flowscope_ingest_dropped_unauthorized_total</span>.
            Removing every row reverts to accept-all.
          </Banner>
        </div>
      )}

      <Section
        eyebrow={`Allowlist · ${rows ? (list.data?.count ?? rows.length) : '—'}`}
        hint="enabled rows are ingested · disabled rows are dropped at the listener"
      >
        {editing && (
          <AllowlistForm
            initial={editing === 'new' ? null : editing}
            firstRow={editing === 'new' && acceptAll}
            onClose={() => setEditing(null)}
          />
        )}
        {list.isLoading && <div className="text-dim text-[12px] font-mono">loading…</div>}
        {list.error && <LoadError what="exporter allowlist" error={list.error} need="read" />}
        {rows && rows.length === 0 && !editing && (
          <Empty>no entries · click "add exporter" to start</Empty>
        )}
        {rows && rows.length > 0 && (
          <div className="border border-line">
            <DataTable id="settings-exporters" className="w-full">
              <thead>
                {/* font-mono here: the header cells inherit it. */}
                <tr className="border-b border-line bg-raise font-mono">
                  <Th {...thProps('exporter')}>exporter</Th>
                  <Th {...thProps('label')}>label</Th>
                  <Th {...thProps('state')}>state</Th>
                  <Th {...thProps('notes')}>notes</Th>
                  <Th {...thProps('updated')}>updated</Th>
                  <Th />
                </tr>
              </thead>
              <tbody>
                {sortedRows.map((e) => (
                  <Row key={e.exporter} e={e} onEdit={() => setEditing(e)} />
                ))}
              </tbody>
            </DataTable>
          </div>
        )}
      </Section>
    </div>
  )
}

function Row({ e, onEdit }: { e: ExporterAllowlistEntry; onEdit: () => void }) {
  const qc = useQueryClient()
  const confirm = useAppConfirm()
  const del = useMutation({
    mutationFn: () => api.deleteAllowlist(e.exporter),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['allowlist'] }),
  })
  return (
    <Fragment>
      <tr className="border-b border-line/60 hover:bg-surface">
        <td className="px-3 py-1.5 text-[12.5px] font-mono text-text">{e.exporter}</td>
        <td className="px-3 py-1.5 text-[12.5px] text-text">{e.label || <span className="text-faint">—</span>}</td>
        <td className="px-3 py-1.5">
          {e.enabled ? <Tag tone="ok">enabled</Tag> : <Tag tone="warn">disabled</Tag>}
        </td>
        <td className="px-3 py-1.5 text-[12px] text-faint truncate max-w-[40ch]" title={e.notes || undefined}>
          {e.notes || '—'}
        </td>
        <td className="px-3 py-1.5 text-[11px] font-mono text-faint">
          {e.updated_at ? e.updated_at.slice(0, 19).replace('T', ' ') : '—'}
          {e.updated_by ? ` · ${e.updated_by}` : ''}
        </td>
        <td className="px-3 py-1.5">
          <div className="flex justify-end gap-2">
            <Btn onClick={onEdit}>edit</Btn>
            <Btn
              tone="crit"
              disabled={del.isPending}
              onClick={async () => {
                const ok = await confirm({
                  title: `Remove ${e.exporter}?`,
                  body: 'Future flows from this source will be dropped (or accepted, if this leaves the allowlist empty).',
                  confirmLabel: 'Remove',
                  tone: 'crit',
                })
                if (ok) del.mutate()
              }}
            >
              {del.isPending ? 'removing…' : 'remove'}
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

// AllowlistForm adds or edits one row. firstRow is set when the list is
// empty: saving then switches ingest to deny-by-default, so the operator
// confirms that first, more sternly when the first row is a muted one.
function AllowlistForm({
  initial,
  firstRow,
  onClose,
}: {
  initial: ExporterAllowlistEntry | null
  firstRow: boolean
  onClose: () => void
}) {
  const isEdit = !!initial
  const confirm = useAppConfirm()
  const [e, setE] = useState<ExporterAllowlistEntry>(
    initial ?? { exporter: '', label: '', enabled: true, notes: '' },
  )
  const [error, setError] = useState<string | null>(null)
  const qc = useQueryClient()
  const save = useMutation({
    mutationFn: () => api.putAllowlist(e),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['allowlist'] })
      onClose()
    },
    onError: (err: Error) => setError(err.message),
  })
  return (
    <div className="border border-accent/40 bg-accent-wash px-4 py-4 mb-4">
      <div className="flex items-baseline gap-3 mb-3">
        <span className="text-[11px] uppercase tracking-[0.1em] text-accent font-semibold">
          {isEdit ? 'Edit exporter' : 'Add exporter'}
        </span>
        <button onClick={onClose} className="ml-auto font-mono text-[11px] text-dim hover:text-text">cancel</button>
      </div>
      <div className="grid grid-cols-1 md:grid-cols-4 gap-3">
        <Field label="exporter (IPv4 or IPv6)">
          <input
            disabled={isEdit}
            value={e.exporter}
            onChange={(ev) => setE({ ...e, exporter: ev.target.value })}
            placeholder="10.2.0.11"
            className="s-input"
            data-testid="allowlist-exporter"
          />
        </Field>
        <Field label="label">
          <input
            value={e.label ?? ''}
            onChange={(ev) => setE({ ...e, label: ev.target.value })}
            placeholder="core-rtr-1"
            className="s-input"
          />
        </Field>
        <Field label="state">
          <select
            value={e.enabled ? 'on' : 'off'}
            onChange={(ev) => setE({ ...e, enabled: ev.target.value === 'on' })}
            className="s-input"
            data-testid="allowlist-state"
          >
            <option value="on">enabled</option>
            <option value="off">disabled (mute)</option>
          </select>
        </Field>
        <Field label="notes">
          <input
            value={e.notes ?? ''}
            onChange={(ev) => setE({ ...e, notes: ev.target.value })}
            placeholder="DC-A · Cisco N9K"
            className="s-input"
          />
        </Field>
      </div>
      {error && <div className="mt-3 text-crit font-mono text-[12px]">{error}</div>}
      <div className="flex items-center gap-3 mt-4">
        <Btn tone="accent" size="md" disabled={save.isPending || !e.exporter} onClick={async () => {
            setError(null)
            if (firstRow) {
              const ok = await confirm(
                e.enabled
                  ? {
                      title: 'Switch ingest to deny-by-default?',
                      body: `This is the first allowlist entry. Once it is saved, ingest accepts flows only from ${e.exporter} and drops every other exporter until you add them too.`,
                      confirmLabel: 'Save and enforce',
                      tone: 'warn',
                    }
                  : {
                      title: 'Stop ingesting from every exporter?',
                      body: `This first entry is disabled. Once it is saved, the allowlist is on and has no enabled entry, so ingest drops flows from every exporter, ${e.exporter} included. To mute one device, first add the exporters you want to keep as enabled entries.`,
                      confirmLabel: 'Save and drop everything',
                      tone: 'crit',
                    },
              )
              if (!ok) return
            }
            save.mutate()
          }}
          data-testid="allowlist-save"
        >
          {save.isPending ? 'saving…' : 'save'}
        </Btn>
        <Btn size="md" onClick={onClose}>cancel</Btn>
      </div>
    </div>
  )
}
