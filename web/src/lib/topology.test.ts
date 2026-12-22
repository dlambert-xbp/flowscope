import { describe, expect, it } from 'vitest'
import type { TopologyEdge, TopologyNode, TraceHop, TraceLink } from '../api'
import type { Filter } from '../filters'
import {
  DEFAULT_TOPO_STATE,
  MAP_LABEL_MAX_CHARS,
  MAP_NODE_R,
  MAP_PANE,
  TOPO_NODE_CAP,
  defaultFocus,
  groupPairs,
  hopPosition,
  ifaceText,
  isStale,
  layoutFocused,
  layoutRadial,
  layoutTrace,
  layoutWhole,
  mapLabel,
  mapScale,
  neighbourhood,
  pairId,
  pairLabel,
  placeLabels,
  parseTraceForm,
  readTopoState,
  sameTrace,
  samplingText,
  searchNodes,
  segmentCount,
  topologyHref,
  traceApiQuery,
  traceFormOf,
  traceFromFilters,
  traceHighlight,
  traceRows,
  withTopoState,
  type LabelPlace,
  type TopoState,
} from './topology'

function node(id: string, over: Partial<TopologyNode> = {}): TopologyNode {
  return {
    id,
    label: id,
    address: id,
    sys_descr: '',
    sys_location: '',
    capabilities: [],
    discovered: false,
    reachable: true,
    last_seen: '2026-12-17T12:00:00Z',
    ...over,
  }
}

// A neighbour that is not a monitored device.
function chassis(id: string, over: Partial<TopologyNode> = {}): TopologyNode {
  return node(`chassis:${id}`, { label: id, address: '', discovered: true, reachable: false, last_seen: '', ...over })
}

function edge(source: string, target: string, sif = 1, tif = 1, over: Partial<TopologyEdge> = {}): TopologyEdge {
  return {
    id: `${source}|${sif}|${target}|${tif}`,
    source,
    target,
    source_port: `Ethernet${sif}`,
    target_port: `Ethernet${tif}`,
    source_ifindex: sif,
    target_ifindex: tif,
    both_ends: true,
    discovery_proto: 'lldp',
    last_seen: '2026-12-17T12:00:00Z',
    ...over,
  }
}

function hop(id: string, segment: number, rank: number, over: Partial<TraceHop> = {}): TraceHop {
  return {
    id,
    exporter: id,
    label: id,
    kind: 'reported',
    segment,
    rank,
    bytes: 1000,
    packets: 10,
    flows: 1,
    first_seen: '2026-12-17T11:00:00Z',
    last_seen: '2026-12-17T11:30:00Z',
    sampling_rate_min: 0,
    sampling_rate_max: 0,
    interfaces: [],
    ...over,
  }
}

function link(from: string, to: string, over: Partial<TraceLink> = {}): TraceLink {
  return { from, to, state: 'confirmed', edge_ids: [], from_port: '', to_port: '', back: false, ...over }
}

const A = '192.0.2.1'
const B = '192.0.2.2'
const C = '192.0.2.3'
const D = '192.0.2.4'

describe('the pane state in the address', () => {
  it('reads an address with none of its parameters as the closed default', () => {
    expect(readTopoState('')).toEqual(DEFAULT_TOPO_STATE)
    expect(readTopoState('?tab=devices&window=6h')).toEqual(DEFAULT_TOPO_STATE)
  })

  it('writes only what differs from the default', () => {
    expect(withTopoState('', { ...DEFAULT_TOPO_STATE, view: 'map' })).toBe('topo=map')
    expect(withTopoState('?tab=devices&window=6h', { ...DEFAULT_TOPO_STATE, view: 'map' })).toBe(
      'tab=devices&window=6h&topo=map',
    )
  })

  it('round-trips every field', () => {
    const state: TopoState = {
      view: 'trace',
      focus: 'chassis:00:1c:73:aa:bb:cc',
      hops: 3,
      unmonitored: true,
      trace: { src: '198.51.100.7', dst: '203.0.113.9', proto: 6, sport: 51515, dport: 443 },
      reverse: true,
    }
    const qs = withTopoState('tab=devices', state)
    expect(readTopoState(`?${qs}`)).toEqual(state)
    const sp = new URLSearchParams(qs)
    expect(sp.get('topo')).toBe('trace')
    expect(sp.get('tfocus')).toBe('chassis:00:1c:73:aa:bb:cc')
    expect(sp.get('thops')).toBe('3')
    expect(sp.get('tunmon')).toBe('1')
    expect(sp.get('tsrc')).toBe('198.51.100.7')
    expect(sp.get('tdst')).toBe('203.0.113.9')
    expect(sp.get('tproto')).toBe('6')
    expect(sp.get('tsport')).toBe('51515')
    expect(sp.get('tdport')).toBe('443')
    expect(sp.get('tdir')).toBe('rev')
  })

  it('round-trips an IPv6 trace', () => {
    const state: TopoState = {
      ...DEFAULT_TOPO_STATE,
      view: 'trace',
      trace: { src: '2001:db8::1', dst: '2001:db8::2' },
    }
    expect(readTopoState(withTopoState('', state))).toEqual(state)
  })

  it('takes every one of its parameters out when the pane closes', () => {
    const open = withTopoState('tab=devices&window=6h', {
      view: 'trace',
      focus: A,
      hops: 1,
      unmonitored: true,
      trace: { src: '198.51.100.7', dst: '203.0.113.9', dport: 443 },
      reverse: true,
    })
    expect(withTopoState(open, DEFAULT_TOPO_STATE)).toBe('tab=devices&window=6h')
  })

  it('reads what it cannot understand as the default', () => {
    const s = readTopoState('?topo=sideways&thops=9&tunmon=yes&tsrc=not-an-address&tdst=203.0.113.9&tdir=rev')
    expect(s.view).toBeNull()
    expect(s.hops).toBe(2)
    expect(s.unmonitored).toBe(false)
    // Half a pair is no trace, and no direction of one.
    expect(s.trace).toBeNull()
    expect(s.reverse).toBe(false)
  })

  it('drops a port or protocol that is out of range and keeps the pair', () => {
    const s = readTopoState('?topo=trace&tsrc=198.51.100.7&tdst=203.0.113.9&tproto=0&tsport=70000&tdport=443')
    expect(s.trace).toEqual({ src: '198.51.100.7', dst: '203.0.113.9', dport: 443 })
  })

  it('never uses the Flows filter names, which the filter bar would read as chips', () => {
    const qs = withTopoState('', {
      ...DEFAULT_TOPO_STATE,
      view: 'trace',
      trace: { src: '198.51.100.7', dst: '203.0.113.9', proto: 6, sport: 1, dport: 2 },
    })
    const names = [...new URLSearchParams(qs).keys()]
    for (const chip of ['src_addr', 'dst_addr', 'src_port', 'dst_port', 'proto', 'exporter']) {
      expect(names).not.toContain(chip)
    }
  })
})

