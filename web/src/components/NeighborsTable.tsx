import { useQuery } from '@tanstack/react-query'

import { api, fmt, type Neighbor, type SeenByNeighbor } from '../api'
import { otherEndOnly, reporterLabel } from '../lib/seenBy'
import { DataTable, Th, useTableSort, type SortColumns } from './sortable'

// epochMs reads an API timestamp as epoch milliseconds, null when it
// doesn't parse. The API drops trailing zeros from fractional seconds,
// so as text these don't sort in time order within a second.
function epochMs(iso: string): number | null {
  const t = Date.parse(iso)
  return Number.isNaN(t) ? null : t
}

// NEIGHBOR_COLS sorts by what each column shows; a cell showing "—" (or
// nothing) has no value and sorts last either way.
const NEIGHBOR_COLS: SortColumns<Neighbor> = {
  local_port: (n) => n.local_port_name || `ifindex ${n.local_ifindex}`,
  via: (n) => n.discovery_proto,
  remote_chassis: (n) => n.remote_chassis_id || null,
  remote_sys_name: (n) => n.remote_sys_name || null,
  remote_port: (n) => n.remote_port_id || null,
  capabilities: (n) => n.remote_capabilities || null,
  mgmt_addr: (n) => n.remote_management_addr || null,
  last_seen: (n) => epochMs(n.last_seen),
}

const SEEN_BY_COLS: SortColumns<SeenByNeighbor> = {
  port: (r) => r.port || null,
  via: (r) => r.discovery_proto,
  reporter: (r) => reporterLabel(r),
  reporter_port: (r) => r.reporter_port || null,
  last_seen: (r) => epochMs(r.last_seen),
}

// NeighborsTable renders the per-device LLDP/CDP adjacency list from
// /api/devices/{exporter}/neighbors: one row per neighbor, in a layout
// that's easy to scan for "what's plugged into Te1/0/24". Under it,
// the links only the other end reported (SeenByTable). It is the whole
// of the Devices → Neighbors sub-tab.
export function NeighborsTable({
  exporter,
  onOpenDevice,
}: {
  exporter: string
  onOpenDevice?: (exporter: string) => void
}) {
  const q = useQuery({
    queryKey: ['neighbors', exporter],
    queryFn: () => api.deviceNeighbors(exporter),
    refetchInterval: 60_000,
  })
  // In the API's order until the operator sorts by a column. The hook
  // runs before the early returns below.
  const rows = q.data?.neighbors ?? []
  const { sortedRows, thProps } = useTableSort(rows, NEIGHBOR_COLS)
  if (q.isLoading) {
    return <div className="font-mono text-[12px] text-dim p-4">loading neighbors…</div>
  }
  if (q.isError) {
    return (
      <div className="font-mono text-[12px] text-crit p-4">
        failed to load neighbors: {(q.error as Error).message}
      </div>
    )
  }
  const seenBy = otherEndOnly(q.data?.seen_by)
  if (rows.length === 0) {
    return (
      <>
        <div data-testid="neighbors-empty" className="font-mono text-[12px] text-dim p-4">
          {seenBy.length > 0
            ? 'this device reported no neighbors itself · LLDP/CDP may not be enabled on it, or its SNMP agent does not serve the table'
            : "no neighbors observed on this device · LLDP/CDP may not be enabled, or the snmp walker hasn't run yet (5-min cadence)"}
        </div>
        <SeenByTable rows={seenBy} onOpenDevice={onOpenDevice} />
      </>
    )
  }
  return (
    <>
    <DataTable
      id="devices-neighbors"
      data-testid="neighbors-table"
      className="w-full text-[12px] font-mono border-t border-line"
    >
      <thead className="text-[10.5px] uppercase tracking-[0.1em] text-faint">
        <tr className="border-b border-line bg-surface">
          <Th {...thProps('local_port')}>local port</Th>
          <Th {...thProps('via')}>via</Th>
          <Th {...thProps('remote_chassis')}>remote chassis</Th>
          <Th {...thProps('remote_sys_name')}>remote sys_name</Th>
          <Th {...thProps('remote_port')}>remote port</Th>
          <Th {...thProps('capabilities')}>capabilities</Th>
          <Th {...thProps('mgmt_addr')}>mgmt addr</Th>
          <Th {...thProps('last_seen')}>last seen</Th>
        </tr>
      </thead>
      <tbody>
        {sortedRows.map((n) => (
          <NeighborRow key={`${n.local_ifindex}-${n.discovery_proto}-${n.remote_chassis_id}-${n.remote_port_id}`} n={n} />
        ))}
      </tbody>
    </DataTable>
    <SeenByTable rows={seenBy} onOpenDevice={onOpenDevice} />
    </>
  )
}

