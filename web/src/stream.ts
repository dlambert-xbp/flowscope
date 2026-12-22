// The live stream client: one WebSocket for the page (WS /api/stream),
// shared by every component that wants live data.
//
// A component does not talk to the socket. It keeps its useQuery, with
// the REST call and the polling interval it always had, and adds
// useStreamed next to it. While the socket is delivering that query's
// data, useStreamed writes each frame into the query's cache and says
// so, and the component turns its polling off. Whenever the socket is
// not delivering (it cannot connect, it dropped, the api refused the
// subscription, the endpoint answered an error), useStreamed says so
// and the component polls exactly as before. Nothing is lost when the
// stream is unavailable; it is only slower to notice changes.
//
// The decisions (connect, wait, give up, push or poll) are the pure
// functions in lib/streamState.ts. This file does what they say.

import { hashKey, useQueryClient, type QueryKey } from '@tanstack/react-query'
import { useEffect, useRef, useState, useSyncExternalStore } from 'react'
import { openStream, type StreamFrame, type StreamName, type StreamSocket } from './api'
import { onCredentialChange } from './authSession'
import { IDLE, pushed, silentTooLong, step, type StreamConn, type StreamEvent } from './lib/streamState'

type Sub = {
  id: string
  stream: StreamName
  query: string
  onData: (data: unknown) => void
  onLive: (live: boolean) => void
  // Status of the newest frame since the socket became ready: null
  // before the first, 0 when the api refused the subscription.
  lastStatus: number | null
  live: boolean
}

// How long the socket is kept after the last subscriber leaves, so
// switching tabs does not close and reopen it.
const LINGER_MS = 5_000
// How often a socket is checked for having gone silent.
const WATCH_MS = 5_000

let conn: StreamConn = IDLE
let socket: StreamSocket | null = null
// Counts sockets. A handler of an earlier socket finds a different
// number and does nothing.
let generation = 0
let heartbeatMs = 15_000
let lastFrameAt = 0
let readyAt = 0
let nextId = 1
const subs = new Map<string, Sub>()
let retryTimer: ReturnType<typeof setTimeout> | undefined
let lingerTimer: ReturnType<typeof setTimeout> | undefined
let watchTimer: ReturnType<typeof setInterval> | undefined

function refresh(sub: Sub) {
  const live = pushed(conn.phase, sub.lastStatus)
  if (live === sub.live) return
  sub.live = live
  sub.onLive(live)
}

function closeSocket() {
  generation++
  socket?.close()
  socket = null
}

function closedEvent(code: number): StreamEvent {
  return {
    type: 'closed',
    code,
    readyForMs: conn.phase === 'ready' ? Date.now() - readyAt : 0,
    rand: Math.random(),
  }
}

function open() {
  closeSocket()
  const gen = generation
  lastFrameAt = Date.now()
  try {
    socket = openStream({
      onReady: (hb) => {
        if (gen !== generation) return
        heartbeatMs = hb
        lastFrameAt = Date.now()
        dispatch({ type: 'ready' })
      },
      onFrame: (frame) => {
        if (gen !== generation) return
        lastFrameAt = Date.now()
        onFrame(frame)
      },
      onClose: (code) => {
        if (gen !== generation) return
        socket = null
        dispatch(closedEvent(code))
      },
    })
  } catch {
    // The browser would not even try (no WebSocket, a blocked
    // address). Handled as a failed attempt, after this call returns.
    setTimeout(() => {
      if (gen === generation) dispatch(closedEvent(0))
    }, 0)
  }
}

function onFrame(frame: StreamFrame) {
  if (frame.type === 'hb') return
  const sub = subs.get(frame.id)
  if (!sub) return // unsubscribed while the frame was on its way
  if (frame.type === 'rejected') {
    sub.lastStatus = 0
  } else {
    if (frame.type !== sub.stream) return
    sub.lastStatus = frame.status
    // Data first, so the query has it by the time polling stops.
    if (frame.status === 200) sub.onData(frame.data)
  }
  refresh(sub)
}

function dispatch(e: StreamEvent) {
  const next = step(conn, e)
  if (next === conn) return
  conn = next
  clearTimeout(retryTimer)
  if (next.phase !== 'ready') {
    // What each subscription last received came from a socket that is
    // gone: every one of them polls until a new socket delivers.
    for (const sub of subs.values()) {
      sub.lastStatus = null
      refresh(sub)
    }
  }
  switch (next.phase) {
    case 'connecting':
      open()
      break
    case 'ready':
      readyAt = Date.now()
      for (const sub of subs.values()) socket?.subscribe(sub.id, sub.stream, sub.query)
      break
    case 'waiting':
      closeSocket()
      retryTimer = setTimeout(() => dispatch({ type: 'retry' }), next.delayMs)
      break
    case 'idle':
    case 'blocked':
      closeSocket()
      break
  }
  watch()
}

