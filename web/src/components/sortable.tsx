import {
  Children,
  createContext,
  isValidElement,
  useContext,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent as ReactKeyboardEvent,
  type PointerEvent as ReactPointerEvent,
  type ReactNode,
  type TableHTMLAttributes,
} from 'react'

export type SortDir = 'asc' | 'desc'
export type SortGetter<T> = (r: T) => number | string | null | undefined
export type SortColumns<T> = Record<string, SortGetter<T>>

// useTableSort sorts rows client-side by one column at a time. A first
// click on a column sorts numbers largest first and text A→Z; a second
// click on the same column flips it. Rows with no value sort last
// either way. thProps(key) spreads straight onto a <Th>.
export function useTableSort<T>(
  rows: T[],
  columns: SortColumns<T>,
  initial?: { key: string; dir?: SortDir },
) {
  const [sortKey, setSortKey] = useState<string | null>(initial?.key ?? null)
  const [sortDir, setSortDir] = useState<SortDir>(initial?.dir ?? 'desc')

  const toggle = (key: string) => {
    if (key === sortKey) {
      setSortDir((d) => (d === 'asc' ? 'desc' : 'asc'))
      return
    }
    setSortKey(key)
    const get = columns[key]
    const sample = get ? rows.map(get).find((v) => v != null) : undefined
    setSortDir(typeof sample === 'number' ? 'desc' : 'asc')
  }

  const sortedRows = useMemo(() => {
    if (!sortKey) return rows
    const get = columns[sortKey]
    if (!get) return rows
    const sign = sortDir === 'asc' ? 1 : -1
    return [...rows].sort((a, b) => {
      const av = get(a)
      const bv = get(b)
      if (av == null && bv == null) return 0
      if (av == null) return 1
      if (bv == null) return -1
      if (typeof av === 'number' && typeof bv === 'number') return (av - bv) * sign
      return String(av).localeCompare(String(bv), undefined, { numeric: true }) * sign
    })
  }, [rows, sortKey, sortDir, columns])

  const thProps = (key: string) => ({
    sortKey: key,
    active: sortKey === key,
    dir: sortDir,
    onToggle: toggle,
  })

  return { sortedRows, sortKey, sortDir, toggle, thProps }
}

/* ----------------------------- Column resizing ----------------------------- */

// Narrowest a dragged column may get, and the least room the flexible
// column, which takes up whatever width the others leave, keeps.
const COL_MIN = 40
const FLEX_MIN = 64
const NUDGE = 8

type ResizeApi = {
  startDrag: (th: HTMLTableCellElement, e: ReactPointerEvent<HTMLElement>) => void
  nudge: (th: HTMLTableCellElement, delta: number) => void
  reset: () => void
}

const ResizeContext = createContext<ResizeApi | null>(null)

const storageKey = (id: string, cols: number) => `flowscope.table.${id}.${cols}`

// Saved as {w: widths, f: index of the flexible column}. A bare array
// (no flexible column saved) is read too.
type SavedWidths = { widths: number[]; flex: number | null }

function loadWidths(id: string, cols: number): SavedWidths | null {
  try {
    const raw = localStorage.getItem(storageKey(id, cols))
    if (!raw) return null
    const v: unknown = JSON.parse(raw)
    const o = (Array.isArray(v) ? { w: v } : v) as { w?: unknown; f?: unknown } | null
    const w = o?.w
    if (
      Array.isArray(w) &&
      w.length === cols &&
      w.every((x) => typeof x === 'number' && Number.isFinite(x) && x >= COL_MIN && x <= 4000)
    ) {
      const f = o?.f
      const flex = typeof f === 'number' && Number.isInteger(f) && f >= 0 && f < cols ? f : null
      return { widths: w as number[], flex }
    }
  } catch {
    // localStorage unavailable, or a value we did not write
  }
  return null
}

function saveWidths(id: string, widths: number[], flex: number | null) {
  try {
    localStorage.setItem(storageKey(id, widths.length), JSON.stringify({ w: widths, f: flex }))
  } catch {
    // localStorage unavailable: the widths last for this page view
  }
}

function clearWidths(id: string, cols: number) {
  try {
    localStorage.removeItem(storageKey(id, cols))
  } catch {
    // ignore
  }
}

// headerCells returns the cells of the table's last header row: the
// row whose cells sit over the columns.
function headerCells(table: HTMLTableElement): HTMLTableCellElement[] {
  const head = table.tHead
  if (!head || head.rows.length === 0) return []
  return Array.from(head.rows[head.rows.length - 1].cells)
}

