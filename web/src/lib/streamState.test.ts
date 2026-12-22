import { describe, expect, it } from 'vitest'
import {
  BACKOFF_MAX_MS,
  CLOSE_FORBIDDEN,
  CLOSE_UNAUTHORIZED,
  CONNECT_TIMEOUT_MS,
  IDLE,
  STABLE_MS,
  backoffMs,
  pushed,
  silentTooLong,
  step,
  type StreamConn,
  type StreamEvent,
} from './streamState'

// run feeds events to the state machine in order.
function run(from: StreamConn, ...events: StreamEvent[]): StreamConn {
  return events.reduce(step, from)
}

const closed = (code = 1006, readyForMs = 0, rand = 0.5): StreamEvent => ({
  type: 'closed',
  code,
  readyForMs,
  rand,
})

describe('backoffMs', () => {
  it('doubles from about a second and stops at the cap', () => {
    // rand 1: the top of each step.
    expect([1, 2, 3, 4, 5, 6, 7, 20].map((n) => backoffMs(n, 1))).toEqual([
      1000, 2000, 4000, 8000, 16000, 30000, 30000, 30000,
    ])
  })

  it('spreads each wait over the upper half of its step, never zero', () => {
    expect(backoffMs(1, 0)).toBe(500)
    expect(backoffMs(1, 0.5)).toBe(750)
    expect(backoffMs(3, 0)).toBe(2000)
    expect(backoffMs(99, 0)).toBe(BACKOFF_MAX_MS / 2)
  })

  it('takes a nonsense attempt or random number as the nearest sane one', () => {
    expect(backoffMs(0, 0.5)).toBe(backoffMs(1, 0.5))
    expect(backoffMs(-3, 0.5)).toBe(backoffMs(1, 0.5))
    expect(backoffMs(2, 7)).toBe(backoffMs(2, 1))
    expect(backoffMs(2, -1)).toBe(backoffMs(2, 0))
  })
})

describe('step: connecting', () => {
  it('opens a socket when the first subscriber arrives, and not before', () => {
    expect(IDLE.phase).toBe('idle')
    expect(step(IDLE, { type: 'ready' })).toBe(IDLE)
    expect(step(IDLE, { type: 'retry' })).toBe(IDLE)
    expect(step(IDLE, closed())).toBe(IDLE)
    expect(step(IDLE, { type: 'credential' })).toBe(IDLE)
    expect(step(IDLE, { type: 'wanted' })).toEqual({
      phase: 'connecting',
      wanted: true,
      attempt: 0,
      delayMs: 0,
    })
  })

  it('is ready once the api accepts the credential', () => {
    const c = run(IDLE, { type: 'wanted' }, { type: 'ready' })
    expect(c.phase).toBe('ready')
    // A second subscriber changes nothing.
    expect(step(c, { type: 'wanted' })).toBe(c)
  })

  it('closes the socket when the last subscriber has gone', () => {
    const ready = run(IDLE, { type: 'wanted' }, { type: 'ready' })
    expect(step(ready, { type: 'unwanted' })).toBe(IDLE)
    const waiting = run(IDLE, { type: 'wanted' }, closed())
    expect(step(waiting, { type: 'unwanted' })).toBe(IDLE)
    // The timer of a wait that was abandoned does nothing.
    expect(step(IDLE, { type: 'retry' })).toBe(IDLE)
  })
})

describe('step: reconnecting', () => {
  it('waits longer after each failure in a row', () => {
    let c = step(IDLE, { type: 'wanted' })
    const waits: number[] = []
    for (let i = 0; i < 7; i++) {
      c = step(c, closed(1006, 0, 1))
      expect(c.phase).toBe('waiting')
      waits.push(c.delayMs)
      c = step(c, { type: 'retry' })
      expect(c.phase).toBe('connecting')
    }
    expect(waits).toEqual([1000, 2000, 4000, 8000, 16000, 30000, 30000])
  })

  it('uses the random number it is given for the wait', () => {
    const c = step(IDLE, { type: 'wanted' })
    expect(step(c, closed(1006, 0, 0)).delayMs).toBe(500)
    expect(step(c, closed(1006, 0, 1)).delayMs).toBe(1000)
  })

  it('starts the backoff over after a connection that worked for a while', () => {
    let c = step(IDLE, { type: 'wanted' })
    c = run(c, closed(), { type: 'retry' }, closed(), { type: 'retry' }, closed(), { type: 'retry' })
    expect(c.attempt).toBe(3)
    c = step(c, { type: 'ready' })
    c = step(c, closed(1006, STABLE_MS, 1))
    expect(c).toEqual({ phase: 'waiting', wanted: true, attempt: 1, delayMs: 1000 })
  })

  it('keeps backing off when the api accepts the socket and drops it straight away', () => {
    let c = step(IDLE, { type: 'wanted' })
    const waits: number[] = []
    for (let i = 0; i < 4; i++) {
      c = step(c, { type: 'ready' })
      c = step(c, closed(1006, 200, 1))
      waits.push(c.delayMs)
      c = step(c, { type: 'retry' })
    }
    expect(waits).toEqual([1000, 2000, 4000, 8000])
  })

  it('reconnects after the api goes away (1001) or drops a slow client (1006)', () => {
    const ready = run(IDLE, { type: 'wanted' }, { type: 'ready' })
    expect(step(ready, closed(1001, 60_000)).phase).toBe('waiting')
    expect(step(ready, closed(1006, 60_000)).phase).toBe('waiting')
    // No close code at all: the socket never opened, or went silent.
    expect(step(ready, closed(0, 60_000)).phase).toBe('waiting')
  })

  it('ignores a close that arrives when no socket is meant to be open', () => {
    const waiting = run(IDLE, { type: 'wanted' }, closed())
    expect(step(waiting, closed())).toBe(waiting)
    const blocked = run(IDLE, { type: 'wanted' }, closed(CLOSE_UNAUTHORIZED))
    expect(step(blocked, closed())).toBe(blocked)
    expect(step(blocked, { type: 'retry' })).toBe(blocked)
    expect(step(blocked, { type: 'ready' })).toBe(blocked)
  })
})

