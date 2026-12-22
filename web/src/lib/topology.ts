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

/* ------------------------------ Map labels ------------------------------ */

// The radius of a device's circle on the map, in drawing units.
export const MAP_NODE_R = 15

// Pane is the size of the box the map is drawn in, in pixels. The
// drawing is scaled to fit it, so the size of a label on screen depends
// on it.
export type Pane = { w: number; h: number }

// The pane assumed when none is measured.
export const MAP_PANE: Pane = { w: 1400, h: 540 }

// A name longer than this is cut and ends in "…"; the whole name is in
// the node's tooltip and in the panel beside the map.
export const MAP_LABEL_MAX_CHARS = 20

// A label is this tall on screen when the drawing allows it.
const LABEL_PX = 11.5
// In drawing units a label is never smaller than the first (so it does
// not shrink next to its circle in a small picture) nor larger than the
// second (MAP_LABEL_MAX_CHARS characters at that size still fit a cell
// of the grid with room to spare).
const LABEL_MIN_UNITS = 10
const LABEL_MAX_UNITS = 16
// The map's font is monospace: every character is this wide, and a line
// this tall, as a share of the font size.
const LABEL_CHAR_W = 0.6
const LABEL_LINE_H = 1.25
// How far from its circle a label may sit, nearest first. The farther
// places are for a device with many links: the room between two links
// widens away from the device.
const LABEL_GAPS = [5, 17, 33, 55] as const
// The most gaps between a node's links that are tried as places.
const LABEL_MAX_BETWEEN = 12
// A link passing this near a label counts as crossing it.
const LABEL_CLEAR = 2
// A direction this far off an axis has its label start at the circle
// instead of being centred on it (sin 22.5°).
const LABEL_DIAGONAL = 0.38

// mapLabel is a device's name as the map draws it.
export function mapLabel(text: string, max: number = MAP_LABEL_MAX_CHARS): string {
  return text.length > max ? `${text.slice(0, Math.max(1, max - 1))}…` : text
}

// mapScale is how many pixels one drawing unit takes when viewBox is
// fitted inside pane.
export function mapScale(viewBox: ViewBox, pane: Pane = MAP_PANE): number {
  if (!(viewBox.w > 0) || !(viewBox.h > 0) || !(pane.w > 0) || !(pane.h > 0)) return 1
  return Math.min(pane.w / viewBox.w, pane.h / viewBox.h)
}

// labelFontSize is the size of the map's labels in drawing units: what
// renders LABEL_PX tall in pane, within the limits above.
export function labelFontSize(viewBox: ViewBox, pane: Pane = MAP_PANE): number {
  return round2(Math.min(LABEL_MAX_UNITS, Math.max(LABEL_MIN_UNITS, LABEL_PX / mapScale(viewBox, pane))))
}

export type LabelSide = 'below' | 'above' | 'right' | 'left' | 'between'

// LabelPlace is where a node's name is drawn: a box by its centre.
export type LabelPlace = {
  // The name as drawn (cut to MAP_LABEL_MAX_CHARS).
  text: string
  x: number
  y: number
  w: number
  h: number
  // Which side of the circle it is on; "between" is the gap between two
  // of the node's links.
  side: LabelSide
  // How the text sits in the box: starting at its left edge, centred,
  // or ending at its right edge. The edge nearest the circle is the one
  // that is exact, so a width that was misjudged moves the far end.
  anchor: 'start' | 'middle' | 'end'
  // No link of this node passes through the box. False only for a node
  // with so many links that no place is clear.
  clear: boolean
}

type Box = { x: number; y: number; w: number; h: number }

// segmentHitsBox holds when the line from a to b passes through box
// grown by grow on every side.
function segmentHitsBox(a: Point, b: Point, box: Box, grow: number): boolean {
  const x0 = box.x - box.w / 2 - grow
  const x1 = box.x + box.w / 2 + grow
  const y0 = box.y - box.h / 2 - grow
  const y1 = box.y + box.h / 2 + grow
  let t0 = 0
  let t1 = 1
  const clip = (p: number, q: number): boolean => {
    if (p === 0) return q >= 0
    const r = q / p
    if (p < 0) {
      if (r > t1) return false
      if (r > t0) t0 = r
    } else {
      if (r < t0) return false
      if (r < t1) t1 = r
    }
    return true
  }
  const dx = b.x - a.x
  const dy = b.y - a.y
  return clip(-dx, a.x - x0) && clip(dx, x1 - a.x) && clip(-dy, a.y - y0) && clip(dy, y1 - a.y)
}

function boxesOverlap(a: Box, b: Box, grow: number): boolean {
  return Math.abs(a.x - b.x) < (a.w + b.w) / 2 + grow && Math.abs(a.y - b.y) < (a.h + b.h) / 2 + grow
}

