import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { setSettingsAuthToken } from './api'
import { bootAuth, getAuthScreen, resetAuthSessionForTest } from './authSession'
import { STREAM_SWITCH_KEY, resetStreamForTest, subscribe } from './stream'

// The live stream client against a scripted WebSocket: what it sends,
// what it does with what arrives, and when it says "poll instead".
// Timers and the clock are faked, and Math.random is pinned to 0, so
// the first retry waits exactly 500 ms.

class FakeSocket {
  static all: FakeSocket[] = []
  readyState = 0
  sent: Array<Record<string, string>> = []
  closedByClient = false
  onopen: (() => void) | null = null
  onmessage: ((ev: { data: string }) => void) | null = null
  onclose: ((ev: { code: number; reason: string }) => void) | null = null
  url: string
  constructor(url: string) {
    this.url = url
    FakeSocket.all.push(this)
  }
  send(text: string) {
    this.sent.push(JSON.parse(text))
  }
  close() {
    this.closedByClient = true
    this.readyState = 3
  }
  // What the api side does.
  accept() {
    this.readyState = 1
    this.onopen?.()
  }
  push(frame: object) {
    this.onmessage?.({ data: JSON.stringify(frame) })
  }
  drop(code: number, reason = '') {
    this.readyState = 3
    this.onclose?.({ code, reason })
  }
}

function memoryStorage() {
  const m = new Map<string, string>()
  return {
    getItem: (k: string) => m.get(k) ?? null,
    setItem: (k: string, v: string) => void m.set(k, v),
    removeItem: (k: string) => void m.delete(k),
  }
}

// watcher is a subscriber that writes down what it is told.
function watcher() {
  const data: unknown[] = []
  const live: boolean[] = []
  return { data, live, onData: (d: unknown) => void data.push(d), onLive: (l: boolean) => void live.push(l) }
}

// ready takes the newest socket through the handshake and the auth
// answer, and returns it.
function ready(): FakeSocket {
  const s = FakeSocket.all[FakeSocket.all.length - 1]
  s.accept()
  s.push({ type: 'ready', heartbeat_ms: 15_000 })
  return s
}

function subscribeFrames(s: FakeSocket) {
  return s.sent.filter((m) => m.type === 'subscribe')
}

beforeEach(() => {
  FakeSocket.all = []
  vi.useFakeTimers()
  vi.spyOn(Math, 'random').mockReturnValue(0)
  vi.stubGlobal('WebSocket', FakeSocket)
  vi.stubGlobal('location', { protocol: 'https:', host: 'flowscope.example' })
  vi.stubGlobal('localStorage', memoryStorage())
  localStorage.setItem('flowscope:auth-token', 'fls_tok')
  resetAuthSessionForTest()
  resetStreamForTest()
})