// watch runs the silence check while a socket is open.
function watch() {
  const open = conn.phase === 'connecting' || conn.phase === 'ready'
  if (!open) {
    clearInterval(watchTimer)
    watchTimer = undefined
    return
  }
  if (watchTimer !== undefined) return
  watchTimer = setInterval(() => {
    if (!silentTooLong(conn.phase, Date.now() - lastFrameAt, heartbeatMs)) return
    const e = closedEvent(0)
    closeSocket()
    dispatch(e)
  }, WATCH_MS)
}

// STREAM_SWITCH_KEY is a switch in localStorage: with the value "off"
// this browser never opens the stream and every query polls, as if the
// api had no WebSocket. It is read when a component subscribes. The
// Playwright suite sets it for every spec (playwright.config.ts): most
// specs stub REST answers, and a live socket would write the real data
// over the stubbed. It is also how to rule the stream out when a view
// looks wrong.
export const STREAM_SWITCH_KEY = 'flowscope.stream'

function switchedOff(): boolean {
  try {
    return localStorage.getItem(STREAM_SWITCH_KEY) === 'off'
  } catch {
    return false
  }
}

// A socket opened with the old credential says nothing about the new
// one (and may have been refused): start over.
onCredentialChange(() => dispatch({ type: 'credential' }))

// subscribe asks for one stream. onData gets the body of every frame
// that carried a 200; onLive is told whenever "the socket is
// delivering this" changes (it starts false). The function returned
// ends the subscription.
export function subscribe(
  stream: StreamName,
  query: string,
  onData: (data: unknown) => void,
  onLive: (live: boolean) => void,
): () => void {
  if (switchedOff()) return () => {}
  const sub: Sub = { id: `s${nextId++}`, stream, query, onData, onLive, lastStatus: null, live: false }
  subs.set(sub.id, sub)
  clearTimeout(lingerTimer)
  if (conn.phase === 'ready') socket?.subscribe(sub.id, stream, query)
  dispatch({ type: 'wanted' })
  return () => {
    if (!subs.delete(sub.id)) return
    if (conn.phase === 'ready') socket?.unsubscribe(sub.id)
    if (subs.size > 0) return
    clearTimeout(lingerTimer)
    lingerTimer = setTimeout(() => {
      if (subs.size === 0) dispatch({ type: 'unwanted' })
    }, LINGER_MS)
  }
}

// useStreamed feeds one query from the live stream and reports whether
// it is doing so. Put it beside the useQuery it feeds, with that
// query's key and the query string its REST call sends, and turn the
// query's polling off while it returns true:
//
//   const live = useStreamed('summary', 'window=1h', ['summary', rangeKey])
//   useQuery({ queryKey: ['summary', rangeKey], queryFn: ..., refetchInterval: live ? false : 2000 })
//
// query null means "do not stream this now" (the view is paused, or
// shows a fixed past range): no subscription, and the answer is false.
//
// A hidden browser tab is not subscribed either. Its queries do not
// poll while it is hidden (TanStack Query's default), and a tab left
// open in the background should not keep the api querying for it. When
// the tab is shown again the subscription is made anew and the api
// answers it at once.
export function useStreamed(stream: StreamName, query: string | null, queryKey: QueryKey): boolean {
  const qc = useQueryClient()
  const [live, setLive] = useState(false)
  const visible = useSyncExternalStore(onVisibility, pageVisible, () => true)
  const want = visible ? query : null
  // What this render wants, for a frame that lands after a render
  // changed it and before the effect below has caught up: a tail that
  // was just paused must not take one more frame.
  const wantRef = useRef(want)
  wantRef.current = want
  const keyHash = hashKey(queryKey)
  useEffect(() => {
    if (want === null) return
    // The key as it was when this subscription was made: a frame that
    // arrives between a key change and the re-subscription belongs to
    // the old key.
    const off = subscribe(
      stream,
      want,
      (data) => {
        if (wantRef.current === want) qc.setQueryData(queryKey, data)
      },
      setLive,
    )
    return () => {
      off()
      setLive(false)
    }
    // queryKey is compared by its hash: callers build a new array on
    // every render.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [qc, stream, want, keyHash])
  return live && want !== null
}

function pageVisible(): boolean {
  return typeof document === 'undefined' || document.visibilityState !== 'hidden'
}

function onVisibility(cb: () => void): () => void {
  if (typeof document === 'undefined') return () => {}
  document.addEventListener('visibilitychange', cb)
  return () => document.removeEventListener('visibilitychange', cb)
}

// For tests: the state of a page that has just loaded.
export function resetStreamForTest() {
  clearTimeout(retryTimer)
  clearTimeout(lingerTimer)
  clearInterval(watchTimer)
  watchTimer = undefined
  closeSocket()
  subs.clear()
  conn = IDLE
}
