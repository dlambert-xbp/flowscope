// topology is everything about the Topology pane (Devices → Topology)
// that is not drawing: its state as it is kept in the address, which
// part of the link graph is shown, where each node goes, and how a
// flow-path trace is laid out and listed. Pure functions over what the
// api returned: no clock, no randomness, and no window or document
// except as a default argument, so the same input always gives the
// same picture.

import type {
  TopologyEdge,
  TopologyNode,
  TraceDirection,
  TraceHop,
  TraceHopInterface,
} from '../api'
import type { Filter } from '../filters'
import { DEVICES_TAB_PARAMS, TOPOLOGY_PARAMS } from './fleet'
import { isIPv4, isIPv6 } from './search'

/* ------------------------------ URL state ------------------------------ */

export type TopoView = 'map' | 'trace'

export type TopoHops = 1 | 2 | 3

export const TOPO_DEFAULT_HOPS: TopoHops = 2

// The most nodes the map draws at once. What is left out is counted
// and said, never dropped quietly.
export const TOPO_NODE_CAP = 60

// A link whose newest sighting is this much older than the graph is
// drawn as stale. SNMP walks neighbours every 5 minutes.
export const TOPO_STALE_MS = 30 * 60 * 1000

// TraceQuery is the flow a trace follows: an address pair, optionally
// narrowed to one protocol and to ports.
export type TraceQuery = {
  src: string
  dst: string
  proto?: number
  sport?: number
  dport?: number
}

// TopoState is everything about the Topology pane an operator can
// change, and so everything a link to it can carry.
export type TopoState = {
  // null: the pane is not showing.
  view: TopoView | null
  // The node the map is centred on; null is the whole network.
  focus: string | null
  hops: TopoHops
  // Whether neighbours that are not monitored devices are drawn.
  unmonitored: boolean
  // The traced flow; null when none has been asked for.
  trace: TraceQuery | null
  // Show the reverse direction of the trace.
  reverse: boolean
}

export const DEFAULT_TOPO_STATE: TopoState = {
  view: null,
  focus: null,
  hops: TOPO_DEFAULT_HOPS,
  unmonitored: false,
  trace: null,
  reverse: false,
}

const P = {
  view: 'topo',
  focus: 'tfocus',
  hops: 'thops',
  unmonitored: 'tunmon',
  src: 'tsrc',
  dst: 'tdst',
  proto: 'tproto',
  sport: 'tsport',
  dport: 'tdport',
  dir: 'tdir',
} as const

export function isAddress(s: string): boolean {
  return isIPv4(s) || isIPv6(s)
}

// intIn reads text as a whole number from min to max; undefined when
// it is anything else.
function intIn(v: string | null | undefined, min: number, max: number): number | undefined {
  if (v == null || !/^\d{1,5}$/.test(v)) return undefined
  const n = Number(v)
  return n >= min && n <= max ? n : undefined
}

function traceOf(
  src: string | null | undefined,
  dst: string | null | undefined,
  proto: string | null | undefined,
  sport: string | null | undefined,
  dport: string | null | undefined,
): TraceQuery | null {
  const s = (src ?? '').trim()
  const d = (dst ?? '').trim()
  if (!isAddress(s) || !isAddress(d)) return null
  const q: TraceQuery = { src: s, dst: d }
  const p = intIn(proto, 1, 255)
  const sp = intIn(sport, 1, 65535)
  const dp = intIn(dport, 1, 65535)
  if (p !== undefined) q.proto = p
  if (sp !== undefined) q.sport = sp
  if (dp !== undefined) q.dport = dp
  return q
}

// readTopoState reads the pane's state from an address's query string.
// Anything it cannot read is the default: a mistyped link still opens.
export function readTopoState(search: string = window.location.search): TopoState {
  const sp = new URLSearchParams(search)
  const view = sp.get(P.view)
  const hops = intIn(sp.get(P.hops), 1, 3) as TopoHops | undefined
  const trace = traceOf(sp.get(P.src), sp.get(P.dst), sp.get(P.proto), sp.get(P.sport), sp.get(P.dport))
  return {
    view: view === 'map' || view === 'trace' ? view : null,
    focus: sp.get(P.focus) || null,
    hops: hops ?? TOPO_DEFAULT_HOPS,
    unmonitored: sp.get(P.unmonitored) === '1',
    trace,
    reverse: trace !== null && sp.get(P.dir) === 'rev',
  }
}

