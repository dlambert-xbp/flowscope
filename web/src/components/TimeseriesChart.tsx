import { clock, dateTime, displayTimeZone } from '../lib/time'
import { useEffect, useId, useRef, useState, type MouseEvent, type ReactNode } from 'react'
import uPlot from 'uplot'
import 'uplot/dist/uPlot.min.css'
import { useTheme } from '../theme'
import { useTimeRange } from '../timeRange'
import {
  clusterMarkers,
  clusterSummary,
  clustersKey,
  markersInWindow,
  type ChartMarker,
  type MarkerCluster,
} from '../lib/chartMarkers'

// TimeseriesChart is the shared uPlot wrapper for every chart in the
// product. One series per `series` entry, drag-to-zoom that maps to
// the global TimeRange so every other panel re-narrows in sync, and
// theme-aware colours that rebuild on theme switch.
//
// Brushing semantics: the operator drags across the chart, the
// pixel range is converted to (from, to) Date objects via
// u.posToVal(), and the global TimeRange is updated to that absolute
// window. The URL picks it up, every consumer (charts, tables,
// summary tiles) re-renders against the same window. Reset is via
// the TimeRangeSelector preset buttons in the top bar.
//
// Markers: a chart given `markers` draws each event as a thin vertical
// line across the plot with a glyph above it (a triangle for an alert,
// a diamond for an anomaly, a count for several that fall within a few
// pixels). The canvas part is a uPlot draw hook (drawMarkers below);
// which markers are in range and which share a glyph is decided in
// lib/chartMarkers.ts. The hook also reports where the glyphs landed,
// and the component lays a focusable target over each one whose hover
// or focus shows what it is.

export type ChartSeries = {
  label: string
  color: string // resolved hex or rgb; not a CSS var
  values: number[] // same length as xs; null/NaN are gaps
  format?: (v: number) => string
  width?: number
}

export type TimeseriesChartProps = {
  xs: number[] // unix seconds
  series: ChartSeries[]
  height?: number
  yMin?: number
  yMax?: number
  yFormat?: (v: number) => string
  loading?: boolean
  error?: Error
  emptyLabel?: string
  // Events drawn on the time axis. Left out (undefined), the chart has
  // no marker layer at all; an empty list keeps the layer with nothing
  // on it.
  markers?: ChartMarker[]
}

type PlotColors = {
  line: string
  lineSoft: string
  faint: string
  // Markers: alerts by severity, anomalies in a series colour that is
  // never a state, and the page ground for the count on a filled glyph.
  crit: string
  warn: string
  info: string
  anomaly: string
  ink: string
}

// Where the glyphs of the last draw landed, in CSS pixels from the
// chart's outer box: the plot area's left edge and top, its width, and
// the clusters with x measured from that left edge.
type MarkerHits = {
  key: string
  left: number
  top: number
  width: number
  clusters: MarkerCluster[]
}

const NO_HITS: MarkerHits = { key: '', left: 0, top: 0, width: 0, clusters: [] }

// Room above the plot for the glyphs, and where their centre sits in
// it (CSS pixels above the plot's top edge).
const MARKER_PAD_TOP = 18
const GLYPH_RISE = 9

function readPlotColors(): PlotColors {
  const cs = getComputedStyle(document.documentElement)
  const v = (name: string) => cs.getPropertyValue(name).trim()
  const line = v('--color-line') || '#2a2d32'
  const lineSoft = v('--color-line-soft') || '#1a1c20'
  const faint = v('--color-faint') || '#87888b'
  // The light theme has a plain-hue "mark" tone for strokes; the dark
  // theme uses the state colour itself.
  return {
    line,
    lineSoft,
    faint,
    crit: v('--color-crit-mark') || v('--color-crit') || faint,
    warn: v('--color-warn-mark') || v('--color-warn') || faint,
    info: v('--color-dim') || faint,
    anomaly: v('--color-series-2') || faint,
    ink: v('--color-ink') || lineSoft,
  }
}

