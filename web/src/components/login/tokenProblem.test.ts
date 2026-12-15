import { describe, expect, it } from 'vitest'
import { EMPTY_TOKEN, UNSTORED_TOKEN, tokenProblem } from './tokenProblem'

describe('tokenProblem', () => {
  it('has nothing to say about a token that gets in', () => {
    expect(tokenProblem({ kind: 'ok' })).toBeNull()
  })

  it('says a refused token was not accepted', () => {
    expect(tokenProblem({ kind: 'unauthorized', expired: false })?.kind).toBe('rejected')
  })

  it('tells an api that could not be reached apart from a wrong token', () => {
    const p = tokenProblem({ kind: 'error' })
    expect(p?.kind).toBe('unreachable')
    expect(p?.message).not.toBe(tokenProblem({ kind: 'unauthorized', expired: false })?.message)
  })

  it('names the status when the api answered with an error', () => {
    const p = tokenProblem({ kind: 'error', status: 503 })
    expect(p?.kind).toBe('failed')
    expect(p?.message.includes('503')).toBe(true)
  })

  it('tells a token the browser would not store apart from a wrong one', () => {
    expect(UNSTORED_TOKEN.kind).toBe('unstored')
    expect(UNSTORED_TOKEN.message).not.toBe(tokenProblem({ kind: 'unauthorized', expired: false })?.message)
  })

  it('has its own wording for a form submitted empty', () => {
    expect(EMPTY_TOKEN.kind).toBe('empty')
    expect(EMPTY_TOKEN.message.length).toBeGreaterThan(0)
  })
})