// SeenByTable lists the links only the other end reported: another
// device heard this one on its port, and this device's own table does
// not show it. Nothing is drawn when there are none.
function SeenByTable({
  rows,
  onOpenDevice,
}: {
  rows: SeenByNeighbor[]
  onOpenDevice?: (exporter: string) => void
}) {
  const { sortedRows, thProps } = useTableSort(rows, SEEN_BY_COLS)
  if (rows.length === 0) return null
  return (
    <div data-testid="neighbors-seen-by" className="mt-5">
      <div className="font-mono text-[10.5px] uppercase tracking-[0.1em] text-faint px-3 pb-1">
        reported by the other end · {rows.length}
      </div>
      <div className="font-mono text-[11px] text-dim px-3 pb-2">
        Other devices heard this one on these ports; its own table above does not list them.
      </div>
      <DataTable
        id="devices-neighbors-seen-by"
        data-testid="neighbors-seen-by-table"
        className="w-full text-[12px] font-mono border-t border-line"
      >
        <thead className="text-[10.5px] uppercase tracking-[0.1em] text-faint">
          <tr className="border-b border-line bg-surface">
            <Th {...thProps('port')} title="This device's port, as the other end was told it">
              local port
            </Th>
            <Th {...thProps('via')}>via</Th>
            <Th {...thProps('reporter')}>reported by</Th>
            <Th {...thProps('reporter_port')}>its port</Th>
            <Th {...thProps('last_seen')}>last seen</Th>
          </tr>
        </thead>
        <tbody>
          {sortedRows.map((r) => (
            <tr
              key={`${r.reporter}-${r.reporter_ifindex}-${r.discovery_proto}-${r.port}`}
              data-testid="neighbors-seen-by-row"
              className="border-b border-line-soft hover:bg-hover"
            >
              <td className="px-3 py-1.5 truncate" title={r.ifindex ? `ifindex ${r.ifindex}` : 'not one of the interfaces SNMP walked'}>
                {r.port || '—'}
              </td>
              <td className="px-3 py-1.5">
                <span
                  className={`px-1.5 py-0.5 border text-[10px] uppercase tracking-[0.08em] ${
                    r.discovery_proto === 'lldp' ? 'border-accent text-accent' : 'border-warn text-warn'
                  }`}
                >
                  {r.discovery_proto}
                </span>
              </td>
              <td className="px-3 py-1.5 truncate" title={r.reporter}>
                {onOpenDevice ? (
                  <button
                    type="button"
                    data-testid="neighbors-seen-by-open"
                    onClick={() => onOpenDevice(r.reporter)}
                    className="text-left underline decoration-line underline-offset-2 hover:text-accent hover:decoration-accent"
                  >
                    {reporterLabel(r)}
                  </button>
                ) : (
                  reporterLabel(r)
                )}
              </td>
              <td className="px-3 py-1.5 truncate">{r.reporter_port || `ifindex ${r.reporter_ifindex}`}</td>
              <td className="px-3 py-1.5 text-faint">{fmt.clock(r.last_seen)}</td>
            </tr>
          ))}
        </tbody>
      </DataTable>
    </div>
  )
}

function NeighborRow({ n }: { n: Neighbor }) {
  return (
    <tr className="border-b border-line-soft hover:bg-hover">
      <td className="px-3 py-1.5 truncate">
        {n.local_port_name || `ifindex ${n.local_ifindex}`}
      </td>
      <td className="px-3 py-1.5">
        <span
          className={`px-1.5 py-0.5 border text-[10px] uppercase tracking-[0.08em] ${
            n.discovery_proto === 'lldp' ? 'border-accent text-accent' : 'border-warn text-warn'
          }`}
        >
          {n.discovery_proto}
        </span>
      </td>
      <td className="px-3 py-1.5 truncate" title={n.remote_chassis_id}>
        {n.remote_chassis_id}
      </td>
      <td className="px-3 py-1.5 truncate" title={n.remote_sys_desc}>
        {n.remote_sys_name || '—'}
      </td>
      <td className="px-3 py-1.5 truncate">{n.remote_port_id || '—'}</td>
      <td className="px-3 py-1.5 truncate text-faint">{n.remote_capabilities || '—'}</td>
      <td className="px-3 py-1.5 truncate text-faint">{n.remote_management_addr || '—'}</td>
      <td className="px-3 py-1.5 text-faint" title={n.first_seen}>
        {fmt.clock(n.last_seen)}
      </td>
    </tr>
  )
}