describe('topologyHref', () => {
  it('keeps the time range, clears the rest of the Devices tab and opens the trace', () => {
    const href = topologyHref(
      { trace: { src: '198.51.100.7', dst: '203.0.113.9', proto: 6, dport: 443 } },
      '?tab=flows&window=6h&device=192.0.2.1&iface=7&discovered=1&dq=edge&tfocus=192.0.2.9&thops=3',
      '/',
    )
    const url = new URL(href, 'http://x')
    expect(url.pathname).toBe('/')
    const sp = url.searchParams
    expect(sp.get('tab')).toBe('devices')
    expect(sp.get('window')).toBe('6h')
    expect(sp.get('topo')).toBe('trace')
    expect(sp.get('tsrc')).toBe('198.51.100.7')
    expect(sp.get('tdst')).toBe('203.0.113.9')
    expect(sp.get('tproto')).toBe('6')
    expect(sp.get('tdport')).toBe('443')
    for (const gone of ['device', 'iface', 'discovered', 'dq', 'tfocus', 'thops', 'tsport', 'tdir']) {
      expect(sp.has(gone)).toBe(false)
    }
  })

  it('keeps an absolute range and opens the map on a device', () => {
    const href = topologyHref(
      { focus: A },
      '?from=2026-12-17T10%3A00%3A00.000Z&to=2026-12-17T11%3A00%3A00.000Z',
      '/',
    )
    const sp = new URL(href, 'http://x').searchParams
    expect(sp.get('from')).toBe('2026-12-17T10:00:00.000Z')
    expect(sp.get('to')).toBe('2026-12-17T11:00:00.000Z')
    expect(sp.get('topo')).toBe('map')
    expect(sp.get('tfocus')).toBe(A)
  })
})

describe('the trace query', () => {
  const chips = (pairs: [Filter['key'], string][]): Filter[] => pairs.map(([key, value]) => ({ key, value }))

  it('is null without both addresses', () => {
    expect(traceFromFilters([])).toBeNull()
    expect(traceFromFilters(chips([['src_addr', '198.51.100.7']]))).toBeNull()
    expect(traceFromFilters(chips([['dst_addr', '203.0.113.9'], ['dst_port', '443']]))).toBeNull()
    expect(traceFromFilters(chips([['src_addr', 'nonsense'], ['dst_addr', '203.0.113.9']]))).toBeNull()
  })

  it('takes the 5-tuple and nothing else', () => {
    const q = traceFromFilters(
      chips([
        ['exporter', '192.0.2.1'],
        ['input_ifindex', '7'],
        ['src_as', '64500'],
        ['src_addr', '198.51.100.7'],
        ['src_port', '51515'],
        ['dst_addr', '203.0.113.9'],
        ['dst_port', '443'],
        ['proto', '6'],
      ]),
    )
    expect(q).toEqual({ src: '198.51.100.7', dst: '203.0.113.9', proto: 6, sport: 51515, dport: 443 })
    expect(Object.keys(q ?? {}).sort()).toEqual(['dport', 'dst', 'proto', 'sport', 'src'])
  })

  it('goes to the api under the api names', () => {
    expect(traceApiQuery({ src: '198.51.100.7', dst: '203.0.113.9' }).toString()).toBe(
      'src_addr=198.51.100.7&dst_addr=203.0.113.9',
    )
    expect(
      traceApiQuery({ src: '198.51.100.7', dst: '203.0.113.9', proto: 17, sport: 53, dport: 5353 }).toString(),
    ).toBe('src_addr=198.51.100.7&dst_addr=203.0.113.9&proto=17&src_port=53&dst_port=5353')
  })

  it('compares by value', () => {
    expect(sameTrace(null, null)).toBe(true)
    expect(sameTrace(null, { src: 'a', dst: 'b' })).toBe(false)
    expect(sameTrace({ src: 'a', dst: 'b', dport: 443 }, { src: 'a', dst: 'b', dport: 443 })).toBe(true)
    expect(sameTrace({ src: 'a', dst: 'b', dport: 443 }, { src: 'a', dst: 'b' })).toBe(false)
  })
})

describe('the trace form', () => {
  const empty = traceFormOf(null)

  it('starts empty, or from the query in the address', () => {
    expect(empty).toEqual({ src: '', dst: '', proto: '', sport: '', dport: '' })
    expect(traceFormOf({ src: '198.51.100.7', dst: '203.0.113.9', proto: 6, dport: 443 })).toEqual({
      src: '198.51.100.7',
      dst: '203.0.113.9',
      proto: 'tcp',
      sport: '',
      dport: '443',
    })
    expect(traceFormOf({ src: '198.51.100.7', dst: '203.0.113.9', proto: 89 }).proto).toBe('89')
  })

  it('needs both addresses', () => {
    const r = parseTraceForm({ ...empty, src: '198.51.100.7' })
    expect(r.ok).toBe(false)
  })

  it('refuses what is not an address, a protocol or a port', () => {
    const base = { ...empty, src: '198.51.100.7', dst: '203.0.113.9' }
    expect(parseTraceForm({ ...base, src: '198.51.100' }).ok).toBe(false)
    expect(parseTraceForm({ ...base, dst: 'edge-01' }).ok).toBe(false)
    expect(parseTraceForm({ ...base, proto: 'tcpp' }).ok).toBe(false)
    expect(parseTraceForm({ ...base, proto: '256' }).ok).toBe(false)
    expect(parseTraceForm({ ...base, sport: '0' }).ok).toBe(false)
    expect(parseTraceForm({ ...base, dport: '65536' }).ok).toBe(false)
    expect(parseTraceForm({ ...base, dport: '44a' }).ok).toBe(false)
  })

  it('reads a protocol by name or number and trims what was typed', () => {
    expect(
      parseTraceForm({ src: ' 198.51.100.7 ', dst: '203.0.113.9', proto: 'TCP', sport: '', dport: ' 443 ' }),
    ).toEqual({ ok: true, query: { src: '198.51.100.7', dst: '203.0.113.9', proto: 6, dport: 443 } })
    expect(parseTraceForm({ ...empty, src: '2001:db8::1', dst: '2001:db8::2', proto: '17' })).toEqual({
      ok: true,
      query: { src: '2001:db8::1', dst: '2001:db8::2', proto: 17 },
    })
  })
})