afterEach(() => {
  resetStreamForTest()
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

describe('opening the stream', () => {
  it('opens no socket until something subscribes', () => {
    expect(FakeSocket.all).toHaveLength(0)
  })

  it('sends the token in the first frame and nowhere in the address', () => {
    const w = watcher()
    subscribe('summary', 'window=1h', w.onData, w.onLive)
    expect(FakeSocket.all).toHaveLength(1)
    const s = FakeSocket.all[0]
    expect(s.url).toBe('wss://flowscope.example/api/stream')
    // Nothing before the socket is open, and nothing but auth before "ready".
    expect(s.sent).toEqual([])
    s.accept()
    expect(s.sent).toEqual([{ type: 'auth', token: 'fls_tok' }])
    s.push({ type: 'ready', heartbeat_ms: 15_000 })
    expect(s.sent).toHaveLength(2)
    expect(s.sent[1]).toMatchObject({ type: 'subscribe', stream: 'summary', query: 'window=1h' })
  })

  it('opens no socket at all when the stream is switched off in this browser', () => {
    localStorage.setItem(STREAM_SWITCH_KEY, 'off')
    const w = watcher()
    const off = subscribe('summary', 'window=1h', w.onData, w.onLive)
    vi.advanceTimersByTime(60_000)
    expect(FakeSocket.all).toHaveLength(0)
    expect(w.live).toEqual([])
    off()
  })

  it('uses ws: on a plain-http page and sends an empty token when none is stored', () => {
    vi.stubGlobal('location', { protocol: 'http:', host: '10.0.0.5:8081' })
    localStorage.removeItem('flowscope:auth-token')
    const w = watcher()
    subscribe('summary', '', w.onData, w.onLive)
    const s = FakeSocket.all[0]
    expect(s.url).toBe('ws://10.0.0.5:8081/api/stream')
    s.accept()
    expect(s.sent).toEqual([{ type: 'auth', token: '' }])
  })

  it('shares one socket between subscribers', () => {
    const a = watcher()
    const b = watcher()
    subscribe('summary', 'window=1h', a.onData, a.onLive)
    const s = ready()
    subscribe('flows', 'limit=20', b.onData, b.onLive)
    expect(FakeSocket.all).toHaveLength(1)
    const subs = subscribeFrames(s)
    expect(subs.map((m) => m.stream)).toEqual(['summary', 'flows'])
    expect(subs[0].id).not.toBe(subs[1].id)
  })
})

describe('push or poll', () => {
  it('hands on each 200 frame and says the data is being pushed', () => {
    const w = watcher()
    subscribe('summary', 'window=1h', w.onData, w.onLive)
    const s = ready()
    const { id } = subscribeFrames(s)[0]
    // Ready, but nothing delivered yet: still polling.
    expect(w.live).toEqual([])
    s.push({ type: 'summary', id, ts: 't1', status: 200, data: { flows: 7 } })
    expect(w.data).toEqual([{ flows: 7 }])
    expect(w.live).toEqual([true])
    s.push({ type: 'summary', id, ts: 't2', status: 200, data: { flows: 9 } })
    s.push({ type: 'hb' })
    expect(w.data).toEqual([{ flows: 7 }, { flows: 9 }])
    expect(w.live).toEqual([true])
  })

  it('goes back to polling when the endpoint answers an error, and to push when it recovers', () => {
    const w = watcher()
    subscribe('ingest', '', w.onData, w.onLive)
    const s = ready()
    const { id } = subscribeFrames(s)[0]
    s.push({ type: 'ingest', id, ts: 't1', status: 200, data: { ok: 1 } })
    s.push({ type: 'ingest', id, ts: 't2', status: 503, data: { error: 'not configured' } })
    // The error body is not handed on as data: the poll fetches the error.
    expect(w.data).toEqual([{ ok: 1 }])
    expect(w.live).toEqual([true, false])
    s.push({ type: 'ingest', id, ts: 't3', status: 200, data: { ok: 2 } })
    expect(w.live).toEqual([true, false, true])
  })

  it('keeps polling for a subscription the api refused', () => {
    const w = watcher()
    subscribe('summary', 'window=1h', w.onData, w.onLive)
    const s = ready()
    const { id } = subscribeFrames(s)[0]
    s.push({ type: 'rejected', id, error: 'server has too many live topics' })
    expect(w.live).toEqual([])
    expect(w.data).toEqual([])
  })

  it('ignores frames that are not for a current subscription', () => {
    const w = watcher()
    const off = subscribe('summary', 'window=1h', w.onData, w.onLive)
    const s = ready()
    const { id } = subscribeFrames(s)[0]
    s.push({ type: 'summary', id: 'someone-else', ts: 't', status: 200, data: 1 })
    // The right id on the wrong stream.
    s.push({ type: 'flows', id, ts: 't', status: 200, data: 2 })
    s.onmessage?.({ data: 'not json' })
    expect(w.data).toEqual([])
    // A frame already on its way when the subscription ended.
    off()
    expect(s.sent[s.sent.length - 1]).toEqual({ type: 'unsubscribe', id })
    s.push({ type: 'summary', id, ts: 't', status: 200, data: 3 })
    expect(w.data).toEqual([])
    expect(w.live).toEqual([])
  })
})

describe('losing the socket', () => {
  it('polls at once, reconnects after a backoff and subscribes again', () => {
    const w = watcher()
    subscribe('summary', 'window=1h', w.onData, w.onLive)
    const first = ready()
    const { id } = subscribeFrames(first)[0]
    first.push({ type: 'summary', id, ts: 't', status: 200, data: 1 })
    expect(w.live).toEqual([true])

    first.drop(1006)
    expect(w.live).toEqual([true, false])
    vi.advanceTimersByTime(499)
    expect(FakeSocket.all).toHaveLength(1)
    vi.advanceTimersByTime(1)
    expect(FakeSocket.all).toHaveLength(2)

    const second = ready()
    expect(subscribeFrames(second)).toEqual([{ type: 'subscribe', id, stream: 'summary', query: 'window=1h' }])
    // Not pushed again until the new socket has delivered.
    expect(w.live).toEqual([true, false])
    second.push({ type: 'summary', id, ts: 't', status: 200, data: 2 })
    expect(w.live).toEqual([true, false, true])
    expect(w.data).toEqual([1, 2])
  })

  it('waits longer after each failed attempt', () => {
    const w = watcher()
    subscribe('summary', '', w.onData, w.onLive)
    // Never accepted: 500 ms, then 1 s, then 2 s (random pinned to 0).
    for (const [i, wait] of [500, 1000, 2000].entries()) {
      FakeSocket.all[i].drop(1006)
      vi.advanceTimersByTime(wait - 1)
      expect(FakeSocket.all).toHaveLength(i + 1)
      vi.advanceTimersByTime(1)
      expect(FakeSocket.all).toHaveLength(i + 2)
    }
  })

  it('gives up on a socket that has gone silent', () => {
    const w = watcher()
    subscribe('summary', '', w.onData, w.onLive)
    const s = ready()
    const { id } = subscribeFrames(s)[0]
    s.push({ type: 'summary', id, ts: 't', status: 200, data: 1 })
    // Heartbeats keep it.
    for (let i = 0; i < 4; i++) {
      vi.advanceTimersByTime(15_000)
      s.push({ type: 'hb' })
    }
    expect(s.closedByClient).toBe(false)
    expect(w.live).toEqual([true])
    // Then nothing for three heartbeats and a check.
    vi.advanceTimersByTime(50_000)
    expect(s.closedByClient).toBe(true)
    expect(w.live).toEqual([true, false])
    vi.advanceTimersByTime(500)
    expect(FakeSocket.all).toHaveLength(2)
  })

  it('ignores what a replaced socket says afterwards', () => {
    const w = watcher()
    subscribe('summary', '', w.onData, w.onLive)
    const first = ready()
    const { id } = subscribeFrames(first)[0]
    first.drop(1006)
    vi.advanceTimersByTime(500)
    const second = ready()
    first.push({ type: 'summary', id, ts: 't', status: 200, data: 'stale' })
    first.drop(1006)
    expect(w.data).toEqual([])
    expect(second.closedByClient).toBe(false)
    vi.advanceTimersByTime(30_000)
    expect(FakeSocket.all).toHaveLength(2)
  })
})

describe('a refused credential', () => {
  it('reports the 4401 like a REST 401 and does not reconnect until the credential changes', () => {
    bootAuth({ authOpen: false, probe: 'ok', expired: false })
    const w = watcher()
    subscribe('summary', '', w.onData, w.onLive)
    const s = ready()
    const { id } = subscribeFrames(s)[0]
    s.push({ type: 'summary', id, ts: 't', status: 200, data: 1 })
    expect(getAuthScreen()).toBe('app')

    s.drop(4401, 'session expired')
    expect(getAuthScreen()).toBe('session-ended')
    expect(w.live).toEqual([true, false])
    vi.advanceTimersByTime(120_000)
    expect(FakeSocket.all).toHaveLength(1)

    // A new token is stored: one new socket, authenticated with it.
    setSettingsAuthToken('fls_new')
    expect(FakeSocket.all).toHaveLength(2)
    const next = FakeSocket.all[1]
    next.accept()
    expect(next.sent).toEqual([{ type: 'auth', token: 'fls_new' }])
  })

  it('shows the sign-in page when the first attempt is refused', () => {
    bootAuth({ authOpen: false, probe: 'unknown', expired: false })
    const w = watcher()
    subscribe('summary', '', w.onData, w.onLive)
    const s = FakeSocket.all[0]
    s.accept()
    s.drop(4401, 'unauthorized')
    expect(getAuthScreen()).toBe('sign-in')
  })

  it('does not treat a 4403 as signed out, and does not retry it', () => {
    bootAuth({ authOpen: false, probe: 'ok', expired: false })
    const w = watcher()
    subscribe('summary', '', w.onData, w.onLive)
    const s = FakeSocket.all[0]
    s.accept()
    s.drop(4403, 'forbidden')
    expect(getAuthScreen()).toBe('app')
    vi.advanceTimersByTime(120_000)
    expect(FakeSocket.all).toHaveLength(1)
  })

  it('reopens a working socket when the credential changes', () => {
    const w = watcher()
    subscribe('summary', '', w.onData, w.onLive)
    const s = ready()
    setSettingsAuthToken('fls_other')
    expect(s.closedByClient).toBe(true)
    expect(FakeSocket.all).toHaveLength(2)
  })
})

describe('the last subscriber leaving', () => {
  it('keeps the socket for a moment, then closes it', () => {
    const w = watcher()
    const off = subscribe('summary', '', w.onData, w.onLive)
    const s = ready()
    off()
    vi.advanceTimersByTime(4_999)
    expect(s.closedByClient).toBe(false)
    vi.advanceTimersByTime(1)
    expect(s.closedByClient).toBe(true)
    // And does not reconnect.
    vi.advanceTimersByTime(120_000)
    expect(FakeSocket.all).toHaveLength(1)
  })

  it('keeps the socket when another subscriber arrives in that moment', () => {
    const w = watcher()
    const off = subscribe('summary', '', w.onData, w.onLive)
    const s = ready()
    off()
    vi.advanceTimersByTime(3_000)
    subscribe('flows', 'limit=20', w.onData, w.onLive)
    vi.advanceTimersByTime(10_000)
    expect(s.closedByClient).toBe(false)
    expect(FakeSocket.all).toHaveLength(1)
    expect(subscribeFrames(s).map((m) => m.stream)).toEqual(['summary', 'flows'])
  })
})