// withTopoState returns search (a query string, with or without its
// "?") with the pane's parameters replaced by state. Whatever is at
// its default is left out, and a closed pane leaves none of them. The
// result has no leading "?".
export function withTopoState(search: string, state: TopoState): string {
  const sp = new URLSearchParams(search)
  for (const p of TOPOLOGY_PARAMS) sp.delete(p)
  if (state.view === null) return sp.toString()
  sp.set(P.view, state.view)
  if (state.focus) sp.set(P.focus, state.focus)
  if (state.hops !== TOPO_DEFAULT_HOPS) sp.set(P.hops, String(state.hops))
  if (state.unmonitored) sp.set(P.unmonitored, '1')
  if (state.trace) {
    sp.set(P.src, state.trace.src)
    sp.set(P.dst, state.trace.dst)
    if (state.trace.proto !== undefined) sp.set(P.proto, String(state.trace.proto))
    if (state.trace.sport !== undefined) sp.set(P.sport, String(state.trace.sport))
    if (state.trace.dport !== undefined) sp.set(P.dport, String(state.trace.dport))
    if (state.reverse) sp.set(P.dir, 'rev')
  }
  return sp.toString()
}

// Where in the Topology pane a link lands: the map centred on a node,
// or the trace of a flow. A trace without a view opens the trace.
export type TopologyTarget = {
  view?: TopoView
  focus?: string
  trace?: TraceQuery
}

// topologyHref is the address of a place in the Topology pane. Like
// fleet.devicesHref it keeps what the current address says about
// everything else (the time range) and replaces whatever it says about
// the Devices tab.
export function topologyHref(
  target: TopologyTarget,
  search: string = window.location.search,
  pathname: string = window.location.pathname,
): string {
  const sp = new URLSearchParams(search)
  for (const p of DEVICES_TAB_PARAMS) sp.delete(p)
  sp.set('tab', 'devices')
  const qs = withTopoState(sp.toString(), {
    ...DEFAULT_TOPO_STATE,
    view: target.view ?? (target.trace ? 'trace' : 'map'),
    focus: target.focus ?? null,
    trace: target.trace ?? null,
  })
  return `${pathname}?${qs}`
}

/* ------------------------------ Trace query ------------------------------ */

// traceFromFilters reads a drill-down's filters as a trace query. A
// trace needs both ends, so it is null unless the filters name a
// source and a destination address. Only the 5-tuple is taken: a trace
// asks every device, so an exporter or interface filter has no place
// in it.
export function traceFromFilters(filters: readonly Filter[]): TraceQuery | null {
  const get = (key: Filter['key']) => filters.find((f) => f.key === key)?.value
  return traceOf(get('src_addr'), get('dst_addr'), get('proto'), get('src_port'), get('dst_port'))
}

// traceApiQuery is a trace query as GET /api/topology/trace takes it.
export function traceApiQuery(q: TraceQuery): URLSearchParams {
  const sp = new URLSearchParams()
  sp.set('src_addr', q.src)
  sp.set('dst_addr', q.dst)
  if (q.proto !== undefined) sp.set('proto', String(q.proto))
  if (q.sport !== undefined) sp.set('src_port', String(q.sport))
  if (q.dport !== undefined) sp.set('dst_port', String(q.dport))
  return sp
}

// The trace form's fields, as typed.
export type TraceForm = {
  src: string
  dst: string
  proto: string
  sport: string
  dport: string
}

export function traceFormOf(q: TraceQuery | null): TraceForm {
  return {
    src: q?.src ?? '',
    dst: q?.dst ?? '',
    proto: q?.proto === undefined ? '' : (PROTO_NAME[q.proto] ?? String(q.proto)),
    sport: q?.sport === undefined ? '' : String(q.sport),
    dport: q?.dport === undefined ? '' : String(q.dport),
  }
}

const PROTO_NUMBER: Record<string, number> = { icmp: 1, tcp: 6, udp: 17, gre: 47, esp: 50, icmpv6: 58 }
const PROTO_NAME: Record<number, string> = { 1: 'icmp', 6: 'tcp', 17: 'udp', 47: 'gre', 50: 'esp', 58: 'icmpv6' }

// protoLabel names a protocol number the way the form accepts it back.
export function protoLabel(n: number): string {
  return PROTO_NAME[n] ?? String(n)
}

export type TraceFormResult = { ok: true; query: TraceQuery } | { ok: false; error: string }