export function TimeseriesChart({
  xs,
  series,
  height = 180,
  yMin,
  yMax,
  yFormat,
  loading,
  error,
  emptyLabel,
  markers,
}: TimeseriesChartProps) {
  const outerRef = useRef<HTMLDivElement | null>(null)
  const wrapRef = useRef<HTMLDivElement | null>(null)
  const plotRef = useRef<uPlot | null>(null)
  const themeRef = useRef<string>('')
  const { resolved } = useTheme()
  const { setAbsolute } = useTimeRange()
  // Latest brush handler captured in a ref so the uPlot hook (built
  // once at construction time) always calls the freshest closure.
  // Avoids rebuilding the plot every render just to refresh callbacks.
  const setAbsoluteRef = useRef(setAbsolute)
  setAbsoluteRef.current = setAbsolute
  // The markers the draw hook reads. A ref for the same reason: the
  // hook is built once, the list changes with every refetch.
  const markersRef = useRef<ChartMarker[] | undefined>(markers)
  markersRef.current = markers
  const hasMarkerLayer = markers !== undefined
  const [hits, setHits] = useState<MarkerHits>(NO_HITS)
  const hitsKeyRef = useRef('')
  const reportHits = (next: MarkerHits) => {
    if (hitsKeyRef.current === next.key) return
    hitsKeyRef.current = next.key
    setHits(next.clusters.length === 0 ? NO_HITS : next)
  }
  const reportHitsRef = useRef(reportHits)
  reportHitsRef.current = reportHits
  // Structural signature: any change here forces a destroy + rebuild
  // of the uPlot instance so series labels, colours, axis formatters
  // and y-anchors all refresh. Pure data changes (new xs / new
  // series[i].values) take the cheap setData path.
  const structuralKey = `${height}|${yMin ?? ''}|${yMax ?? ''}|${hasMarkerLayer ? 'm' : ''}|${series.length}|${series.map((s) => `${s.label}/${s.color}`).join(',')}`
  const structuralRef = useRef(structuralKey)

  useEffect(() => {
    const wrap = wrapRef.current
    if (!wrap) return

    if (xs.length === 0) {
      if (plotRef.current) {
        plotRef.current.destroy()
        plotRef.current = null
      }
      delete wrap.dataset.plotTheme
      reportHitsRef.current(NO_HITS)
      return
    }

    const data: uPlot.AlignedData = [xs, ...series.map((s) => s.values)]
    const width = wrap.clientWidth || 600

    const structuralChanged = structuralRef.current !== structuralKey
    if (
      plotRef.current &&
      (themeRef.current !== resolved || structuralChanged)
    ) {
      plotRef.current.destroy()
      plotRef.current = null
    }
    themeRef.current = resolved
    structuralRef.current = structuralKey

    if (!plotRef.current) {
      plotRef.current = new uPlot(
        buildOpts({
          width,
          height,
          colors: readPlotColors(),
          series,
          yMin,
          yMax,
          yFormat,
          onBrush: (from, to) => setAbsoluteRef.current(from, to),
          markerLayer: hasMarkerLayer
            ? {
                read: () => markersRef.current ?? [],
                outer: () => outerRef.current,
                report: (h) => reportHitsRef.current(h),
              }
            : undefined,
        }),
        data,
        wrap,
      )
      // The theme the plot was drawn in: tests read it to check that a
      // theme switch redraws every chart.
      wrap.dataset.plotTheme = resolved
    } else {
      plotRef.current.setSize({ width, height })
      // resetScales=true (the uPlot default) refits the chart to the
      // freshly fetched window. With brushing now wired to the
      // global TimeRange, every refetch already reflects the
      // operator's chosen window — let uPlot snap to that data
      // extent cleanly instead of preserving a stale pixel scale.
      plotRef.current.setData(data)
    }
  }, [xs, series, height, yMin, yMax, yFormat, resolved, structuralKey])

  // New markers with the same data: draw again without rebuilding the
  // series paths. (New data draws by itself, and reads the ref.)
  const markersKey = markers ? markers.map((m) => `${m.t}/${m.kind}/${m.severity ?? ''}/${m.label}/${m.href ?? ''}`).join('|') : ''
  useEffect(() => {
    plotRef.current?.redraw(false)
  }, [markersKey])
  useEffect(() => {
    if (!hasMarkerLayer) reportHitsRef.current(NO_HITS)
  }, [hasMarkerLayer])

  useEffect(() => {
    const wrap = wrapRef.current
    if (!wrap) return
    const ro = new ResizeObserver(() => {
      if (plotRef.current && wrap.clientWidth > 0) {
        plotRef.current.setSize({ width: wrap.clientWidth, height })
      }
    })
    ro.observe(wrap)
    return () => {
      ro.disconnect()
      plotRef.current?.destroy()
      plotRef.current = null
    }
  }, [height])

  return (
    <div className="relative" ref={outerRef}>
      <div
        ref={wrapRef}
        data-testid="timeseries-chart"
        className="w-full bg-ink border border-line uplot-host"
        style={{ height }}
      />
      {hasMarkerLayer && xs.length > 0 && <MarkerTargets hits={hits} />}
      {loading && xs.length === 0 && <Overlay>loading…</Overlay>}
      {error && <Overlay tone="error">{error.message}</Overlay>}
      {!loading && !error && xs.length === 0 && (
        <Overlay>{emptyLabel ?? 'no points yet'}</Overlay>
      )}
      {xs.length > 0 && (
        <div className="absolute bottom-1.5 left-2 font-mono text-[10px] text-faint pointer-events-none">
          drag to set time range
        </div>
      )}
    </div>
  )
}

