import { useQuery } from '@tanstack/react-query'
import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { api, fmt } from '../api'
import type {
  TopologyEdge,
  TopologyNode,
  TopologyResponse,
  TopologyTraceResponse,
  TraceDirection,
  TraceHop,
  TraceLink,
} from '../api'
import { toApi, type TimeRange } from '../timeRange'
import { DataTable, Th } from './sortable'
import {
  HOP_KIND_LABEL,
  MAP_NODE_R,
  MAP_PANE,
  TOPO_NODE_CAP,
  TRACE_NODE_H,
  TRACE_NODE_W,
  groupPairs,
  ifaceText,
  isStale,
  layoutFocused,
  layoutTrace,
  layoutWhole,
  neighbourhood,
  pairLabel,
  parseTraceForm,
  protoLabel,
  sameTrace,
  samplingText,
  searchNodes,
  segmentCount,
  traceApiQuery,
  traceFormOf,
  traceHighlight,
  traceRows,
  type LabelPlace,
  type LinkPair,
  type WholeMap,
  type Point,
  type TopoHops,
  type TopoState,
  type ViewBox,
  type TraceForm,
  type TraceQuery,
} from '../lib/topology'

// Drawn state uses the brighter "mark" colours the light theme defines
// for fills and strokes, and the ordinary ones in the dark theme.
const OK = 'var(--color-ok-mark, var(--color-ok))'
const WARN = 'var(--color-warn-mark, var(--color-warn))'
const ACCENT = 'var(--color-accent)'
const LINE = 'var(--color-faint)'

const NODE_R = MAP_NODE_R
const MAP_HEIGHT = 540
// The map's width is measured to the nearest this many pixels, so that
// dragging the window's edge does not lay the picture out again at
// every pixel.
const PANE_STEP = 40
const ZOOM_MIN = 0.5
const ZOOM_MAX = 4
const ZOOM_STEP = 1.4

// useTopology is the whole link graph. It is small next to anything
// that reads flows, and links change when someone moves a cable, so a
// minute between reads is plenty.
function useTopology() {
  return useQuery({
    queryKey: ['topology'],
    queryFn: () => api.topology(),
    refetchInterval: 60_000,
  })
}

// useTrace asks which devices reported the flow. It reads raw flow
// records, so it runs once for a flow and a time range and again only
// when the operator asks ("Run again"): never on a timer, on window
// focus, or because the Map and Trace sub-views both show it.
function useTrace(trace: TraceQuery | null, range: TimeRange, rangeKey: unknown) {
  const apiRange = toApi(range)
  return useQuery({
    queryKey: [
      'topology-trace',
      trace?.src ?? '',
      trace?.dst ?? '',
      trace?.proto ?? 0,
      trace?.sport ?? 0,
      trace?.dport ?? 0,
      rangeKey,
    ],
    queryFn: () => api.topologyTrace(traceApiQuery(trace as TraceQuery), apiRange),
    enabled: trace !== null,
    refetchInterval: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    staleTime: Infinity,
    retry: false,
  })
}

function shownDirection(data: TopologyTraceResponse | undefined, reverse: boolean): TraceDirection | null {
  if (!data) return null
  const want = reverse ? 'reverse' : 'forward'
  return data.directions.find((d) => d.direction === want) ?? null
}

function errorText(e: unknown): string {
  return e instanceof Error ? e.message : String(e)
}

function traceTitle(t: TraceQuery): string {
  const port = (p?: number) => (p === undefined ? '' : `:${p}`)
  const proto = t.proto === undefined ? '' : ` ${protoLabel(t.proto)}`
  return `${t.src}${port(t.sport)} → ${t.dst}${port(t.dport)}${proto}`
}

// TopologyRailEntry is the "Topology" line at the top of the Devices
// rail, under "All devices". The header has no room for another tab, and
// the map is about devices, so this is where it is reached from.
export function TopologyRailEntry({ active, onOpen }: { active: boolean; onOpen: () => void }) {
  return (
    <button
      type="button"
      onClick={onOpen}
      data-testid="devices-topology-link"
      aria-pressed={active}
      title="The links between devices (LLDP/CDP), and the path of a flow across them"
      className={`w-full text-left px-3 py-2 border-b border-line flex items-center gap-2 font-mono text-[12px] hover:bg-hover ${
        active ? 'bg-accent-wash' : ''
      }`}
    >
      <span>Topology</span>
    </button>
  )
}

// TopologyPanel is Devices → Topology: a map of the links devices
// report about each other (LLDP/CDP), and a trace of one flow across
// the devices that reported it. state is what the address says;
// onChange shows the new state at once and then writes the address.
export function TopologyPanel({
  state,
  onChange,
  range,
  rangeKey,
  onOpenDevice,
}: {
  state: TopoState
  onChange: (next: TopoState) => void
  range: TimeRange
  rangeKey: unknown
  onOpenDevice: (exporter: string) => void
}) {
  const view = state.view ?? 'map'
  const topology = useTopology()
  const trace = useTrace(state.trace, range, rangeKey)
  return (
    // min-w-0 and no sideways overflow: a wide diagram scrolls inside
    // its own box and never widens the page. Downwards the pane scrolls
    // itself, as the other panes of the Devices tab do: the page is as
    // tall as the window, so nothing else would.
    <article className="min-w-0 overflow-x-hidden overflow-y-auto" data-testid="topology-view">
      <header className="px-6 pt-5 pb-3 border-b border-line">
        <div className="text-[11px] uppercase tracking-[0.1em] text-dim font-semibold">Topology</div>
        <p className="mt-1 text-[12px] text-dim max-w-[90ch] leading-[1.5]">
          Links are what devices report about their neighbours over LLDP and CDP, read by SNMP. The map shows every
          device, or one device and what is around it; the trace follows one flow across the devices that reported it.
        </p>
      </header>
      <div className="flex border-b border-line bg-ink">
        <SubTab id="map" active={view} onChange={(v) => onChange({ ...state, view: v })}>
          Map
        </SubTab>
        <SubTab id="trace" active={view} onChange={(v) => onChange({ ...state, view: v })}>
          Trace across devices
        </SubTab>
      </div>
      {view === 'map' ? (
        <MapView state={state} onChange={onChange} topology={topology} trace={trace} onOpenDevice={onOpenDevice} />
      ) : (
        <TraceView state={state} onChange={onChange} trace={trace} topology={topology.data} />
      )}
    </article>
  )
}

function SubTab({
  id,
  active,
  onChange,
  children,
}: {
  id: 'map' | 'trace'
  active: 'map' | 'trace'
  onChange: (v: 'map' | 'trace') => void
  children: ReactNode
}) {
  const on = id === active
  return (
    <button
      type="button"
      onClick={() => onChange(id)}
      data-testid={`topology-subtab-${id}`}
      aria-pressed={on}
      className={`px-4 py-2 font-mono text-[12px] border-b-2 -mb-px ${
        on ? 'border-accent text-text' : 'border-transparent text-dim hover:text-text'
      }`}
    >
      {children}
    </button>
  )
}

/* --------------------------------- Map --------------------------------- */

type Selection = { kind: 'node'; id: string } | { kind: 'pair'; id: string }

