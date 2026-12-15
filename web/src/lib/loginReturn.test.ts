import { describe, expect, it } from 'vitest'
import { RETURN_MAX_AGE_MS, returnPathToRestore, validReturnPath } from './loginReturn'

describe('validReturnPath', () => {
  it('takes an address inside the app', () => {
    expect(validReturnPath('/')).toBe(true)
    expect(validReturnPath('/?tab=devices&device=192.0.2.7')).toBe(true)
    expect(validReturnPath('/?tab=flows&fs=investigate#x')).toBe(true)
  })

  it('refuses anything that is not a path on this origin', () => {
    expect(validReturnPath('')).toBe(false)
    expect(validReturnPath('https://example.com/')).toBe(false)
    expect(validReturnPath('//example.com/')).toBe(false)
    expect(validReturnPath('/\\example.com/')).toBe(false)
    expect(validReturnPath('javascript:alert(1)')).toBe(false)
    expect(validReturnPath(null)).toBe(false)
    expect(validReturnPath(42)).toBe(false)
    expect(validReturnPath('/' + 'a'.repeat(5000))).toBe(false)
  })

  it("refuses the api's own sign-in pages", () => {
    expect(validReturnPath('/auth/login')).toBe(false)
    expect(validReturnPath('/auth/callback?code=x&state=y')).toBe(false)
    expect(validReturnPath('/auth')).toBe(false)
    expect(validReturnPath('/authors')).toBe(true)
  })
})

describe('returnPathToRestore', () => {
  const NOW = 1_800_000_000_000
  const note = (path: unknown, at: unknown = NOW - 30_000) => JSON.stringify({ path, at })

  it('gives back the noted address on the bare page a sign-in returns to', () => {
    expect(returnPathToRestore(note('/?tab=devices&device=192.0.2.7'), NOW, '/')).toBe(
      '/?tab=devices&device=192.0.2.7',
    )
  })

  it('leaves a page that has an address of its own alone', () => {
    expect(returnPathToRestore(note('/?tab=devices'), NOW, '/?tab=alerts')).toBeNull()
    expect(returnPathToRestore(note('/?tab=devices'), NOW, '/#x')).toBeNull()
  })

  it('ignores a note from a sign-in that was abandoned', () => {
    expect(returnPathToRestore(note('/?tab=devices', NOW - RETURN_MAX_AGE_MS - 1), NOW, '/')).toBeNull()
    expect(returnPathToRestore(note('/?tab=devices', NOW - RETURN_MAX_AGE_MS), NOW, '/')).toBe('/?tab=devices')
    // A clock that went backwards.
    expect(returnPathToRestore(note('/?tab=devices', NOW + 1000), NOW, '/')).toBeNull()
  })

  it('ignores a note it cannot read or would not follow', () => {
    expect(returnPathToRestore(null, NOW, '/')).toBeNull()
    expect(returnPathToRestore('', NOW, '/')).toBeNull()
    expect(returnPathToRestore('[not json', NOW, '/')).toBeNull()
    expect(returnPathToRestore('"/?tab=devices"', NOW, '/')).toBeNull()
    expect(returnPathToRestore('/?tab=devices', NOW, '/')).toBeNull()
    expect(returnPathToRestore(note('/?tab=devices', 'now'), NOW, '/')).toBeNull()
    expect(returnPathToRestore(note('//example.com/'), NOW, '/')).toBeNull()
    expect(returnPathToRestore(note('https://example.com/'), NOW, '/')).toBeNull()
    expect(returnPathToRestore(note('/auth/login'), NOW, '/')).toBeNull()
    // Nothing to restore: it is where the page already is.
    expect(returnPathToRestore(note('/'), NOW, '/')).toBeNull()
  })
})