function Overlay({
  children,
  tone,
}: {
  children: ReactNode
  tone?: 'error'
}) {
  return (
    <div
      className={`absolute inset-0 flex items-center justify-center font-mono text-[11px] pointer-events-none ${
        tone === 'error' ? 'text-crit' : 'text-dim'
      }`}
    >
      {children}
    </div>
  )
}

// followAppLink follows a link to another view of the app without a
// page load: the address is written and then announced the way
// back/forward is, which is what every view listens for (the same way
// lib/anomalyContext's openAnomalies goes). A modified click (new tab,
// new window) is left to the browser.
export function followAppLink(e: MouseEvent<HTMLAnchorElement>, href: string): void {
  if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return
  e.preventDefault()
  window.history.replaceState(window.history.state, '', href)
  window.dispatchEvent(new PopStateEvent('popstate'))
}

// MarkerTargets is the part of the marker layer a person can reach: one
// link or button over each glyph the canvas drew, in time order, so Tab
// walks the events left to right. Hovering or focusing one shows what
// it is; Escape puts the note away. A glyph that stands for one event
// with somewhere to go is a link, followed inside the app.
function MarkerTargets({ hits }: { hits: MarkerHits }) {
  const tipId = useId()
  const [hover, setHover] = useState<number | null>(null)
  const [focus, setFocus] = useState<number | null>(null)
  const [dismissed, setDismissed] = useState(false)
  const wanted = hover ?? focus
  const active = !dismissed && wanted !== null && wanted < hits.clusters.length ? wanted : null
  const show = (set: (i: number | null) => void, i: number | null) => {
    setDismissed(false)
    set(i)
  }
  const tip = active !== null ? hits.clusters[active] : null
  return (
    <>
      {hits.clusters.map((c, i) => {
        const single = c.markers.length === 1 ? c.markers[0] : null
        const name =
          single !== null
            ? `${single.kind === 'alert' ? 'Alert' : 'Anomaly'} at ${dateTime(single.t * 1000)}: ${single.label}`
            : `${c.markers.length} events around ${dateTime(c.markers[0].t * 1000)}`
        const common = {
          'data-testid': 'chart-marker',
          'data-kind': c.kind,
          'data-count': c.markers.length,
          'data-severity': c.severity ?? '',
          'aria-label': name,
          'aria-describedby': active === i ? tipId : undefined,
          className:
            'absolute z-10 block w-[18px] h-[18px] -translate-x-1/2 -translate-y-1/2 cursor-pointer rounded-sm focus-visible:outline focus-visible:outline-1 focus-visible:outline-accent',
          style: { left: hits.left + c.x, top: hits.top - GLYPH_RISE },
          onMouseEnter: () => show(setHover, i),
          onMouseLeave: () => setHover(null),
          onFocus: () => show(setFocus, i),
          onBlur: () => setFocus(null),
          onKeyDown: (e: { key: string }) => {
            if (e.key === 'Escape') setDismissed(true)
          },
        }
        return single?.href ? (
          <a key={i} href={single.href} onClick={(e) => followAppLink(e, single.href!)} {...common} />
        ) : (
          <button key={i} type="button" {...common} />
        )
      })}
      {tip && <MarkerTip id={tipId} cluster={tip} hits={hits} />}
    </>
  )
}