// boxToPoint is the distance from box to p; 0 when p is inside it.
function boxToPoint(box: Box, p: Point): number {
  return Math.hypot(Math.max(Math.abs(p.x - box.x) - box.w / 2, 0), Math.max(Math.abs(p.y - box.y) - box.h / 2, 0))
}

// placeLabels chooses where each node's name goes. The rule: a name
// never lies across a link of its own node. For every node the places
// tried are under the circle, above it, right and left of it, and in
// the middle of the widest gaps between its links, each at four
// distances; the first one no link of the node crosses is taken,
// nearest and in that order. Among places that are clear, one that
// also keeps off other nodes, other names and other links is
// preferred. A node with so many links that every place is crossed
// gets the place crossed least, marked clear: false.
//
// Nodes with the most links choose first (they have the least room),
// then by id, so the same graph always gives the same picture.
export function placeLabels(
  nodes: readonly { id: string; label?: string }[],
  positions: ReadonlyMap<string, Point>,
  links: readonly Link[],
  fontSize: number,
): Map<string, LabelPlace> {
  const out = new Map<string, LabelPlace>()
  const shown = nodes.filter((n) => positions.has(n.id))
  const ids = new Set(shown.map((n) => n.id))
  // One segment for each pair of nodes, however many links join them.
  const segs = new Map<string, { a: string; b: string }>()
  for (const l of links) {
    if (!l || l.source === l.target || !ids.has(l.source) || !ids.has(l.target)) continue
    const id = pairId(l.source, l.target)
    if (!segs.has(id)) segs.set(id, { a: l.source, b: l.target })
  }
  const segList = [...segs.values()]
  const degree = new Map<string, number>()
  for (const s of segList) {
    degree.set(s.a, (degree.get(s.a) ?? 0) + 1)
    degree.set(s.b, (degree.get(s.b) ?? 0) + 1)
  }
  const order = [...shown].sort(
    (m, n) => (degree.get(n.id) ?? 0) - (degree.get(m.id) ?? 0) || cmp(m.id, n.id),
  )
  const h = fontSize * LABEL_LINE_H
  for (const n of order) {
    const p = positions.get(n.id) as Point
    const text = mapLabel(n.label || n.id)
    const w = text.length * fontSize * LABEL_CHAR_W
    const own: { a: Point; b: Point }[] = []
    const others: { a: Point; b: Point }[] = []
    const angles: number[] = []
    for (const s of segList) {
      const a = positions.get(s.a) as Point
      const b = positions.get(s.b) as Point
      if (s.a === n.id || s.b === n.id) {
        const far = s.a === n.id ? b : a
        own.push({ a, b })
        if (far.x !== p.x || far.y !== p.y) angles.push(Math.atan2(far.y - p.y, far.x - p.x))
      } else {
        others.push({ a, b })
      }
    }
    const dirs: { side: LabelSide; c: number; s: number }[] = [
      { side: 'below', c: 0, s: 1 },
      { side: 'above', c: 0, s: -1 },
      { side: 'right', c: 1, s: 0 },
      { side: 'left', c: -1, s: 0 },
    ]
    // The middles of the widest gaps between this node's links.
    angles.sort((x, y) => x - y)
    const gaps: { size: number; mid: number }[] = []
    for (let i = 0; i < angles.length; i++) {
      const from = angles[i]
      const to = i + 1 < angles.length ? angles[i + 1] : angles[0] + 2 * Math.PI
      gaps.push({ size: to - from, mid: (from + to) / 2 })
    }
    // Widest first; among gaps of one width (to a hundredth of a
    // radian: the spokes of a hub are evenly spread) the most level
    // first, because a line of text fits a level gap best.
    const level = (g: { mid: number }) => Math.round(Math.abs(Math.sin(g.mid)) * 100)
    gaps.sort(
      (x, y) => Math.round(y.size * 100) - Math.round(x.size * 100) || level(x) - level(y) || x.mid - y.mid,
    )
    for (const g of gaps.slice(0, LABEL_MAX_BETWEEN)) {
      if (g.size < 0.2) continue
      dirs.push({ side: 'between', c: Math.cos(g.mid), s: Math.sin(g.mid) })
    }

    let best: LabelPlace | null = null
    let bestCost = Infinity
    let rank = 0
    for (const gap of LABEL_GAPS) {
      const d = MAP_NODE_R + gap
      for (const dir of dirs) {
        const ax = p.x + d * dir.c
        const ay = p.y + d * dir.s
        const anchor = dir.c > LABEL_DIAGONAL ? 'start' : dir.c < -LABEL_DIAGONAL ? 'end' : 'middle'
        const box: Box = {
          x: anchor === 'start' ? ax + w / 2 : anchor === 'end' ? ax - w / 2 : ax,
          y: dir.s > LABEL_DIAGONAL ? ay + h / 2 : dir.s < -LABEL_DIAGONAL ? ay - h / 2 : ay,
          w,
          h,
        }
        let crossed = 0
        for (const s of own) if (segmentHitsBox(s.a, s.b, box, LABEL_CLEAR)) crossed++
        let cost = crossed * 100000 + rank
        rank++
        // Nothing found yet can be beaten by a place its own links cross
        // more; the rest of the cost is not worth working out.
        if (cost >= bestCost) continue
        for (const m of shown) {
          if (m.id === n.id) continue
          if (boxToPoint(box, positions.get(m.id) as Point) < MAP_NODE_R + LABEL_CLEAR) cost += 1000
        }
        for (const placed of out.values()) if (boxesOverlap(box, placed, LABEL_CLEAR)) cost += 1000
        for (const s of others) if (segmentHitsBox(s.a, s.b, box, LABEL_CLEAR)) cost += 100
        if (cost < bestCost) {
          bestCost = cost
          best = {
            text,
            x: round2(box.x),
            y: round2(box.y),
            w: round2(w),
            h: round2(h),
            side: dir.side,
            anchor,
            clear: crossed === 0,
          }
        }
      }
    }
    if (best) out.set(n.id, best)
  }
  return out
}