function MapView({
  state,
  onChange,
  topology,
  trace,
  onOpenDevice,
}: {
  state: TopoState
  onChange: (next: TopoState) => void
  topology: ReturnType<typeof useTopology>
  trace: ReturnType<typeof useTrace>
  onOpenDevice: (exporter: string) => void
}) {
  const data = topology.data
  if (!data) {
    if (topology.isError) {
      return (
        <div data-testid="topology-error" className="px-6 py-6 font-mono text-[12px] text-crit">
          The link graph could not be loaded: {errorText(topology.error)}
        </div>
      )
    }
    return (
      <div data-testid="topology-loading" className="px-6 py-6 font-mono text-[12px] text-dim">
        loading the link graph…
      </div>
    )
  }
  if (data.nodes.length === 0) {
    return (
      <div data-testid="topology-empty" className="px-6 py-6 font-mono text-[12px] text-dim max-w-[80ch]">
        There is nothing to draw yet. The map needs at least one device; links appear once SNMP has walked a device
        that has LLDP or CDP turned on (neighbours are read every 5 minutes).
      </div>
    )
  }
  return (
    <MapBody
      state={state}
      onChange={onChange}
      data={data}
      // A failed refresh keeps the last good graph on screen and says
      // that it is no longer current.
      refreshError={topology.isError ? errorText(topology.error) : ''}
      trace={trace}
      onOpenDevice={onOpenDevice}
    />
  )
}