describe('defaultFocus', () => {
  it('is the monitored device with the most neighbours', () => {
    const nodes = [node(A), node(B), node(C), node(D)]
    const edges = [edge(A, B), edge(B, C), edge(B, D)]
    expect(defaultFocus(nodes, edges)).toBe(B)
  })

  it('takes the smallest id among equals, whatever the order given', () => {
    const edges = [edge(A, B), edge(C, D)]
    expect(defaultFocus([node(D), node(C), node(B), node(A)], edges)).toBe(A)
  })

  it('counts a neighbour once however many links lead to it', () => {
    const nodes = [node(A), node(B), node(C), node(D)]
    // A has four links to one neighbour; C has two neighbours.
    const edges = [edge(A, B, 1, 1), edge(A, B, 2, 2), edge(A, B, 3, 3), edge(A, B, 4, 4), edge(B, C), edge(C, D)]
    expect(defaultFocus(nodes, edges)).toBe(B)
  })

  it('does not count unmonitored neighbours unless they are shown', () => {
    const phones = ['a', 'b', 'c'].map((x) => chassis(x))
    const nodes = [node(A), node(B), node(C), ...phones]
    const edges = [edge(A, B), edge(B, C), ...phones.map((p) => edge(A, p.id))]
    expect(defaultFocus(nodes, edges, false)).toBe(B)
    expect(defaultFocus(nodes, edges, true)).toBe(A)
  })

  it('never picks an unmonitored node while a monitored one exists', () => {
    const hub = chassis('hub')
    const nodes = [node(A), node(B), node(C), hub]
    const edges = [edge(A, hub.id), edge(B, hub.id), edge(C, hub.id)]
    expect(defaultFocus(nodes, edges, true)).toBe(A)
  })

  it('is null for an empty graph and a device for a graph with no links', () => {
    expect(defaultFocus([], [])).toBeNull()
    expect(defaultFocus([node(B), node(A)], [])).toBe(A)
  })
})

describe('neighbourhood', () => {
  // A - B - C - D in a line, plus an unmonitored neighbour of A.
  const phone = chassis('phone')
  const line = {
    nodes: [node(A), node(B), node(C), node(D), phone],
    edges: [edge(A, B), edge(B, C), edge(C, D), edge(A, phone.id)],
  }
  const ids = (h: { nodes: TopologyNode[] }) => h.nodes.map((n) => n.id)

  it('reaches as many hops as asked', () => {
    expect(ids(neighbourhood(line, A, 1))).toEqual([A, B])
    expect(ids(neighbourhood(line, A, 2))).toEqual([A, B, C])
    expect(ids(neighbourhood(line, A, 3))).toEqual([A, B, C, D])
    expect(ids(neighbourhood(line, C, 1))).toEqual([B, C, D])
  })

  it('returns the links between the nodes it kept and no others', () => {
    const h = neighbourhood(line, A, 2)
    expect(h.edges.map((e) => e.id)).toEqual([edge(A, B).id, edge(B, C).id])
    expect(h.omitted).toBe(0)
  })

  it('leaves unmonitored neighbours out until asked', () => {
    expect(ids(neighbourhood(line, A, 1, TOPO_NODE_CAP, false))).toEqual([A, B])
    expect(ids(neighbourhood(line, A, 1, TOPO_NODE_CAP, true))).toEqual([A, B, phone.id])
  })

  it('does not walk through a hidden unmonitored node', () => {
    // A - (unmonitored) - B: B is only reachable through it.
    const mid = chassis('mid')
    const g = { nodes: [node(A), node(B), mid], edges: [edge(A, mid.id), edge(B, mid.id)] }
    expect(ids(neighbourhood(g, A, 3, TOPO_NODE_CAP, false))).toEqual([A])
    expect(ids(neighbourhood(g, A, 3, TOPO_NODE_CAP, true))).toEqual([A, B, mid.id])
  })

  it('still draws an unmonitored node the map is centred on', () => {
    expect(ids(neighbourhood(line, phone.id, 1, TOPO_NODE_CAP, false))).toEqual([A, phone.id])
  })

  it('stops at the cap, nearest first, and counts what it left out', () => {
    // A hub with 100 spokes, each spoke with one leaf behind it.
    const spokes = Array.from({ length: 100 }, (_, i) => `198.51.100.${i + 1}`)
    const leaves = spokes.map((_, i) => `203.0.113.${i + 1}`)
    const g = {
      nodes: [node(A), ...spokes.map((s) => node(s)), ...leaves.map((l) => node(l))],
      edges: [...spokes.map((s) => edge(A, s)), ...spokes.map((s, i) => edge(s, leaves[i]))],
    }
    const h = neighbourhood(g, A, 2, 60)
    expect(h.nodes).toHaveLength(60)
    // 201 nodes within two hops, 60 drawn.
    expect(h.omitted).toBe(141)
    // The hub and spokes only: every spoke is nearer than any leaf.
    expect(h.nodes.every((n) => n.id === A || spokes.includes(n.id))).toBe(true)
    // Each kept node is linked to the hub, so the picture is connected.
    expect(h.edges).toHaveLength(59)

    const one = neighbourhood(g, A, 1, 60)
    expect(one.nodes).toHaveLength(60)
    expect(one.omitted).toBe(41)
  })

  it('is empty for a focus that is not in the graph', () => {
    expect(neighbourhood(line, '192.0.2.99', 2)).toEqual({ nodes: [], edges: [], omitted: 0 })
  })

  it('tolerates links that name absent nodes, self links and a missing capability list', () => {
    const bare = { ...node(B), capabilities: undefined } as unknown as TopologyNode
    const g = {
      nodes: [node(A), bare],
      edges: [edge(A, B), edge(A, '192.0.2.200'), edge('192.0.2.201', B), edge(A, A)],
    }
    const h = neighbourhood(g, A, 3)
    expect(ids(h)).toEqual([A, B])
    expect(h.edges.map((e) => e.id)).toEqual([edge(A, B).id])
  })
})