// parseTraceForm checks the form before anything is asked of the api:
// a typo must not become a request. The protocol may be a number
// (1-255) or one of the names protoLabel gives.
export function parseTraceForm(f: TraceForm): TraceFormResult {
  const src = f.src.trim()
  const dst = f.dst.trim()
  if (src === '' || dst === '') {
    return { ok: false, error: 'A trace needs both a source and a destination address.' }
  }
  if (!isAddress(src)) return { ok: false, error: `"${src}" is not an IPv4 or IPv6 address.` }
  if (!isAddress(dst)) return { ok: false, error: `"${dst}" is not an IPv4 or IPv6 address.` }
  const query: TraceQuery = { src, dst }
  const protoText = f.proto.trim().toLowerCase()
  if (protoText !== '') {
    const proto = PROTO_NUMBER[protoText] ?? intIn(protoText, 1, 255)
    if (proto === undefined) {
      return { ok: false, error: 'Protocol is a number from 1 to 255, or tcp, udp, icmp, icmpv6, gre or esp.' }
    }
    query.proto = proto
  }
  const ports: [keyof TraceForm & ('sport' | 'dport'), string][] = [
    ['sport', 'Source port'],
    ['dport', 'Destination port'],
  ]
  for (const [key, name] of ports) {
    const text = f[key].trim()
    if (text === '') continue
    const port = intIn(text, 1, 65535)
    if (port === undefined) return { ok: false, error: `${name} is a number from 1 to 65535.` }
    query[key] = port
  }
  return { ok: true, query }
}

export function sameTrace(a: TraceQuery | null, b: TraceQuery | null): boolean {
  if (a === null || b === null) return a === b
  return (
    a.src === b.src && a.dst === b.dst && a.proto === b.proto && a.sport === b.sport && a.dport === b.dport
  )
}

/* -------------------------------- Graph -------------------------------- */

export type TopoGraph = {
  nodes: readonly TopologyNode[]
  edges: readonly TopologyEdge[]
}

// Ids are compared as plain text, not by locale, so the order is the
// same in every browser.
function cmp(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0
}

// A link as far as the graph functions need one.
type Link = { source: string; target: string }

// adjacency lists each node's neighbours among ids, in id order. A
// link that names a node not in ids, or a node twice, is skipped: the
// graph comes from what devices report about each other and need not
// be whole.
function adjacency(ids: ReadonlySet<string>, links: readonly Link[]): Map<string, string[]> {
  const sets = new Map<string, Set<string>>()
  for (const id of ids) sets.set(id, new Set())
  for (const l of links) {
    if (!l || l.source === l.target) continue
    const a = sets.get(l.source)
    const b = sets.get(l.target)
    if (!a || !b) continue
    a.add(l.target)
    b.add(l.source)
  }
  const out = new Map<string, string[]>()
  for (const [id, s] of sets) out.set(id, [...s].sort(cmp))
  return out
}

// shownIds is the nodes that may be drawn: every monitored device, and
// the rest only when asked for. keep is drawn either way (a link may
// centre the map on a node that is not monitored).
function shownIds(nodes: readonly TopologyNode[], includeUnmonitored: boolean, keep?: string): Set<string> {
  const ids = new Set<string>()
  for (const n of nodes) {
    if (includeUnmonitored || !n.discovered || n.id === keep) ids.add(n.id)
  }
  return ids
}

// defaultFocus is where the map centres when the address names no
// node: the monitored device with the most neighbours that would be
// drawn, the smallest id among equals. With no monitored device it is
// the best-connected node of any kind, if those are shown. null when
// there is nothing to centre on.
export function defaultFocus(
  nodes: readonly TopologyNode[],
  edges: readonly TopologyEdge[],
  includeUnmonitored = false,
): string | null {
  const ids = shownIds(nodes, includeUnmonitored)
  const adj = adjacency(ids, edges)
  let candidates = nodes.filter((n) => !n.discovered)
  if (candidates.length === 0) candidates = nodes.filter((n) => ids.has(n.id))
  let best: string | null = null
  let bestDegree = -1
  for (const n of candidates) {
    const degree = adj.get(n.id)?.length ?? 0
    if (degree > bestDegree || (degree === bestDegree && best !== null && cmp(n.id, best) < 0)) {
      best = n.id
      bestDegree = degree
    }
  }
  return best
}

export type Neighbourhood = {
  // The nodes drawn, in id order; empty when focus is not in the graph.
  nodes: TopologyNode[]
  // Every link between two of them.
  edges: TopologyEdge[]
  // Nodes within reach that the cap left out.
  omitted: number
}