// withLabelRoom is viewBox grown, where it must be, to hold every label.
function withLabelRoom(viewBox: ViewBox, labels: ReadonlyMap<string, LabelPlace>): ViewBox {
  const pad = 6
  let x0 = viewBox.x
  let y0 = viewBox.y
  let x1 = viewBox.x + viewBox.w
  let y1 = viewBox.y + viewBox.h
  for (const l of labels.values()) {
    x0 = Math.min(x0, l.x - l.w / 2 - pad)
    x1 = Math.max(x1, l.x + l.w / 2 + pad)
    y0 = Math.min(y0, l.y - l.h / 2 - pad)
    y1 = Math.max(y1, l.y + l.h / 2 + pad)
  }
  return { x: round2(x0), y: round2(y0), w: round2(x1 - x0), h: round2(y1 - y0) }
}

function paneOr(pane: Pane | undefined): Pane {
  return pane && pane.w > 0 && pane.h > 0 ? pane : MAP_PANE
}

export type FocusedMap = RadialLayout & {
  labels: Map<string, LabelPlace>
  // The size of the labels' text, in drawing units.
  labelSize: number
}

// layoutFocused is the map centred on one device: layoutRadial, with a
// place for every name.
export function layoutFocused(
  focus: string,
  nodes: readonly { id: string; label?: string }[],
  pairs: readonly Link[],
  pane?: Pane,
): FocusedMap {
  const radial = layoutRadial(focus, nodes, pairs)
  const labelSize = labelFontSize(radial.viewBox, paneOr(pane))
  const labels = placeLabels(nodes, radial.positions, pairs, labelSize)
  return { ...radial, viewBox: withLabelRoom(radial.viewBox, labels), labels, labelSize }
}

/* --------------------------- Whole-network map --------------------------- */

