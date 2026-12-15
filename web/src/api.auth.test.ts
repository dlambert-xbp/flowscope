import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, setSettingsAuthToken } from './api'
import { bootAuth, getAuthScreen, resetAuthSessionForTest } from './authSession'

// What the api layer does with credentials: the two sign-in checks,
// and how every other request reports a 401. fetch is replaced by a
// function that writes down each call and answers from a script.

type Call = { url: string; method: string; token: string | null }

function answer(status: number, headers: Record<string, string> = {}): Response {
  return new Response(status === 200 ? '{"templates":[]}' : 'no', { status, headers })
}

const EXPIRED = { 'WWW-Authenticate': 'oidc realm="flowscope"' }

let calls: Call[] = []

function script(...answers: Array<Response | Error>) {
  let i = 0
  vi.stubGlobal('fetch', async (url: string, init?: RequestInit) => {
    calls.push({
      url,
      method: init?.method ?? 'GET',
      token: new Headers(init?.headers).get('X-Auth-Token'),
    })
    const a = answers[Math.min(i++, answers.length - 1)]
    if (a instanceof Error) throw a
    return a
  })
}

function memoryStorage() {
  const m = new Map<string, string>()
  return {
    getItem: (k: string) => m.get(k) ?? null,
    setItem: (k: string, v: string) => void m.set(k, v),
    removeItem: (k: string) => void m.delete(k),
  }
}

beforeEach(() => {
  calls = []
  vi.stubGlobal('localStorage', memoryStorage())
  resetAuthSessionForTest()
})

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('api.verifyToken', () => {
  it('asks once, with the token in the header and nowhere in the address, and stores nothing', async () => {
    script(answer(200))
    expect(await api.verifyToken('fls_typed')).toEqual({ kind: 'ok' })
    expect(calls).toEqual([{ url: '/api/alerts/templates', method: 'GET', token: 'fls_typed' }])
    expect(localStorage.getItem('flowscope:auth-token')).toBeNull()
  })

  it('checks the typed token, not the one already stored', async () => {
    setSettingsAuthToken('fls_old')
    script(answer(200))
    await api.verifyToken('fls_typed')
    expect(calls[0].token).toBe('fls_typed')
    expect(localStorage.getItem('flowscope:auth-token')).toBe('fls_old')
  })

  it('reports a refused token as refused', async () => {
    script(answer(401))
    expect(await api.verifyToken('fls_wrong')).toEqual({ kind: 'unauthorized', expired: false })
    expect(calls).toHaveLength(1)
  })

  it('reports an api it could not reach as no verdict, not as a wrong token', async () => {
    script(new TypeError('Failed to fetch'))
    expect(await api.verifyToken('fls_typed')).toEqual({ kind: 'error' })
  })

  it('reports an api error with its status', async () => {
    script(answer(503))
    expect(await api.verifyToken('fls_typed')).toEqual({ kind: 'error', status: 503 })
  })

  it('refuses text no header can carry without asking the api', async () => {
    script(answer(200))
    expect(await api.verifyToken('line one\nline two')).toEqual({ kind: 'unauthorized', expired: false })
    expect(calls).toEqual([])
  })

  it('clears an expired SSO cookie and tries the token once more', async () => {
    script(answer(401, EXPIRED), answer(200), answer(200))
    expect(await api.verifyToken('fls_typed')).toEqual({ kind: 'ok' })
    expect(calls.map((c) => `${c.method} ${c.url}`)).toEqual([
      'GET /api/alerts/templates',
      'POST /auth/logout',
      'GET /api/alerts/templates',
    ])
    // The token goes to the api's check only, never to /auth/logout.
    expect(calls[1].token).toBeNull()
  })

  it('does not change the screen: the sign-in page decides what a verdict means', async () => {
    bootAuth({ authOpen: false, probe: 'unauthorized', expired: false })
    script(answer(200))
    await api.verifyToken('fls_typed')
    expect(getAuthScreen()).toBe('sign-in')
  })
})

describe('api.authProbe', () => {
  it('asks with the stored token', async () => {
    setSettingsAuthToken('fls_stored')
    script(answer(200))
    expect(await api.authProbe()).toEqual({ kind: 'ok' })
    expect(calls).toEqual([{ url: '/api/alerts/templates', method: 'GET', token: 'fls_stored' }])
  })

  it('asks with no token header when none is stored', async () => {
    script(answer(401))
    expect(await api.authProbe()).toEqual({ kind: 'unauthorized', expired: false })
    expect(calls[0].token).toBeNull()
  })

  it('tells an expired session apart from no credential', async () => {
    script(answer(401, EXPIRED))
    expect(await api.authProbe()).toEqual({ kind: 'unauthorized', expired: true })
  })
})

describe('a 401 from any other request', () => {
  it('brings up the sign-in page with the session-ended line after the credential had worked', async () => {
    bootAuth({ authOpen: false, probe: 'ok', expired: false })
    script(answer(401))
    let failed = false
    try {
      await api.alertSummary()
    } catch {
      failed = true
    }
    // The caller still gets its error.
    expect(failed).toBe(true)
    expect(getAuthScreen()).toBe('session-ended')
  })

  it('brings up the plain sign-in page when nothing had worked', async () => {
    script(answer(401))
    await api.alertSummary().catch(() => undefined)
    expect(getAuthScreen()).toBe('sign-in')
  })

  it('does not send the browser to the identity provider', async () => {
    // Before the sign-in page existed, this answer (an expired SSO
    // session) navigated to /auth/login. Now it is reported like any
    // other 401, and the sign-in page says the session ended.
    script(answer(401, EXPIRED))
    await api.alertSummary().catch(() => undefined)
    expect(getAuthScreen()).toBe('session-ended')
  })

  it('leaves the screen alone for a 403 or a 500', async () => {
    bootAuth({ authOpen: false, probe: 'ok', expired: false })
    script(answer(403), answer(500))
    await api.alertSummary().catch(() => undefined)
    await api.alertSummary().catch(() => undefined)
    expect(getAuthScreen()).toBe('app')
  })

  it('is not counted from /auth/me, which answers 401 to everyone without an SSO session', async () => {
    bootAuth({ authOpen: false, probe: 'ok', expired: false })
    script(answer(401))
    expect(await api.authMe()).toBeNull()
    expect(getAuthScreen()).toBe('app')
  })
})
