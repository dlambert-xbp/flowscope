// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, renderHook, screen } from '@testing-library/react'
import type { ReactNode } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  COL_MAX,
  COL_MIN,
  DataTable,
  FIT_MAX,
  Th,
  clampWidth,
  dragWidth,
  fitWidth,
  isRowClick,
  parseSavedWidths,
  tableMinWidth,
  useTableSort,
  withWidth,
  type SortColumns,
} from './sortable'

afterEach(() => {
  cleanup()
  localStorage.clear()
})

type Row = { name: string; bytes: number | null }

const rows: Row[] = [
  { name: 'bravo', bytes: 2 },
  { name: 'alpha', bytes: 10 },
  { name: 'charlie', bytes: null },
]

const columns: SortColumns<Row> = {
  name: (r) => r.name,
  bytes: (r) => r.bytes,
}

const names = (rs: Row[]) => rs.map((r) => r.name)

describe('useTableSort', () => {
  it('leaves the rows in the order given until a column is chosen', () => {
    const { result } = renderHook(() => useTableSort(rows, columns))
    expect(names(result.current.sortedRows)).toEqual(['bravo', 'alpha', 'charlie'])
    expect(result.current.sortKey).toBeNull()
  })

  it('sorts numbers largest first on the first click and flips on the second', () => {
    const { result } = renderHook(() => useTableSort(rows, columns))
    act(() => result.current.toggle('bytes'))
    expect(result.current.sortDir).toBe('desc')
    expect(names(result.current.sortedRows)).toEqual(['alpha', 'bravo', 'charlie'])
    act(() => result.current.toggle('bytes'))
    expect(result.current.sortDir).toBe('asc')
    // The row with no value stays last either way.
    expect(names(result.current.sortedRows)).toEqual(['bravo', 'alpha', 'charlie'])
  })

  it('sorts text A to Z on the first click', () => {
    const { result } = renderHook(() => useTableSort(rows, columns))
    act(() => result.current.toggle('name'))
    expect(result.current.sortDir).toBe('asc')
    expect(names(result.current.sortedRows)).toEqual(['alpha', 'bravo', 'charlie'])
  })

  it('starts from the given column and direction', () => {
    const { result } = renderHook(() => useTableSort(rows, columns, { key: 'name', dir: 'desc' }))
    expect(names(result.current.sortedRows)).toEqual(['charlie', 'bravo', 'alpha'])
    expect(result.current.thProps('name')).toEqual({
      sortKey: 'name',
      active: true,
      dir: 'desc',
      onToggle: result.current.toggle,
    })
    expect(result.current.thProps('bytes').active).toBe(false)
  })
})

describe('Th', () => {
  function renderHeader(cell: ReactNode): HTMLTableCellElement {
    const { container } = render(
      <table>
        <thead>
          <tr>{cell}</tr>
        </thead>
      </table>,
    )
    return container.querySelector('th') as HTMLTableCellElement
  }

  it('is a plain header cell without a sort key', () => {
    const th = renderHeader(<Th title="Device name">Name</Th>)
    expect(th.textContent).toBe('Name')
    expect(th.getAttribute('title')).toBe('Device name')
    expect(th.getAttribute('aria-sort')).toBeNull()
    expect(th.querySelector('button')).toBeNull()
  })

  it('is a sort button that reports its key when clicked', () => {
    const onToggle = vi.fn()
    const th = renderHeader(
      <Th sortKey="bytes" active={false} dir="desc" onToggle={onToggle}>
        Bytes
      </Th>,
    )
    expect(th.getAttribute('aria-sort')).toBe('none')
    expect(th.textContent).toBe('Bytes↕')
    fireEvent.click(screen.getByTestId('sort-bytes'))
    expect(onToggle).toHaveBeenCalledTimes(1)
    expect(onToggle).toHaveBeenCalledWith('bytes')
  })

  it('shows which way the active column is sorted', () => {
    const th = renderHeader(
      <Th sortKey="bytes" active dir="asc" onToggle={() => {}}>
        Bytes
      </Th>,
    )
    expect(th.getAttribute('aria-sort')).toBe('ascending')
    expect(th.textContent).toBe('Bytes▲')
    expect(screen.getByTestId('sort-bytes').className.split(' ')).toContain('is-active')
  })

  it('has no resize handle outside a DataTable', () => {
    const th = renderHeader(
      <Th sortKey="bytes" active dir="desc" onToggle={() => {}}>
        Bytes
      </Th>,
    )
    expect(th.getAttribute('aria-sort')).toBe('descending')
    expect(th.textContent).toBe('Bytes▼')
    expect(th.querySelector('[data-testid^="col-resize"]')).toBeNull()
  })
})

