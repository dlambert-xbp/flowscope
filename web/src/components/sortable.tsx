import {
  Children,
  createContext,
  isValidElement,
  useContext,
  useEffect,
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

// COL_MIN is the narrowest a column may be dragged to: the cell padding,
// the sort arrow and a letter or two of the label. A column that is
// already narrower (a checkbox column) may keep the width it has.
export const COL_MIN = 56
// COL_MAX is the widest a column may be dragged or saved.
export const COL_MAX = 4000
// FIT_MAX is the widest a double-click fits a column to its content.
export const FIT_MAX = 640
// SAVED_MIN is the narrowest a saved width is read as: widths written
// when the minimum was smaller are kept, anything below this is raised.
const SAVED_MIN = 16
const NUDGE = 8

// clampWidth holds w between min and max.
export function clampWidth(w: number, min = COL_MIN, max = COL_MAX): number {
  return Math.min(max, Math.max(min, w))
}

// dragWidth is the width of a column that was startW wide once the
// pointer has moved dx pixels: startW + dx in whole pixels, never under
// COL_MIN (or under startW, for a column that began narrower than
// that), never over COL_MAX.
export function dragWidth(startW: number, dx: number): number {
  return Math.round(clampWidth(startW + dx, Math.min(COL_MIN, startW)))
}

// withWidth returns widths with column i set to w: a new array, or the
// same one when nothing changes.
export function withWidth(widths: number[], i: number, w: number): number[] {
  if (i < 0 || i >= widths.length || widths[i] === w) return widths
  const next = widths.slice()
  next[i] = w
  return next
}

// fitWidth is the width a double-click gives a column whose content is
// natural pixels wide.
export function fitWidth(natural: number): number {
  return clampWidth(Math.ceil(natural), COL_MIN, FIT_MAX)
}

// tableMinWidth is the narrowest a table with these column widths may
// be: every column at its width, the last one at last when given (a
// pinned action column has a width of its own). A container wider than
// this leaves the rest to the last column.
export function tableMinWidth(widths: number[], last?: number): number {
  const n = widths.length
  if (n === 0) return 0
  let sum = last ?? widths[n - 1]
  for (let i = 0; i < n - 1; i++) sum += widths[i]
  return Math.round(sum * 100) / 100
}

// parseSavedWidths reads what saveWidths wrote for a table of cols
// columns: {w: widths, f: index of the last column}. Anything else is
// null, and the table lays itself out: another column count, a value
// that is not a positive number, text that is not JSON, and widths
// saved when another column took up the slack (f is some other column
// or missing, or the value is a bare array). That column was the
// widest; the width saved for it was measured once and never drawn,
// so fixing it there now would open a table that used to fit wider
// than its container.
export function parseSavedWidths(raw: string | null | undefined, cols: number): number[] | null {
  if (!raw || cols <= 0) return null
  let v: unknown
  try {
    v = JSON.parse(raw)
  } catch {
    return null
  }
  if (v === null || typeof v !== 'object' || Array.isArray(v)) return null
  const { w, f } = v as { w?: unknown; f?: unknown }
  if (f !== cols - 1) return null
  if (!Array.isArray(w) || w.length !== cols) return null
  if (!w.every((x) => typeof x === 'number' && Number.isFinite(x) && x > 0)) return null
  return (w as number[]).map((x) => clampWidth(x, SAVED_MIN, COL_MAX))
}

// What a click on a row must not land on for the row to take it.
const ROW_CONTROLS =
  'a, button, input, select, textarea, label, summary, [role="button"], [role="separator"], [contenteditable="true"]'

// isRowClick tells a click a row should act on (open its chart, its
// drawer) from one that belongs to something else: a control inside
// the row (a filter value, a link, the row's own action button), a
// click with a modifier or another button, the end of a text
// selection in the row, or a click a handler has already dealt with.
export function isRowClick(e: {
  target: EventTarget | null
  currentTarget: EventTarget | null
  button: number
  metaKey: boolean
  ctrlKey: boolean
  shiftKey: boolean
  altKey: boolean
  defaultPrevented: boolean
}): boolean {
  if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return false
  if (e.defaultPrevented) return false
  const row = e.currentTarget
  const target = e.target
  if (!(row instanceof Element) || !(target instanceof Element)) return false
  const control = target.closest(ROW_CONTROLS)
  if (control && control !== row && row.contains(control)) return false
  const sel = typeof window !== 'undefined' && window.getSelection ? window.getSelection() : null
  if (sel && !sel.isCollapsed && sel.toString().trim() !== '' && row.contains(sel.anchorNode)) {
    return false
  }
  return true
}

type ResizeApi = {
  startDrag: (th: HTMLTableCellElement, e: ReactPointerEvent<HTMLElement>) => void
  nudge: (th: HTMLTableCellElement, delta: number) => void
  fit: (th: HTMLTableCellElement) => void
  reset: () => void
}

const ResizeContext = createContext<ResizeApi | null>(null)

const storageKey = (id: string, cols: number) => `flowscope.table.${id}.${cols}`

function loadWidths(id: string, cols: number): number[] | null {
  try {
    return parseSavedWidths(localStorage.getItem(storageKey(id, cols)), cols)
  } catch {
    // localStorage unavailable
    return null
  }
}

// Saved as {w: widths, f: index of the last column}: f is what a build
// from before the last column always took the slack reads as the
// column that does, so its tables open the same from these widths,
// and what parseSavedWidths tells these widths from that build's by.
function saveWidths(id: string, widths: number[]) {
  try {
    localStorage.setItem(
      storageKey(id, widths.length),
      JSON.stringify({ w: widths, f: widths.length - 1 }),
    )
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

// measureColumns reads the width every column is drawn at, to a
// hundredth of a pixel and rounded down, so that fixing the columns at
// these widths moves nothing and never adds up to more than the table.
// Null when the table is not laid out (hidden, or not in a browser).
function measureColumns(table: HTMLTableElement): number[] | null {
  const widths = headerCells(table).map(
    (c) => Math.floor(c.getBoundingClientRect().width * 100) / 100,
  )
  return widths.length > 0 && widths.every((w) => w > 0) ? widths : null
}

// holdScroll notes how far every ancestor of el is scrolled and returns
// what scrolls them back there. A layout read while the table is
// narrower or shorter than it is drawn can pull a scroll position in
// to fit; this undoes it.
function holdScroll(el: Element): () => void {
  const held: Array<[Element, number, number]> = []
  for (let p = el.parentElement; p; p = p.parentElement) {
    if (p.scrollLeft !== 0 || p.scrollTop !== 0) held.push([p, p.scrollLeft, p.scrollTop])
  }
  return () => {
    for (const [p, left, top] of held) {
      if (p.scrollLeft !== left) p.scrollLeft = left
      if (p.scrollTop !== top) p.scrollTop = top
    }
  }
}

// naturalWidth measures how wide column i's content is: its header and
// every row now in the table, each on one line, padding included. The
// table is switched to the automatic layout at its content's width for
// the reading and put back before the browser paints. Rows that span
// columns (an open chart) are left out: they are not column content.
// Whatever was scrolled, the wrapper or the page, stays where it was.
function naturalWidth(table: HTMLTableElement, i: number): number | null {
  const cell = headerCells(table)[i]
  if (!cell) return null
  const undo: Array<() => void> = []
  const set = (el: HTMLElement, prop: string, value: string) => {
    const prev = el.style.getPropertyValue(prop)
    const prio = el.style.getPropertyPriority(prop)
    el.style.setProperty(prop, value, 'important')
    undo.push(() => {
      if (prev) el.style.setProperty(prop, prev, prio)
      else el.style.removeProperty(prop)
    })
  }
  const hadSized = table.classList.contains('fs-sized')
  // fs-sized keeps every cell on one line (index.css).
  if (!hadSized) table.classList.add('fs-sized')
  const restoreScroll = holdScroll(table)
  let w = 0
  try {
    set(table, 'table-layout', 'auto')
    set(table, 'width', 'max-content')
    set(table, 'min-width', '0')
    for (const group of Array.from(table.children)) {
      if (group.tagName !== 'COLGROUP') continue
      for (const col of Array.from(group.children)) set(col as HTMLElement, 'width', 'auto')
    }
    for (const body of Array.from(table.tBodies)) {
      for (const row of Array.from(body.rows)) {
        for (const td of Array.from(row.cells)) {
          if (td.colSpan !== 1) set(td, 'display', 'none')
        }
      }
    }
    w = cell.getBoundingClientRect().width
  } finally {
    for (let k = undo.length - 1; k >= 0; k--) undo[k]()
    if (!hadSized) table.classList.remove('fs-sized')
    restoreScroll()
  }
  return w > 0 ? w : null
}

// DataTable is a <table> whose columns the operator can resize by
// dragging the right edge of a header cell rendered by <Th> (or with a
// <ColumnResizer />). Until a column is first resized the table lays
// itself out as before, its own <colgroup> included. The first resize
// fixes every column at the width it is drawn at, so nothing moves.
// From then on a drag changes that one column, by exactly as far as
// the pointer moved: the columns to its right shift, the table grows
// or shrinks with it and scrolls sideways once it is wider than its
// container. While the columns add up to less than the container the
// last column takes the rest (it has no handle of its own); no other
// column's width ever changes. A column narrowed while the wrapper is
// scrolled sideways still follows the pointer: the wrapper keeps its
// scroll width until the drag ends. Widths persist in localStorage
// under id, per column count.
//
// On a handle: double-click fits the column to its content (header and
// the rows now shown, up to FIT_MAX); Alt + double-click puts every
// column back to the automatic layout and forgets the saved widths;
// Escape during a drag undoes it. With a handle focused, ← → resize
// its column (Shift for bigger steps), Enter fits it, Delete resets
// all.
//
// pinLast pins the last column — a row's action button — to the right
// edge of the scrolling wrapper, header cell included, so it stays in
// view however wide the table is. Its value is that column's width in
// pixels once the columns are fixed (the same as in the table's own
// <colgroup>). The pinned cells are opaque and follow the row's
// background: rows of a pinned table hover with hover:bg-surface and
// mark a highlighted row with bg-accent-wash (see .fs-pin in
// index.css).
//
// wrapCells lets cell text wrap once the columns are fixed, for tables
// of prose; by default a fixed column's cells stay on one line and end
// in an ellipsis.
//
// The table sits in a sideways-scrolling wrapper (data-testid
// <table's testid>-scroll). A table whose cells open menus or popovers
// that must overflow it passes scroll={false}.
export function DataTable({
  id,
  scroll = true,
  pinLast,
  wrapCells = false,
  wrapperClassName,
  className,
  children,
  style,
  ...rest
}: {
  id: string
  scroll?: boolean
  pinLast?: number
  wrapCells?: boolean
  wrapperClassName?: string
  children: ReactNode
} & TableHTMLAttributes<HTMLTableElement>) {
  const ref = useRef<HTMLTableElement>(null)
  const wrapRef = useRef<HTMLDivElement>(null)
  const [cols, setCols] = useState(0)
  const [widths, setWidths] = useState<number[] | null>(null)
  // The latest widths, for the drag and key handlers, which outlive a
  // render.
  const widthsRef = useRef<number[] | null>(null)
  widthsRef.current = widths
  const colsRef = useRef(0)
  colsRef.current = cols
  // Ends the drag in progress, if any. Only the pointer handlers and
  // the unmount effect touch it.
  const endDrag = useRef<((commit: boolean) => void) | null>(null)

  // Count the columns after every render: a table can add or drop one.
  // On a change, take up the widths saved for the new count, if any.
  useLayoutEffect(() => {
    const table = ref.current
    if (!table) return
    const n = columnCount(table)
    if (n !== colsRef.current) {
      colsRef.current = n
      setCols(n)
      setWidths(n > 0 ? loadWidths(id, n) : null)
    }
  })

  // A table taken off the page mid-drag still lets go of the pointer
  // and the page-wide resize cursor.
  useEffect(() => () => endDrag.current?.(true), [])

  // Mark the wrapper while the table is wider than it, which is when
  // the pinned column sits over other cells and wants its hairline.
  const pinned = pinLast != null
  useEffect(() => {
    const wrap = wrapRef.current
    const table = ref.current
    if (!pinned || !wrap || !table || typeof ResizeObserver === 'undefined') return
    const update = () => {
      wrap.toggleAttribute('data-fs-overflow', wrap.scrollWidth > wrap.clientWidth + 1)
    }
    const ro = new ResizeObserver(update)
    ro.observe(wrap)
    ro.observe(table)
    update()
    return () => ro.disconnect()
  }, [pinned])

  const api = useMemo<ResizeApi | null>(() => {
    if (cols === 0) return null
    // The widths to resize from: the fixed ones, or the ones the
    // automatic layout drew. Null when they can't be read or the header
    // no longer matches.
    const current = (): number[] | null => {
      if (widthsRef.current) return widthsRef.current
      const table = ref.current
      if (!table || columnCount(table) !== colsRef.current) return null
      const m = measureColumns(table)
      return m && m.length === colsRef.current ? m : null
    }
    // The last column takes the slack and has no width of its own to
    // set, so it is not resizable.
    const column = (th: HTMLTableCellElement, base: number[] | null): number => {
      const i = th.cellIndex
      return base && i >= 0 && i < base.length - 1 ? i : -1
    }
    const commit = (next: number[]) => {
      widthsRef.current = next
      setWidths(next)
      saveWidths(id, next)
    }
    return {
      startDrag(th, e) {
        if (e.button !== 0) return
        const before = widthsRef.current
        const base = current()
        const i = column(th, base)
        if (!base || i < 0) return
        // No text selection, no focus change, and not a press on the
        // sort button under the handle's edge.
        e.preventDefault()
        e.stopPropagation()
        endDrag.current?.(true)
        const handle = e.currentTarget
        const pointerId = e.pointerId
        try {
          handle.setPointerCapture(pointerId)
        } catch {
          // No capture (a synthetic event): the window listeners below
          // still follow the pointer.
        }
        // A wrapper scrolled sideways keeps its scroll width for the
        // length of the drag: were it to shrink with the column, the
        // browser would pull the scroll position in by as much and the
        // handle would stay put under a pointer that had moved. An
        // empty block as wide as the wrapper's content holds it; the
        // wrapper settles when the drag ends.
        const wrap = wrapRef.current
        let hold: HTMLDivElement | null = null
        if (wrap && wrap.scrollLeft > 0) {
          hold = document.createElement('div')
          hold.setAttribute('data-fs-hold', '')
          hold.setAttribute('aria-hidden', 'true')
          hold.style.cssText = `width:${wrap.scrollWidth}px;height:0;pointer-events:none`
          wrap.appendChild(hold)
        }
        const startX = e.clientX
        const startW = base[i]
        let latest: number[] | null = null
        const onMove = (ev: PointerEvent) => {
          if (ev.pointerId !== pointerId) return
          // A press that has not moved fixes nothing.
          if (!latest && ev.clientX === startX) return
          const next = withWidth(latest ?? base, i, dragWidth(startW, ev.clientX - startX))
          if (next === latest) return
          latest = next
          setWidths(next)
        }
        const end = (keep: boolean) => {
          window.removeEventListener('pointermove', onMove)
          window.removeEventListener('pointerup', onUp)
          window.removeEventListener('pointercancel', onUp)
          window.removeEventListener('keydown', onKey, true)
          handle.removeEventListener('lostpointercapture', onLost)
          try {
            if (handle.hasPointerCapture(pointerId)) handle.releasePointerCapture(pointerId)
          } catch {
            // already released, or the handle is gone
          }
          handle.classList.remove('is-dragging')
          document.body.classList.remove('col-resizing')
          if (endDrag.current === end) endDrag.current = null
          if (latest) {
            if (keep) saveWidths(id, latest)
            else setWidths(before)
          }
          if (hold) {
            hold.remove()
            hold = null
            // The table may fit its wrapper now without having changed
            // size since the block went: the observer would not say so.
            if (wrap && wrap.hasAttribute('data-fs-overflow')) {
              wrap.toggleAttribute('data-fs-overflow', wrap.scrollWidth > wrap.clientWidth + 1)
            }
          }
        }
        const onUp = (ev: PointerEvent) => {
          if (ev.pointerId === pointerId) end(true)
        }
        const onLost = () => end(true)
        const onKey = (ev: KeyboardEvent) => {
          if (ev.key !== 'Escape') return
          ev.preventDefault()
          ev.stopPropagation()
          end(false)
        }
        // On the window, not the handle: a captured pointer's events
        // bubble here, and so do an uncaptured one's if the capture is
        // lost or the handle is re-rendered away mid-drag.
        window.addEventListener('pointermove', onMove)
        window.addEventListener('pointerup', onUp)
        window.addEventListener('pointercancel', onUp)
        window.addEventListener('keydown', onKey, true)
        handle.addEventListener('lostpointercapture', onLost)
        handle.classList.add('is-dragging')
        document.body.classList.add('col-resizing')
        endDrag.current = end
      },
      nudge(th, delta) {
        const base = current()
        const i = column(th, base)
        if (!base || i < 0) return
        const next = withWidth(base, i, dragWidth(base[i], delta))
        if (next !== base) commit(next)
      },
      fit(th) {
        const table = ref.current
        const base = current()
        const i = column(th, base)
        if (!table || !base || i < 0) return
        const natural = naturalWidth(table, i)
        if (natural === null) return
        const next = withWidth(base, i, fitWidth(natural))
        if (next !== base || !widthsRef.current) commit(next)
      },
      reset() {
        endDrag.current?.(false)
        widthsRef.current = null
        setWidths(null)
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
  if (sized) {
    tableStyle = {
      ...style,
      tableLayout: 'fixed',
      width: `max(100%, ${tableMinWidth(widths, pinLast)}px)`,
    }
    body = kids.filter((c) => !(isValidElement(c) && c.type === 'colgroup'))
  }
  const testId = (rest as { 'data-testid'?: string })['data-testid'] ?? `table-${id}`
  const tableClass =
    [
      className,
      sized ? 'fs-sized' : '',
      sized && wrapCells ? 'fs-wrap' : '',
      pinned ? 'fs-pin' : '',
    ]
      .filter(Boolean)
      .join(' ') || undefined
  return (
    <div
      ref={wrapRef}
      data-testid={`${testId}-scroll`}
      className={`${scroll ? 'overflow-x-auto' : ''} ${wrapperClassName ?? ''}`.trim() || undefined}
    >
      <table {...rest} ref={ref} className={tableClass} style={tableStyle} data-testid={testId}>
        {sized && (
          <colgroup key="fs-widths">
            {widths.map((w, i) => (
              // The last column has no width: it is as wide as the
              // table leaves it, never less than tableMinWidth allows.
              <col key={i} style={i === widths.length - 1 ? undefined : { width: `${w}px` }} />
            ))}
          </colgroup>
        )}
        <ResizeContext.Provider value={api}>{body}</ResizeContext.Provider>
      </table>
    </div>
  )
}

// ColumnResizer is the drag handle on a header cell's right edge. <Th>
// renders one; a header cell built by hand adds it, with the
// th-resizable class on the cell. name is the column's, for the
// handle's data-testid (col-resize-<name>); without one the handle is
// col-resize-<column index>. Outside a DataTable it renders nothing.
export function ColumnResizer({ name }: { name?: string }) {
  const api = useContext(ResizeContext)
  const ref = useRef<HTMLSpanElement>(null)
  useLayoutEffect(() => {
    const el = ref.current
    if (!el || name != null) return
    const th = el.closest('th')
    if (th) el.setAttribute('data-testid', `col-resize-${th.cellIndex}`)
  })
  if (!api) return null
  const cell = (el: HTMLElement) => el.closest('th') as HTMLTableCellElement | null
  return (
    <span
      ref={ref}
      role="separator"
      aria-orientation="vertical"
      aria-label="Resize column"
      title="Drag to resize · double-click to fit · Alt + double-click to reset all columns"
      tabIndex={0}
      className="th-resize"
      data-testid={name != null ? `col-resize-${name}` : undefined}
      onPointerDown={(e) => {
        const th = cell(e.currentTarget)
        if (th) api.startDrag(th, e)
      }}
      onClick={(e) => e.stopPropagation()}
      onDoubleClick={(e) => {
        e.stopPropagation()
        if (e.altKey) {
          api.reset()
          return
        }
        const th = cell(e.currentTarget)
        if (th) api.fit(th)
      }}
      onKeyDown={(e: ReactKeyboardEvent<HTMLElement>) => {
        const th = cell(e.currentTarget)
        if (!th) return
        if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
          e.preventDefault()
          api.nudge(th, (e.key === 'ArrowLeft' ? -1 : 1) * (e.shiftKey ? NUDGE * 4 : NUDGE))
        } else if (e.key === 'Enter') {
          e.preventDefault()
          api.fit(th)
        } else if (e.key === 'Delete') {
          e.preventDefault()
          api.reset()
        }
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
// resize handle (data-testid col-resize-<sortKey>, or
// col-resize-<column index> without a sort key).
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
        {children != null && <span className="th-label">{children}</span>}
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
      <ColumnResizer name={sortKey} />
    </th>
  )
}