// columnCount is the number of columns a table's header lays out, or 0
// when the header can't be resized column by column (no header, or a
// cell spanning columns).
function columnCount(table: HTMLTableElement): number {
  const cells = headerCells(table)
  return cells.some((c) => c.colSpan !== 1) ? 0 : cells.length
}

// DataTable is a <table> whose columns the operator can resize by
// dragging the right edge of a header cell rendered by <Th> (or with a
// <ColumnResizer />). Until the first drag the table lays itself out as
// before, its own <colgroup> included. The first drag fixes every column
// at its current width; from then on each column keeps the width it is
// given, one flexible column takes up the rest (at first the widest;
// never the one being resized), and the table scrolls sideways
// when the columns outgrow it. Widths persist in localStorage under id,
// per column count. Double-clicking a handle restores the automatic
// layout; with a handle focused, the arrow keys resize its column.
//
// The table sits in a sideways-scrolling wrapper. A table whose cells
// open menus or popovers that must overflow it passes scroll={false}.
export function DataTable({
  id,
  scroll = true,
  wrapperClassName,
  children,
  style,
  ...rest
}: {
  id: string
  scroll?: boolean
  wrapperClassName?: string
  children: ReactNode
} & TableHTMLAttributes<HTMLTableElement>) {
  const ref = useRef<HTMLTableElement>(null)
  const [cols, setCols] = useState(0)
  const [widths, setWidths] = useState<number[] | null>(null)
  // The column that takes up the slack; null means the widest.
  const [flex, setFlex] = useState<number | null>(null)
  const flexRef = useRef<number | null>(null)
  flexRef.current = flex
  // The latest widths, for the drag and key handlers, which outlive a
  // render.
  const widthsRef = useRef<number[] | null>(null)
  widthsRef.current = widths
  const colsRef = useRef(0)
  colsRef.current = cols

  // Count the columns after every render: a table can add or drop one.
  // On a change, take up the widths saved for the new count, if any.
  useLayoutEffect(() => {
    const table = ref.current
    if (!table) return
    const n = columnCount(table)
    if (n !== colsRef.current) {
      colsRef.current = n
      setCols(n)
      const saved = n > 0 ? loadWidths(id, n) : null
      setWidths(saved?.widths ?? null)
      setFlex(saved?.flex ?? null)
    }
  })

  const api = useMemo<ResizeApi | null>(() => {
    if (cols === 0) return null
    const measure = (): number[] | null => {
      const table = ref.current
      if (!table || columnCount(table) !== colsRef.current) return null
      return headerCells(table).map((c) =>
        Math.max(COL_MIN, Math.round(c.getBoundingClientRect().width)),
      )
    }
    // Keep the slack off the column being resized: when it is the
    // flexible one, hand that role to the widest of the others.
    const pickFlex = (base: number[], i: number): number => {
      let f = flexRef.current ?? widestColumn(base, -1)
      if (f === i) f = widestColumn(base, i)
      flexRef.current = f
      setFlex(f)
      return f
    }
    const set = (i: number, w: number) => {
      setWidths((prev) => {
        if (!prev || prev[i] === w) return prev
        const next = prev.slice()
        next[i] = w
        return next
      })
    }
    return {
      startDrag(th, e) {
        if (e.button !== 0) return
        const base = widthsRef.current ?? measure()
        const i = th.cellIndex
        if (!base || i < 0 || i >= base.length) return
        e.preventDefault()
        e.stopPropagation()
        const handle = e.currentTarget
        handle.setPointerCapture(e.pointerId)
        pickFlex(base, i)
        setWidths(base)
        const startX = e.clientX
        const startW = base[i]
        const onMove = (ev: PointerEvent) => {
          set(i, Math.max(COL_MIN, Math.round(startW + ev.clientX - startX)))
        }
        const onUp = () => {
          handle.removeEventListener('pointermove', onMove)
          handle.removeEventListener('pointerup', onUp)
          handle.removeEventListener('pointercancel', onUp)
          document.body.classList.remove('col-resizing')
          // The last move's width is in state by the next frame.
          requestAnimationFrame(() => {
            if (widthsRef.current) saveWidths(id, widthsRef.current, flexRef.current)
          })
        }
        handle.addEventListener('pointermove', onMove)
        handle.addEventListener('pointerup', onUp)
        handle.addEventListener('pointercancel', onUp)
        document.body.classList.add('col-resizing')
      },
      nudge(th, delta) {
        const base = widthsRef.current ?? measure()
        const i = th.cellIndex
        if (!base || i < 0 || i >= base.length) return
        const f = pickFlex(base, i)
        const next = base.slice()
        next[i] = Math.max(COL_MIN, base[i] + delta)
        setWidths(next)
        saveWidths(id, next, f)
      },
      reset() {
        setWidths(null)
        setFlex(null)
        clearWidths(id, colsRef.current)
      },
    }
  }, [cols, id])

  // Rendering the children through one array keeps their keys the same
  // whether or not their own <colgroup> is swapped for the widths, so
  // nothing remounts mid-drag.
  const kids = Children.toArray(children)
  const sized = widths !== null && widths.length === cols
  let tableStyle = style
  let body = kids
  const flexIdx = sized ? (flex !== null && flex < widths.length ? flex : widestColumn(widths, -1)) : -1
  if (sized) {
    const fixed = widths.reduce((a, b, i) => (i === flexIdx ? a : a + b), 0)
    tableStyle = { ...style, tableLayout: 'fixed', width: `max(100%, ${fixed + FLEX_MIN}px)` }
    body = kids.filter((c) => !(isValidElement(c) && c.type === 'colgroup'))
  }
  const testId = (rest as { 'data-testid'?: string })['data-testid'] ?? `table-${id}`
  return (
    <div className={`${scroll ? 'overflow-x-auto' : ''} ${wrapperClassName ?? ''}`.trim() || undefined}>
      <table {...rest} ref={ref} style={tableStyle} data-testid={testId}>
        {sized && (
          <colgroup key="fs-widths">
            {widths.map((w, i) => (
              <col key={i} style={i === flexIdx ? undefined : { width: `${w}px` }} />
            ))}
          </colgroup>
        )}
        <ResizeContext.Provider value={api}>{body}</ResizeContext.Provider>
      </table>
    </div>
  )
}

