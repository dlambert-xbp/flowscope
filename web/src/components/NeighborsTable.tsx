import { useQuery } from '@tanstack/react-query'

import { api, fmt, type Neighbor } from '../api'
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

// NeighborsTable renders the per-device LLDP/CDP adjacency list from
// /api/devices/{exporter}/neighbors: one row per neighbor, in a layout
// that's easy to scan for "what's plugged into Te1/0/24". It is the
// whole of the Devices → Neighbors sub-tab.
export function NeighborsTable({ exporter }: { exporter: string }) {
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
  if (rows.length === 0) {
    return (
      <div data-testid="neighbors-empty" className="font-mono text-[12px] text-dim p-4">
        no neighbors observed on this device · LLDP/CDP may not be
        enabled, or the snmp walker hasn't run yet (5-min cadence)
      </div>
    )
  }
  return (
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
