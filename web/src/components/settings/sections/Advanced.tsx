import { useQuery } from '@tanstack/react-query'
import { api, type AdvancedField } from '../../../api'
import { DataTable, Th, useTableSort, type SortColumns } from '../../sortable'
import { SectionHeader } from '../Shell'
import { Banner, LoadError, Section, StyleScope } from '../shared'

// Advanced is a metadata-only view of every operationally relevant
// tunable. v1 is honest: nothing reloads at runtime today, so the
// reload column would be uniform [restart] noise — replaced with
// the banner up top. Adding a future [live] field reintroduces the
// column conditionally.

export function Advanced() {
  const data = useQuery({
    queryKey: ['advanced-fields'],
    queryFn: () => api.listAdvanced(),
  })

  const fields = data.data?.fields ?? []

  // Group by service for visual cohesion.
  const groups = new Map<string, AdvancedField[]>()
  for (const f of fields) {
    const key = f.service
    if (!groups.has(key)) groups.set(key, [])
    groups.get(key)!.push(f)
  }

  return (
    <div>
      <SectionHeader
        eyebrow="Advanced"
        title="Tuning & runtime knobs"
        subtitle="Every operationally relevant configuration the FlowScope services accept. Edit through env vars on the deployment; restart the service for changes to take effect."
      />
      <StyleScope />

      <div className="px-6 pt-4">
        <Banner tone="warn">
          <strong className="text-warn">All fields are restart-required in v1.</strong>{' '}
          Nothing in the FlowScope services re-reads configuration at runtime today.
          Adding a live-reloadable field requires a real reload tick in the owning
          service, not just a UI change.
        </Banner>
      </div>

      <Section eyebrow={`Fields · ${data.error ? '—' : fields.length}`}>
        {data.isLoading && <div className="text-dim text-[12px] font-mono">loading…</div>}
        {data.error && <LoadError what="field catalogue" error={data.error} need="read" />}

        {Array.from(groups.entries()).map(([svc, items]) => (
          <div key={svc} className="mb-5">
            <div className="text-[11px] uppercase tracking-[0.1em] text-faint font-mono font-semibold mb-2">
              {svc}
            </div>
            <div className="border border-line">
              <FieldTable svc={svc} items={items} />
            </div>
          </div>
        ))}
      </Section>
    </div>
  )
}

// FIELD_COLS sorts by what each column shows; "—" (or an empty cell)
// has no value and sorts last either way.
const FIELD_COLS: SortColumns<AdvancedField> = {
  name: (f) => f.name,
  env_var: (f) => f.env_var || null,
  default: (f) => f.default_text || null,
  description: (f) => f.description,
}

// FieldTable is one service's fields. Each service's table sorts, and
// keeps its column widths, on its own; until sorted its rows stay in
// catalogue order.
function FieldTable({ svc, items }: { svc: string; items: AdvancedField[] }) {
  const { sortedRows, thProps } = useTableSort(items, FIELD_COLS)
  // Service names aren't ids ("snmp + api"): kebab-case them.
  const slug = svc.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '') || 'other'
  return (
    <DataTable id={`settings-advanced-${slug}`} className="w-full" wrapCells>
      <thead>
        {/* font-mono here: the header cells inherit it. */}
        <tr className="border-b border-line bg-raise font-mono">
          <Th {...thProps('name')}>name</Th>
          <Th {...thProps('env_var')}>env var</Th>
          <Th {...thProps('default')}>default</Th>
          <Th {...thProps('description')}>description</Th>
        </tr>
      </thead>
      <tbody>
        {sortedRows.map((f) => (
          <tr key={`${svc}-${f.name}`} className="border-b border-line/60">
            <td className="px-3 py-1.5 text-[12.5px] text-text">{f.name}</td>
            <td className="px-3 py-1.5 text-[12px] font-mono text-faint">
              {f.env_var ?? '—'}
            </td>
            <td className="px-3 py-1.5 text-[12px] font-mono text-dim">
              {f.default_text ?? '—'}
            </td>
            <td
              className="px-3 py-1.5 text-[12px] text-faint max-w-[60ch]"
              title={f.description}
            >
              {f.description}
            </td>
          </tr>
        ))}
      </tbody>
    </DataTable>
  )
}