export type WholeMap = {
  // The nodes drawn, in id order.
  nodes: TopologyNode[]
  // Every link between two of them.
  edges: TopologyEdge[]
  positions: Map<string, Point>
  // Where each node's name is drawn, and the size of its text in
  // drawing units.
  labels: Map<string, LabelPlace>
  labelSize: number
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
const WHOLE_CELL_W = 210
const WHOLE_CELL_H = 84
// The picture is at least this large, so that a network of two devices
// is not drawn with circles the size of the pane.
const WHOLE_MIN_W = 960
const WHOLE_MIN_H = 480

// layoutWhole is the map with no device at its centre: every node that
// may be drawn. Nodes joined by links form a group; each group is laid
// out radially around its best-connected node (a monitored device
// before one that is not, the smallest id among equals), and the groups
// are packed in rows, largest first. Nodes with no link go in a grid
// underneath, in id order.
//
// How many groups go in a row, and how many columns the grid has, are
// whatever draws the picture largest in pane (the box the map is shown
// in): a wide pane gets a wide picture, so names stay readable.
//
// At most cap nodes are drawn: groups largest first, a group that does
// not fit in what is left nearest-to-its-centre first, then unlinked
// nodes. What is left out is counted in omitted.
export function layoutWhole(
  graph: TopoGraph,
  cap: number = TOPO_NODE_CAP,
  includeUnmonitored = false,
  pane?: Pane,
): WholeMap {
  const fit = paneOr(pane)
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

  // Rows of groups, none wider than rowWidth (a group wider than that
  // has a row to itself).
  type Row = { from: number; to: number; w: number; h: number }
  const packRows = (rowWidth: number): Row[] => {
    const rows: Row[] = []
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
      rows.push({ from: i, to: j, w: x, h: rowH })
      i = j
    }
    return rows
  }
  // The row widths worth trying: the first group alone, the first two
  // side by side, and so on. Every other width packs the same as one
  // of these or leaves a row emptier.
  const rowWidths: number[] = []
  let run = 0
  for (const l of laid) {
    run += l.viewBox.w
    rowWidths.push(run)
  }
  if (rowWidths.length === 0) rowWidths.push(0)
  const colChoices = loose.length === 0 ? [0] : loose.map((_, n) => n + 1)

  // The arrangement that is drawn largest in the pane; among equals
  // (a small network is held to the least view box either way) the
  // shortest, then the narrowest.
  let best: { rows: Row[]; cols: number; w: number; h: number; groupsW: number; groupsH: number; scale: number } | null =
    null
  for (const rowWidth of rowWidths) {
    const rows = packRows(rowWidth)
    let groupsW = 0
    let groupsH = 0
    for (const r of rows) {
      if (r.w > groupsW) groupsW = r.w
      groupsH += r.h
    }
    for (const cols of colChoices) {
      const w = Math.max(groupsW, cols * WHOLE_CELL_W)
      const h = groupsH + (cols === 0 ? 0 : Math.ceil(loose.length / cols) * WHOLE_CELL_H)
      const scale = Math.min(fit.w / Math.max(w, WHOLE_MIN_W), fit.h / Math.max(h, WHOLE_MIN_H))
      const eps = 1e-9
      const better =
        best === null ||
        scale > best.scale + eps ||
        (scale > best.scale - eps && (h < best.h - eps || (h < best.h + eps && w < best.w - eps)))
      if (better) best = { rows, cols, w, h, groupsW, groupsH, scale }
    }
  }
  const chosen = best ?? { rows: [], cols: 0, w: 0, h: 0, groupsW: 0, groupsH: 0, scale: 1 }
  const width = chosen.w
  const height = chosen.h

  // The groups and the grid are each centred across the picture.
  const groupsX = (width - chosen.groupsW) / 2
  let y = 0
  for (const row of chosen.rows) {
    let at = groupsX
    for (let k = row.from; k < row.to; k++) {
      const vb = laid[k].viewBox
      // A shorter group is centred in its row.
      const dx = at - vb.x
      const dy = y + (row.h - vb.h) / 2 - vb.y
      for (const [id, p] of laid[k].positions) positions.set(id, { x: round2(p.x + dx), y: round2(p.y + dy) })
      at += vb.w
    }
    y += row.h
  }
  if (loose.length > 0) {
    const cols = chosen.cols
    const gridX = (width - cols * WHOLE_CELL_W) / 2
    loose.forEach((id, n) => {
      positions.set(id, {
        x: round2(gridX + (n % cols) * WHOLE_CELL_W + WHOLE_CELL_W / 2),
        // The circle sits above the middle of its cell: its name goes
        // under it.
        y: round2(y + Math.floor(n / cols) * WHOLE_CELL_H + WHOLE_CELL_H / 2 - 10),
      })
    })
  }

  // A small picture sits in the middle of the least view box.
  const w = Math.max(width, WHOLE_MIN_W)
  const h = Math.max(height, WHOLE_MIN_H)
  const viewBox: ViewBox = { x: round2((width - w) / 2), y: round2((height - h) / 2), w: round2(w), h: round2(h) }
  const nodes = [...drawn].sort(cmp).map((id) => byId.get(id) as TopologyNode)
  const edges = graph.edges.filter((e) => e.source !== e.target && drawn.has(e.source) && drawn.has(e.target))
  const labelSize = labelFontSize(viewBox, fit)
  const labels = placeLabels(nodes, positions, edges, labelSize)
  return {
    nodes,
    edges,
    positions,
    labels,
    labelSize,
    viewBox: withLabelRoom(viewBox, labels),
    total: ids.size,
    omitted: ids.size - drawn.size,
    groups: groups.length,
    unlinked: unlinked.length,
  }
}

// pairLabel says a pair of nodes and the ports of every link between
// them, for a reader that cannot see the line: "Link between core-01
// and leaf-02: Ethernet1 to Ethernet49". name gives a node's name.
export function pairLabel(pair: LinkPair, name: (id: string) => string): string {
  const port = (p: string) => p || 'port not known'
  const ports = pair.edges.map((e) =>
    e.source === pair.source
      ? `${port(e.source_port)} to ${port(e.target_port)}`
      : `${port(e.target_port)} to ${port(e.source_port)}`,
  )
  const head =
    pair.edges.length === 1
      ? `Link between ${name(pair.source)} and ${name(pair.target)}`
      : `${pair.edges.length} links between ${name(pair.source)} and ${name(pair.target)}`
  return `${head}: ${ports.join('; ')}`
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
