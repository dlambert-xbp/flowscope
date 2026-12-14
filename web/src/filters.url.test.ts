// @vitest-environment jsdom
import { act, cleanup, renderHook } from '@testing-library/react'
import { afterEach, describe, expect, it } from 'vitest'
import { setURLFilters, useFilters } from './filters'

// Each test starts from its own address.
function visit(pathAndQuery: string): void {
  window.history.replaceState({}, '', pathAndQuery)
}

afterEach(() => {
  cleanup()
  visit('/')
})

describe('useFilters', () => {
  it('reads the filters in the address, each with its label', () => {
    visit('/?exporter=192.0.2.1&_l_exporter=edge-01&dst_port=443')
    const { result } = renderHook(() => useFilters())
    expect(result.current.filters).toEqual([
      { key: 'exporter', value: '192.0.2.1', label: 'edge-01' },
      { key: 'dst_port', value: '443' },
    ])
  })

  it('drops keys it does not know and filters with no value', () => {
    visit('/?bogus=1&src_addr=&proto=6')
    const { result } = renderHook(() => useFilters())
    expect(result.current.filters).toEqual([{ key: 'proto', value: '6' }])
  })

  it('writes the filters back, keeping parameters that are not its own', () => {
    visit('/?window=15m&exporter=192.0.2.1&_l_exporter=edge-01&src_addr=')
    renderHook(() => useFilters())
    expect(window.location.pathname).toBe('/')
    expect(window.location.search).toBe('?window=15m&exporter=192.0.2.1&_l_exporter=edge-01')
  })

  it('round-trips a filter and its label through the address', () => {
    const first = renderHook(() => useFilters())
    act(() => first.result.current.add({ key: 'exporter', value: '192.0.2.1', label: 'edge-01' }))
    expect(window.location.search).toBe('?exporter=192.0.2.1&_l_exporter=edge-01')
    first.unmount()

    const second = renderHook(() => useFilters())
    expect(second.result.current.filters).toEqual([{ key: 'exporter', value: '192.0.2.1', label: 'edge-01' }])
  })

  it('does not write a label that only repeats the value', () => {
    const { result } = renderHook(() => useFilters())
    act(() => result.current.add({ key: 'dst_port', value: '443', label: '443' }))
    expect(window.location.search).toBe('?dst_port=443')
  })

  it('replaces the value when a key is added again', () => {
    visit('/?exporter=192.0.2.1&dst_port=443')
    const { result } = renderHook(() => useFilters())
    act(() => result.current.add({ key: 'exporter', value: '192.0.2.2' }))
    expect(result.current.filters).toEqual([
      { key: 'dst_port', value: '443' },
      { key: 'exporter', value: '192.0.2.2' },
    ])
    expect(window.location.search).toBe('?dst_port=443&exporter=192.0.2.2')
  })

  it('removes one filter, and clears them all', () => {
    visit('/?exporter=192.0.2.1&_l_exporter=edge-01&dst_port=443&window=15m')
    const { result } = renderHook(() => useFilters())
    act(() => result.current.remove('exporter'))
    expect(result.current.filters).toEqual([{ key: 'dst_port', value: '443' }])
    expect(window.location.search).toBe('?window=15m&dst_port=443')
    act(() => result.current.clear())
    expect(result.current.filters).toEqual([])
    expect(window.location.search).toBe('?window=15m')
  })

  it('round-trips the member a port-channel filter was picked through, and drops it with the chip', () => {
    visit('/?exporter=192.0.2.1&output_ifindex=1000010&_l_output_ifindex=Port-Channel10&_via_output_ifindex=1')
    const { result } = renderHook(() => useFilters())
    expect(result.current.filters).toEqual([
      { key: 'exporter', value: '192.0.2.1' },
      { key: 'output_ifindex', value: '1000010', label: 'Port-Channel10', via: '1' },
    ])
    expect(window.location.search).toBe(
      '?exporter=192.0.2.1&output_ifindex=1000010&_l_output_ifindex=Port-Channel10&_via_output_ifindex=1',
    )
    // Picking another interface replaces the chip and what came with it.
    act(() => result.current.add({ key: 'output_ifindex', value: '2', label: 'Ethernet2' }))
    expect(window.location.search).toBe('?exporter=192.0.2.1&output_ifindex=2&_l_output_ifindex=Ethernet2')
    act(() => result.current.add({ key: 'output_ifindex', value: '1000010', label: 'Port-Channel10', via: '1' }))
    act(() => result.current.remove('output_ifindex'))
    expect(window.location.search).toBe('?exporter=192.0.2.1')
  })

  it('reads the address again on back / forward', () => {
    const { result } = renderHook(() => useFilters())
    expect(result.current.filters).toEqual([])
    act(() => {
      visit('/?proto=17')
      window.dispatchEvent(new PopStateEvent('popstate'))
    })
    expect(result.current.filters).toEqual([{ key: 'proto', value: '17' }])
  })

  it('with local: true neither reads nor writes the address', () => {
    visit('/?exporter=192.0.2.1')
    const { result } = renderHook(() => useFilters({ local: true }))
    expect(result.current.filters).toEqual([])
    act(() => result.current.add({ key: 'dst_port', value: '443' }))
    expect(result.current.filters).toEqual([{ key: 'dst_port', value: '443' }])
    expect(window.location.search).toBe('?exporter=192.0.2.1')
  })
})

describe('setURLFilters', () => {
  it('replaces the filters in the address in one write and adds the extra parameters', () => {
    visit('/?window=15m&exporter=192.0.2.1&_l_exporter=edge-01')
    setURLFilters(
      [
        { key: 'src_as', value: '64500', label: 'AS64500' },
        { key: 'dst_port', value: '443', label: '443' },
      ],
      { fs: 'investigate' },
    )
    expect(window.location.search).toBe('?window=15m&src_as=64500&_l_src_as=AS64500&dst_port=443&fs=investigate')
  })

  it('leaves the path alone when no filters or parameters remain', () => {
    visit('/?exporter=192.0.2.1&_l_exporter=edge-01')
    setURLFilters([])
    expect(window.location.pathname).toBe('/')
    expect(window.location.search).toBe('')
  })
})