// MarkerTip is the note under a glyph: when, what kind and what, for
// each event it stands for, the first few of a cluster and how many
// more. It hangs to the side of the glyph that has room.
function MarkerTip({ id, cluster, hits }: { id: string; cluster: MarkerCluster; hits: MarkerHits }) {
  const { shown, more } = clusterSummary(cluster)
  const x = hits.left + cluster.x
  const rightHalf = cluster.x > hits.width / 2
  return (
    <div
      id={id}
      role="tooltip"
      data-testid="chart-marker-tooltip"
      className="absolute z-20 w-[340px] max-w-[80vw] bg-surface border border-line shadow-lg px-2.5 py-2 font-mono text-[11px] text-text pointer-events-none"
      style={rightHalf ? { right: `calc(100% - ${x + 9}px)`, top: hits.top + 4 } : { left: x - 9, top: hits.top + 4 }}
    >
      {cluster.markers.length > 1 && (
        <div className="mb-1 text-[10px] uppercase tracking-[0.1em] text-faint font-semibold">
          {cluster.markers.length} events
        </div>
      )}
      <ul>
        {shown.map((m, i) => (
          <li key={i} data-testid="chart-marker-tooltip-row" className="flex flex-wrap items-baseline gap-x-2 py-0.5">
            <span className="text-dim tabular whitespace-nowrap">{dateTime(m.t * 1000)}</span>
            <span
              className={`whitespace-nowrap uppercase tracking-[0.06em] text-[10px] ${
                m.kind === 'anomaly'
                  ? 'text-dim'
                  : m.severity === 'critical'
                    ? 'text-crit'
                    : m.severity === 'warning'
                      ? 'text-warn'
                      : 'text-dim'
              }`}
            >
              {m.kind === 'anomaly' ? 'anomaly' : `${m.severity ?? 'info'} alert`}
            </span>
            <span className="basis-full min-w-0 break-words">{m.label}</span>
          </li>
        ))}
      </ul>
      {more > 0 && (
        <div data-testid="chart-marker-tooltip-more" className="pt-0.5 text-dim">
          +{more} more
        </div>
      )}
    </div>
  )
}

// MarkerLayer is how the draw hook talks to the component: the markers
// to draw now, the box the glyph positions are measured from, and where
// to report them.
type MarkerLayer = {
  read: () => ChartMarker[]
  outer: () => HTMLElement | null
  report: (hits: MarkerHits) => void
}

