import { useMutation, useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query'
import { Fragment, useState } from 'react'
import { api, type CustomService, type LibraryRow, type ServiceLookup } from '../../../api'
import { DataTable, Th, useTableSort, type SortColumns } from '../../sortable'
import { useAppConfirm } from '../../ui/appConfirm'
import { SectionHeader } from '../Shell'
import { Btn, Empty, Field, LoadError, RowError, Section, StyleScope, Tag, errorText } from '../shared'

// Services panel: layered view of the port → service-name registry.
//
//   1. Lookup widget — instant resolve of one (proto, port) tuple,
//      hits /api/services/lookup which is the same path every other
//      part of the app uses for chip labels.
//
//   2. Library — paginated browse of the built-in dataset (nmap +
//      IANA, ~22k entries). The "*" marker on a row means the same
//      port has more than one well-known meaning.
//
//   3. Custom — operator overrides (with port ranges + groups). A
//      custom always wins; narrowest range wins among customs.

type SubTab = 'library' | 'custom'

export function Services() {
  const [tab, setTab] = useState<SubTab>('library')

  return (
    <div>
      <SectionHeader
        eyebrow="Services"
        title="Service registry"
        subtitle={
          <>
            FlowScope ships the IANA Service Names registry plus the nmap-services
            dataset (~22,000 well-known ports) so flows render with meaningful
            labels out of the box. Operators can override or extend with custom
            services — single ports or ranges, optionally tagged with a logical
            group the alert engine can reference. Custom names always win;
            narrower matches win over wider ones.
          </>
        }
      />
      <StyleScope />
      <Lookup />

      <div className="px-6 pt-4 flex items-center gap-2">
        <SubTabBtn active={tab === 'library'} onClick={() => setTab('library')}>
          Library
        </SubTabBtn>
        <SubTabBtn active={tab === 'custom'} onClick={() => setTab('custom')}>
          Custom services
        </SubTabBtn>
      </div>

      {tab === 'library' ? <Library /> : <Custom />}
    </div>
  )
}

function SubTabBtn({ active, onClick, children }: { active: boolean; onClick: () => void; children: React.ReactNode }) {
  return (
    <button
      type="button"
      onClick={onClick}
      className={`px-3 py-1.5 text-[12.5px] border-b-2 transition-colors ${
        active ? 'border-accent text-text' : 'border-transparent text-dim hover:text-text'
      }`}
    >
      {children}
    </button>
  )
}

/* ----------------------------- Lookup ----------------------------- */

function Lookup() {
  const [proto, setProto] = useState('udp')
  const [port, setPort] = useState('4789')
  const lookup = useQuery({
    queryKey: ['service-lookup', proto, port],
    queryFn: () => api.serviceLookup(proto, Number(port)),
    enabled: Number(port) > 0 && Number(port) <= 65535,
    retry: false,
  })

  return (
    <Section eyebrow="Quick lookup" hint="resolve a (proto, port) the same way the app does">
      <div className="flex flex-wrap items-end gap-3">
        <Field label="proto">
          <select
            value={proto}
            onChange={(e) => setProto(e.target.value)}
            className="s-input s-input--narrow"
          >
            <option value="tcp">tcp</option>
            <option value="udp">udp</option>
            <option value="sctp">sctp</option>
            <option value="dccp">dccp</option>
          </select>
        </Field>
        <Field label="port">
          <input
            type="number"
            min={1}
            max={65535}
            value={port}
            onChange={(e) => setPort(e.target.value)}
            className="s-input s-input--narrow"
          />
        </Field>
        <div className="flex-1 min-w-[300px]">
          <LookupResult result={lookup.data} loading={lookup.isFetching} error={lookup.error} />
        </div>
      </div>
    </Section>
  )
}

function LookupResult({
  result,
  loading,
  error,
}: {
  result?: ServiceLookup
  loading: boolean
  error: Error | null
}) {
  if (loading) return <div className="text-faint text-[12px] font-mono">resolving…</div>
  // A failed lookup is not "no well-known mapping".
  if (error) {
    return <div className="text-crit font-mono text-[12px]">lookup failed · {errorText(error, 'read')}</div>
  }
  if (!result || !result.found) {
    return (
      <div className="text-dim text-[12.5px] font-mono">
        no well-known mapping · the UI shows the raw port
      </div>
    )
  }
  return (
    <div className="font-mono text-[12.5px] leading-[1.6]">
      <div className="flex items-center gap-2">
        <span className="text-text font-semibold">{result.primary.name}</span>
        <Tag tone={result.primary.source === 'custom' ? 'accent' : undefined}>
          {result.primary.source}
        </Tag>
        {result.multi && <Tag tone="warn" title="more than one known meaning">*</Tag>}
        {result.primary.group && <Tag tone="accent">{result.primary.group}</Tag>}
      </div>
      {result.primary.description && (
        <div className="text-faint mt-0.5 max-w-[60ch] truncate">{result.primary.description}</div>
      )}
      {result.alternatives && result.alternatives.length > 0 && (
        <div className="mt-1 text-faint">
          also known as:{' '}
          {result.alternatives
            .slice(0, 5)
            .map((a) => a.name)
            .join(' · ')}
          {result.alternatives.length > 5 && ` · +${result.alternatives.length - 5} more`}
        </div>
      )}
    </div>
  )
}

/* ----------------------------- Library ----------------------------- */

function Library() {
  const [q, setQ] = useState('')
  const [proto, setProto] = useState('')
  const limit = 200
  const [offset, setOffset] = useState(0)

  const lib = useQuery({
    queryKey: ['service-library', q, proto, offset],
    queryFn: () => api.serviceLibrary(q, proto, limit, offset),
    placeholderData: (prev) => prev,
  })

  const onSearch = (next: string) => {
    setOffset(0)
    setQ(next)
  }

  // Rows only from a successful fetch; a failure is said, not shown as
  // an empty library. An older api answered an empty search with
  // rows: null, so read rows defensively.
  const data = lib.error ? undefined : lib.data
  const libRows = data?.rows ?? []
  return (
    <Section
      eyebrow={`Library · ${
        data?.counts.built_in
          ? data.counts.built_in.toLocaleString() + ' entries'
          : lib.error
            ? '—'
            : 'loading…'
      }`}
      hint={
        !data
          ? ''
          : data.total === 0
            ? 'no matches'
            : `showing ${offset + 1}–${Math.min(offset + libRows.length, data.total)} of ${data.total.toLocaleString()}`
      }
      actions={
        <>
          <select
            value={proto}
            onChange={(e) => {
              setOffset(0)
              setProto(e.target.value)
            }}
            className="s-input s-input--narrow"
          >
            <option value="">any proto</option>
            <option value="tcp">tcp</option>
            <option value="udp">udp</option>
            <option value="sctp">sctp</option>
            <option value="dccp">dccp</option>
          </select>
          <input
            placeholder="search name (e.g. vxlan, https)"
            value={q}
            onChange={(e) => onSearch(e.target.value)}
            className="s-input"
            style={{ width: 240 }}
          />
        </>
      }
    >
      {lib.error ? (
        <LoadError what="service library" error={lib.error} need="read" />
      ) : (
        <div className="border border-line">
          {/* Resizable but not sortable: the api pages this list (by
              port, then proto) and takes no sort, and sorting one page
              of it here would pass for sorting the whole library. */}
          <DataTable id="settings-services-library" className="w-full">
            <thead>
              {/* font-mono here: the header cells inherit it. Numeric headers
                  stay left like their cells (index.css's th/td rule beats
                  text-right). */}
              <tr className="border-b border-line bg-raise font-mono">
                <Th>name</Th>
                <Th>proto</Th>
                <Th>port</Th>
                <Th>source</Th>
                <Th>description</Th>
              </tr>
            </thead>
            <tbody>
              {libRows.map((r) => (
                <LibraryRow_ key={`${r.proto}-${r.port}-${r.name}`} r={r} />
              ))}
              {data && libRows.length === 0 && (
                <tr>
                  <td colSpan={5} className="px-3 py-4 text-center text-faint text-[12px] font-mono">
                    no matches
                  </td>
                </tr>
              )}
            </tbody>
          </DataTable>
        </div>
      )}

      <div className="mt-3 flex items-center gap-2 font-mono text-[11px]">
        <Btn onClick={() => setOffset(Math.max(0, offset - limit))} disabled={offset === 0}>
          prev
        </Btn>
        <Btn
          onClick={() => setOffset(offset + limit)}
          disabled={!data || offset + limit >= data.total}
        >
          next
        </Btn>
        <span className="ml-auto text-faint">
          page size {limit}
        </span>
      </div>
    </Section>
  )
}

function LibraryRow_({ r }: { r: LibraryRow }) {
  return (
    <tr className="border-b border-line/60 hover:bg-surface">
      <td className="px-3 py-1.5 text-[12.5px] text-text">{r.name}</td>
      <td className="px-3 py-1.5 text-[12.5px] font-mono text-dim uppercase">{r.proto}</td>
      <td className="px-3 py-1.5 text-[12.5px] font-mono text-text text-right tabular-nums">{r.port}</td>
      <td className="px-3 py-1.5">
        <Tag>{r.source}</Tag>
        {r.multi && (
          <span className="ml-1.5">
            <Tag tone="warn" title="more than one known meaning">*</Tag>
          </span>
        )}
      </td>
      <td
        className="px-3 py-1.5 text-[12px] text-faint truncate max-w-[40ch]"
        title={r.description ?? undefined}
      >
        {r.description ?? '—'}
      </td>
    </tr>
  )
}

/* ----------------------------- Custom ----------------------------- */

// epochMs is an api timestamp as a sort value; a missing or
// unparseable one is null, which sorts last.
function epochMs(iso: string | null | undefined): number | null {
  const ms = iso ? Date.parse(iso) : NaN
  return Number.isNaN(ms) ? null : ms
}

// Sort values, each the value its column shows. A port range sorts by
// its low port, then its high one: 80, 80–90, 81.
const CUSTOM_COLS: SortColumns<CustomService> = {
  name: (c) => c.name,
  proto: (c) => c.proto,
  port: (c) => c.port_lo * 65536 + c.port_hi,
  group: (c) => c.group || null,
  updated: (c) => epochMs(c.updated_at),
}

function Custom() {
  const list = useQuery({
    queryKey: ['custom-services'],
    queryFn: () => api.listCustomServices(),
  })
  const [editing, setEditing] = useState<CustomService | 'new' | null>(null)
  const rows = list.error ? undefined : list.data?.rows
  const { sortedRows, thProps } = useTableSort(rows ?? [], CUSTOM_COLS)

  return (
    <Section
      eyebrow={`Custom services · ${rows ? (list.data?.count ?? rows.length) : '—'}`}
      hint="overlay on top of the built-in registry · narrowest match wins"
      actions={
        <Btn tone="accent" onClick={() => setEditing('new')}>
          + service
        </Btn>
      }
    >
      {editing && (
        <CustomForm
          initial={editing === 'new' ? null : editing}
          onClose={() => setEditing(null)}
        />
      )}

      {list.isLoading && (
        <div className="text-dim font-mono text-[12px]">loading…</div>
      )}

      {list.error && <LoadError what="custom services" error={list.error} need="read" />}

      {rows && rows.length === 0 && (
        <Empty>
          no custom services yet · click "new" to add one
        </Empty>
      )}

      {rows && rows.length > 0 && (
        <div className="border border-line">
          <DataTable id="settings-services-custom" className="w-full">
            <thead>
              {/* font-mono here: the header cells inherit it. Numeric headers
                  stay left like their cells (index.css's th/td rule beats
                  text-right). */}
              <tr className="border-b border-line bg-raise font-mono">
                <Th {...thProps('name')}>name</Th>
                <Th {...thProps('proto')}>proto</Th>
                <Th {...thProps('port')}>port(s)</Th>
                <Th {...thProps('group')}>group</Th>
                <Th {...thProps('updated')}>updated</Th>
                <Th />
              </tr>
            </thead>
            <tbody>
              {sortedRows.map((c) => (
                <CustomRow key={c.id} c={c} onEdit={() => setEditing(c)} />
              ))}
            </tbody>
          </DataTable>
        </div>
      )}
    </Section>
  )
}

// invalidateServiceNames refreshes everything that shows a resolved
// service name after a custom service changes. The api re-primes its
// resolver before answering a put/delete, so the refetch sees the
// edit. ['service-name'] (ServiceLabel) is cached with an infinite
// staleTime, so without this every chip keeps the old name until a
// full reload. The library is built-in only and is unaffected.
function invalidateServiceNames(qc: QueryClient) {
  qc.invalidateQueries({ queryKey: ['custom-services'] })
  qc.invalidateQueries({ queryKey: ['service-name'] })
  qc.invalidateQueries({ queryKey: ['service-lookup'] })
}

function CustomRow({ c, onEdit }: { c: CustomService; onEdit: () => void }) {
  const qc = useQueryClient()
  const confirm = useAppConfirm()
  const del = useMutation({
    mutationFn: () => api.deleteCustomService(c.id),
    onSuccess: () => invalidateServiceNames(qc),
  })

  const portText =
    c.port_lo === c.port_hi ? String(c.port_lo) : `${c.port_lo}–${c.port_hi}`

  return (
    <Fragment>
      <tr className="border-b border-line/60 hover:bg-surface">
        <td className="px-3 py-1.5 text-[12.5px] text-text">{c.name}</td>
        <td className="px-3 py-1.5 text-[12.5px] font-mono text-dim uppercase">{c.proto}</td>
        <td className="px-3 py-1.5 text-[12.5px] font-mono text-text text-right tabular-nums">
          {portText}
        </td>
        <td className="px-3 py-1.5 text-[12px]">
          {c.group ? <Tag tone="accent">{c.group}</Tag> : <span className="text-faint">—</span>}
        </td>
        <td className="px-3 py-1.5 text-[11px] font-mono text-faint">
          {c.updated_at ? c.updated_at.slice(0, 19).replace('T', ' ') : '—'}
          {c.updated_by ? ` · ${c.updated_by}` : ''}
        </td>
        <td className="px-3 py-1.5">
          <div className="flex justify-end gap-2">
            <Btn onClick={onEdit}>edit</Btn>
            <Btn
              tone="crit"
              disabled={del.isPending}
              onClick={async () => {
                const ok = await confirm({
                  title: `Delete ${c.name}?`,
                  body: 'The override is removed and the built-in name (if any) returns.',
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

function CustomForm({ initial, onClose }: { initial: CustomService | null; onClose: () => void }) {
  const qc = useQueryClient()
  const isEdit = !!initial
  const [c, setC] = useState<Partial<CustomService>>(
    initial ?? {
      proto: 'udp',
      port_lo: 4789,
      port_hi: 4789,
      name: '',
      description: '',
      group: '',
    },
  )
  const [error, setError] = useState<string | null>(null)
  const save = useMutation({
    mutationFn: () => api.putCustomService(c),
    onSuccess: () => {
      invalidateServiceNames(qc)
      onClose()
    },
    onError: (e: Error) => setError(e.message),
  })

  return (
    <div className="border border-accent/40 bg-accent-wash px-4 py-4 mb-4">
      <div className="flex items-baseline gap-3 mb-3">
        <span className="text-[11px] uppercase tracking-[0.1em] text-accent font-semibold">
          {isEdit ? 'Edit custom service' : 'New custom service'}
        </span>
        <button onClick={onClose} className="ml-auto font-mono text-[11px] text-dim hover:text-text">
          cancel
        </button>
      </div>
      <div className="grid grid-cols-2 md:grid-cols-6 gap-3">
        <Field label="proto">
          <select
            value={c.proto}
            onChange={(e) => setC({ ...c, proto: e.target.value })}
            className="s-input"
          >
            <option value="tcp">tcp</option>
            <option value="udp">udp</option>
            <option value="sctp">sctp</option>
            <option value="dccp">dccp</option>
          </select>
        </Field>
        <Field label="port (lo)">
          <input
            type="number"
            value={c.port_lo ?? ''}
            min={1}
            max={65535}
            onChange={(e) => setC({ ...c, port_lo: Number(e.target.value) || 0 })}
            className="s-input"
          />
        </Field>
        <Field label="port (hi)" hint="same as lo for a single port">
          <input
            type="number"
            value={c.port_hi ?? ''}
            min={1}
            max={65535}
            onChange={(e) => setC({ ...c, port_hi: Number(e.target.value) || 0 })}
            className="s-input"
          />
        </Field>
        <Field label="name">
          <input
            value={c.name ?? ''}
            onChange={(e) => setC({ ...c, name: e.target.value })}
            placeholder="vxlan"
            className="s-input"
          />
        </Field>
        <Field label="group" hint="optional · alert rules can match by group">
          <input
            value={c.group ?? ''}
            onChange={(e) => setC({ ...c, group: e.target.value })}
            placeholder="DC-internal"
            className="s-input"
          />
        </Field>
        <Field label="owner" hint="who owns this entry">
          <input
            value={c.owner ?? ''}
            onChange={(e) => setC({ ...c, owner: e.target.value })}
            placeholder="netops"
            className="s-input"
          />
        </Field>
        <div className="col-span-2 md:col-span-6">
          <Field label="description">
            <input
              value={c.description ?? ''}
              onChange={(e) => setC({ ...c, description: e.target.value })}
              placeholder="Virtual eXtensible LAN — overlay encap"
              className="s-input"
            />
          </Field>
        </div>
      </div>

      {error && <div className="mt-3 text-crit font-mono text-[12px]">{error}</div>}

      <div className="flex items-center gap-3 mt-4">
        <Btn
          tone="accent"
          size="md"
          disabled={save.isPending || !c.name || !c.port_lo}
          onClick={() => {
            setError(null)
            save.mutate()
          }}
        >
          {save.isPending ? 'saving…' : 'save'}
        </Btn>
        <Btn size="md" onClick={onClose}>
          cancel
        </Btn>
        <span className="ml-auto font-mono text-[10.5px] text-faint">
          custom always wins · narrowest range first
        </span>
      </div>
    </div>
  )
}
