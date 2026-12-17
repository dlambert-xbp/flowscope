import type { SeenByNeighbor } from '../api'

// otherEndOnly keeps the links only the far end reported: the ones the
// device's own neighbour table does not already show. A link both ends
// report is in that table and is not repeated.
export function otherEndOnly(rows: SeenByNeighbor[] | null | undefined): SeenByNeighbor[] {
  return (rows ?? []).filter((r) => !r.reported_here)
}

// reporterLabel names the device that reported a link: its sysName,
// else its address.
export function reporterLabel(r: SeenByNeighbor): string {
  return r.reporter_name.trim() || r.reporter
}
