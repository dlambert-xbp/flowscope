import { beforeEach, describe, expect, it } from 'vitest'
import {
  holdApp,
  bootAuth,
  credentialChanged,
  credentialEpoch,
  decideScreen,
  getAuthScreen,
  reportAuthorized,
  reportUnauthorized,
  resetAuthSessionForTest,
  signedIn,
  type AuthFacts,
} from './authSession'

const BASE: AuthFacts = {
  authOpen: false,
  probe: 'unknown',
  worked: false,
  lost: false,
  expired: false,
  held: false,
}

describe('decideScreen', () => {
  it('shows the app when the bootstrap request got in', () => {
    expect(decideScreen({ ...BASE, probe: 'ok', worked: true })).toBe('app')
  })

  it('shows the sign-in page when the bootstrap request answered 401', () => {
    expect(decideScreen({ ...BASE, probe: 'unauthorized' })).toBe('sign-in')
  })

  it('says the session ended when the 401 at the start named an expired session', () => {
    expect(decideScreen({ ...BASE, probe: 'unauthorized', expired: true })).toBe('session-ended')
  })

  it('shows the app when the bootstrap request gave no verdict', () => {
    expect(decideScreen(BASE)).toBe('app')
  })

  it('says the session ended when a 401 arrives after the credential had worked', () => {
    expect(decideScreen({ ...BASE, probe: 'ok', worked: true, lost: true })).toBe('session-ended')
  })

  it('shows the plain sign-in page when a 401 arrives and nothing had worked', () => {
    expect(decideScreen({ ...BASE, lost: true })).toBe('sign-in')
  })

  it('never shows the sign-in page over an open api, whatever else is true', () => {
    for (const probe of ['ok', 'unauthorized', 'unknown'] as const) {
      for (const worked of [false, true]) {
        for (const lost of [false, true]) {
          for (const expired of [false, true]) {
            expect(decideScreen({ authOpen: true, probe, worked, lost, expired, held: false })).toBe('app')
            expect(decideScreen({ authOpen: false, probe, worked, lost, expired, held: true })).toBe('app')
          }
        }
      }
    }
  })
})

// The store reads auth_open from the config module, which in a test
// that loads no config holds its defaults: auth_open false.
describe('the auth session', () => {
  beforeEach(() => resetAuthSessionForTest())

  it('keeps the app up while something is held, through a credential change and a 401', () => {
    bootAuth({ authOpen: false, probe: 'ok', expired: false })
    const release = holdApp()
    // The operator saves a mis-pasted token while a minted one is on
    // screen: the next request answers 401.
    credentialChanged()
    reportUnauthorized(credentialEpoch(), false)
    expect(getAuthScreen()).toBe('app')
    release()
    expect(getAuthScreen()).toBe('sign-in')
  })

  it('keeps the app up until every hold is released, and a release counts once', () => {
    bootAuth({ authOpen: false, probe: 'ok', expired: false })
    const a = holdApp()
    const b = holdApp()
    reportUnauthorized(credentialEpoch(), false)
    a()
    a()
    expect(getAuthScreen()).toBe('app')
    b()
    expect(getAuthScreen()).toBe('session-ended')
  })

  it('a hold that sees no 401 changes nothing when released', () => {
    bootAuth({ authOpen: false, probe: 'ok', expired: false })
    holdApp()()
    expect(getAuthScreen()).toBe('app')
  })

  it('starts on the app', () => {
    expect(getAuthScreen()).toBe('app')
  })

  it('goes to the sign-in page from a 401 at the start, and to the app on sign-in', () => {
    bootAuth({ authOpen: false, probe: 'unauthorized', expired: false })
    expect(getAuthScreen()).toBe('sign-in')
    signedIn()
    expect(getAuthScreen()).toBe('app')
  })

  it('says the session ended when a working credential stops working', () => {
    bootAuth({ authOpen: false, probe: 'ok', expired: false })
    reportUnauthorized(credentialEpoch(), false)
    expect(getAuthScreen()).toBe('session-ended')
  })

  it('says the session ended after a sign-in here stops working', () => {
    bootAuth({ authOpen: false, probe: 'unauthorized', expired: false })
    signedIn()
    reportUnauthorized(credentialEpoch(), false)
    expect(getAuthScreen()).toBe('session-ended')
  })

  it('counts a successful request as the credential working when the start gave no verdict', () => {
    bootAuth({ authOpen: false, probe: 'unknown', expired: false })
    reportAuthorized(credentialEpoch())
    reportUnauthorized(credentialEpoch(), false)
    expect(getAuthScreen()).toBe('session-ended')
  })

  it('shows the plain sign-in page for a 401 when the start gave no verdict and nothing worked', () => {
    bootAuth({ authOpen: false, probe: 'unknown', expired: false })
    reportUnauthorized(credentialEpoch(), false)
    expect(getAuthScreen()).toBe('sign-in')
  })

  it('a success after the 401 does not turn "sign in" into "session ended"', () => {
    bootAuth({ authOpen: false, probe: 'unknown', expired: false })
    reportUnauthorized(credentialEpoch(), false)
    reportAuthorized(credentialEpoch())
    expect(getAuthScreen()).toBe('sign-in')
  })

  it('says the session ended when the api names an expired session', () => {
    bootAuth({ authOpen: false, probe: 'unknown', expired: false })
    reportUnauthorized(credentialEpoch(), true)
    expect(getAuthScreen()).toBe('session-ended')
  })

  it('keeps the app up over an api that was open, even when it starts answering 401', () => {
    // The first API token was just minted: its plaintext is on screen.
    bootAuth({ authOpen: true, probe: 'unknown', expired: false })
    reportAuthorized(credentialEpoch())
    reportUnauthorized(credentialEpoch(), false)
    expect(getAuthScreen()).toBe('app')
  })

  it('ignores the answer to a request made with an earlier credential', () => {
    bootAuth({ authOpen: false, probe: 'unauthorized', expired: false })
    const before = credentialEpoch()
    signedIn()
    // A request sent before the sign-in comes back 401 after it.
    reportUnauthorized(before, false)
    expect(getAuthScreen()).toBe('app')
    reportUnauthorized(credentialEpoch(), false)
    expect(getAuthScreen()).toBe('session-ended')
  })

  it('a replaced or cleared token starts again: a 401 for the new one is a plain sign-in', () => {
    bootAuth({ authOpen: false, probe: 'ok', expired: false })
    const before = credentialEpoch()
    credentialChanged()
    expect(getAuthScreen()).toBe('app')
    reportAuthorized(before)
    reportUnauthorized(credentialEpoch(), false)
    expect(getAuthScreen()).toBe('sign-in')
  })
})
