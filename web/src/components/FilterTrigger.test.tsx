// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { FilterTrigger } from './FilterTrigger'

afterEach(cleanup)

describe('FilterTrigger', () => {
  it('renders its children in a button carrying the test id', () => {
    render(
      <FilterTrigger k="src_addr" value="192.0.2.7" onAdd={() => {}} testId="trigger">
        192.0.2.7
      </FilterTrigger>,
    )
    const button = screen.getByTestId('trigger')
    expect(button.tagName).toBe('BUTTON')
    expect(button.textContent).toBe('192.0.2.7')
  })

  it('adds the filter it stands for when clicked', () => {
    const onAdd = vi.fn()
    render(
      <FilterTrigger k="dst_port" value="443" label="https" keyLabel="service" onAdd={onAdd} testId="trigger">
        https
      </FilterTrigger>,
    )
    expect(onAdd).not.toHaveBeenCalled()
    fireEvent.click(screen.getByTestId('trigger'))
    expect(onAdd).toHaveBeenCalledTimes(1)
    expect(onAdd).toHaveBeenCalledWith({ key: 'dst_port', value: '443', label: 'https', keyLabel: 'service' })
  })

  it('fills its cell and truncates only when block is set', () => {
    render(
      <>
        <FilterTrigger k="exporter" value="192.0.2.1" onAdd={() => {}} testId="inline">
          edge-01
        </FilterTrigger>
        <FilterTrigger k="exporter" value="192.0.2.1" onAdd={() => {}} testId="block" block>
          edge-01
        </FilterTrigger>
      </>,
    )
    const classes = (id: string) => screen.getByTestId(id).className.split(' ')
    expect(classes('block')).toContain('truncate')
    expect(classes('block')).toContain('w-full')
    expect(classes('inline')).not.toContain('truncate')
    expect(classes('inline')).not.toContain('w-full')
  })
})