// drawMarkers is the uPlot draw hook of the marker layer. It runs at
// the end of every draw (new data, a resize, a zoom, redraw()), so the
// markers always sit on the x scale the series were just drawn with.
// Markers outside that scale are not drawn; those a few pixels apart
// share one glyph (lib/chartMarkers.ts).
function drawMarkers(u: uPlot, layer: MarkerLayer, colors: PlotColors) {
  const outer = layer.outer()
  // A draw queued before the plot was destroyed.
  if (!outer || !u.root.isConnected) return
  const min = u.scales.x.min
  const max = u.scales.x.max
  const all = layer.read()
  if (min == null || max == null || all.length === 0) {
    layer.report(NO_HITS)
    return
  }
  // CSS pixels from the plot area's left edge.
  const clusters = clusterMarkers(markersInWindow(all, min, max), (t) => u.valToPos(t, 'x'))
  const colorOf = (c: MarkerCluster) =>
    c.kind === 'anomaly'
      ? colors.anomaly
      : c.severity === 'critical'
        ? colors.crit
        : c.severity === 'warning'
          ? colors.warn
          : colors.info

  // The canvas is in device pixels.
  const r = uPlot.pxRatio || 1
  const { left, top, height } = u.bbox
  const ctx = u.ctx
  ctx.save()
  for (const c of clusters) {
    const color = colorOf(c)
    const x = Math.round(left + c.x * r)
    const cy = top - GLYPH_RISE * r
    ctx.strokeStyle = color
    ctx.fillStyle = color
    ctx.lineWidth = Math.max(1, Math.round(r))
    // An anomaly's line is dashed, so the two kinds differ by more
    // than colour.
    ctx.setLineDash(c.kind === 'anomaly' ? [3 * r, 3 * r] : [])
    ctx.globalAlpha = 0.6
    ctx.beginPath()
    ctx.moveTo(x, top - 3 * r)
    ctx.lineTo(x, top + height)
    ctx.stroke()
    ctx.globalAlpha = 1
    ctx.setLineDash([])
    if (c.markers.length > 1) {
      // Several events: a filled plate with how many.
      const text = c.markers.length > 99 ? '99+' : String(c.markers.length)
      ctx.font = `600 ${9 * r}px ui-monospace, "IBM Plex Mono", monospace`
      const w = Math.max(13 * r, ctx.measureText(text).width + 6 * r)
      const h = 12 * r
      ctx.fillRect(Math.round(x - w / 2), Math.round(cy - h / 2), Math.round(w), Math.round(h))
      ctx.fillStyle = colors.ink
      ctx.textAlign = 'center'
      ctx.textBaseline = 'middle'
      ctx.fillText(text, x, cy + 0.5 * r)
    } else if (c.kind === 'alert') {
      // One alert: a triangle pointing down at its line.
      ctx.beginPath()
      ctx.moveTo(x - 5 * r, cy - 4.5 * r)
      ctx.lineTo(x + 5 * r, cy - 4.5 * r)
      ctx.lineTo(x, cy + 5 * r)
      ctx.closePath()
      ctx.fill()
    } else {
      // One anomaly: a diamond.
      ctx.beginPath()
      ctx.moveTo(x, cy - 5 * r)
      ctx.lineTo(x + 5 * r, cy)
      ctx.lineTo(x, cy + 5 * r)
      ctx.lineTo(x - 5 * r, cy)
      ctx.closePath()
      ctx.fill()
    }
  }
  ctx.restore()

  // Where the targets go, measured from the component's outer box.
  const o = u.over.getBoundingClientRect()
  const b = outer.getBoundingClientRect()
  const offLeft = o.left - b.left
  const offTop = o.top - b.top
  layer.report({
    key: `${Math.round(offLeft * 2) / 2},${Math.round(offTop * 2) / 2},${Math.round(o.width)};${clustersKey(clusters)}`,
    left: offLeft,
    top: offTop,
    width: o.width,
    clusters,
  })
}