describe('groupPairs', () => {
  it('draws parallel links as one pair holding each link', () => {
    const pairs = groupPairs([edge(A, B, 1, 1), edge(B, C), edge(A, B, 2, 2)])
    expect(pairs.map((p) => [p.source, p.target, p.edges.length])).toEqual([
      [A, B, 2],
      [B, C, 1],
    ])
    expect(pairs[0].id).toBe(pairId(A, B))
    expect(pairs[0].edges.map((e) => e.source_ifindex)).toEqual([1, 2])
  })

  it('joins a link given the other way round and drops a self link', () => {
    const pairs = groupPairs([edge(A, B), edge(B, A, 5, 5), edge(C, C)])
    expect(pairs).toHaveLength(1)
    expect(pairs[0].source).toBe(A)
    expect(pairs[0].edges).toHaveLength(2)
    expect(pairId(B, A)).toBe(pairId(A, B))
  })
})

describe('layoutRadial', () => {
  const nodes = [node(A), node(B), node(C), node(D), node('192.0.2.5'), node('192.0.2.6')]
  const pairs = groupPairs([edge(A, B), edge(A, C), edge(B, D), edge(B, '192.0.2.5'), edge(C, '192.0.2.6'), edge(C, D)])

  it('puts the focus at the centre and every node somewhere finite and distinct', () => {
    const l = layoutRadial(A, nodes, pairs)
    expect(l.positions.get(A)).toEqual({ x: 0, y: 0 })
    expect(l.positions.size).toBe(nodes.length)
    const seen = new Set<string>()
    for (const p of l.positions.values()) {
      expect(Number.isFinite(p.x) && Number.isFinite(p.y)).toBe(true)
      seen.add(`${p.x},${p.y}`)
    }
    expect(seen.size).toBe(nodes.length)
  })

  it('rings nodes by their distance from the focus', () => {
    const l = layoutRadial(A, nodes, pairs)
    const r = (id: string) => {
      const p = l.positions.get(id)
      if (!p) throw new Error(`${id} has no position`)
      return Math.hypot(p.x, p.y)
    }
    expect(l.depth.get(A)).toBe(0)
    expect(l.depth.get(B)).toBe(1)
    expect(l.depth.get(D)).toBe(2)
    expect(r(B)).toBeCloseTo(r(C), 1)
    expect(r(D)).toBeCloseTo(r('192.0.2.6'), 1)
    expect(r(D)).toBeGreaterThan(r(B))
    expect(r(B)).toBeGreaterThan(0)
  })

  it('is the same picture whatever order the nodes and links arrive in', () => {
    const a = layoutRadial(A, nodes, pairs)
    const b = layoutRadial(A, [...nodes].reverse(), [...pairs].reverse())
    expect([...b.positions].sort()).toEqual([...a.positions].sort())
    expect(b.viewBox).toEqual(a.viewBox)
    expect(layoutRadial(A, nodes, pairs)).toEqual(a)
  })

  it('has a view box that holds every node', () => {
    const l = layoutRadial(B, nodes, pairs)
    for (const p of l.positions.values()) {
      expect(p.x).toBeGreaterThan(l.viewBox.x)
      expect(p.x).toBeLessThan(l.viewBox.x + l.viewBox.w)
      expect(p.y).toBeGreaterThan(l.viewBox.y)
      expect(p.y).toBeLessThan(l.viewBox.y + l.viewBox.h)
    }
  })

  it('keeps a crowded ring wide enough for its nodes', () => {
    const spokes = Array.from({ length: 59 }, (_, i) => `198.51.100.${i + 1}`)
    const l = layoutRadial(
      A,
      [node(A), ...spokes.map((s) => node(s))],
      spokes.map((s) => ({ source: A, target: s })),
    )
    const first = l.positions.get(spokes[0])
    const second = l.positions.get(spokes[1])
    if (!first || !second) throw new Error('spokes have no positions')
    // Neighbours on the ring are not drawn on top of each other.
    expect(Math.hypot(first.x - second.x, first.y - second.y)).toBeGreaterThan(60)
  })

  it('places a node that is not joined to the focus, and one alone', () => {
    const l = layoutRadial(A, [node(A), node(B), node(C)], [{ source: A, target: B }])
    expect(l.positions.size).toBe(3)
    expect(l.positions.get(C)).not.toEqual(l.positions.get(B))
    const alone = layoutRadial(A, [node(A)], [])
    expect(alone.positions.get(A)).toEqual({ x: 0, y: 0 })
    expect(alone.viewBox.w).toBeGreaterThan(0)
    expect(alone.viewBox.h).toBeGreaterThan(0)
    expect(layoutRadial(A, [], []).positions.size).toBe(0)
  })
})