// widestColumn returns the index of the widest column other than skip.
function widestColumn(widths: number[], skip: number): number {
  let best = -1
  widths.forEach((w, i) => {
    if (i !== skip && (best < 0 || w > widths[best])) best = i
  })
  return best < 0 ? widths.length - 1 : best
}

// ColumnResizer is the drag handle on a header cell's right edge. <Th>
// renders one; a header cell built by hand adds it, with the
// th-resizable class on the cell. Outside a DataTable it renders
// nothing.
export function ColumnResizer() {
  const api = useContext(ResizeContext)
  if (!api) return null
  const cell = (el: HTMLElement) => el.closest('th') as HTMLTableCellElement | null
  return (
    <span
      role="separator"
      aria-orientation="vertical"
      aria-label="Resize column (double-click to reset)"
      tabIndex={0}
      className="th-resize"
      data-testid="col-resize"
      onPointerDown={(e) => {
        const th = cell(e.currentTarget)
        if (th) api.startDrag(th, e)
      }}
      onClick={(e) => e.stopPropagation()}
      onDoubleClick={(e) => {
        e.stopPropagation()
        api.reset()
      }}
      onKeyDown={(e: ReactKeyboardEvent<HTMLElement>) => {
        if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return
        e.preventDefault()
        const th = cell(e.currentTarget)
        if (th) api.nudge(th, (e.key === 'ArrowLeft' ? -1 : 1) * (e.shiftKey ? NUDGE * 4 : NUDGE))
      }}
    />
  )
}

// useResizable reports whether the nearest DataTable can resize its
// columns: header cells built by hand add th-resizable when it does.
export function useResizable(): boolean {
  return useContext(ResizeContext) !== null
}

/* ----------------------------- Header cell ----------------------------- */

// Th is a header cell. Given sortKey and onToggle it is a sort button
// (data-testid sort-<sortKey>); inside a DataTable it also carries a
// resize handle.
export function Th({
  sortKey,
  active,
  dir,
  onToggle,
  align,
  title,
  children,
}: {
  sortKey?: string
  active?: boolean
  dir?: SortDir
  onToggle?: (k: string) => void
  align?: 'r'
  title?: string
  children?: ReactNode
}) {
  const resizable = useResizable()
  const sortable = sortKey != null && onToggle != null
  const className =
    [align === 'r' ? 'r' : '', resizable ? 'th-resizable' : ''].filter(Boolean).join(' ') ||
    undefined
  if (!sortable) {
    return (
      <th className={className} title={title}>
        {children}
        <ColumnResizer />
      </th>
    )
  }
  return (
    <th
      className={className}
      title={title}
      aria-sort={active ? (dir === 'asc' ? 'ascending' : 'descending') : 'none'}
    >
      <button
        type="button"
        onClick={() => onToggle!(sortKey!)}
        data-testid={`sort-${sortKey}`}
        className={`th-sort ${align === 'r' ? 'th-sort-r' : ''} ${active ? 'is-active' : ''}`}
      >
        <span>{children}</span>
        <span className="th-arrow" aria-hidden>
          {active ? (dir === 'asc' ? '▲' : '▼') : '↕'}
        </span>
      </button>
      <ColumnResizer />
    </th>
  )
}