function MapBody({
  state,
  onChange,
  data,
  refreshError,
  trace,
  onOpenDevice,
}: {
  state: TopoState
  onChange: (next: TopoState) => void
  data: TopologyResponse
  refreshError: string
  trace: ReturnType<typeof useTrace>
  onOpenDevice: (exporter: string) => void
}) {
  // With no device named the map is the whole network; with one, that
  // device and what is within reach of it.
  const focus = state.focus
  // The box the map is drawn in. The layout is fitted to it, so that
  // names are a readable size on this screen and not only on a wide
  // one. Until it has been measured it is taken to be a wide one.
  const paneRef = useRef<HTMLDivElement>(null)
  const [paneW, setPaneW] = useState(MAP_PANE.w)
  const pane = useMemo(() => ({ w: paneW, h: MAP_HEIGHT }), [paneW])
  const whole = useMemo(
    () => (focus === null ? layoutWhole(data, TOPO_NODE_CAP, state.unmonitored, pane) : null),
    [data, focus, state.unmonitored, pane],
  )
  const hood = useMemo(
    () =>
      focus === null
        ? { nodes: [], edges: [], omitted: 0 }
        : neighbourhood(data, focus, state.hops, TOPO_NODE_CAP, state.unmonitored),
    [data, focus, state.hops, state.unmonitored],
  )
  const shown = whole ?? hood
  const pairs = useMemo(() => groupPairs(shown.edges), [shown.edges])
  const layout = useMemo(
    () => whole ?? layoutFocused(focus ?? '', hood.nodes, pairs, pane),
    [whole, focus, hood.nodes, pairs, pane],
  )
  const direction = state.trace ? shownDirection(trace.data, state.reverse) : null
  const highlight = useMemo(() => traceHighlight(direction), [direction])

  // What the panel beside the map describes. A click on a node centres
  // the map on it, so the centre is what is described until a link is
  // picked.
  const [selection, setSelection] = useState<Selection | null>(null)
  useEffect(() => setSelection(null), [focus])
  const selected: Selection | null = selection ?? (focus ? { kind: 'node', id: focus } : null)

  const focusOn = (id: string) => {
    setSelection(null)
    onChange({ ...state, view: 'map', focus: id })
  }
  // The device a key press centred the map on. The picture is drawn
  // again around it, and the keyboard's place must not be lost with the
  // old one: the new picture takes it from here.
  const refocus = useRef<string | null>(null)

  const focusMissing = state.focus !== null && hood.nodes.length === 0
  // Measured before the first paint, so the picture is not seen laid
  // out for a pane it is not in. The box is absent while the centre is
  // not in the graph, hence the dependency.
  useLayoutEffect(() => {
    const el = paneRef.current
    if (!el) return
    const read = () => {
      const w = el.getBoundingClientRect().width
      if (w > 0) setPaneW(Math.max(PANE_STEP, Math.round(w / PANE_STEP) * PANE_STEP))
    }
    read()
    if (typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver(read)
    observer.observe(el)
    return () => observer.disconnect()
  }, [focusMissing])
  const shownHops = direction ? direction.hops.filter((h) => layout.positions.has(h.id)).length : 0

  return (
    <div className="px-6 py-4 space-y-3">
      <MapControls state={state} onChange={onChange} nodes={data.nodes} onFocus={focusOn} />
      {refreshError && (
        <div data-testid="topology-refresh-error" className="font-mono text-[11.5px] text-warn">
          The link graph could not be refreshed ({refreshError}); this is the last one that loaded.
        </div>
      )}
      {state.trace && (
        <div data-testid="topology-trace-note" className="font-mono text-[11.5px] text-dim">
          Marking the path of <span className="text-text">{traceTitle(state.trace)}</span>
          {state.reverse ? ' (reverse direction)' : ''}:{' '}
          {trace.isError
            ? `the trace failed (${errorText(trace.error)}).`
            : !direction
              ? 'tracing…'
              : direction.hops.length === 0
                ? 'no device reported it in the time range.'
                : `${shownHops} of its ${direction.hops.length} devices are in this view.`}{' '}
          <button
            type="button"
            data-testid="topology-open-trace"
            onClick={() => onChange({ ...state, view: 'trace' })}
            className="text-accent hover:underline"
          >
            open the trace →
          </button>
        </div>
      )}
      {focusMissing ? (
        <div data-testid="topology-empty" className="font-mono text-[12px] text-dim py-6">
          {state.focus} is not in the link graph: it is not a device (or is waiting under Discovered, ignored or
          forgotten) and no device reports it as a neighbour. Search for a device above, or{' '}
          <button
            type="button"
            data-testid="topology-focus-reset"
            onClick={() => onChange({ ...state, focus: null })}
            className="text-accent hover:underline"
          >
            show the whole network
          </button>
          .
        </div>
      ) : (
        <div
          className="grid gap-4"
          style={{ gridTemplateColumns: 'minmax(0, 1fr) 300px' }}
          // Escape lets go of the link that was picked, from the map or
          // from the panel that describes it.
          onKeyDown={(e) => {
            if (e.key === 'Escape' && selection !== null) {
              e.stopPropagation()
              setSelection(null)
            }
          }}
        >
          <div className="min-w-0" ref={paneRef}>
            <MapCanvas
              // A new centre is a new picture: pan and zoom start over.
              key={focus ?? ''}
              focus={focus ?? ''}
              nodes={shown.nodes}
              pairs={pairs}
              layout={layout}
              generatedAt={data.generated_at}
              highlight={highlight}
              selected={selected}
              onNode={focusOn}
              onPair={(id) => setSelection({ kind: 'pair', id })}
              refocus={refocus}
            />
            <div className="mt-2 font-mono text-[11px] text-faint flex flex-wrap gap-x-4 gap-y-1">
              <span data-testid="topology-count">
                {shown.nodes.length} {shown.nodes.length === 1 ? 'device' : 'devices'} · {shown.edges.length}{' '}
                {shown.edges.length === 1 ? 'link' : 'links'}{' '}
                {whole ? '· whole network' : `within ${state.hops} ${state.hops === 1 ? 'hop' : 'hops'}`}
              </span>
              {whole && whole.omitted > 0 && (
                <span data-testid="topology-omitted" className="text-warn">
                  {whole.omitted} more {whole.omitted === 1 ? 'device is' : 'devices are'} not drawn (the map draws
                  at most {TOPO_NODE_CAP} of the {whole.total}); find a device in the box above to see it and what is
                  around it
                </span>
              )}
              {!whole && hood.omitted > 0 && (
                <span data-testid="topology-omitted" className="text-warn">
                  {hood.omitted} more within reach not shown (the map draws at most {TOPO_NODE_CAP}); use fewer hops
                  or centre on a device nearer to what you are looking for
                </span>
              )}
              {shown.edges.length === 0 && data.edges.length === 0 && (
                <span data-testid="topology-no-links">no device has reported an LLDP or CDP neighbour yet</span>
              )}
            </div>
            <MapLegend />
          </div>
          <SelectionPanel
            selected={selected}
            data={data}
            pairs={pairs}
            focus={focus}
            whole={whole}
            unmonitored={state.unmonitored}
            onOpenDevice={onOpenDevice}
            onFocus={focusOn}
          />
        </div>
      )}
    </div>
  )
}

function MapControls({
  state,
  onChange,
  nodes,
  onFocus,
}: {
  state: TopoState
  onChange: (next: TopoState) => void
  nodes: readonly TopologyNode[]
  onFocus: (id: string) => void
}) {
  const [text, setText] = useState('')
  const results = useMemo(() => searchNodes(nodes, text), [nodes, text])
  return (
    <div className="flex flex-wrap items-start gap-x-4 gap-y-2 font-mono text-[12px]">
      <div className="relative w-[280px]">
        <input
          type="search"
          value={text}
          onChange={(e) => setText(e.target.value)}
          placeholder="find a device: name, address, location"
          aria-label="Find a device to centre the map on"
          data-testid="topology-search"
          className="w-full bg-surface border border-line px-2 py-1 text-text placeholder:text-faint outline-none focus:border-accent"
        />
        {text.trim() !== '' && (
          <ul className="absolute z-10 left-0 right-0 mt-px bg-raise border border-line max-h-[280px] overflow-auto">
            {results.length === 0 ? (
              <li data-testid="topology-search-none" className="px-2 py-1.5 text-faint">
                no device matches
              </li>
            ) : (
              results.map((n) => (
                <li key={n.id}>
                  <button
                    type="button"
                    data-testid="topology-search-result"
                    data-node-id={n.id}
                    onClick={() => {
                      setText('')
                      onFocus(n.id)
                    }}
                    className="w-full text-left px-2 py-1.5 hover:bg-hover flex items-baseline gap-2"
                  >
                    <span className="truncate text-text">{n.label || n.id}</span>
                    <span className="ml-auto shrink-0 text-faint text-[10.5px]">
                      {n.discovered ? 'not monitored' : n.address}
                    </span>
                  </button>
                </li>
              ))
            )}
          </ul>
        )}
      </div>
      {/* Hops is how far from the centre the map reaches: there is no
          centre in the whole-network view. */}
      {state.focus !== null && (
        <label className="flex items-center gap-2 text-dim">
          hops
          <select
            value={state.hops}
            onChange={(e) => onChange({ ...state, hops: Number(e.target.value) as TopoHops })}
            data-testid="topology-hops"
            className="bg-surface border border-line px-1 py-1 text-text"
          >
            <option value={1}>1</option>
            <option value={2}>2</option>
            <option value={3}>3</option>
          </select>
        </label>
      )}
      <button
        type="button"
        aria-pressed={state.unmonitored}
        onClick={() => onChange({ ...state, unmonitored: !state.unmonitored })}
        data-testid="topology-unmonitored-toggle"
        title="Neighbours that LLDP/CDP reports and that are not monitored devices: servers, phones, switches not added"
        className={`px-2 py-1 border ${
          state.unmonitored ? 'border-accent text-text bg-accent-wash' : 'border-line text-dim hover:text-text'
        }`}
      >
        {state.unmonitored ? 'showing' : 'show'} unmonitored neighbours
      </button>
      {state.focus !== null && (
        <button
          type="button"
          onClick={() => onChange({ ...state, focus: null })}
          data-testid="topology-focus-default"
          className="px-2 py-1 border border-line text-dim hover:text-text"
        >
          whole network
        </button>
      )}
    </div>
  )
}

function MapLegend() {
  const item = 'inline-flex items-center gap-1.5'
  return (
    <div className="mt-2 font-mono text-[10.5px] text-faint flex flex-wrap gap-x-4 gap-y-1" data-testid="topology-legend">
      <span className={item}>
        <svg width="14" height="14" aria-hidden="true">
          <circle cx="7" cy="7" r="5" fill="var(--color-surface)" stroke={OK} strokeWidth="2" />
        </svg>
        heard from in the last 5 min
      </span>
      <span className={item}>
        <svg width="14" height="14" aria-hidden="true">
          <circle cx="7" cy="7" r="5" fill="var(--color-surface)" stroke={LINE} strokeWidth="2" opacity="0.55" />
        </svg>
        not heard from
      </span>
      <span className={item}>
        <svg width="14" height="14" aria-hidden="true">
          <circle cx="7" cy="7" r="5" fill="none" stroke={LINE} strokeWidth="1.5" strokeDasharray="3 2" />
        </svg>
        not monitored
      </span>
      <span className={item}>
        <svg width="22" height="14" aria-hidden="true">
          <line x1="1" y1="7" x2="21" y2="7" stroke={LINE} strokeWidth="1.5" strokeDasharray="4 3" />
        </svg>
        link not seen for 30 min
      </span>
      <span className={item}>
        <svg width="22" height="14" aria-hidden="true">
          <line x1="1" y1="7" x2="21" y2="7" stroke={ACCENT} strokeWidth="3" />
        </svg>
        on the traced path
      </span>
      <span>click a device to centre on it · drag to move · Tab, then Enter, picks a link or a device</span>
    </div>
  )
}

function shortLabel(s: string, max: number): string {
  return s.length > max ? `${s.slice(0, max - 1)}…` : s
}

function MapCanvas({
  focus,
  nodes,
  pairs,
  layout,
  generatedAt,
  highlight,
  selected,
  onNode,
  onPair,
  refocus,
}: {
  focus: string
  nodes: readonly TopologyNode[]
  pairs: readonly LinkPair[]
  layout: { positions: Map<string, Point>; viewBox: ViewBox; labels: Map<string, LabelPlace>; labelSize: number }
  generatedAt: string
  highlight: { nodeIds: Set<string>; edgeIds: Set<string> }
  selected: Selection | null
  onNode: (id: string) => void
  onPair: (id: string) => void
  // Names the device the keyboard should be on when this picture is
  // first drawn; see MapBody.
  refocus: { current: string | null }
}) {
  const svgRef = useRef<SVGSVGElement>(null)
  useEffect(() => {
    const id = refocus.current
    if (id === null) return
    refocus.current = null
    const marks = svgRef.current?.querySelectorAll<SVGGElement>('[data-testid="topology-node"]') ?? []
    for (const el of marks) {
      if (el.getAttribute('data-node-id') === id) {
        el.focus()
        break
      }
    }
  }, [refocus])
  // Pan (in drawing units) and zoom of this picture. Local on purpose:
  // where the operator dragged the map to is not something a link to
  // the page should carry.
  const [pan, setPan] = useState<Point>({ x: 0, y: 0 })
  const [zoom, setZoom] = useState(1)
  // Set while a drag has moved, so that letting go over a node is not
  // taken for a click on it.
  const dragged = useRef(false)

  const vb = layout.viewBox
  const w = vb.w / zoom
  const h = vb.h / zoom
  const x = vb.x + (vb.w - w) / 2 - pan.x
  const y = vb.y + (vb.h - h) / 2 - pan.y

  const onMouseDown = (e: React.MouseEvent) => {
    if (e.button !== 0) return
    const svg = svgRef.current
    if (!svg) return
    const box = svg.getBoundingClientRect()
    if (box.width === 0 || box.height === 0) return
    // The drawing is fitted inside the box, so one pixel is the larger
    // of the two ratios in drawing units.
    const unit = Math.max(w / box.width, h / box.height)
    const startX = e.clientX
    const startY = e.clientY
    const start = pan
    dragged.current = false
    const onMove = (ev: MouseEvent) => {
      const dx = ev.clientX - startX
      const dy = ev.clientY - startY
      if (!dragged.current && Math.abs(dx) + Math.abs(dy) < 4) return
      dragged.current = true
      setPan({ x: start.x + dx * unit, y: start.y + dy * unit })
    }
    const onUp = () => {
      document.removeEventListener('mousemove', onMove)
      document.removeEventListener('mouseup', onUp)
      document.body.style.userSelect = ''
    }
    document.addEventListener('mousemove', onMove)
    document.addEventListener('mouseup', onUp)
    document.body.style.userSelect = 'none'
  }
  // A click that ends a drag is not a click on what is under it.
  const clicked = (act: () => void) => () => {
    if (dragged.current) {
      dragged.current = false
      return
    }
    act()
  }
  // Enter and Space do what a click does. Space would otherwise scroll
  // the pane.
  const keyed = (act: () => void) => (e: React.KeyboardEvent) => {
    if (e.key !== 'Enter' && e.key !== ' ') return
    e.preventDefault()
    act()
  }

  const byId = new Map(nodes.map((n) => [n.id, n]))
  const nameOf = (id: string) => byId.get(id)?.label || id
  const zoomButton = 'w-7 h-7 border border-line bg-surface text-dim hover:text-text font-mono text-[13px] leading-none'

  return (
    <div className="relative border border-line bg-surface/40 overflow-hidden text-text" style={{ height: MAP_HEIGHT }}>
      <svg
        ref={svgRef}
        data-testid="topology-svg"
        // A group, not an image: the links and devices in it can be
        // reached and picked from the keyboard.
        role="group"
        aria-label={focus === '' ? 'Link map of the whole network' : `Link map centred on ${nameOf(focus)}`}
        viewBox={`${x} ${y} ${w} ${h}`}
        preserveAspectRatio="xMidYMid meet"
        width="100%"
        height="100%"
        onMouseDown={onMouseDown}
        className="cursor-grab active:cursor-grabbing select-none"
      >
        {pairs.map((p) => {
          const a = layout.positions.get(p.source)
          const b = layout.positions.get(p.target)
          if (!a || !b) return null
          const onTrace = p.edges.some((e) => highlight.edgeIds.has(e.id))
          const stale = p.edges.every((e) => isStale(e, generatedAt))
          const picked = selected?.kind === 'pair' && selected.id === p.id
          return (
            <g
              key={p.id}
              data-testid="topology-link"
              data-pair-id={p.id}
              data-on-trace={onTrace ? '1' : '0'}
              data-stale={stale ? '1' : '0'}
              role="button"
              tabIndex={0}
              aria-pressed={picked}
              aria-label={`${pairLabel(p, nameOf)}${stale ? ', not seen for 30 min' : ''}${
                onTrace ? ', on the traced path' : ''
              }`}
              onClick={clicked(() => onPair(p.id))}
              onKeyDown={keyed(() => onPair(p.id))}
              className="topo-key cursor-pointer"
            >
              <title>
                {`${byId.get(p.source)?.label || p.source} – ${byId.get(p.target)?.label || p.target}: ${p.edges.length} ${
                  p.edges.length === 1 ? 'link' : 'links'
                }${stale ? ', not seen for 30 min' : ''}${onTrace ? ', on the traced path' : ''}`}
              </title>
              {/* A wide line nobody sees: a 1.5px line is too thin to click. */}
              <line x1={a.x} y1={a.y} x2={b.x} y2={b.y} stroke="transparent" strokeWidth={14} />
              {/* Shown while the keyboard is on this link (index.css). */}
              <line
                className="topo-ring"
                data-testid="topology-link-ring"
                x1={a.x}
                y1={a.y}
                x2={b.x}
                y2={b.y}
                stroke={ACCENT}
                strokeWidth={9}
                strokeOpacity={0.55}
                strokeLinecap="round"
              />
              <line
                x1={a.x}
                y1={a.y}
                x2={b.x}
                y2={b.y}
                stroke={onTrace || picked ? ACCENT : LINE}
                strokeWidth={onTrace ? 3.5 : picked ? 2.5 : 1.5}
                strokeDasharray={stale ? '6 5' : undefined}
                opacity={onTrace || picked ? 1 : 0.8}
              />
              {p.edges.length > 1 && (
                <text
                  x={(a.x + b.x) / 2}
                  y={(a.y + b.y) / 2 - 5}
                  textAnchor="middle"
                  fontSize={10}
                  fill="currentColor"
                  className="font-mono"
                >
                  ×{p.edges.length}
                </text>
              )}
            </g>
          )
        })}
        {nodes.map((n) => {
          const p = layout.positions.get(n.id)
          if (!p) return null
          const onTrace = highlight.nodeIds.has(n.id)
          const isFocus = n.id === focus
          const stroke = onTrace ? ACCENT : n.discovered ? LINE : n.reachable ? OK : LINE
          const state = n.discovered ? 'not monitored' : n.reachable ? 'heard from in the last 5 min' : 'not heard from'
          const full = n.label || n.id
          const centre = () => {
            // The picture is drawn again only when the centre changes.
            if (!isFocus) refocus.current = n.id
            onNode(n.id)
          }
          return (
            <g
              key={n.id}
              data-testid="topology-node"
              data-node-id={n.id}
              data-on-trace={onTrace ? '1' : '0'}
              data-focus={isFocus ? '1' : '0'}
              data-state={n.discovered ? 'unmonitored' : n.reachable ? 'reachable' : 'unreachable'}
              role="button"
              tabIndex={0}
              aria-label={`${full}${n.address && n.address !== n.label ? ` (${n.address})` : ''}: ${state}${
                onTrace ? ', on the traced path' : ''
              }${isFocus ? '; the map is centred on it' : '; centre the map on it'}`}
              onClick={clicked(() => onNode(n.id))}
              onKeyDown={keyed(centre)}
              className="topo-key cursor-pointer"
              // Not heard from is dimmed; the legend and the panel say
              // it in words too.
              opacity={!n.discovered && !n.reachable && !onTrace ? 0.55 : 1}
            >
              <title>{`${full}${n.address && n.address !== n.label ? ` (${n.address})` : ''}: ${state}${
                onTrace ? ', on the traced path' : ''
              }`}</title>
              {isFocus && <circle cx={p.x} cy={p.y} r={NODE_R + 6} fill="none" stroke={ACCENT} strokeWidth={1} />}
              {/* Shown while the keyboard is on this device (index.css). */}
              <circle
                className="topo-ring"
                data-testid="topology-node-ring"
                cx={p.x}
                cy={p.y}
                r={NODE_R + 3.5}
                fill="none"
                stroke={ACCENT}
                strokeWidth={3}
              />
              <circle
                cx={p.x}
                cy={p.y}
                r={NODE_R}
                fill={n.discovered ? 'var(--color-ink)' : 'var(--color-surface)'}
                stroke={stroke}
                strokeWidth={onTrace ? 4 : n.discovered ? 1.5 : 2.5}
                strokeDasharray={n.discovered ? '4 3' : undefined}
              />
            </g>
          )
        })}
        {/* Names are drawn last, over everything, and outside their
            device's group: the group is then the circle alone, so its
            middle is always on the circle. */}
        {nodes.map((n) => {
          const label = layout.labels.get(n.id)
          if (!label) return null
          const full = n.label || n.id
          return (
            // Where the layout put it: clear of this device's links. The
            // outline in the page's colour keeps a name readable where
            // something does pass behind it. A click on a name is a
            // click on its device; the keyboard and a screen reader
            // have the device itself.
            <text
              key={n.id}
              data-testid="topology-node-label"
              data-node-id={n.id}
              data-side={label.side}
              data-clear={label.clear ? '1' : '0'}
              aria-hidden="true"
              x={label.anchor === 'start' ? label.x - label.w / 2 : label.anchor === 'end' ? label.x + label.w / 2 : label.x}
              y={label.y + layout.labelSize * 0.35}
              textAnchor={label.anchor}
              fontSize={layout.labelSize}
              fill="currentColor"
              stroke="var(--color-ink)"
              strokeWidth={layout.labelSize * 0.28}
              strokeLinejoin="round"
              paintOrder="stroke"
              opacity={!n.discovered && !n.reachable && !highlight.nodeIds.has(n.id) ? 0.55 : 1}
              onClick={clicked(() => onNode(n.id))}
              className="font-mono cursor-pointer"
            >
              {/* The whole name, when the one drawn is cut short. */}
              <title>{full}</title>
              {label.text}
            </text>
          )
        })}
      </svg>
      <div className="absolute right-2 top-2 flex flex-col gap-1">
        <button
          type="button"
          aria-label="Zoom in"
          data-testid="topology-zoom-in"
          onClick={() => setZoom((z) => Math.min(ZOOM_MAX, z * ZOOM_STEP))}
          className={zoomButton}
        >
          +
        </button>
        <button
          type="button"
          aria-label="Zoom out"
          data-testid="topology-zoom-out"
          onClick={() => setZoom((z) => Math.max(ZOOM_MIN, z / ZOOM_STEP))}
          className={zoomButton}
        >
          −
        </button>
        <button
          type="button"
          aria-label="Reset zoom and position"
          title="Reset zoom and position"
          data-testid="topology-zoom-reset"
          onClick={() => {
            setZoom(1)
            setPan({ x: 0, y: 0 })
          }}
          className={zoomButton}
        >
          ⟲
        </button>
      </div>
    </div>
  )
}

function Field({ name, children }: { name: string; children: ReactNode }) {
  return (
    <div className="flex gap-2 py-0.5">
      <dt className="w-[84px] shrink-0 text-faint">{name}</dt>
      <dd className="min-w-0 break-words text-text">{children}</dd>
    </div>
  )
}

function SelectionPanel({
  selected,
  data,
  pairs,
  focus,
  whole,
  unmonitored,
  onOpenDevice,
  onFocus,
}: {
  selected: Selection | null
  data: TopologyResponse
  pairs: readonly LinkPair[]
  focus: string | null
  // The whole-network picture when that is what the map shows.
  whole: WholeMap | null
  unmonitored: boolean
  onOpenDevice: (exporter: string) => void
  onFocus: (id: string) => void
}) {
  const nodeById = useMemo(() => new Map(data.nodes.map((n) => [n.id, n])), [data.nodes])
  const name = (id: string) => nodeById.get(id)?.label || id
  let body: ReactNode = <div className="text-faint">Click a device or a link.</div>
  if (whole && selected === null) {
    body = (
      <div data-testid="topology-whole-summary">
        <div className="text-[13px] text-text" data-testid="topology-selection-title">
          Whole network
        </div>
        <dl className="mt-2">
          <Field name="devices">
            <span data-testid="topology-whole-devices">{whole.total}</span>
            {unmonitored ? ' (with neighbours that are not monitored)' : ''}
          </Field>
          <Field name="links">{pairs.reduce((s, p) => s + p.edges.length, 0)}</Field>
          <Field name="groups">
            {whole.groups} {whole.groups === 1 ? 'group' : 'groups'} of linked devices
          </Field>
          <Field name="no links">
            <span data-testid="topology-whole-unlinked">{whole.unlinked}</span>
          </Field>
        </dl>
        <div className="mt-2 text-faint leading-[1.5]">
          {whole.unlinked > 0 && !unmonitored
            ? 'A device with no links may still be joined to the rest through a neighbour that is not monitored: “show unmonitored neighbours” draws those. '
            : ''}
          Click a device to see it and what is around it.
        </div>
      </div>
    )
  }
  if (selected?.kind === 'node') {
    const n = nodeById.get(selected.id)
    if (n) {
      // Counted over the whole graph, not only what is drawn.
      const links = data.edges.filter((e) => e.source === n.id || e.target === n.id).length
      body = (
        <>
          <div className="text-[13px] text-text break-words" data-testid="topology-selection-title">
            {n.label || n.id}
          </div>
          <dl className="mt-2">
            {n.address && <Field name="address">{n.address}</Field>}
            <Field name="state">
              {n.discovered
                ? 'not monitored: reported by a neighbour only'
                : n.reachable
                  ? 'heard from in the last 5 minutes'
                  : n.last_seen
                    ? 'not heard from in the last 5 minutes'
                    : 'never heard from (SNMP only)'}
            </Field>
            {!n.discovered && n.last_seen && <Field name="last heard">{fmt.time(n.last_seen)}</Field>}
            {n.sys_location && <Field name="location">{n.sys_location}</Field>}
            {(n.capabilities ?? []).length > 0 && <Field name="reported as">{n.capabilities.join(', ')}</Field>}
            <Field name="links">{links}</Field>
            {n.sys_descr && <Field name="description">{shortLabel(n.sys_descr, 160)}</Field>}
          </dl>
          <div className="mt-3 flex flex-wrap gap-2">
            {!n.discovered && (
              <button
                type="button"
                data-testid="topology-open-device"
                onClick={() => onOpenDevice(n.id)}
                className="px-2 py-1 border border-line text-accent hover:bg-hover"
              >
                Open device →
              </button>
            )}
            {n.id !== focus && (
              <button
                type="button"
                data-testid="topology-centre"
                onClick={() => onFocus(n.id)}
                className="px-2 py-1 border border-line text-dim hover:text-text"
              >
                Centre here
              </button>
            )}
          </div>
        </>
      )
    }
  } else if (selected?.kind === 'pair') {
    const pair = pairs.find((p) => p.id === selected.id)
    if (pair) {
      body = (
        <>
          <div className="text-[13px] text-text break-words" data-testid="topology-selection-title">
            {name(pair.source)} – {name(pair.target)}
          </div>
          <div className="mt-1 text-faint">
            {pair.edges.length} {pair.edges.length === 1 ? 'link' : 'parallel links'}
          </div>
          <ul className="mt-2 space-y-2">
            {pair.edges.map((e) => (
              <LinkRow key={e.id} edge={e} generatedAt={data.generated_at} />
            ))}
          </ul>
          <div className="mt-3 flex flex-wrap gap-2">
            {[pair.source, pair.target]
              .filter((id) => id !== focus)
              .map((id) => (
                <button
                  key={id}
                  type="button"
                  data-testid="topology-centre"
                  onClick={() => onFocus(id)}
                  className="px-2 py-1 border border-line text-dim hover:text-text"
                >
                  Centre on {shortLabel(name(id), 20)}
                </button>
              ))}
          </div>
        </>
      )
    }
  }
  return (
    <aside
      data-testid="topology-selection"
      className="border border-line bg-surface/40 p-3 font-mono text-[11.5px] self-start min-w-0"
    >
      {body}
    </aside>
  )
}

function LinkRow({ edge, generatedAt }: { edge: TopologyEdge; generatedAt: string }) {
  const stale = isStale(edge, generatedAt)
  return (
    <li data-testid="topology-link-row" data-edge-id={edge.id} className="border-t border-line-soft pt-2">
      <div className="text-text break-words">
        {edge.source_port || 'port not known'} <span className="text-faint">↔</span>{' '}
        {edge.target_port || 'port not known'}
      </div>
      <div className="text-faint">
        {edge.discovery_proto.toUpperCase()} · {edge.both_ends ? 'reported by both devices' : 'reported by one device'}
      </div>
      <div className={stale ? 'text-warn' : 'text-faint'}>
        last seen {fmt.time(edge.last_seen)}
        {stale ? ' · not seen for over 30 minutes' : ''}
      </div>
    </li>
  )
}

/* -------------------------------- Trace -------------------------------- */

function TraceView({
  state,
  onChange,
  trace,
  topology,
}: {
  state: TopoState
  onChange: (next: TopoState) => void
  trace: ReturnType<typeof useTrace>
  topology: TopologyResponse | undefined
}) {
  const data = trace.data
  const direction = shownDirection(data, state.reverse)
  // Only a hop that is a node of the link graph can be shown on the
  // map. Until the graph has loaded, none is offered.
  const nodeIds = useMemo(() => new Set((topology?.nodes ?? []).map((n) => n.id)), [topology])
  const showOnMap = (id: string) => onChange({ ...state, view: 'map', focus: id })
  return (
    <div className="px-6 py-4 space-y-4">
      <TraceFormBar
        // The address changed under the form (a link, back/forward):
        // show what it says now.
        key={state.trace ? traceTitle(state.trace) : ''}
        trace={state.trace}
        onApply={(q) => onChange({ ...state, view: 'trace', trace: q, reverse: sameTrace(q, state.trace) && state.reverse })}
        onRerun={state.trace ? () => void trace.refetch() : undefined}
        running={trace.isFetching}
      />
      <TraceCaveats />
      {state.trace === null ? (
        <div data-testid="trace-prompt" className="font-mono text-[12px] text-dim py-4">
          Enter the two addresses of a conversation above, or open a conversation under Flows and choose “Trace across
          devices”. The trace reads the time range selected at the top of the page.
        </div>
      ) : trace.isError && !trace.isFetching ? (
        <div data-testid="trace-error" role="alert" className="font-mono text-[12px] text-crit py-4">
          The trace failed: {errorText(trace.error)}
        </div>
      ) : !data || !direction ? (
        <div data-testid="trace-loading" className="font-mono text-[12px] text-dim py-4">
          asking every device’s flow records for {traceTitle(state.trace)}…
        </div>
      ) : (
        <>
          <TraceSummary data={data} state={state} onChange={onChange} />
          <DirectionBody
            direction={direction}
            canShowOnMap={(id) => nodeIds.has(id)}
            onShowOnMap={showOnMap}
          />
        </>
      )}
    </div>
  )
}

function TraceFormBar({
  trace,
  onApply,
  onRerun,
  running,
}: {
  trace: TraceQuery | null
  onApply: (q: TraceQuery) => void
  onRerun?: () => void
  running: boolean
}) {
  const [form, setForm] = useState<TraceForm>(() => traceFormOf(trace))
  const [error, setError] = useState('')
  const set = (key: keyof TraceForm) => (e: React.ChangeEvent<HTMLInputElement>) =>
    setForm((f) => ({ ...f, [key]: e.target.value }))
  const input = 'bg-surface border border-line px-2 py-1 text-text placeholder:text-faint outline-none focus:border-accent'
  return (
    <form
      data-testid="trace-form"
      noValidate
      onSubmit={(e) => {
        e.preventDefault()
        const parsed = parseTraceForm(form)
        if (!parsed.ok) {
          setError(parsed.error)
          return
        }
        setError('')
        onApply(parsed.query)
      }}
      className="font-mono text-[12px]"
    >
      <div className="flex flex-wrap items-end gap-x-3 gap-y-2">
        <label className="flex flex-col gap-1 text-faint">
          source address
          <input
            data-testid="trace-src"
            value={form.src}
            onChange={set('src')}
            placeholder="192.0.2.10"
            className={`${input} w-[230px]`}
          />
        </label>
        <label className="flex flex-col gap-1 text-faint">
          destination address
          <input
            data-testid="trace-dst"
            value={form.dst}
            onChange={set('dst')}
            placeholder="198.51.100.20"
            className={`${input} w-[230px]`}
          />
        </label>
        <label className="flex flex-col gap-1 text-faint">
          protocol
          <input
            data-testid="trace-proto"
            value={form.proto}
            onChange={set('proto')}
            placeholder="any"
            className={`${input} w-[80px]`}
          />
        </label>
        <label className="flex flex-col gap-1 text-faint">
          source port
          <input
            data-testid="trace-sport"
            value={form.sport}
            onChange={set('sport')}
            placeholder="any"
            inputMode="numeric"
            className={`${input} w-[90px]`}
          />
        </label>
        <label className="flex flex-col gap-1 text-faint">
          destination port
          <input
            data-testid="trace-dport"
            value={form.dport}
            onChange={set('dport')}
            placeholder="any"
            inputMode="numeric"
            className={`${input} w-[90px]`}
          />
        </label>
        <button
          type="submit"
          data-testid="trace-apply"
          className="px-3 py-1 border border-accent text-accent hover:bg-accent-wash"
        >
          Trace
        </button>
        {onRerun && (
          <button
            type="button"
            data-testid="trace-rerun"
            onClick={onRerun}
            disabled={running}
            title="Read the flow records again; the trace does not refresh on its own"
            className="px-3 py-1 border border-line text-dim hover:text-text disabled:opacity-50"
          >
            {running ? 'running…' : 'Run again'}
          </button>
        )}
      </div>
      {error && (
        <div data-testid="trace-form-error" role="alert" className="mt-2 text-crit">
          {error}
        </div>
      )}
    </form>
  )
}

// What a trace cannot tell. Always on the page: an operator reading a
// path with a device missing should not have to guess why.
function TraceCaveats() {
  return (
    <ul
      data-testid="trace-caveats"
      className="border border-line bg-surface/40 px-4 py-2 text-[11.5px] text-dim leading-[1.6] list-disc list-inside max-w-[110ch]"
    >
      <li>
        Bytes and packets are each device’s own figure for the flow. They are never added across devices: every device
        on the path counts the same traffic.
      </li>
      <li>
        sFlow figures are estimates from sampled packets. A small flow can be missed by some devices and seen by
        others; such a device shows as “no flows seen”, which does not mean the traffic did not cross it.
      </li>
      <li>
        A device that does not export flows, or is not monitored, cannot report the flow. It is shown as a gap when the
        links on either side lead to it.
      </li>
      <li>
        If the flow is translated on the way (NAT, a load balancer, a proxy), its addresses or ports differ on the far
        side and those devices will not match. Trace the translated addresses separately.
      </li>
      <li>
        The order comes from LLDP/CDP links and the interfaces each device reported. A dashed step rests on one
        device’s records only.
      </li>
    </ul>
  )
}

function TraceSummary({
  data,
  state,
  onChange,
}: {
  data: TopologyTraceResponse
  state: TopoState
  onChange: (next: TopoState) => void
}) {
  const hours = Math.round((data.max_window_seconds / 3600) * 10) / 10
  const reported = (d: TraceDirection) => d.hops.filter((h) => h.kind === 'reported').length
  return (
    <div className="space-y-2 font-mono text-[12px]">
      <div className="flex flex-wrap items-center gap-2">
        {data.directions.map((d) => {
          const on = (d.direction === 'reverse') === state.reverse
          const n = reported(d)
          return (
            <button
              key={d.direction}
              type="button"
              aria-pressed={on}
              data-testid={`trace-direction-${d.direction}`}
              onClick={() => onChange({ ...state, reverse: d.direction === 'reverse' })}
              className={`px-2 py-1 border text-left ${
                on ? 'border-accent text-text bg-accent-wash' : 'border-line text-dim hover:text-text'
              }`}
            >
              <span className="text-faint">{d.direction}</span> {d.src_addr} → {d.dst_addr}{' '}
              <span className="text-faint">
                · {n} {n === 1 ? 'device' : 'devices'}
              </span>
            </button>
          )
        })}
      </div>
      <div className="text-faint" data-testid="trace-range">
        Flow records read from {fmt.time(data.from)} to {fmt.time(data.to)}.
      </div>
      {data.clamped && (
        <div data-testid="trace-clamped" className="text-warn">
          The selected time range is longer than a trace reads. Only its newest {hours} hours were read; choose a
          shorter range to trace an earlier time.
        </div>
      )}
      {data.truncated && (
        <div data-testid="trace-truncated" className="text-warn">
          More devices and interfaces reported this flow than a trace returns. The ones with the fewest bytes were left
          out; add a protocol or ports, or shorten the range.
        </div>
      )}
    </div>
  )
}

function orderingText(d: TraceDirection): string {
  const pieces = segmentCount(d)
  const unplaced = d.hops.filter((h) => h.segment < 0).length
  if (d.ordering === 'full') {
    const guessed = d.links.some((l) => l.state === 'inferred') || d.hops.some((h) => h.kind !== 'reported')
    return guessed
      ? 'Devices are in path order. Dashed steps and hollow boxes are inferred: see the notes above.'
      : 'Devices are in path order; every step is confirmed by the devices on both sides.'
  }
  if (d.ordering === 'partial') {
    const parts: string[] = []
    if (pieces > 1) {
      parts.push(
        `The path is in ${pieces} pieces: between them is more than one device with no record of the flow, so they cannot be joined.`,
      )
    } else {
      parts.push('Part of the path is in order.')
    }
    if (unplaced > 0) {
      parts.push(
        `${unplaced} ${unplaced === 1 ? 'device' : 'devices'} reported the flow on interfaces that match no known link and ${
          unplaced === 1 ? 'is' : 'are'
        } listed last, in no order.`,
      )
    }
    return parts.join(' ')
  }
  if (d.ordering_reason === 'no_neighbour_data') {
    return 'None of these devices has LLDP/CDP neighbour data, so there is no path to order them by. They are listed by bytes, largest first.'
  }
  if (d.ordering_reason === 'no_interface_match') {
    return 'The interfaces these devices reported the flow on match none of their known links, so they cannot be put in path order. They are listed by bytes, largest first.'
  }
  return 'These devices are listed in no order.'
}

function DirectionBody({
  direction,
  canShowOnMap,
  onShowOnMap,
}: {
  direction: TraceDirection
  canShowOnMap: (id: string) => boolean
  onShowOnMap: (id: string) => void
}) {
  if (direction.hops.length === 0) {
    return (
      <div data-testid="trace-empty" className="font-mono text-[12px] text-dim py-4 max-w-[90ch]">
        No device has a record of {direction.src_addr} → {direction.dst_addr} in this time range. The flow may be too
        small for sampling to have caught it, translated before it reached a monitored device, or outside the range.
      </div>
    )
  }
  return (
    <div className="space-y-3">
      <div data-testid="trace-ordering" data-ordering={direction.ordering} className="font-mono text-[12px] text-dim">
        {orderingText(direction)}
      </div>
      {direction.loop && (
        <div data-testid="trace-loop" className="font-mono text-[12px] text-warn">
          The steps form a loop (the flow was reported going round, or its path changed during the range). The dotted
          step is the one left out to put the devices in order.
        </div>
      )}
      <TraceDiagram direction={direction} canShowOnMap={canShowOnMap} onShowOnMap={onShowOnMap} />
      <HopTable direction={direction} canShowOnMap={canShowOnMap} onShowOnMap={onShowOnMap} />
    </div>
  )
}

// The arrowheads of the trace diagram: a confirmed step, an inferred
// one, and the step left out to break a loop.
const ARROWS = [
  { id: 'trace-arrow-confirmed', colour: OK },
  { id: 'trace-arrow-inferred', colour: LINE },
  { id: 'trace-arrow-back', colour: WARN },
] as const

function linkTitle(l: TraceLink, name: (id: string) => string): string {
  const port = (p: string) => (p ? ` (${p})` : '')
  const state = l.state === 'confirmed' ? 'confirmed by both devices' : 'inferred from one device’s records'
  return `${name(l.from)}${port(l.from_port)} → ${name(l.to)}${port(l.to_port)}: ${state}${
    l.back ? '; left out of the ordering to break a loop' : ''
  }`
}

function TraceDiagram({
  direction,
  canShowOnMap,
  onShowOnMap,
}: {
  direction: TraceDirection
  canShowOnMap: (id: string) => boolean
  onShowOnMap: (id: string) => void
}) {
  const layout = useMemo(() => layoutTrace(direction), [direction])
  const byId = new Map(direction.hops.map((h) => [h.id, h]))
  const name = (id: string) => byId.get(id)?.label || id
  const halfW = TRACE_NODE_W / 2
  const halfH = TRACE_NODE_H / 2
  return (
    <div className="border border-line bg-surface/40 overflow-auto text-text" data-testid="trace-diagram">
      <svg
        width={layout.width}
        height={layout.height}
        viewBox={`0 0 ${layout.width} ${layout.height}`}
        role="img"
        aria-label={`Path of ${direction.src_addr} to ${direction.dst_addr} across devices`}
        className="block"
      >
        <defs>
          {/* One arrowhead per line colour: a marker cannot take its
              line's colour in every browser. */}
          {ARROWS.map((a) => (
            <marker
              key={a.id}
              id={a.id}
              viewBox="0 0 10 10"
              refX="9"
              refY="5"
              markerWidth="7"
              markerHeight="7"
              orient="auto"
            >
              <path d="M0,0 L10,5 L0,10 z" fill={a.colour} />
            </marker>
          ))}
        </defs>
        {layout.unplacedY !== null && (
          <text x={20} y={layout.unplacedY - 6} fontSize={10.5} fill="currentColor" opacity={0.7} className="font-mono">
            reported the flow, not placed on the path
          </text>
        )}
        {direction.links.map((l) => {
          const a = layout.positions.get(l.from)
          const b = layout.positions.get(l.to)
          if (!a || !b) return null
          // Left to right the arrow runs edge to edge. Any other way
          // (a loop's return step, two devices in one column) it bows
          // so that it does not run through the boxes between.
          const forward = b.x > a.x
          const x1 = forward ? a.x + halfW : a.x
          const y1 = forward ? a.y : a.y + (b.y >= a.y ? halfH : -halfH)
          const x2 = forward ? b.x - halfW : b.x
          const y2 = forward ? b.y : b.y + (b.y > a.y ? -halfH : halfH)
          const sameRow = !forward && a.y === b.y
          const d = forward
            ? `M${x1},${y1} L${x2},${y2}`
            : sameRow
              ? `M${a.x},${a.y + halfH} C${a.x},${a.y + halfH + 34} ${b.x},${b.y + halfH + 34} ${b.x},${b.y + halfH}`
              : `M${x1},${y1} L${x2},${y2}`
          const arrow = l.back ? ARROWS[2] : l.state === 'confirmed' ? ARROWS[0] : ARROWS[1]
          const colour = arrow.colour
          return (
            <g
              key={`${l.from}>${l.to}`}
              data-testid="trace-link"
              data-state={l.state}
              data-back={l.back ? '1' : '0'}
            >
              <title>{linkTitle(l, name)}</title>
              <path
                d={d}
                fill="none"
                stroke={colour}
                strokeWidth={l.state === 'confirmed' ? 2 : 1.5}
                strokeDasharray={l.back ? '2 4' : l.state === 'inferred' ? '7 5' : undefined}
                markerEnd={`url(#${arrow.id})`}
              />
              {forward && a.y === b.y && (
                <text
                  x={(x1 + x2) / 2}
                  y={y1 - 6}
                  textAnchor="middle"
                  fontSize={9.5}
                  fill="currentColor"
                  opacity={0.75}
                  className="font-mono"
                >
                  {l.state}
                </text>
              )}
            </g>
          )
        })}
        {direction.hops.map((h) => {
          const p = layout.positions.get(h.id)
          if (!p) return null
          const gap = h.kind !== 'reported'
          const linkable = canShowOnMap(h.id)
          return (
            <g
              key={h.id}
              data-testid="trace-hop"
              data-kind={h.kind}
              data-hop-id={h.id}
              onClick={linkable ? () => onShowOnMap(h.id) : undefined}
              className={linkable ? 'cursor-pointer' : undefined}
            >
              <title>
                {`${h.label || h.id}: ${HOP_KIND_LABEL[h.kind]}${linkable ? ' · click to show on the map' : ''}`}
              </title>
              <rect
                x={p.x - halfW}
                y={p.y - halfH}
                width={TRACE_NODE_W}
                height={TRACE_NODE_H}
                // A gap is hollow and dashed; a device with records is
                // filled.
                fill={gap ? 'none' : 'var(--color-raise)'}
                stroke={gap ? LINE : OK}
                strokeWidth={gap ? 1.5 : 2}
                strokeDasharray={gap ? '5 4' : undefined}
              />
              <text x={p.x} y={p.y - 4} textAnchor="middle" fontSize={11.5} fill="currentColor" className="font-mono">
                {shortLabel(h.label || h.id, 23)}
              </text>
              <text
                x={p.x}
                y={p.y + 13}
                textAnchor="middle"
                fontSize={10}
                fill="currentColor"
                opacity={0.75}
                className="font-mono"
              >
                {gap ? HOP_KIND_LABEL[h.kind] : `${fmt.bytes(h.bytes)} · ${fmt.compact(h.packets)} pkts`}
              </text>
            </g>
          )
        })}
      </svg>
    </div>
  )
}

function HopTable({
  direction,
  canShowOnMap,
  onShowOnMap,
}: {
  direction: TraceDirection
  canShowOnMap: (id: string) => boolean
  onShowOnMap: (id: string) => void
}) {
  const rows = useMemo(() => traceRows(direction), [direction])
  return (
    <DataTable
      id="topology-trace-hops"
      data-testid="trace-hops-table"
      className="w-full text-[12px] font-mono border-t border-line"
    >
      <thead className="text-[10.5px] uppercase tracking-[0.1em] text-faint">
        <tr className="border-b border-line bg-surface">
          <Th title="Position on the path; devices an ECMP split shares have the same number">#</Th>
          <Th>device</Th>
          <Th>in interface</Th>
          <Th>out interface</Th>
          <Th align="r" title="This device's own figure; not added across devices">
            bytes
          </Th>
          <Th align="r">packets</Th>
          <Th title="sFlow: one packet in this many was sampled and the figures scaled up by it">sampling</Th>
          <Th>first seen</Th>
          <Th>last seen</Th>
          <Th>status</Th>
        </tr>
      </thead>
      <tbody>
        {rows.map((r) => {
          const h: TraceHop = r.hop
          const i = r.iface
          const gap = h.kind !== 'reported'
          return (
            <tr
              key={r.key}
              data-testid="trace-hop-row"
              data-kind={h.kind}
              data-hop-id={h.id}
              className={`border-b border-line-soft hover:bg-hover ${gap ? 'text-dim' : ''}`}
            >
              <td className="px-3 py-1.5 text-faint">{r.first ? r.position : ''}</td>
              <td className="px-3 py-1.5">
                {r.first && (
                  <div className="min-w-0">
                    {canShowOnMap(h.id) ? (
                      <button
                        type="button"
                        data-testid="trace-hop-map"
                        onClick={() => onShowOnMap(h.id)}
                        title="Show on the map"
                        className="truncate max-w-full text-left hover:text-accent hover:underline"
                      >
                        {h.label || h.id}
                      </button>
                    ) : (
                      <div className="truncate">{h.label || h.id}</div>
                    )}
                    {h.exporter && h.exporter !== h.label && (
                      <div className="text-faint text-[10.5px] truncate">{h.exporter}</div>
                    )}
                  </div>
                )}
              </td>
              <td className="px-3 py-1.5 truncate">{i ? ifaceText(i.in_name, i.in_ifindex) : '—'}</td>
              <td className="px-3 py-1.5 truncate">{i ? ifaceText(i.out_name, i.out_ifindex) : '—'}</td>
              <td className="px-3 py-1.5 r">{gap ? '—' : fmt.bytes(i ? i.bytes : h.bytes)}</td>
              <td className="px-3 py-1.5 r">{gap ? '—' : fmt.num(i ? i.packets : h.packets)}</td>
              <td className="px-3 py-1.5">
                {gap
                  ? '—'
                  : samplingText(i ? i.sampling_rate_min : h.sampling_rate_min, i ? i.sampling_rate_max : h.sampling_rate_max)}
              </td>
              <td className="px-3 py-1.5 text-faint">{gap ? '—' : fmt.time(i ? i.first_seen : h.first_seen)}</td>
              <td className="px-3 py-1.5 text-faint">{gap ? '—' : fmt.time(i ? i.last_seen : h.last_seen)}</td>
              <td className="px-3 py-1.5">{r.first ? HOP_KIND_LABEL[h.kind] : ''}</td>
            </tr>
          )
        })}
      </tbody>
    </DataTable>
  )
}