describe('column width maths', () => {
  it('has the limits the expectations below are worked from', () => {
    expect(COL_MIN).toBe(56)
    expect(COL_MAX).toBe(4000)
    expect(FIT_MAX).toBe(640)
  })

  it('clamps a width between a minimum and a maximum', () => {
    expect(clampWidth(100)).toBe(100)
    expect(clampWidth(10)).toBe(56)
    expect(clampWidth(5000)).toBe(4000)
    expect(clampWidth(10, 16)).toBe(16)
    expect(clampWidth(900, 56, 640)).toBe(640)
  })

  it('moves a dragged column by exactly the pointer delta, in whole pixels', () => {
    expect(dragWidth(100, 90)).toBe(190)
    expect(dragWidth(190, -90)).toBe(100)
    // 100.4 + 0.2 = 100.6, drawn at 101.
    expect(dragWidth(100.4, 0.2)).toBe(101)
  })

  it('stops a drag at the minimum and the maximum', () => {
    expect(dragWidth(100, -90)).toBe(56)
    expect(dragWidth(100, 99999)).toBe(4000)
  })

  it('lets a column that began under the minimum keep its width, not shrink further', () => {
    expect(dragWidth(37, -20)).toBe(37)
    expect(dragWidth(37, 30)).toBe(67)
  })

  it('sets one column and leaves the others, and the array given, alone', () => {
    const widths = [100, 120, 80]
    const next = withWidth(widths, 1, 150)
    expect(next).toEqual([100, 150, 80])
    expect(widths).toEqual([100, 120, 80])
    // Nothing to change: the same array, so no re-render.
    expect(withWidth(widths, 1, 120)).toBe(widths)
    expect(withWidth(widths, 3, 50)).toBe(widths)
    expect(withWidth(widths, -1, 50)).toBe(widths)
  })

  it('fits a column to its content, within the minimum and the fit cap', () => {
    expect(fitWidth(123.2)).toBe(124)
    expect(fitWidth(10)).toBe(56)
    expect(fitWidth(900)).toBe(640)
  })

  it('adds the columns up to the least width the table may have', () => {
    expect(tableMinWidth([100, 120, 80])).toBe(300)
    // A pinned last column counts at its own width, not the saved one.
    expect(tableMinWidth([100, 120, 80], 92)).toBe(312)
    expect(tableMinWidth([50.25, 60.5, 70])).toBe(180.75)
    expect(tableMinWidth([])).toBe(0)
  })
})

