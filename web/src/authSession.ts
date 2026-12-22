// Which screen the page shows: the app, or the sign-in page. One piece
// of state for the whole page, like the theme (theme.tsx): main.tsx
// sets it before React mounts, the api layer (api.ts) reports every
// 401 and every success into it, and AuthGate renders from it.
//
// Nothing here makes a request or touches the DOM.

import { useSyncExternalStore } from 'react'
import { getConfig } from './config'

export type AuthScreen = 'app' | 'sign-in' | 'session-ended'

// What the bootstrap request (an authenticated read, made before the
// first paint) said. 'unknown': it was not made, did not answer in
// time, or answered something other than 200 / 401.
export type ProbeResult = 'ok' | 'unauthorized' | 'unknown'

export type AuthFacts = {
  // The api said it lets requests through without a credential
  // (auth_open in /api/config/effective) at some point since the
  // credential last changed. Sticky on purpose: see decideScreen.
  authOpen: boolean
  probe: ProbeResult
  // A request carrying the current credential has succeeded while the
  // api was not open: there was a working session to lose.
  worked: boolean
  // A 401 arrived after the page started.
  lost: boolean
  // The api said the OIDC session cookie has expired
  // (401 + WWW-Authenticate: oidc).
  expired: boolean
  // Something on screen exists nowhere else and would be lost if the
  // app were unmounted (holdApp): a newly minted token's plaintext.
  held: boolean
}

// decideScreen is the whole decision.
//
// An open api never shows the sign-in page, even after a 401. The one
// way an open api starts answering 401 is the first API token being
// minted, and the operator who minted it is looking at its plaintext,
// which is shown once: replacing the app with the sign-in page at that
// moment would lose the only credential there is. Settings says what
// to do instead (save the token under Session token), and a reload
// then lands on the sign-in page.
//
// authOpen does not outlive a credential change (credentialChanged),
// and the same loss can happen on an api that was never open: an admin
// mints a replacement token and mis-pastes it under Session token. So
// the plaintext also holds the app itself, for as long as it is on
// screen (held). The 401s are still recorded, and the sign-in page
// appears when the hold is released.
export function decideScreen(f: AuthFacts): AuthScreen {
  if (f.authOpen || f.held) return 'app'
  if (f.lost) return f.worked || f.expired ? 'session-ended' : 'sign-in'
  if (f.probe === 'unauthorized') return f.expired ? 'session-ended' : 'sign-in'
  return 'app'
}

const INITIAL: AuthFacts = {
  authOpen: false,
  probe: 'unknown',
  worked: false,
  lost: false,
  expired: false,
  held: false,
}

let facts: AuthFacts = INITIAL
let screen: AuthScreen = decideScreen(facts)
// Counts credential changes. A request notes the epoch it started in;
// its answer is ignored if the credential has changed since, so a 401
// for the old credential cannot undo a sign-in that happened while it
// was in flight.
let epoch = 0
// How many holdApp calls have not been released.
let holds = 0
const listeners = new Set<() => void>()

function set(next: AuthFacts) {
  facts = next
  const s = decideScreen(next)
  if (s === screen) return
  screen = s
  listeners.forEach((l) => l())
}

function subscribe(onChange: () => void) {
  listeners.add(onChange)
  return () => {
    listeners.delete(onChange)
  }
}

export function getAuthScreen(): AuthScreen {
  return screen
}

export function useAuthScreen(): AuthScreen {
  return useSyncExternalStore(subscribe, getAuthScreen)
}

export function credentialEpoch(): number {
  return epoch
}

// Called after every credential change (a new epoch). For what holds a
// credential longer than one request: the live stream's socket
// (stream.ts) was opened with the old one and must be reopened.
const credentialListeners = new Set<() => void>()

export function onCredentialChange(cb: () => void): () => void {
  credentialListeners.add(cb)
  return () => {
    credentialListeners.delete(cb)
  }
}

// bootAuth records what the page learned before its first paint.
export function bootAuth(boot: { authOpen: boolean; probe: ProbeResult; expired: boolean }) {
  set({
    authOpen: boot.authOpen,
    probe: boot.probe,
    worked: boot.probe === 'ok' && !boot.authOpen,
    lost: false,
    expired: boot.expired,
    held: holds > 0,
  })
}

// reportAuthorized: a request to a gated endpoint succeeded.
export function reportAuthorized(startEpoch: number) {
  if (startEpoch !== epoch || facts.lost) return
  const open = facts.authOpen || getConfig().auth_open
  if (open === facts.authOpen && (open || facts.worked)) return
  set({ ...facts, authOpen: open, worked: facts.worked || !open })
}

// reportUnauthorized: a request to a gated endpoint answered 401.
export function reportUnauthorized(startEpoch: number, expired: boolean) {
  if (startEpoch !== epoch) return
  set({
    ...facts,
    authOpen: facts.authOpen || getConfig().auth_open,
    lost: true,
    expired: facts.expired || expired,
  })
}

// signedIn: the sign-in page verified a credential and stored it.
export function signedIn() {
  epoch++
  set({ authOpen: false, probe: 'ok', worked: true, lost: false, expired: false, held: holds > 0 })
  credentialListeners.forEach((l) => l())
}

// holdApp keeps the app on screen, whatever the api answers, until the
// function it returns is called. For a component showing something
// that cannot be fetched again (a minted token's plaintext): call it
// from an effect and return the release as the cleanup.
export function holdApp(): () => void {
  holds++
  set({ ...facts, held: true })
  let released = false
  return () => {
    if (released) return
    released = true
    holds--
    set({ ...facts, held: holds > 0 })
  }
}

// credentialChanged: the stored token was replaced or cleared (Settings
// → Auth & tokens, sign out). What the old one could do says nothing
// about the new one.
export function credentialChanged() {
  epoch++
  set({ ...facts, authOpen: false, worked: false, lost: false, expired: false, probe: 'unknown' })
  credentialListeners.forEach((l) => l())
}

// For tests: back to the state of a page that has just loaded.
export function resetAuthSessionForTest() {
  epoch = 0
  holds = 0
  facts = INITIAL
  screen = decideScreen(facts)
  listeners.clear()
  // credentialListeners are kept: they belong to modules (stream.ts),
  // which register once for the life of the page.
}
