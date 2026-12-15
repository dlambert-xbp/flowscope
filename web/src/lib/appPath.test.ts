import { describe, expect, it } from 'vitest'
import { isAppPath } from './appPath'

describe('isAppPath', () => {
  it('accepts only the root', () => {
    expect(isAppPath('/')).toBe(true)
    expect(isAppPath('/index.html')).toBe(true)
    for (const p of ['/login', '/nothing', '/fruitbasket', '//', '/index.html/x', '/Overview']) {
      expect(isAppPath(p)).toBe(false)
    }
  })
})