describe('parseSavedWidths', () => {
  it('reads the saved object, which names the last column as the flexible one', () => {
    expect(parseSavedWidths('{"w":[100,120,80],"f":2}', 3)).toEqual([100, 120, 80])
  })

  it('ignores widths saved when another column took up the slack', () => {
    // The build before this one: f is the widest column, or missing,
    // and the width saved for that column was never drawn.
    expect(parseSavedWidths('{"w":[100,120,80],"f":1}', 3)).toBeNull()
    expect(parseSavedWidths('{"w":[100,120,80],"f":0}', 3)).toBeNull()
    expect(parseSavedWidths('{"w":[100,120,80],"f":null}', 3)).toBeNull()
    expect(parseSavedWidths('{"w":[100,120,80]}', 3)).toBeNull()
    // The first format, a bare array.
    expect(parseSavedWidths('[100,120,80]', 3)).toBeNull()
  })

  it('keeps widths under the minimum a drag stops at and pulls in the extremes', () => {
    expect(parseSavedWidths('{"w":[100,40,9000],"f":2}', 3)).toEqual([100, 40, 4000])
    expect(parseSavedWidths('{"w":[100,4,80],"f":2}', 3)).toEqual([100, 16, 80])
  })

  it('ignores anything else instead of throwing', () => {
    expect(parseSavedWidths(null, 3)).toBeNull()
    expect(parseSavedWidths('', 3)).toBeNull()
    expect(parseSavedWidths('not json', 3)).toBeNull()
    expect(parseSavedWidths('null', 3)).toBeNull()
    expect(parseSavedWidths('42', 3)).toBeNull()
    expect(parseSavedWidths('{"w":"nope","f":2}', 3)).toBeNull()
    expect(parseSavedWidths('{"w":[100,"x",80],"f":2}', 3)).toBeNull()
    expect(parseSavedWidths('{"w":[100,-5,80],"f":2}', 3)).toBeNull()
    expect(parseSavedWidths('{"w":[100,0,80],"f":2}', 3)).toBeNull()
    expect(parseSavedWidths('{"w":[100,1e999,80],"f":2}', 3)).toBeNull()
    // Saved for another column count.
    expect(parseSavedWidths('{"w":[100,120],"f":2}', 3)).toBeNull()
    expect(parseSavedWidths('{"w":[100,120,80],"f":2}', 4)).toBeNull()
    expect(parseSavedWidths('{"w":[],"f":-1}', 0)).toBeNull()
  })
})

describe('isRowClick', () => {
  function row() {
    const { container } = render(
      <div role="button">
        <table>
          <tbody>
            <tr>
              <td>
                <span data-testid="text">10.0.0.1</span>
              </td>
              <td>
                <button type="button">
                  <span data-testid="in-button">filter</span>
                </button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>,
    )
    return container.querySelector('tr') as HTMLTableRowElement
  }
  const click = (target: Element, currentTarget: Element, over: Partial<MouseEventInit> = {}) => ({
    target,
    currentTarget,
    button: 0,
    metaKey: false,
    ctrlKey: false,
    shiftKey: false,
    altKey: false,
    defaultPrevented: false,
    ...over,
  })

  it('takes a plain click on the row itself or on text in it', () => {
    const tr = row()
    expect(isRowClick(click(tr, tr))).toBe(true)
    // The role="button" around the table is outside the row: not the
    // row's control.
    expect(isRowClick(click(screen.getByTestId('text'), tr))).toBe(true)
  })

  it('leaves a click on a control inside the row to the control', () => {
    const tr = row()
    expect(isRowClick(click(screen.getByTestId('in-button'), tr))).toBe(false)
  })

  it('leaves modified and non-primary clicks alone', () => {
    const tr = row()
    const text = screen.getByTestId('text')
    expect(isRowClick(click(text, tr, { ctrlKey: true }))).toBe(false)
    expect(isRowClick(click(text, tr, { metaKey: true }))).toBe(false)
    expect(isRowClick(click(text, tr, { shiftKey: true }))).toBe(false)
    expect(isRowClick(click(text, tr, { altKey: true }))).toBe(false)
    expect(isRowClick(click(text, tr, { button: 1 }))).toBe(false)
  })

  it('leaves a click that was already handled alone', () => {
    const tr = row()
    expect(isRowClick({ ...click(screen.getByTestId('text'), tr), defaultPrevented: true })).toBe(
      false,
    )
  })
})

// pointer sends a pointer event jsdom can carry. jsdom has no
// PointerEvent, and the plain Event that fireEvent.pointerDown falls
// back to drops button, clientX and pointerId; a MouseEvent of the same
// type keeps the first two and pointerId is set on it.
function pointer(target: Element | Window, type: string, clientX: number) {
  const ev = new MouseEvent(type, { bubbles: true, cancelable: true, button: 0, clientX })
  Object.defineProperty(ev, 'pointerId', { value: 1 })
  fireEvent(target, ev)
}

