// The decisions of the live stream client (WS /api/stream), as pure
// functions: when to connect, how long to wait before trying again,
// when to give up until the credential changes, and whether a piece of
// data is being pushed or has to be polled for. stream.ts does what
// these say; nothing here opens a socket or sets a timer.

// Close codes the api uses for "the credential was refused": the
// WebSocket form of a REST 401 and 403 (internal/stream).
export const CLOSE_UNAUTHORIZED = 4401
export const CLOSE_FORBIDDEN = 4403

// The first retry waits about a second, and each failure after it
// doubles the wait up to this.
export const BACKOFF_BASE_MS = 1_000
export const BACKOFF_MAX_MS = 30_000

// A connection that stayed ready this long was a working one: the
// next failure starts the backoff over. A shorter one counts as one
// more failed attempt, so an api that accepts and at once drops the
// socket is not reconnected to in a tight loop.
export const STABLE_MS = 30_000

// How long the handshake and the auth answer may take.
export const CONNECT_TIMEOUT_MS = 15_000

export type StreamPhase =
  // Nobody on the page wants live data: no socket.
  | 'idle'
  // A socket is being opened, or is open and waiting for "ready".
  | 'connecting'
  // The api accepted the credential: subscriptions are being served.
  | 'ready'
  // The last socket failed; a timer is running until the next try.
  | 'waiting'
  // The api refused the credential. Trying again with the same one
  // would be refused again, so nothing happens until it changes.
  | 'blocked'

export type StreamConn = {
  phase: StreamPhase
  // Some component is subscribed.
  wanted: boolean
  // Failed attempts in a row (see STABLE_MS).
  attempt: number
  // In 'waiting': how long to wait before the next try.
  delayMs: number
}

export const IDLE: StreamConn = { phase: 'idle', wanted: false, attempt: 0, delayMs: 0 }

export type StreamEvent =
  // The first subscription was added / the last one has been gone a while.
  | { type: 'wanted' }
  | { type: 'unwanted' }
  // The api answered the auth frame with "ready".
  | { type: 'ready' }
  // The socket closed or failed. code is the close code (0 when there
  // was none: it never opened, or went silent). readyForMs is how long
  // it had been ready (0 if it never was). rand is in [0, 1): the
  // jitter of the wait that follows.
  | { type: 'closed'; code: number; readyForMs: number; rand: number }
  // The wait is over.
  | { type: 'retry' }
  // The stored token was replaced, or someone signed in.
  | { type: 'credential' }

// backoffMs is the wait before attempt number `attempt` + 1 (attempt
// counts the failures so far, from 1). Exponential, capped, with the
// upper half of each step randomised so that browsers that lost the
// same api do not all come back in the same instant.
export function backoffMs(attempt: number, rand: number): number {
  const exp = Math.min(Math.max(attempt, 1) - 1, 16)
  const step = Math.min(BACKOFF_MAX_MS, BACKOFF_BASE_MS * 2 ** exp)
  const r = Math.min(Math.max(rand, 0), 1)
  return Math.round(step / 2 + (step / 2) * r)
}

// step is the whole connection state machine. It returns the same
// object when the event changes nothing.
export function step(c: StreamConn, e: StreamEvent): StreamConn {
  switch (e.type) {
    case 'wanted':
      if (c.phase === 'idle') return { phase: 'connecting', wanted: true, attempt: 0, delayMs: 0 }
      return c.wanted ? c : { ...c, wanted: true }

    case 'unwanted':
      if (c.phase === 'idle') return c
      // Still refused: stay blocked, so a component that mounts next
      // does not retry a credential the api has already said no to.
      if (c.phase === 'blocked') return c.wanted ? { ...c, wanted: false } : c
      return IDLE

    case 'ready':
      if (c.phase !== 'connecting') return c
      return { ...c, phase: 'ready', delayMs: 0 }

    case 'closed': {
      if (c.phase !== 'connecting' && c.phase !== 'ready') return c
      if (e.code === CLOSE_UNAUTHORIZED || e.code === CLOSE_FORBIDDEN) {
        return { phase: 'blocked', wanted: c.wanted, attempt: 0, delayMs: 0 }
      }
      const attempt = c.phase === 'ready' && e.readyForMs >= STABLE_MS ? 1 : c.attempt + 1
      return { phase: 'waiting', wanted: c.wanted, attempt, delayMs: backoffMs(attempt, e.rand) }
    }

    case 'retry':
      if (c.phase !== 'waiting') return c
      return { ...c, phase: 'connecting', delayMs: 0 }

    case 'credential':
      if (c.phase === 'idle') return c
      // A new credential: whatever the old one was doing is over. A
      // new object even from 'connecting', so the socket is reopened.
      return c.wanted ? { phase: 'connecting', wanted: true, attempt: 0, delayMs: 0 } : IDLE
  }
}

// pushed says whether one subscription's data is arriving over the
// socket, so its query need not poll. lastStatus is the status of the
// newest frame for it since the socket became ready: null before the
// first, 0 when the api refused the subscription.
//
// Anything else means poll: no socket, a socket still connecting, no
// frame yet, or a frame that carried an error. In the last case the
// poll gets the same error from the REST endpoint and shows it the way
// it always has.
export function pushed(phase: StreamPhase, lastStatus: number | null): boolean {
  return phase === 'ready' && lastStatus === 200
}

// silentTooLong says whether a socket has gone quiet for long enough
// to be given up on. silentMs is the time since it was opened or last
// delivered a frame. A ready socket carries a heartbeat frame every
// heartbeatMs; three missed in a row means it is dead in a way the
// browser has not noticed (a sleeping laptop, a proxy that dropped the
// connection without closing it).
export function silentTooLong(phase: StreamPhase, silentMs: number, heartbeatMs: number): boolean {
  if (phase === 'connecting') return silentMs > CONNECT_TIMEOUT_MS
  if (phase === 'ready') return silentMs > 3 * Math.max(heartbeatMs, 1_000)
  return false
}