// neighbourhood is the part of the graph the map draws: focus and every
// node within hops links of it, nearest first, up to cap nodes. The
// nodes kept are always connected to focus through kept nodes.
export function neighbourhood(
  graph: TopoGraph,
  focus: string,
  hops: number,
  cap: number = TOPO_NODE_CAP,
  includeUnmonitored = false,
): Neighbourhood {
  const byId = new Map<string, TopologyNode>()
  for (const n of graph.nodes) byId.set(n.id, n)
  if (!byId.has(focus)) return { nodes: [], edges: [], omitted: 0 }
  const adj = adjacency(shownIds(graph.nodes, includeUnmonitored, focus), graph.edges)
  const kept = new Set<string>([focus])
  const seen = new Set<string>([focus])
  let omitted = 0
  let frontier = [focus]
  for (let d = 0; d < hops && frontier.length > 0; d++) {
    const next: string[] = []
    for (const u of frontier) {
      for (const v of adj.get(u) ?? []) {
        if (seen.has(v)) continue
        seen.add(v)
        next.push(v)
        // Breadth-first order: once the cap is reached nothing nearer
        // is still to come, so everything after it is left out.
        if (kept.size < cap) kept.add(v)
        else omitted++
      }
    }
    frontier = next
  }
  return {
    nodes: [...kept].sort(cmp).map((id) => byId.get(id) as TopologyNode),
    edges: graph.edges.filter((e) => e.source !== e.target && kept.has(e.source) && kept.has(e.target)),
    omitted,
  }
}

// LinkPair is the one line drawn between two nodes, with every
// physical link it stands for (parallel links are one line marked
// "×2").
export type LinkPair = {
  id: string
  // source sorts before target.
  source: string
  target: string
  edges: TopologyEdge[]
}

export function pairId(a: string, b: string): string {
  return cmp(a, b) <= 0 ? `${a}<>${b}` : `${b}<>${a}`
}

// groupPairs gathers links by the two nodes they join, in (source,
// target) order, each pair's links in the order given.
export function groupPairs(edges: readonly TopologyEdge[]): LinkPair[] {
  const out = new Map<string, LinkPair>()
  for (const e of edges) {
    if (e.source === e.target) continue
    const [source, target] = cmp(e.source, e.target) <= 0 ? [e.source, e.target] : [e.target, e.source]
    const id = pairId(source, target)
    const pair = out.get(id)
    if (pair) pair.edges.push(e)
    else out.set(id, { id, source, target, edges: [e] })
  }
  return [...out.values()].sort((a, b) => cmp(a.source, b.source) || cmp(a.target, b.target))
}

// searchNodes finds nodes by name, address or location, ignoring case:
// names that start with the text first, then the rest, each by name,
// at most max.
export function searchNodes(nodes: readonly TopologyNode[], text: string, max = 20): TopologyNode[] {
  const t = text.trim().toLowerCase()
  if (t === '') return []
  const starts: TopologyNode[] = []
  const rest: TopologyNode[] = []
  for (const n of nodes) {
    const label = (n.label ?? '').toLowerCase()
    if (label.startsWith(t)) starts.push(n)
    else if (
      label.includes(t) ||
      (n.address ?? '').toLowerCase().includes(t) ||
      (n.sys_location ?? '').toLowerCase().includes(t)
    ) {
      rest.push(n)
    }
  }
  const byLabel = (a: TopologyNode, b: TopologyNode) =>
    (a.label || a.id).localeCompare(b.label || b.id, undefined, { numeric: true, sensitivity: 'base' }) ||
    a.id.localeCompare(b.id, undefined, { numeric: true })
  return [...starts.sort(byLabel), ...rest.sort(byLabel)].slice(0, max)
}

// isStale holds for a link last seen more than TOPO_STALE_MS before
// the graph was built. Both times are the server's, so the browser's
// clock does not matter. A time that cannot be read is not stale: it
// is unknown.
export function isStale(edge: { last_seen: string }, generatedAt: string, maxAgeMs: number = TOPO_STALE_MS): boolean {
  const seen = Date.parse(edge.last_seen)
  const now = Date.parse(generatedAt)
  if (Number.isNaN(seen) || Number.isNaN(now)) return false
  return now - seen > maxAgeMs
}

/* ------------------------------ Map layout ------------------------------ */

export type Point = { x: number; y: number }

export type ViewBox = { x: number; y: number; w: number; h: number }

export type RadialLayout = {
  positions: Map<string, Point>
  // Links from the centre: 0 for the focus.
  depth: Map<string, number>
  viewBox: ViewBox
}