describe('DataTable', () => {
  const KEY = 'flowscope.table.unit.3'
  const SAVED = '{"w":[100,120,80],"f":2}'

  function renderTable(props: { pinLast?: number } = {}) {
    const { container } = render(
      <DataTable id="unit" {...props}>
        <thead>
          <tr>
            <Th sortKey="a" active={false} dir="desc" onToggle={() => {}}>
              A
            </Th>
            <Th sortKey="b" active={false} dir="desc" onToggle={() => {}}>
              B
            </Th>
            <Th />
          </tr>
        </thead>
        <tbody>
          <tr>
            <td>1</td>
            <td>2</td>
            <td>go</td>
          </tr>
        </tbody>
      </DataTable>,
    )
    const colWidths = () =>
      Array.from(container.querySelectorAll('col')).map((c) => (c as HTMLElement).style.width)
    return { table: screen.getByTestId('table-unit'), colWidths }
  }

  it('lays itself out until a width is saved, in a scrolling wrapper', () => {
    const { table, colWidths } = renderTable()
    expect(colWidths()).toEqual([])
    expect(table.classList.contains('fs-sized')).toBe(false)
    expect(table.classList.contains('fs-pin')).toBe(false)
    expect(screen.getByTestId('table-unit-scroll').contains(table)).toBe(true)
  })

  it('names each handle after its sort key, or its column index', () => {
    renderTable()
    expect(screen.getByTestId('col-resize-a')).toBeTruthy()
    expect(screen.getByTestId('col-resize-b')).toBeTruthy()
    expect(screen.getByTestId('col-resize-2')).toBeTruthy()
  })

  it('fixes every column but the last at its saved width', () => {
    localStorage.setItem(KEY, SAVED)
    const { table, colWidths } = renderTable()
    // The last column has no width: it takes what the table leaves.
    expect(colWidths()).toEqual(['100px', '120px', ''])
    expect(table.classList.contains('fs-sized')).toBe(true)
  })

  it('lays itself out over widths an earlier build saved, and leaves them stored', () => {
    // f: 1 is that build's flexible column, the widest.
    localStorage.setItem(KEY, '{"w":[100,120,80],"f":1}')
    const { table, colWidths } = renderTable()
    expect(colWidths()).toEqual([])
    expect(table.classList.contains('fs-sized')).toBe(false)
    expect(localStorage.getItem(KEY)).toBe('{"w":[100,120,80],"f":1}')
  })

  it('ignores saved widths it cannot read', () => {
    localStorage.setItem(KEY, '{"w":"nope"}')
    const { table, colWidths } = renderTable()
    expect(colWidths()).toEqual([])
    expect(table.classList.contains('fs-sized')).toBe(false)
  })

  it('marks a table with a pinned last column', () => {
    const { table } = renderTable({ pinLast: 92 })
    expect(table.classList.contains('fs-pin')).toBe(true)
  })

  it('resizes the focused handle\'s column with the arrow keys and saves it', () => {
    localStorage.setItem(KEY, SAVED)
    const { colWidths } = renderTable()
    const handle = screen.getByTestId('col-resize-a')
    // One step is 8px.
    fireEvent.keyDown(handle, { key: 'ArrowRight' })
    expect(colWidths()).toEqual(['108px', '120px', ''])
    expect(localStorage.getItem(KEY)).toBe('{"w":[108,120,80],"f":2}')
    // With Shift, four steps: 108 - 32 = 76, then 76 - 32 stops at the
    // 56px minimum.
    fireEvent.keyDown(handle, { key: 'ArrowLeft', shiftKey: true })
    expect(colWidths()).toEqual(['76px', '120px', ''])
    fireEvent.keyDown(handle, { key: 'ArrowLeft', shiftKey: true })
    expect(colWidths()).toEqual(['56px', '120px', ''])
    expect(localStorage.getItem(KEY)).toBe('{"w":[56,120,80],"f":2}')
  })

  it('does not resize the last column, which takes the slack', () => {
    localStorage.setItem(KEY, SAVED)
    const { colWidths } = renderTable()
    fireEvent.keyDown(screen.getByTestId('col-resize-2'), { key: 'ArrowRight' })
    expect(colWidths()).toEqual(['100px', '120px', ''])
    expect(localStorage.getItem(KEY)).toBe(SAVED)
  })

  it('goes back to the automatic layout and forgets the widths on Delete', () => {
    localStorage.setItem(KEY, SAVED)
    const { table, colWidths } = renderTable()
    fireEvent.keyDown(screen.getByTestId('col-resize-b'), { key: 'Delete' })
    expect(colWidths()).toEqual([])
    expect(table.classList.contains('fs-sized')).toBe(false)
    expect(localStorage.getItem(KEY)).toBeNull()
  })

  it('fits a column on a double-click and keeps the wrapper where it was scrolled', () => {
    localStorage.setItem(KEY, SAVED)
    const { colWidths } = renderTable()
    const wrap = screen.getByTestId('table-unit-scroll')
    const handle = screen.getByTestId('col-resize-a')
    const th = handle.closest('th') as HTMLTableCellElement
    wrap.scrollLeft = 900
    // What a browser does while the column is measured: the table is
    // narrower for the reading, so the scroll position is pulled in.
    th.getBoundingClientRect = () => {
      wrap.scrollLeft = 100
      return { width: 150.2 } as DOMRect
    }
    fireEvent.doubleClick(handle)
    expect(wrap.scrollLeft).toBe(900)
    // 150.2px of content, rounded up.
    expect(colWidths()).toEqual(['151px', '120px', ''])
    expect(localStorage.getItem(KEY)).toBe('{"w":[151,120,80],"f":2}')
  })

  it('holds the scroll width of a wrapper scrolled sideways for the length of a drag', () => {
    localStorage.setItem(KEY, SAVED)
    const { colWidths } = renderTable()
    const wrap = screen.getByTestId('table-unit-scroll')
    const handle = screen.getByTestId('col-resize-a')
    Object.defineProperty(wrap, 'scrollWidth', { configurable: true, value: 2192 })
    wrap.scrollLeft = 1192
    pointer(handle, 'pointerdown', 500)
    const hold = wrap.querySelector('[data-fs-hold]') as HTMLElement
    expect(hold.style.width).toBe('2192px')
    // 30px to the left: 100 - 30.
    pointer(window, 'pointermove', 470)
    expect(colWidths()).toEqual(['70px', '120px', ''])
    expect(wrap.querySelector('[data-fs-hold]')).toBe(hold)
    pointer(window, 'pointerup', 470)
    expect(wrap.querySelector('[data-fs-hold]')).toBeNull()
    expect(localStorage.getItem(KEY)).toBe('{"w":[70,120,80],"f":2}')
  })

  it('adds nothing to a wrapper that is not scrolled', () => {
    localStorage.setItem(KEY, SAVED)
    const { colWidths } = renderTable()
    const wrap = screen.getByTestId('table-unit-scroll')
    const handle = screen.getByTestId('col-resize-a')
    pointer(handle, 'pointerdown', 500)
    expect(wrap.querySelector('[data-fs-hold]')).toBeNull()
    pointer(window, 'pointermove', 540)
    expect(colWidths()).toEqual(['140px', '120px', ''])
    pointer(window, 'pointerup', 540)
    expect(localStorage.getItem(KEY)).toBe('{"w":[140,120,80],"f":2}')
  })

  it('leaves a table that is not laid out alone', () => {
    // jsdom draws nothing, so there are no widths to start from.
    const { colWidths } = renderTable()
    fireEvent.keyDown(screen.getByTestId('col-resize-a'), { key: 'ArrowRight' })
    expect(colWidths()).toEqual([])
    expect(localStorage.getItem(KEY)).toBeNull()
  })
})