describe('layoutWhole', () => {
  const E = '192.0.2.5'
  const F = '192.0.2.6'
  const G = '192.0.2.7'
  // A-B-C is one group, D-E another, F and G have no links.
  const nodes = [node(A), node(B), node(C), node(D), node(E), node(F), node(G)]
  const edges = [edge(A, B), edge(B, C), edge(D, E)]

  it('draws every device, linked or not, and counts the groups', () => {
    const w = layoutWhole({ nodes, edges })
    expect(w.nodes.map((n) => n.id)).toEqual([A, B, C, D, E, F, G])
    expect(w.positions.size).toBe(7)
    expect(w.edges).toHaveLength(3)
    expect(w.total).toBe(7)
    expect(w.omitted).toBe(0)
    expect(w.groups).toBe(2)
    expect(w.unlinked).toBe(2)
  })

  it('puts no two devices on top of each other, and all inside the view box', () => {
    const w = layoutWhole({ nodes, edges })
    const pts = [...w.positions.values()]
    for (let i = 0; i < pts.length; i++) {
      expect(pts[i].x).toBeGreaterThan(w.viewBox.x)
      expect(pts[i].x).toBeLessThan(w.viewBox.x + w.viewBox.w)
      expect(pts[i].y).toBeGreaterThan(w.viewBox.y)
      expect(pts[i].y).toBeLessThan(w.viewBox.y + w.viewBox.h)
      for (let j = i + 1; j < pts.length; j++) {
        expect(Math.hypot(pts[i].x - pts[j].x, pts[i].y - pts[j].y)).toBeGreaterThan(60)
      }
    }
  })

  it('keeps the groups apart: no device of one is inside the span of another', () => {
    const w = layoutWhole({ nodes, edges })
    const xs = (ids: string[]) => ids.map((id) => (w.positions.get(id) as { x: number }).x)
    // Both groups fit in one row, the larger first.
    expect(Math.max(...xs([A, B, C]))).toBeLessThan(Math.min(...xs([D, E])))
    // Devices with no links are underneath every group.
    const ys = (ids: string[]) => ids.map((id) => (w.positions.get(id) as { y: number }).y)
    expect(Math.min(...ys([F, G]))).toBeGreaterThan(Math.max(...ys([A, B, C, D, E])))
  })

  it('is the same picture whatever order the nodes and links arrive in', () => {
    const a = layoutWhole({ nodes, edges })
    const b = layoutWhole({ nodes: [...nodes].reverse(), edges: [...edges].reverse() })
    expect([...b.positions].sort()).toEqual([...a.positions].sort())
    expect(b.viewBox).toEqual(a.viewBox)
    expect(b.nodes).toEqual(a.nodes)
  })

  it('leaves neighbours that are not monitored out until asked, and then they join groups', () => {
    const x = chassis('00:00:5e:00:53:01')
    // C and F are joined only through a neighbour that is not monitored.
    const g = { nodes: [...nodes, x], edges: [...edges, edge(C, x.id), edge(F, x.id)] }
    const off = layoutWhole(g)
    expect(off.total).toBe(7)
    expect(off.positions.has(x.id)).toBe(false)
    expect(off.groups).toBe(2)
    expect(off.unlinked).toBe(2)
    const on = layoutWhole(g, TOPO_NODE_CAP, true)
    expect(on.total).toBe(8)
    expect(on.positions.has(x.id)).toBe(true)
    expect(on.groups).toBe(2)
    expect(on.unlinked).toBe(1)
    expect(on.edges).toHaveLength(5)
  })

  it('draws no more than the cap, largest group first, and counts the rest', () => {
    const w = layoutWhole({ nodes, edges }, 4)
    expect(w.total).toBe(7)
    expect(w.omitted).toBe(3)
    // All of A-B-C, then what fits of D-E; no room for F or G.
    expect(w.nodes.map((n) => n.id)).toEqual([A, B, C, D])
    expect(w.positions.size).toBe(4)
    expect(w.edges).toHaveLength(2)
    // Counted over the whole graph, not what is drawn.
    expect(w.groups).toBe(2)
    expect(w.unlinked).toBe(2)
  })

  it('cuts a group larger than the cap from its centre outwards, still joined', () => {
    const spokes = Array.from({ length: 70 }, (_, i) => `198.51.100.${i + 1}`)
    const w = layoutWhole({
      nodes: [node(A), ...spokes.map((s) => node(s))],
      edges: spokes.map((s, i) => edge(A, s, i + 1, 1)),
    })
    expect(w.nodes).toHaveLength(TOPO_NODE_CAP)
    expect(w.omitted).toBe(11)
    expect(w.positions.has(A)).toBe(true)
    expect(w.edges).toHaveLength(TOPO_NODE_CAP - 1)
  })

  it('handles devices with no links at all, one device, and none', () => {
    const lone = layoutWhole({ nodes: [node(A), node(B), node(C)], edges: [] })
    expect(lone.positions.size).toBe(3)
    expect(lone.groups).toBe(0)
    expect(lone.unlinked).toBe(3)
    expect(new Set([...lone.positions.values()].map((p) => `${p.x},${p.y}`)).size).toBe(3)
    const one = layoutWhole({ nodes: [node(A)], edges: [] })
    expect(one.positions.size).toBe(1)
    expect(one.viewBox.w).toBeGreaterThan(0)
    expect(one.viewBox.h).toBeGreaterThan(0)
    const none = layoutWhole({ nodes: [], edges: [] })
    expect(none.positions.size).toBe(0)
    expect(none.total).toBe(0)
    expect(none.omitted).toBe(0)
  })
})