// The least distance between two rings, and the least room a node has
// along its ring.
const RING_GAP = 150
const NODE_ARC = 96
const MAP_PAD_X = 110
const MAP_PAD_Y = 64

function round2(n: number): number {
  return Math.round(n * 100) / 100
}

// layoutRadial places focus at the centre and every other node on a
// ring by its distance from it. Each node sits in the middle of an arc
// of its parent's arc, as wide as its share of the leaves below, so a
// branch with more devices gets more room. Children are taken in id
// order; the same graph always gives the same picture. A node not
// joined to focus goes on a ring of its own outside the rest.
export function layoutRadial(
  focus: string,
  nodes: readonly { id: string }[],
  pairs: readonly Link[],
): RadialLayout {
  const positions = new Map<string, Point>()
  const depth = new Map<string, number>()
  const ids = new Set(nodes.map((n) => n.id))
  if (ids.size === 0) return { positions, depth, viewBox: { x: -200, y: -150, w: 400, h: 300 } }
  const root = ids.has(focus) ? focus : [...ids].sort(cmp)[0]
  const adj = adjacency(ids, pairs)

  // Breadth-first tree from the root.
  const children = new Map<string, string[]>()
  const order: string[] = [root]
  depth.set(root, 0)
  for (let i = 0; i < order.length; i++) {
    const u = order[i]
    const kids: string[] = []
    for (const v of adj.get(u) ?? []) {
      if (depth.has(v)) continue
      depth.set(v, (depth.get(u) as number) + 1)
      kids.push(v)
      order.push(v)
    }
    children.set(u, kids)
  }
  const leaves = new Map<string, number>()
  for (let i = order.length - 1; i >= 0; i--) {
    const kids = children.get(order[i]) as string[]
    leaves.set(order[i], kids.length === 0 ? 1 : kids.reduce((s, k) => s + (leaves.get(k) as number), 0))
  }
  let maxDepth = 0
  const perDepth: number[] = []
  for (const d of depth.values()) {
    perDepth[d] = (perDepth[d] ?? 0) + 1
    if (d > maxDepth) maxDepth = d
  }
  const loose = [...ids].filter((id) => !depth.has(id)).sort(cmp)
  if (loose.length > 0) perDepth[maxDepth + 1] = loose.length

  // A ring is wide enough for every node on it.
  const radius: number[] = [0]
  for (let d = 1; d < perDepth.length; d++) {
    radius[d] = Math.max(radius[d - 1] + RING_GAP, ((perDepth[d] ?? 0) * NODE_ARC) / (2 * Math.PI))
  }
  const put = (id: string, r: number, angle: number) => {
    positions.set(id, { x: round2(r * Math.cos(angle)), y: round2(r * Math.sin(angle)) })
  }
  // Angles start at the top and go clockwise.
  const top = -Math.PI / 2
  const stack: { id: string; from: number; to: number }[] = [{ id: root, from: top, to: top + 2 * Math.PI }]
  while (stack.length > 0) {
    const { id, from, to } = stack.pop() as { id: string; from: number; to: number }
    put(id, radius[depth.get(id) as number], (from + to) / 2)
    const kids = children.get(id) as string[]
    const total = leaves.get(id) as number
    let at = from
    for (const k of kids) {
      const span = ((to - from) * (leaves.get(k) as number)) / total
      stack.push({ id: k, from: at, to: at + span })
      at += span
    }
  }
  loose.forEach((id, i) => {
    depth.set(id, maxDepth + 1)
    put(id, radius[maxDepth + 1], top + (2 * Math.PI * (i + 0.5)) / loose.length)
  })

  let minX = 0
  let maxX = 0
  let minY = 0
  let maxY = 0
  for (const p of positions.values()) {
    if (p.x < minX) minX = p.x
    if (p.x > maxX) maxX = p.x
    if (p.y < minY) minY = p.y
    if (p.y > maxY) maxY = p.y
  }
  return {
    positions,
    depth,
    viewBox: {
      x: round2(minX - MAP_PAD_X),
      y: round2(minY - MAP_PAD_Y),
      w: round2(maxX - minX + 2 * MAP_PAD_X),
      h: round2(maxY - minY + 2 * MAP_PAD_Y),
    },
  }
}

/* --------------------------- Whole-network map --------------------------- */