describe('step: a refused credential', () => {
  it('does not retry a credential the api said no to', () => {
    for (const code of [CLOSE_UNAUTHORIZED, CLOSE_FORBIDDEN]) {
      const connecting = step(IDLE, { type: 'wanted' })
      expect(step(connecting, closed(code)).phase).toBe('blocked')
      // Also when it had been working: the token was revoked, or the
      // session expired.
      const ready = step(connecting, { type: 'ready' })
      expect(step(ready, closed(code, 600_000)).phase).toBe('blocked')
    }
  })

  it('stays blocked while components come and go', () => {
    let c = run(IDLE, { type: 'wanted' }, closed(CLOSE_UNAUTHORIZED))
    c = step(c, { type: 'unwanted' })
    expect(c).toMatchObject({ phase: 'blocked', wanted: false })
    c = step(c, { type: 'wanted' })
    expect(c).toMatchObject({ phase: 'blocked', wanted: true })
  })

  it('tries again when the credential changes', () => {
    const blocked = run(IDLE, { type: 'wanted' }, closed(CLOSE_UNAUTHORIZED))
    expect(step(blocked, { type: 'credential' })).toEqual({
      phase: 'connecting',
      wanted: true,
      attempt: 0,
      delayMs: 0,
    })
    // Nobody is subscribed any more (the sign-in page is up): idle
    // until the app is back.
    const unwanted = step(blocked, { type: 'unwanted' })
    expect(step(unwanted, { type: 'credential' })).toBe(IDLE)
  })

  it('reopens a working socket with the new credential', () => {
    const ready = run(IDLE, { type: 'wanted' }, { type: 'ready' })
    const next = step(ready, { type: 'credential' })
    expect(next.phase).toBe('connecting')
    // From 'connecting' too, and as a new object: the socket that is
    // being opened carries the old credential.
    const connecting = step(IDLE, { type: 'wanted' })
    const again = step(connecting, { type: 'credential' })
    expect(again).toEqual(connecting)
    expect(again).not.toBe(connecting)
    // A wait is cut short.
    const waiting = step(connecting, closed())
    expect(step(waiting, { type: 'credential' })).toMatchObject({ phase: 'connecting', attempt: 0 })
  })
})

describe('pushed: push or poll', () => {
  it('polls unless the socket is ready and the newest frame was a 200', () => {
    expect(pushed('ready', 200)).toBe(true)
    // No frame yet.
    expect(pushed('ready', null)).toBe(false)
    // The endpoint answered an error: the poll shows it.
    expect(pushed('ready', 500)).toBe(false)
    expect(pushed('ready', 503)).toBe(false)
    // The api refused the subscription.
    expect(pushed('ready', 0)).toBe(false)
  })

  it('polls whenever the socket is not ready, whatever the last frame said', () => {
    for (const phase of ['idle', 'connecting', 'waiting', 'blocked'] as const) {
      expect(pushed(phase, 200)).toBe(false)
    }
  })
})

describe('silentTooLong', () => {
  it('gives a handshake a fixed time', () => {
    expect(silentTooLong('connecting', CONNECT_TIMEOUT_MS, 15_000)).toBe(false)
    expect(silentTooLong('connecting', CONNECT_TIMEOUT_MS + 1, 15_000)).toBe(true)
  })

  it('gives up on a ready socket after three missed heartbeats', () => {
    expect(silentTooLong('ready', 45_000, 15_000)).toBe(false)
    expect(silentTooLong('ready', 45_001, 15_000)).toBe(true)
    // A nonsense heartbeat interval does not make every socket look dead.
    expect(silentTooLong('ready', 2_000, 0)).toBe(false)
  })

  it('has nothing to say when no socket is open', () => {
    for (const phase of ['idle', 'waiting', 'blocked'] as const) {
      expect(silentTooLong(phase, 1e9, 15_000)).toBe(false)
    }
  })
})