describe('where the map puts names', () => {
  type P = { x: number; y: number }
  // Whether the straight line from a to b passes through the label's
  // box, by walking along it: independent of how the layout decides.
  const crosses = (a: P, b: P, l: LabelPlace, grow = 0): boolean => {
    for (let i = 0; i <= 4000; i++) {
      const t = i / 4000
      const x = a.x + (b.x - a.x) * t
      const y = a.y + (b.y - a.y) * t
      if (Math.abs(x - l.x) < l.w / 2 + grow && Math.abs(y - l.y) < l.h / 2 + grow) return true
    }
    return false
  }
  const overlap = (a: LabelPlace, b: LabelPlace) =>
    Math.abs(a.x - b.x) < (a.w + b.w) / 2 && Math.abs(a.y - b.y) < (a.h + b.h) / 2
  // How far the label's box is from a point; 0 when the point is in it.
  const away = (l: LabelPlace, p: P) =>
    Math.hypot(Math.max(Math.abs(p.x - l.x) - l.w / 2, 0), Math.max(Math.abs(p.y - l.y) - l.h / 2, 0))

  type Drawn = {
    nodes: readonly { id: string }[]
    edges?: readonly { source: string; target: string }[]
    positions: Map<string, P>
    labels: Map<string, LabelPlace>
  }
  // Everything a readable picture needs: every node has a name, no name
  // lies across a link of its own node or on any circle, and no two
  // names overlap.
  const expectReadable = (m: Drawn, links: readonly { source: string; target: string }[]) => {
    const ids = m.nodes.map((n) => n.id)
    for (const id of ids) {
      const l = m.labels.get(id) as LabelPlace
      expect(l, `label of ${id}`).toBeDefined()
      expect(l.clear, `label of ${id} is clear`).toBe(true)
      for (const e of links) {
        if (e.source !== id && e.target !== id) continue
        const a = m.positions.get(e.source) as P
        const b = m.positions.get(e.target) as P
        expect(crosses(a, b, l), `label of ${id} across its link ${e.source} – ${e.target}`).toBe(false)
      }
      for (const other of ids) {
        const d = away(l, m.positions.get(other) as P)
        expect(d, `label of ${id} and the circle of ${other}`).toBeGreaterThan(MAP_NODE_R)
        if (other > id) expect(overlap(l, m.labels.get(other) as LabelPlace), `labels of ${id} and ${other}`).toBe(false)
      }
    }
  }

  it('cuts a long name and ends it in an ellipsis', () => {
    expect(mapLabel('core-01')).toBe('core-01')
    expect(mapLabel('x'.repeat(MAP_LABEL_MAX_CHARS))).toBe('x'.repeat(MAP_LABEL_MAX_CHARS))
    const cut = mapLabel('dc1-core-switch-01.example.net')
    expect(cut).toHaveLength(MAP_LABEL_MAX_CHARS)
    expect(cut.endsWith('…')).toBe(true)
    expect('dc1-core-switch-01.example.net'.startsWith(cut.slice(0, -1))).toBe(true)
  })

  it('keeps both names of a two-device group off the link between them', () => {
    const g = { nodes: [node(A, { label: 'core-switch-01' }), node(B, { label: 'core-switch-02' })], edges: [edge(A, B)] }
    const w = layoutWhole(g)
    const a = w.positions.get(A) as P
    const b = w.positions.get(B) as P
    // The pair is drawn one above the other: a name under the upper
    // device would lie on the link.
    expect(a.x).toBe(b.x)
    expect(a.y).toBeLessThan(b.y)
    const la = w.labels.get(A) as LabelPlace
    const lb = w.labels.get(B) as LabelPlace
    expect(la.side).toBe('above')
    expect(la.y + la.h / 2).toBeLessThan(a.y - MAP_NODE_R)
    expect(lb.side).toBe('below')
    expect(lb.y - lb.h / 2).toBeGreaterThan(b.y + MAP_NODE_R)
    expect(la.text).toBe('core-switch-01')
    expectReadable(w, g.edges)
    // The same pair with the map centred on either end.
    for (const focus of [A, B]) {
      const f = layoutFocused(focus, g.nodes, g.edges)
      expectReadable({ nodes: g.nodes, positions: f.positions, labels: f.labels }, g.edges)
    }
  })

  it('keeps every name of a hub and its spokes off the links, whatever the number of spokes', () => {
    for (const spokes of [2, 3, 4, 5, 6, 8]) {
      for (const long of [false, true]) {
        const ids = Array.from({ length: spokes }, (_, i) => `198.51.100.${i + 1}`)
        const g = {
          nodes: [
            node(A, { label: long ? 'a-very-long-device-name-01.example' : 'hub' }),
            ...ids.map((id) => node(id, { label: long ? `spoke-long-name-${id}` : id })),
          ],
          edges: ids.map((id, i) => edge(A, id, i + 1, 1)),
        }
        const w = layoutWhole(g)
        expect(w.labels.size).toBe(spokes + 1)
        expectReadable(w, g.edges)
        const f = layoutFocused(A, g.nodes, g.edges)
        expectReadable({ nodes: g.nodes, positions: f.positions, labels: f.labels }, g.edges)
      }
    }
  })

  it('keeps names off the links of a ring, a full mesh and two spines over four leaves', () => {
    const ids = ['a', 'b', 'c', 'd', 'e', 'f']
    const ns = ids.map((id) => node(id, { label: `mesh-node-${id}` }))
    const ring = ids.map((id, i) => edge(id, ids[(i + 1) % ids.length]))
    const mesh = ids.flatMap((s, i) => ids.slice(i + 1).map((t) => edge(s, t)))
    const spines = ['c', 'd', 'e', 'f'].flatMap((leaf) => [edge('a', leaf), edge('b', leaf)])
    for (const edges of [ring, mesh, spines]) {
      expectReadable(layoutWhole({ nodes: ns, edges }), edges)
    }
  })

  it('counts parallel links as one line and ignores links to nodes that are not drawn', () => {
    const positions = new Map<string, P>([
      [A, { x: 0, y: 0 }],
      [B, { x: 0, y: 150 }],
    ])
    const labels = placeLabels(
      [node(A), node(B), node(C)],
      positions,
      [edge(A, B, 1, 1), edge(B, A, 2, 2), edge(A, C), edge(A, A)],
      11,
    )
    expect([...labels.keys()].sort()).toEqual([A, B])
    expect((labels.get(A) as LabelPlace).side).toBe('above')
    expect((labels.get(B) as LabelPlace).side).toBe('below')
  })

  it('puts a name under a device that has no links', () => {
    const w = layoutWhole({ nodes: [node(A), node(B), node(C)], edges: [] })
    for (const id of [A, B, C]) expect((w.labels.get(id) as LabelPlace).side).toBe('below')
    expectReadable(w, [])
  })

  it('says so when a device has too many links for any place to be clear, and only then', () => {
    const ids = Array.from({ length: 59 }, (_, i) => `198.51.100.${i + 1}`)
    const w = layoutWhole({ nodes: [node(A), ...ids.map((id) => node(id))], edges: ids.map((id, i) => edge(A, id, i + 1, 1)) })
    expect(w.labels.size).toBe(60)
    expect((w.labels.get(A) as LabelPlace).clear).toBe(false)
    for (const id of ids) expect((w.labels.get(id) as LabelPlace).clear).toBe(true)
  })

  it('is the same whatever order the nodes and links arrive in', () => {
    const g = { nodes: [node(A), node(B), node(C), node(D)], edges: [edge(A, B), edge(A, C), edge(A, D)] }
    const a = layoutWhole(g)
    const b = layoutWhole({ nodes: [...g.nodes].reverse(), edges: [...g.edges].reverse() })
    expect([...b.labels].sort()).toEqual([...a.labels].sort())
    expect(b.labelSize).toBe(a.labelSize)
  })

  it('holds every name inside the view box', () => {
    const ids = Array.from({ length: 8 }, (_, i) => `198.51.100.${i + 1}`)
    const g = {
      nodes: [node(A, { label: 'a-very-long-device-name-01.example' }), ...ids.map((id) => node(id, { label: `spoke-long-name-${id}` }))],
      edges: ids.map((id, i) => edge(A, id, i + 1, 1)),
    }
    const f = layoutFocused(A, g.nodes, g.edges)
    for (const m of [layoutWhole(g), f]) {
      for (const l of m.labels.values()) {
        expect(l.x - l.w / 2).toBeGreaterThan(m.viewBox.x)
        expect(l.x + l.w / 2).toBeLessThan(m.viewBox.x + m.viewBox.w)
        expect(l.y - l.h / 2).toBeGreaterThan(m.viewBox.y)
        expect(l.y + l.h / 2).toBeLessThan(m.viewBox.y + m.viewBox.h)
      }
    }
  })

  describe('and how large they are on screen', () => {
    const id = (i: number) => `198.51.100.${String(i).padStart(3, '0')}`
    const named = (n: number) => Array.from({ length: n }, (_, i) => node(id(i + 1), { label: `access-switch-${i + 1}.example` }))
    // The height of a name in pixels when the picture is fitted in pane.
    const px = (w: { labelSize: number; viewBox: { x: number; y: number; w: number; h: number } }, pane = MAP_PANE) =>
      w.labelSize * mapScale(w.viewBox, pane)

    // A hub with three spokes, three pairs and four devices on their own.
    const fourteen = {
      nodes: named(14),
      edges: [
        edge(id(1), id(2)),
        edge(id(1), id(3)),
        edge(id(1), id(4)),
        edge(id(5), id(6)),
        edge(id(7), id(8)),
        edge(id(9), id(10)),
      ],
    }

    it('draws the names of fourteen devices 11 to 12 pixels tall in a 1400 pixel pane', () => {
      const w = layoutWhole(fourteen)
      expect(w.positions.size).toBe(14)
      expect(px(w)).toBeGreaterThan(11)
      expect(px(w)).toBeLessThan(12.01)
      expectReadable(w, fourteen.edges)
    })

    it('keeps them readable in a narrower pane by fitting the picture to it', () => {
      const pane = { w: 900, h: 540 }
      const w = layoutWhole(fourteen, TOPO_NODE_CAP, false, pane)
      expect(px(w, pane)).toBeGreaterThan(11)
      expectReadable(w, fourteen.edges)
    })

    it('draws sixty devices with no links at least 9 pixels tall, none on another', () => {
      const g = { nodes: named(60), edges: [] }
      for (const pane of [MAP_PANE, { w: 900, h: 540 }]) {
        const w = layoutWhole(g, TOPO_NODE_CAP, false, pane)
        expect(w.positions.size).toBe(60)
        expect(px(w, pane)).toBeGreaterThan(9)
        expectReadable(w, [])
      }
    })

    it('draws sixty devices in small groups at least 9 pixels tall', () => {
      const nodes = named(60)
      // Twenty pairs and twenty devices on their own.
      const pairs = Array.from({ length: 20 }, (_, i) => edge(id(2 * i + 1), id(2 * i + 2)))
      // Ten hubs with three spokes each, and twenty on their own.
      const hubs = Array.from({ length: 10 }, (_, g) => [1, 2, 3].map((k) => edge(id(4 * g + 1), id(4 * g + 1 + k)))).flat()
      for (const edges of [pairs, hubs]) {
        const w = layoutWhole({ nodes, edges })
        expect(w.positions.size).toBe(60)
        expect(px(w)).toBeGreaterThan(9)
        expectReadable(w, edges)
      }
    })

    it('never draws a name smaller in the drawing than next to a lone device', () => {
      const few = layoutWhole({ nodes: named(2), edges: [] })
      const many = layoutWhole({ nodes: named(60), edges: [] })
      expect(many.labelSize).toBeGreaterThan(few.labelSize)
      expect(layoutWhole({ nodes: [], edges: [] }).labelSize).toBeGreaterThan(0)
    })
  })
})