export type WholeMap = {
  // The nodes drawn, in id order.
  nodes: TopologyNode[]
  // Every link between two of them.
  edges: TopologyEdge[]
  positions: Map<string, Point>
  viewBox: ViewBox
  // Nodes that may be drawn (monitored devices, and the rest when asked
  // for), and how many of them the cap left out.
  total: number
  omitted: number
  // Over all of total, not only what is drawn: the groups of devices
  // joined by links, and the devices with no link at all.
  groups: number
  unlinked: number
}

// A device with no links has this much room in the grid under the
// linked groups.
const WHOLE_CELL_W = 190
const WHOLE_CELL_H = 84
// The picture is at least this large, so that a network of two devices
// is not drawn with circles the size of the pane.
const WHOLE_MIN_W = 960
const WHOLE_MIN_H = 480
// Rows of groups are about this many times wider than they are tall:
// the pane is.
const WHOLE_ASPECT = 1.8

// layoutWhole is the map with no device at its centre: every node that
// may be drawn. Nodes joined by links form a group; each group is laid
// out radially around its best-connected node (a monitored device
// before one that is not, the smallest id among equals), and the groups
// are packed in rows, largest first. Nodes with no link go in a grid
// underneath, in id order.
//
// At most cap nodes are drawn: groups largest first, a group that does
// not fit in what is left nearest-to-its-centre first, then unlinked
// nodes. What is left out is counted in omitted.
export function layoutWhole(
  graph: TopoGraph,
  cap: number = TOPO_NODE_CAP,
  includeUnmonitored = false,
): WholeMap {
  const byId = new Map<string, TopologyNode>()
  for (const n of graph.nodes) byId.set(n.id, n)
  const ids = shownIds(graph.nodes, includeUnmonitored)
  const adj = adjacency(ids, graph.edges)

  // Connected groups, each from its lowest id.
  const groupOf = new Map<string, number>()
  const groups: string[][] = []
  const unlinked: string[] = []
  for (const id of [...ids].sort(cmp)) {
    if (groupOf.has(id)) continue
    if ((adj.get(id) ?? []).length === 0) {
      unlinked.push(id)
      continue
    }
    const members = [id]
    groupOf.set(id, groups.length)
    for (let i = 0; i < members.length; i++) {
      for (const v of adj.get(members[i]) ?? []) {
        if (groupOf.has(v)) continue
        groupOf.set(v, groups.length)
        members.push(v)
      }
    }
    groups.push(members.sort(cmp))
  }
  groups.sort((a, b) => b.length - a.length || cmp(a[0], b[0]))

  const rootOf = (members: readonly string[]): string => {
    let best = members[0]
    const rank = (id: string) => [byId.get(id)?.discovered ? 0 : 1, adj.get(id)?.length ?? 0]
    for (const id of members) {
      const [m, d] = rank(id)
      const [bm, bd] = rank(best)
      if (m > bm || (m === bm && d > bd)) best = id
    }
    return best
  }

  // What is drawn of each group, within the cap.
  let left = Math.max(0, cap)
  const boxes: { root: string; kept: string[] }[] = []
  for (const members of groups) {
    if (left === 0) break
    const root = rootOf(members)
    let kept: string[]
    if (members.length <= left) {
      kept = members
    } else {
      // Breadth-first from the root: what is kept stays joined to it.
      kept = [root]
      const seen = new Set<string>([root])
      for (let i = 0; i < kept.length && kept.length < left; i++) {
        for (const v of adj.get(kept[i]) ?? []) {
          if (seen.has(v)) continue
          seen.add(v)
          if (kept.length < left) kept.push(v)
        }
      }
    }
    left -= kept.length
    boxes.push({ root, kept })
  }
  const loose = unlinked.slice(0, left)

  const positions = new Map<string, Point>()
  const drawn = new Set<string>(loose)
  const laid = boxes.map((b) => {
    const keptSet = new Set(b.kept)
    for (const id of b.kept) drawn.add(id)
    const links = graph.edges.filter((e) => keptSet.has(e.source) && keptSet.has(e.target))
    return layoutRadial(
      b.root,
      b.kept.map((id) => ({ id })),
      links,
    )
  })

  // Rows of groups, each as wide as the row allows.
  let area = 0
  let widest = 0
  for (const l of laid) {
    area += l.viewBox.w * l.viewBox.h
    if (l.viewBox.w > widest) widest = l.viewBox.w
  }
  const rowWidth = Math.max(WHOLE_MIN_W, widest, Math.sqrt(area * WHOLE_ASPECT))
  let width = 0
  let y = 0
  let i = 0
  while (i < laid.length) {
    let j = i
    let x = 0
    let rowH = 0
    while (j < laid.length && (j === i || x + laid[j].viewBox.w <= rowWidth)) {
      x += laid[j].viewBox.w
      if (laid[j].viewBox.h > rowH) rowH = laid[j].viewBox.h
      j++
    }
    let at = 0
    for (let k = i; k < j; k++) {
      const vb = laid[k].viewBox
      // A shorter group is centred in its row.
      const dx = at - vb.x
      const dy = y + (rowH - vb.h) / 2 - vb.y
      for (const [id, p] of laid[k].positions) positions.set(id, { x: round2(p.x + dx), y: round2(p.y + dy) })
      at += vb.w
    }
    if (x > width) width = x
    y += rowH
    i = j
  }

  if (loose.length > 0) {
    const across = Math.max(width, WHOLE_MIN_W)
    const cols = Math.max(1, Math.min(loose.length, Math.floor(across / WHOLE_CELL_W)))
    loose.forEach((id, n) => {
      positions.set(id, {
        x: round2((n % cols) * WHOLE_CELL_W + WHOLE_CELL_W / 2),
        // The circle sits above the middle of its cell: its name goes
        // under it.
        y: round2(y + Math.floor(n / cols) * WHOLE_CELL_H + WHOLE_CELL_H / 2 - 10),
      })
    })
    if (cols * WHOLE_CELL_W > width) width = cols * WHOLE_CELL_W
    y += Math.ceil(loose.length / cols) * WHOLE_CELL_H
  }

  // A small picture sits in the middle of the least view box.
  const w = Math.max(width, WHOLE_MIN_W)
  const h = Math.max(y, WHOLE_MIN_H)
  return {
    nodes: [...drawn].sort(cmp).map((id) => byId.get(id) as TopologyNode),
    edges: graph.edges.filter((e) => e.source !== e.target && drawn.has(e.source) && drawn.has(e.target)),
    positions,
    viewBox: { x: round2((width - w) / 2), y: round2((y - h) / 2), w: round2(w), h: round2(h) },
    total: ids.size,
    omitted: ids.size - drawn.size,
    groups: groups.length,
    unlinked: unlinked.length,
  }
}

