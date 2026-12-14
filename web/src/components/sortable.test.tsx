// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, renderHook, screen } from '@testing-library/react'
import type { ReactNode } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { Th, useTableSort, type SortColumns } from './sortable'

afterEach(cleanup)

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
    expect(th.querySelector('[data-testid="col-resize"]')).toBeNull()
  })
})