describe('pairLabel', () => {
  const name = (id: string) => ({ [A]: 'core-01', [B]: 'leaf-02' })[id] ?? id

  it('names both ends and both ports of a link', () => {
    const [pair] = groupPairs([edge(A, B, 3, 49)])
    expect(pairLabel(pair, name)).toBe('Link between core-01 and leaf-02: Ethernet3 to Ethernet49')
  })

  it('lists every parallel link, each the same way round, and says when a port is not known', () => {
    const [pair] = groupPairs([edge(A, B, 1, 49), edge(B, A, 50, 2), edge(A, B, 3, 51, { target_port: '' })])
    expect(pairLabel(pair, name)).toBe(
      '3 links between core-01 and leaf-02: Ethernet1 to Ethernet49; Ethernet2 to Ethernet50; Ethernet3 to port not known',
    )
  })
})

describe('layoutTrace', () => {
  const at = (l: ReturnType<typeof layoutTrace>, id: string) => {
    const p = l.positions.get(id)
    if (!p) throw new Error(`${id} has no position`)
    return p
  }

  it('lays a chain out left to right on one line', () => {
    const l = layoutTrace({ hops: [hop(A, 0, 0), hop(B, 0, 1), hop(C, 0, 2)] })
    expect(at(l, A).x).toBeLessThan(at(l, B).x)
    expect(at(l, B).x).toBeLessThan(at(l, C).x)
    expect(at(l, A).y).toBe(at(l, B).y)
    expect(at(l, B).y).toBe(at(l, C).y)
    expect(l.unplacedY).toBeNull()
    expect(l.width).toBeGreaterThan(at(l, C).x)
    expect(l.height).toBeGreaterThan(at(l, C).y)
  })

  it('stacks the branches of an ECMP split in one column', () => {
    const l = layoutTrace({ hops: [hop(A, 0, 0), hop(B, 0, 1), hop(C, 0, 1), hop(D, 0, 2)] })
    expect(at(l, B).x).toBe(at(l, C).x)
    expect(at(l, B).y).not.toBe(at(l, C).y)
    // The single hops sit midway between the two branches.
    expect(at(l, A).y).toBeCloseTo((at(l, B).y + at(l, C).y) / 2, 5)
    expect(at(l, D).y).toBe(at(l, A).y)
  })

  it('gives each piece of a broken path a band of its own, and unplaced devices the last rows', () => {
    const l = layoutTrace({
      hops: [hop(A, 0, 0), hop(B, 0, 1), hop(C, 1, 0), hop(D, -1, -1), hop('192.0.2.5', -1, -1)],
    })
    expect(at(l, C).y).toBeGreaterThan(at(l, A).y)
    expect(at(l, C).x).toBe(at(l, A).x)
    expect(l.unplacedY).not.toBeNull()
    expect(at(l, D).y).toBeGreaterThan(at(l, C).y)
    // In the order given: most bytes first.
    expect(at(l, D).x).toBeLessThan(at(l, '192.0.2.5').x)
    expect(at(l, D).y).toBe(at(l, '192.0.2.5').y)
    expect(l.height).toBeGreaterThan(at(l, D).y)
  })

  it('is empty for no hops', () => {
    expect(layoutTrace({ hops: [] })).toEqual({ positions: new Map(), width: 0, height: 0, unplacedY: null })
  })
})

