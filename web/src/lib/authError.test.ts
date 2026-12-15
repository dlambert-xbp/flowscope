import { describe, expect, it } from 'vitest'
import { authRefusal, withoutAuthError } from './authError'

describe('authRefusal', () => {
  it('is null when the address carries no reason', () => {
    expect(authRefusal('')).toBeNull()
    expect(authRefusal('?tab=devices')).toBeNull()
    expect(authRefusal('?auth_error=')).toBeNull()
  })

  it('knows every reason the api sends', () => {
    for (const r of ['no_allowed_domains', 'no_email', 'email_unverified', 'domain_not_allowed', 'hd_not_allowed']) {
      const got = authRefusal(`?auth_error=${r}`)
      expect(got?.reason).toBe(r)
      expect(got?.message.length).toBeGreaterThan(20)
    }
  })

  it('never repeats text from the address', () => {
    const got = authRefusal('?auth_error=%3Cb%3Ecall+0800+555+0100%3C%2Fb%3E')
    expect(got?.reason).toBe('unknown')
    expect(got?.message).not.toContain('0800')
    // Names every object has are not reasons.
    expect(authRefusal('?auth_error=toString')?.reason).toBe('unknown')
    expect(authRefusal('?auth_error=__proto__')?.reason).toBe('unknown')
  })
})

describe('withoutAuthError', () => {
  it('takes out the reason and keeps the rest', () => {
    expect(withoutAuthError('?auth_error=no_email')).toBe('')
    expect(withoutAuthError('?tab=devices&auth_error=no_email&exporter=192.0.2.1')).toBe(
      '?tab=devices&exporter=192.0.2.1',
    )
  })

  it('leaves an address without one as it is', () => {
    expect(withoutAuthError('')).toBe('')
    expect(withoutAuthError('?tab=devices')).toBe('?tab=devices')
  })
})
