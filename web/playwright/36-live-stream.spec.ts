import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 35: the live stream (WS /api/stream).
//
// Every other spec runs with the stream switched off (see
// playwright.config.ts) and so covers the polling path. This one turns
// it back on and runs against the real stack, through nginx: the
// socket opens and is upgraded, the token travels in the first frame
// and never in the address, the Overview's and the live tail's data
// arrive as frames, and a query the stream is feeding stops polling.

// No stored state: without the "flowscope.stream" = "off" entry the
// suite sets by default, the app opens the stream.
test.use({ storageState: { cookies: [], origins: [] } })

type Frame = { type?: string; id?: string; stream?: string; query?: string; status?: number; token?: string }

type Socket = {
  url: string
  sent: Frame[]
  received: Array<Frame & { at: number }>
}

// watchStream records every socket the page opens to /api/stream and
// the frames on it. Call it before the page loads: the auth frame is
// sent as soon as the socket opens.
function watchStream(page: Page): Socket[] {
  const sockets: Socket[] = []
  page.on('websocket', (ws) => {
    if (!new URL(ws.url()).pathname.endsWith('/api/stream')) return
    const s: Socket = { url: ws.url(), sent: [], received: [] }
    sockets.push(s)
    const parse = (payload: string | Buffer): Frame | null => {
      try {
        return JSON.parse(payload.toString()) as Frame
      } catch {
        return null
      }
    }
    ws.on('framesent', (f) => {
      const frame = parse(f.payload)
      if (frame) s.sent.push(frame)
    })
    ws.on('framereceived', (f) => {
      const frame = parse(f.payload)
      if (frame) s.received.push({ ...frame, at: Date.now() })
    })
  })
  return sockets
}

test('the overview is pushed over the stream and stops polling', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const sockets = watchStream(page)
  // When each poll of an endpoint only the Overview reads was made.
  const polls: number[] = []
  page.on('request', (req) => {
    if (new URL(req.url()).pathname === '/api/health/streams') polls.push(Date.now())
  })

  await page.goto('/')
  await expect(page.getByTestId('overview-health-panel')).toBeVisible()

  // One socket, with nothing in its address but the path.
  await expect.poll(() => sockets.length).toBe(1)
  const s = sockets[0]
  expect(new URL(s.url).search).toBe('')
  expect(new URL(s.url).pathname).toBe('/api/stream')

  // The first frame authenticates; the api says ready before anything else.
  await expect.poll(() => s.received.some((f) => f.type === 'ready')).toBe(true)
  expect(s.sent[0]?.type).toBe('auth')
  expect(s.received[0]?.type).toBe('ready')

  // The Overview subscribed to its streams, the ranged ones with the
  // query string their REST call sends.
  await expect
    .poll(() => s.sent.filter((f) => f.type === 'subscribe').map((f) => f.stream).sort())
    .toEqual(
      expect.arrayContaining(['alert_summary', 'alerts', 'devices', 'exporters', 'ingest', 'storage', 'streams', 'summary']),
    )
  const summarySub = s.sent.find((f) => f.type === 'subscribe' && f.stream === 'summary')
  expect(summarySub?.query).toMatch(/^window=/)

  // Their data arrives as frames carrying the endpoint's answer.
  await expect.poll(() => s.received.some((f) => f.type === 'summary' && f.status === 200)).toBe(true)
  await expect.poll(() => s.received.some((f) => f.type === 'streams' && f.status === 200)).toBe(true)

  // From the first "streams" frame on, that query is fed by the socket
  // and is not polled: over two of its 5 s intervals, frames keep
  // arriving and no request is made. One second of grace covers a poll
  // that was already on its way when the frame landed.
  const first = s.received.find((f) => f.type === 'streams' && f.status === 200)!
  const framesBefore = s.received.filter((f) => f.type === 'streams').length
  await page.waitForTimeout(11_000)
  expect(s.received.filter((f) => f.type === 'streams').length).toBeGreaterThan(framesBefore)
  expect(polls.filter((at) => at > first.at + 1_000)).toEqual([])

  // Still the one socket: nothing made it reconnect.
  expect(sockets).toHaveLength(1)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('the live tail is pushed over the stream', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const sockets = watchStream(page)

  await page.goto('/?tab=flows&fs=live')
  await expect(page.getByTestId('live-tail-scope')).toBeVisible({ timeout: 10_000 })

  await expect.poll(() => sockets.length).toBe(1)
  const s = sockets[0]
  await expect.poll(() => s.sent.some((f) => f.type === 'subscribe' && f.stream === 'flows')).toBe(true)
  const sub = s.sent.find((f) => f.type === 'subscribe' && f.stream === 'flows')
  expect(sub?.query).toBe('limit=20')
  // The rows come as "flows" frames, each for that subscription.
  await expect.poll(() => s.received.some((f) => f.type === 'flows' && f.status === 200 && f.id === sub?.id)).toBe(true)

  // Pausing the tail ends the subscription, as it ends the polling.
  await page.getByTestId('live-tail-pause').click()
  await expect.poll(() => s.sent.some((f) => f.type === 'unsubscribe' && f.id === sub?.id)).toBe(true)

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})
