import { useQuery } from '@tanstack/react-query'

import { api, type Neighbor } from '../api'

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
  const rows = q.data?.neighbors ?? []
  if (rows.length === 0) {
    return (
      <div data-testid="neighbors-empty" className="font-mono text-[12px] text-dim p-4">
        no neighbors observed on this device · LLDP/CDP may not be
        enabled, or the snmp walker hasn't run yet (5-min cadence)
      </div>
    )
  }
  return (
    <table data-testid="neighbors-table" className="w-full text-[12px] font-mono border-t border-line">
      <thead className="text-[10.5px] uppercase tracking-[0.1em] text-faint">
        <tr className="border-b border-line bg-surface">
          <Th>local port</Th>
          <Th>via</Th>
          <Th>remote chassis</Th>
          <Th>remote sys_name</Th>
          <Th>remote port</Th>
          <Th>capabilities</Th>
          <Th>mgmt addr</Th>
          <Th>last seen</Th>
        </tr>
      </thead>
      <tbody>
        {rows.map((n) => (
          <NeighborRow key={`${n.local_ifindex}-${n.discovery_proto}-${n.remote_chassis_id}-${n.remote_port_id}`} n={n} />
        ))}
      </tbody>
    </table>
  )
}

function Th({ children }: { children: React.ReactNode }) {
  return <th className="text-left px-3 py-2">{children}</th>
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
        {n.last_seen.slice(11, 19)}Z
      </td>
    </tr>
  )
}
