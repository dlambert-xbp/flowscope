import { describe, expect, it } from 'vitest'
import { memoryExcludesCache, memoryPressureComponents } from './memoryRollup'

const c = (component: string) => ({ component })
const names = (xs: { component: string }[]) => xs.map((x) => x.component)

describe('memoryPressureComponents', () => {
  it('judges an Arista switch on RAM (Unavailable) alone', () => {
    const comps = [c('RAM'), c('RAM (Buffers)'), c('RAM (Cache)'), c('RAM (Unavailable)')]
    expect(names(memoryPressureComponents(comps))).toEqual(['RAM (Unavailable)'])
    expect(memoryExcludesCache(comps)).toBe(true)
  })

  it('keeps RAM when there is no Unavailable row, still dropping cache and buffers', () => {
    const comps = [c('RAM'), c('RAM (Buffers)'), c('RAM (Cache)')]
    expect(names(memoryPressureComponents(comps))).toEqual(['RAM'])
    expect(memoryExcludesCache(comps)).toBe(false)
  })

  it('leaves other vendors rows alone', () => {
    const cisco = [c('Processor'), c('I/O')]
    expect(names(memoryPressureComponents(cisco))).toEqual(['Processor', 'I/O'])
    const host = [c('Physical memory')]
    expect(names(memoryPressureComponents(host))).toEqual(['Physical memory'])
    expect(memoryExcludesCache(cisco)).toBe(false)
  })

  it('never returns nothing for a device that reported something', () => {
    const comps = [c('RAM (Cache)')]
    expect(names(memoryPressureComponents(comps))).toEqual(['RAM (Cache)'])
    expect(memoryPressureComponents([])).toEqual([])
  })
})