/* -------------------------------- Trace -------------------------------- */

// The size of a hop's box in the trace diagram, and the distance
// between two columns and two rows of them.
export const TRACE_NODE_W = 168
export const TRACE_NODE_H = 50
const TRACE_COL = 268
const TRACE_ROW = 86
const TRACE_PAD = 20
// Devices that could not be placed are listed this many to a row.
const TRACE_UNPLACED_PER_ROW = 4

export type TraceLayout = {
  // The centre of each hop's box.
  positions: Map<string, Point>
  width: number
  height: number
  // The top of the row of devices that could not be placed; null when
  // there are none.
  unplacedY: number | null
}

function placed(h: TraceHop): boolean {
  return h.segment >= 0 && h.rank >= 0
}

// layoutTrace lays a direction's hops out left to right: one band per
// connected piece of the path, one column per rank, hops that share a
// rank (an ECMP split) stacked in id order. Devices no link places go
// in rows of their own underneath, in the order given.
export function layoutTrace(direction: Pick<TraceDirection, 'hops'>): TraceLayout {
  const positions = new Map<string, Point>()
  const segments = [...new Set(direction.hops.filter(placed).map((h) => h.segment))].sort((a, b) => a - b)
  let y = TRACE_PAD
  let maxX = 0
  const put = (id: string, col: number, top: number) => {
    const x = TRACE_PAD + TRACE_NODE_W / 2 + col * TRACE_COL
    positions.set(id, { x, y: round2(top + TRACE_NODE_H / 2) })
    if (x > maxX) maxX = x
  }
  for (const seg of segments) {
    const byRank = new Map<number, TraceHop[]>()
    for (const h of direction.hops) {
      if (!placed(h) || h.segment !== seg) continue
      const list = byRank.get(h.rank)
      if (list) list.push(h)
      else byRank.set(h.rank, [h])
    }
    let tallest = 1
    for (const list of byRank.values()) tallest = Math.max(tallest, list.length)
    for (const [rank, list] of byRank) {
      list.sort((a, b) => cmp(a.id, b.id))
      // A shorter column is centred in its band.
      const offset = ((tallest - list.length) * TRACE_ROW) / 2
      list.forEach((h, i) => put(h.id, rank, y + offset + i * TRACE_ROW))
    }
    y += tallest * TRACE_ROW
  }
  const unplaced = direction.hops.filter((h) => !placed(h))
  let unplacedY: number | null = null
  if (unplaced.length > 0) {
    // Room for the row's heading.
    y += 18
    unplacedY = y
    unplaced.forEach((h, i) => {
      put(h.id, i % TRACE_UNPLACED_PER_ROW, y + Math.floor(i / TRACE_UNPLACED_PER_ROW) * TRACE_ROW)
    })
    y += Math.ceil(unplaced.length / TRACE_UNPLACED_PER_ROW) * TRACE_ROW
  }
  return {
    positions,
    width: positions.size === 0 ? 0 : maxX + TRACE_NODE_W / 2 + TRACE_PAD,
    height: positions.size === 0 ? 0 : y - (TRACE_ROW - TRACE_NODE_H) + TRACE_PAD,
    unplacedY,
  }
}