function buildOpts({
  width,
  height,
  colors,
  series,
  yMin,
  yMax,
  yFormat,
  onBrush,
  markerLayer,
}: {
  width: number
  height: number
  colors: PlotColors
  series: ChartSeries[]
  yMin?: number
  yMax?: number
  yFormat?: (v: number) => string
  onBrush: (from: Date, to: Date) => void
  markerLayer?: MarkerLayer
}): uPlot.Options {
  // pendingBrushRef: when the user drags, uPlot calls setSelect
  // repeatedly with a growing rect. On mouseup (with setScale=true)
  // uPlot auto-zooms and then fires setSelect again with width=0 to
  // clear the rectangle. We capture the last non-zero pixel range
  // and fire onBrush exactly when it clears — that's the drag-end
  // signal, and gives us both immediate visual feedback (uPlot's
  // auto-zoom) and the absolute (from, to) for the global range.
  let pendingBrush: { min: number; max: number } | null = null

  return {
    width,
    height,
    // A chart with markers keeps room above the plot for their glyphs.
    padding: [markerLayer ? MARKER_PAD_TOP : 12, 16, 6, 8],
    cursor: {
      drag: { x: true, y: false, setScale: true, dist: 4 },
      points: { size: 6 },
    },
    legend: { show: false },
    // Axis labels in the display zone, not the browser's.
    tzDate: (ts) => uPlot.tzDate(new Date(ts * 1000), displayTimeZone()),
    scales: {
      x: { time: true },
      y: {
        range: (_u, dataMin, dataMax) => {
          const lo = yMin !== undefined ? yMin : dataMin
          const hi = yMax !== undefined ? yMax : Math.max(dataMax, lo + 1)
          return [lo, hi]
        },
      },
    },
    hooks: {
      draw: markerLayer ? [(u) => drawMarkers(u, markerLayer, colors)] : [],
      setSelect: [
        (u) => {
          const sel = u.select
          if (sel.width > 0) {
            // Active selection while the operator is dragging.
            const lo = u.posToVal(sel.left, 'x')
            const hi = u.posToVal(sel.left + sel.width, 'x')
            if (Number.isFinite(lo) && Number.isFinite(hi) && hi > lo) {
              pendingBrush = { min: lo, max: hi }
            }
          } else if (pendingBrush) {
            // Selection just cleared — drag completed. uPlot has
            // already auto-zoomed the canvas (setScale: true above);
            // now propagate the same range to the global TimeRange so
            // every other panel re-narrows in sync. The next
            // refetch will arrive with data bounded to this window
            // and the chart will naturally redraw at the new extent.
            const { min, max } = pendingBrush
            pendingBrush = null
            const from = new Date(min * 1000)
            const to = new Date(max * 1000)
            onBrush(from, to)
          }
        },
      ],
    },
    axes: [
      {
        stroke: colors.faint,
        grid: { stroke: colors.lineSoft, width: 1 },
        ticks: { stroke: colors.line, width: 1, size: 4 },
        font: '10px ui-monospace, "IBM Plex Mono", monospace',
        size: 28,
      },
      {
        stroke: colors.faint,
        grid: { stroke: colors.lineSoft, width: 1 },
        ticks: { stroke: colors.line, width: 1, size: 4 },
        font: '10px ui-monospace, "IBM Plex Mono", monospace',
        size: 56,
        values: yFormat
          ? (_u, splits) => splits.map((v) => yFormat(v))
          : undefined,
      },
    ],
    series: [
      {
        value: (_u, v) =>
          v == null ? '—' : clock(v * 1000),
      },
      ...series.map<uPlot.Series>((s) => ({
        label: s.label,
        stroke: s.color,
        width: s.width ?? 1.5,
        points: { show: false },
        value: (_u, v) =>
          v == null
            ? '—'
            : s.format
              ? s.format(v)
              : yFormat
                ? yFormat(v)
                : String(v),
      })),
    ],
  }
}

// resolveColor reads a CSS var (--color-*) from the document and
// falls back to the supplied default. uPlot wants concrete strings,
// not CSS var references, so callers wrap their token names through
// this helper before building series. A caller must also call
// useTheme(): that re-renders it on a theme switch, so it reads the
// new theme's colours and the chart redraws in them.
export function resolveColor(varName: string, fallback: string): string {
  if (typeof document === 'undefined') return fallback
  const v = getComputedStyle(document.documentElement).getPropertyValue(varName).trim()
  return v || fallback
}