describe('traceHighlight', () => {
  it('marks every hop and every link the steps use', () => {
    const h = traceHighlight({
      hops: [hop(A, 0, 0), hop(B, 0, 1, { kind: 'no_flows_seen' }), hop(D, -1, -1)],
      links: [link(A, B, { edge_ids: ['e1', 'e2'] }), link(B, C, { edge_ids: ['e3'] })],
    })
    expect([...h.nodeIds].sort()).toEqual([A, B, D])
    expect([...h.edgeIds].sort()).toEqual(['e1', 'e2', 'e3'])
  })

  it('marks nothing without a trace', () => {
    expect(traceHighlight(undefined).nodeIds.size).toBe(0)
    expect(traceHighlight(null).edgeIds.size).toBe(0)
  })
})

describe('the hop table', () => {
  it('numbers hops along an unbroken path and letters the pieces of a broken one', () => {
    expect(hopPosition({ segment: 0, rank: 0 }, 1)).toBe('1')
    expect(hopPosition({ segment: 0, rank: 2 }, 1)).toBe('3')
    expect(hopPosition({ segment: 0, rank: 0 }, 2)).toBe('A1')
    expect(hopPosition({ segment: 1, rank: 1 }, 2)).toBe('B2')
    expect(hopPosition({ segment: -1, rank: -1 }, 2)).toBe('—')
  })

  it('counts the pieces, leaving unplaced devices out', () => {
    expect(segmentCount({ hops: [hop(A, 0, 0), hop(B, 1, 0), hop(C, -1, -1)] })).toBe(2)
    expect(segmentCount({ hops: [hop(C, -1, -1)] })).toBe(0)
  })

  it('has one line per interface pair, and one for a hop with none', () => {
    const iface = (i: number, o: number, bytes: number) => ({
      in_ifindex: i,
      out_ifindex: o,
      in_name: `Ethernet${i}`,
      out_name: `Ethernet${o}`,
      bytes,
      packets: 1,
      flows: 1,
      first_seen: '',
      last_seen: '',
      sampling_rate_min: 4096,
      sampling_rate_max: 4096,
    })
    const rows = traceRows({
      hops: [
        hop(A, 0, 0, { bytes: 900, interfaces: [iface(1, 2, 600), iface(1, 3, 300)] }),
        hop(B, 0, 1, { kind: 'no_flows_seen', bytes: 0, interfaces: [] }),
      ],
    })
    expect(rows.map((r) => [r.hop.id, r.first, r.position, r.iface?.bytes ?? null])).toEqual([
      [A, true, '1', 600],
      [A, false, '1', 300],
      [B, true, '2', null],
    ])
    expect(new Set(rows.map((r) => r.key)).size).toBe(3)
  })

  it('says what sampling was applied', () => {
    expect(samplingText(0, 0)).toBe('—')
    expect(samplingText(4096, 4096)).toBe('1 in 4,096')
    expect(samplingText(1024, 4096)).toBe('1 in 1,024 to 1 in 4,096')
    expect(samplingText(0, 4096)).toBe('none to 1 in 4,096')
  })

  it('names an interface by name, then ifindex, then not at all', () => {
    expect(ifaceText('Ethernet49/1', 49001)).toBe('Ethernet49/1')
    expect(ifaceText('', 49001)).toBe('ifindex 49001')
    expect(ifaceText('', 0)).toBe('—')
  })
})

describe('searchNodes', () => {
  const nodes = [
    node(A, { label: 'core-01', sys_location: 'Lab A' }),
    node(B, { label: 'edge-01', sys_location: 'Lab B' }),
    node(C, { label: 'edge-02', sys_location: 'Lab A' }),
    node('198.51.100.1', { label: 'lab-edge' }),
  ]

  it('matches name, address and location, ignoring case', () => {
    expect(searchNodes(nodes, 'CORE').map((n) => n.id)).toEqual([A])
    expect(searchNodes(nodes, '198.51').map((n) => n.id)).toEqual(['198.51.100.1'])
    expect(searchNodes(nodes, 'lab b').map((n) => n.id)).toEqual([B])
  })

  it('lists names that start with the text first', () => {
    expect(searchNodes(nodes, 'edge').map((n) => n.id)).toEqual([B, C, '198.51.100.1'])
  })

  it('returns nothing for empty text and at most the cap', () => {
    expect(searchNodes(nodes, '  ')).toEqual([])
    const many = Array.from({ length: 50 }, (_, i) => node(`198.51.100.${i}`, { label: `sw-${i}` }))
    expect(searchNodes(many, 'sw')).toHaveLength(20)
    expect(searchNodes(many, 'sw', 5)).toHaveLength(5)
  })

  it('lists each part by name, numbers by value, whatever order the nodes came in', () => {
    const mixed = [
      node('198.51.100.10', { label: 'sw-10' }),
      node('198.51.100.2', { label: 'sw-2' }),
      node('198.51.100.3', { label: 'Sw-1' }),
      node('198.51.100.4', { label: 'lab-sw-b' }),
      node('198.51.100.5', { label: 'lab-sw-a' }),
    ]
    expect(searchNodes(mixed, 'sw').map((n) => n.label)).toEqual(['Sw-1', 'sw-2', 'sw-10', 'lab-sw-a', 'lab-sw-b'])
  })
})

describe('isStale', () => {
  const built = '2026-12-17T12:00:00Z'

  it('holds for a link last seen more than 30 minutes before the graph was built', () => {
    expect(isStale({ last_seen: '2026-12-17T11:29:59Z' }, built)).toBe(true)
    expect(isStale({ last_seen: '2026-12-17T11:30:00Z' }, built)).toBe(false)
    expect(isStale({ last_seen: '2026-12-17T11:58:00Z' }, built)).toBe(false)
    expect(isStale({ last_seen: '2026-12-16T12:00:00Z' }, built)).toBe(true)
  })

  it('does not call a link stale when a time cannot be read', () => {
    expect(isStale({ last_seen: '' }, built)).toBe(false)
    expect(isStale({ last_seen: '2026-12-16T12:00:00Z' }, '')).toBe(false)
  })
})