// traceHighlight is what a direction of a trace marks on the map: the
// node of every hop, and every topology link its steps use.
export function traceHighlight(direction: Pick<TraceDirection, 'hops' | 'links'> | null | undefined): {
  nodeIds: Set<string>
  edgeIds: Set<string>
} {
  const nodeIds = new Set<string>()
  const edgeIds = new Set<string>()
  if (direction) {
    for (const h of direction.hops) nodeIds.add(h.id)
    for (const l of direction.links) for (const id of l.edge_ids ?? []) edgeIds.add(id)
  }
  return { nodeIds, edgeIds }
}

// segmentCount is how many connected pieces a direction's path is in.
export function segmentCount(direction: Pick<TraceDirection, 'hops'>): number {
  return new Set(direction.hops.filter(placed).map((h) => h.segment)).size
}

// hopPosition is a hop's place as the table gives it: "2" for the
// second device of an unbroken path, "B2" for the second device of the
// second piece when the path is in pieces, "—" for a device no link
// places.
export function hopPosition(hop: Pick<TraceHop, 'segment' | 'rank'>, segments: number): string {
  if (hop.segment < 0 || hop.rank < 0) return '—'
  const n = String(hop.rank + 1)
  if (segments <= 1) return n
  // A, B, … Z, then the piece's number.
  return (hop.segment < 26 ? String.fromCharCode(65 + hop.segment) : `${hop.segment + 1}.`) + n
}

export const HOP_KIND_LABEL: Record<TraceHop['kind'], string> = {
  reported: 'reported the flow',
  no_flows_seen: 'no flows seen',
  not_monitored: 'not monitored',
}

// TraceRow is one line of the hop table: a hop with one of the
// interface pairs it reported the flow on. A hop with none (a gap, or
// a device that named no interface) has one line and iface null.
export type TraceRow = {
  key: string
  hop: TraceHop
  iface: TraceHopInterface | null
  // The hop's first line: the one that names the device.
  first: boolean
  position: string
}

// traceRows lists a direction's hops in the order the api gave them
// (by piece and rank, devices that could not be placed last). Figures
// are each device's own: nothing is added across lines.
export function traceRows(direction: Pick<TraceDirection, 'hops'>): TraceRow[] {
  const segments = segmentCount(direction)
  const out: TraceRow[] = []
  for (const hop of direction.hops) {
    const position = hopPosition(hop, segments)
    const ifaces = hop.interfaces ?? []
    if (ifaces.length === 0) {
      out.push({ key: hop.id, hop, iface: null, first: true, position })
      continue
    }
    ifaces.forEach((iface, i) => {
      out.push({
        key: `${hop.id}|${iface.in_ifindex}|${iface.out_ifindex}`,
        hop,
        iface,
        first: i === 0,
        position,
      })
    })
  }
  return out
}

// samplingText is the sampling rate behind a figure: "1 in 4,096",
// a span when the rows were sampled at different rates, "—" when no
// rate was applied (NetFlow / IPFIX, whose rate is not read).
export function samplingText(min: number, max: number): string {
  const n = (v: number) => new Intl.NumberFormat('en-US').format(v)
  if (!(max > 0)) return '—'
  if (min === max) return `1 in ${n(max)}`
  if (!(min > 0)) return `none to 1 in ${n(max)}`
  return `1 in ${n(min)} to 1 in ${n(max)}`
}

// ifaceText names one side of an interface pair: its name, else its
// ifindex, else "—" when the device did not say.
export function ifaceText(name: string, ifindex: number): string {
  if (name) return name
  return ifindex > 0 ? `ifindex ${ifindex}` : '—'
}
