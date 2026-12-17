import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 31: the Logs sub-tab of a device.
//
// A device's page lists the syslog messages ingest received from it:
// newest first, with a severity and a text filter kept in the address,
// and older messages a page at a time. Every answer the Devices tab
// reads for these devices is stubbed, the log endpoint included, so the
// rows are the same on any stack and no real device is named.

const EXPORTER = '192.0.2.10'
const OTHER = '192.0.2.20'
const SERVER_TIME = '2026-12-17T10:16:00Z'
const EPOCH = '1970-01-01T00:00:00Z'

function device(exporter: string, sysName: string) {
  return {
    exporter,
    sys_name: sysName,
    sys_location: '',
    sys_object_id: '',
    sys_descr: '',
    flows: 0,
    bytes: 0,
    packets: 0,
    first_seen: EPOCH,
    last_seen: EPOCH,
    iface_count: 0,
    last_walked: '2026-12-17T10:10:00Z',
    last_heard: '2026-12-17T10:15:55Z',
  }
}

const DEVICES = [device(EXPORTER, 'edge-01'), device(OTHER, 'edge-02')]

type Log = {
  id: string
  received_at: string
  device_time: string | null
  facility: number
  severity: number
  hostname: string
  app: string
  procid: string
  msgid: string
  message: string
  truncated: boolean
  format: string
}

// The cursor's sequence part is larger than a JavaScript number holds,
// as the real one is; the page treats the id as text.
const SEQ = '17975000000000000'

function log(ms: number, seq: number, severity: number, app: string, message: string, over: Partial<Log> = {}): Log {
  const at = new Date(ms).toISOString()
  return {
    id: `${ms}-${SEQ}${String(seq).padStart(2, '0')}`,
    received_at: at,
    device_time: at,
    facility: 23,
    severity,
    hostname: 'edge-01.example.com',
    app,
    procid: '',
    msgid: '',
    message,
    truncated: false,
    format: 'rfc3164',
    ...over,
  }
}

const T = Date.parse('2026-12-17T10:15:02.980Z')

// Newest first. The last row of the first page and the rows after it
// were received in the same millisecond and differ only in sequence.
const NEWEST: Log[] = [
  log(T, 44, 5, 'Ebra', '%LINEPROTO-5-UPDOWN: Line protocol on Interface Ethernet1, changed state to down'),
  log(T - 1_000, 43, 3, 'Bgp', '%BGP-3-NOTIFICATION: sent to neighbor 198.51.100.7 4/0 (Hold Timer Expired)'),
  // A zone-less stamp in the device's local time (five hours behind
  // UTC), which ingest reads as UTC: the clock is right.
  log(T - 2_000, 42, 4, 'Stp', '%SPANTREE-4-TOPOLOGY_CHANGE: topology change on Ethernet7', {
    device_time: new Date(T - 2_000 - 5 * 3_600_000).toISOString(),
  }),
  // A clock that was never set: the device's own stamp is months off.
  log(T - 3_000, 41, 6, '%SYS-6-CLOCKUPDATE', 'System clock has not been set', {
    device_time: '2026-03-01T00:00:36Z',
    hostname: '',
  }),
  log(T - 4_000, 40, 7, 'Aaa', 'session opened for a config session'),
]
const OLDER: Log[] = [
  log(T - 4_000, 39, 5, 'Ebra', '%LINEPROTO-5-UPDOWN: Line protocol on Interface Ethernet2, changed state to up'),
  log(T - 4_000, 38, 2, 'Bgp', '%BGP-2-PEER_DOWN: neighbor 198.51.100.7 is down'),
  log(T - 60_000, 37, 6, 'Lldp', 'neighbor edge-02 learned on Ethernet7'),
]
const NEXT_BEFORE = NEWEST[NEWEST.length - 1].id

type Mode = 'rows' | 'empty' | 'error' | 'notfound'

type Stub = {
  mode: Mode
  // rows replaces the first page when set.
  rows: Log[] | null
  // Every request for a device's logs, in order.
  seen: { exporter: string; params: URLSearchParams }[]
}

function matches(l: Log, params: URLSearchParams): boolean {
  const sev = params.get('severity')
  if (sev !== null && l.severity > Number(sev)) return false
  const q = (params.get('q') ?? '').toLowerCase()
  if (q && !l.message.toLowerCase().includes(q) && !l.app.toLowerCase().includes(q)) return false
  return true
}

function logsAnswer(stub: Stub, exporter: string, params: URLSearchParams) {
  let logs: Log[]
  let hasMore = false
  if (stub.mode === 'empty' || exporter !== EXPORTER) {
    logs = []
  } else if (stub.rows) {
    logs = stub.rows
  } else if (params.get('before') === NEXT_BEFORE) {
    // The page after the first. It repeats the row the cursor names,
    // which a correct api never does: the list must not show it twice.
    logs = [NEWEST[NEWEST.length - 1], ...OLDER]
  } else {
    logs = NEWEST
    hasMore = true
  }
  logs = logs.filter((l) => matches(l, params))
  // A filtered first page here is short enough to be the whole range.
  if (params.get('severity') !== null || params.get('q')) hasMore = false
  return {
    exporter,
    window: '5m0s',
    server_time: SERVER_TIME,
    count: logs.length,
    has_more: hasMore,
    next_before: hasMore ? NEXT_BEFORE : '',
    logs,
  }
}

async function stubDevices(page: Page, mode: Mode = 'rows'): Promise<Stub> {
  const stub: Stub = { mode, rows: null, seen: [] }
  // Times are asserted in UTC whatever zone the install is set to.
  await page.route(
    (url) => url.pathname === '/api/config/effective',
    (route) => route.fulfill({ json: { default_theme: 'system', default_time_range: '5m', timezone: 'UTC' } }),
  )
  await page.route(
    (url) => url.pathname === '/api/devices',
    (route) =>
      route.fulfill({
        json: { count: DEVICES.length, devices: DEVICES, window: '5m0s', server_time: SERVER_TIME },
      }),
  )
  await page.route(
    (url) => url.pathname === '/api/health/exporters',
    (route) => route.fulfill({ json: { count: 0, rows: [], window: '5m0s' } }),
  )
  await page.route(
    (url) => url.pathname === '/api/interfaces',
    (route) =>
      route.fulfill({ json: { count: 0, total: 0, interfaces: [], source: 'counters', window: '5m0s' } }),
  )
  await page.route(
    (url) => url.pathname.startsWith('/api/devices/'),
    (route) => {
      const url = new URL(route.request().url())
      const path = url.pathname
      if (route.request().method() !== 'GET') return route.abort()
      if (path === '/api/devices/discovered') {
        return route.fulfill({
          json: {
            mode: 'auto',
            state: url.searchParams.get('state') ?? 'pending',
            rows: [],
            total: 0,
            pending_total: 0,
            ignored_total: 0,
            limit: 100,
            offset: 0,
            server_time: SERVER_TIME,
          },
        })
      }
      const d = DEVICES.find((x) => path === `/api/devices/${x.exporter}` || path.startsWith(`/api/devices/${x.exporter}/`))
      if (!d) return route.fulfill({ status: 404, json: { error: 'device not found' } })
      const rest = path.slice(`/api/devices/${d.exporter}`.length)
      switch (rest) {
        case '':
          return route.fulfill({ json: d })
        case '/logs':
          stub.seen.push({ exporter: d.exporter, params: url.searchParams })
          if (stub.mode === 'error') return route.fulfill({ status: 500, json: { error: 'clickhouse: timeout' } })
          if (stub.mode === 'notfound') return route.fulfill({ status: 404, json: { error: 'device not found' } })
          return route.fulfill({ json: logsAnswer(stub, d.exporter, url.searchParams) })
        case '/resources':
          return route.fulfill({ json: { exporter: d.exporter, count: 0, rows: [], window: '5m0s' } })
        case '/neighbors':
          return route.fulfill({ json: { exporter: d.exporter, count: 0, neighbors: [] } })
        case '/bgp':
          return route.fulfill({ json: { exporter: d.exporter, vrf_count: 0, peer_count: 0, vrfs: [] } })
        default:
          // SNMP has not walked these devices.
          return route.fulfill({ status: 404, json: { error: 'not found' } })
      }
    },
  )
  return stub
}

const rows = (page: Page) => page.getByTestId('device-logs-row')
const param = (page: Page, name: string) => new URL(page.url()).searchParams.get(name)
const lastSeen = (stub: Stub) => stub.seen[stub.seen.length - 1]

function expectNoErrors(errors: string[]) {
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
}

test('the Logs sub-tab lists a device\'s messages newest first and is kept in the address', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const stub = await stubDevices(page)
  await page.goto(`/?tab=devices&device=${EXPORTER}`)

  // Nothing asks for logs until the sub-tab is opened.
  await expect(page.getByTestId('devices-subtab-summary')).toBeVisible()
  await expect(page.getByTestId('device-back')).toBeVisible()
  await expect(page.getByTestId('device-logs')).toHaveCount(0)
  expect(param(page, 'dsub')).toBeNull()

  await page.getByTestId('devices-subtab-logs').click()
  await expect(page.getByTestId('device-logs-table')).toBeVisible()
  expect(param(page, 'dsub')).toBe('logs')
  expect(param(page, 'device')).toBe(EXPORTER)

  // Newest first, in the order the api gave, with the time it was
  // received, the severity as a word, the app and the message.
  await expect(rows(page)).toHaveCount(NEWEST.length)
  const first = rows(page).nth(0)
  await expect(first).toContainText('2026-12-17 10:15:02')
  await expect(first.getByTestId('device-logs-row-severity')).toHaveText('notice')
  await expect(first).toContainText('Ebra')
  await expect(first.getByTestId('device-logs-row-message')).toHaveText(NEWEST[0].message)
  await expect(rows(page).nth(1).getByTestId('device-logs-row-severity')).toHaveText('error')
  await expect(rows(page).nth(2).getByTestId('device-logs-row-severity')).toHaveText('warning')
  await expect(rows(page).nth(3).getByTestId('device-logs-row-severity')).toHaveText('info')
  await expect(rows(page).nth(4).getByTestId('device-logs-row-severity')).toHaveText('debug')
  // A device clock far from the receive time is shown beside it; one
  // that agrees is not.
  await expect(rows(page).nth(3).getByTestId('device-logs-row-detail')).toContainText('device clock: 2026-03-01 00:00:36')
  await expect(first.getByTestId('device-logs-row-detail')).not.toContainText('device clock')
  // Nor is one that is a whole zone offset away: local time, not skew.
  await expect(rows(page).nth(2).getByTestId('device-logs-row-detail')).not.toContainText('device clock')

  // The request is for this device, in the page's range, a page at a
  // time, with no filter.
  const req = stub.seen[0]
  expect(req.exporter).toBe(EXPORTER)
  expect(req.params.get('window')).toBe('5m')
  expect(req.params.get('limit')).toBe('200')
  expect(req.params.has('severity')).toBe(false)
  expect(req.params.has('q')).toBe(false)
  expect(req.params.has('before')).toBe(false)

  // A reload lands on Logs again.
  await page.reload()
  await expect(page.getByTestId('device-logs-table')).toBeVisible()
  await expect(rows(page)).toHaveCount(NEWEST.length)
  expectNoErrors(errors)
})

test('the severity and text filters go to the api and stay in the address', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const stub = await stubDevices(page)
  await page.goto(`/?tab=devices&device=${EXPORTER}&dsub=logs`)
  await expect(rows(page)).toHaveCount(NEWEST.length)
  await expect(page.getByTestId('device-logs-clear')).toHaveCount(0)

  // "error or worse" is severity 3 and everything below it.
  await page.getByTestId('device-logs-severity').selectOption('3')
  await expect(rows(page)).toHaveCount(1)
  await expect(rows(page).nth(0).getByTestId('device-logs-row-severity')).toHaveText('error')
  expect(param(page, 'dlsev')).toBe('3')
  expect(lastSeen(stub).params.get('severity')).toBe('3')

  // Typing filters once the typing pauses, not on every key.
  await page.getByTestId('device-logs-severity').selectOption('')
  await expect(rows(page)).toHaveCount(NEWEST.length)
  expect(param(page, 'dlsev')).toBeNull()
  const before = stub.seen.length
  await page.getByTestId('device-logs-filter').pressSequentially('lineproto', { delay: 20 })
  await expect(rows(page)).toHaveCount(1)
  await expect.poll(() => param(page, 'dlq')).toBe('lineproto')
  expect(lastSeen(stub).params.get('q')).toBe('lineproto')
  // Nine keys, far fewer requests.
  expect(stub.seen.length - before).toBeLessThanOrEqual(3)

  // Both at once, and a reload keeps the sub-tab and both filters.
  await page.getByTestId('device-logs-severity').selectOption('5')
  await expect.poll(() => lastSeen(stub).params.get('severity')).toBe('5')
  expect(lastSeen(stub).params.get('q')).toBe('lineproto')
  expect(param(page, 'dlsev')).toBe('5')
  expect(param(page, 'dlq')).toBe('lineproto')
  await page.reload()
  await expect(page.getByTestId('device-logs-severity')).toHaveValue('5')
  await expect(page.getByTestId('device-logs-filter')).toHaveValue('lineproto')
  await expect(rows(page)).toHaveCount(1)
  expect(lastSeen(stub).params.get('severity')).toBe('5')
  expect(lastSeen(stub).params.get('q')).toBe('lineproto')
  expect(param(page, 'dsub')).toBe('logs')

  // Clearing shows everything and takes both out of the address.
  await page.getByTestId('device-logs-clear').click()
  await expect(rows(page)).toHaveCount(NEWEST.length)
  expect(param(page, 'dlsev')).toBeNull()
  expect(param(page, 'dlq')).toBeNull()
  expect(param(page, 'dsub')).toBe('logs')
  expectNoErrors(errors)
})

test('"load older" continues from the cursor with no row twice, then says the range has ended', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const stub = await stubDevices(page)
  await page.goto(`/?tab=devices&device=${EXPORTER}&dsub=logs`)
  await expect(rows(page)).toHaveCount(NEWEST.length)
  await expect(page.getByTestId('device-logs-end')).toHaveCount(0)
  await expect(page.getByTestId('device-logs-paused')).toHaveCount(0)

  await page.getByTestId('device-logs-older').click()
  // The stubbed page repeats the row the cursor names; it is listed
  // once. The rows of that same millisecond that follow are all there.
  await expect(rows(page)).toHaveCount(NEWEST.length + OLDER.length)
  expect(lastSeen(stub).params.get('before')).toBe(NEXT_BEFORE)
  expect(lastSeen(stub).params.get('limit')).toBe('200')
  const shown = await page.getByTestId('device-logs-row-message').allTextContents()
  expect(shown).toEqual([...NEWEST, ...OLDER].map((l) => l.message))
  await expect(page.getByTestId('device-logs-count')).toContainText(String(NEWEST.length + OLDER.length))

  // No more to load, and the list no longer moves under the reader.
  await expect(page.getByTestId('device-logs-end')).toBeVisible()
  await expect(page.getByTestId('device-logs-older')).toHaveCount(0)
  await expect(page.getByTestId('device-logs-paused')).toBeVisible()

  // Back to the newest page.
  await page.getByTestId('device-logs-newest').click()
  await expect(rows(page)).toHaveCount(NEWEST.length)
  await expect(page.getByTestId('device-logs-paused')).toHaveCount(0)
  await expect(page.getByTestId('device-logs-older')).toBeVisible()
  expectNoErrors(errors)
})

test('a device that sent nothing says so, with what to configure', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubDevices(page, 'empty')
  await page.goto(`/?tab=devices&device=${EXPORTER}&dsub=logs`)

  await expect(page.getByTestId('device-logs-empty')).toContainText('No logs from this device in this range')
  await expect(page.getByTestId('device-logs-hint')).toContainText('send syslog to this server')
  await expect(page.getByTestId('device-logs-hint')).toContainText('UDP port 514')
  await expect(page.getByTestId('device-logs-table')).toHaveCount(0)
  await expect(page.getByTestId('device-logs-error')).toHaveCount(0)

  // With a filter set, the filter is what is said to match nothing.
  await page.getByTestId('device-logs-severity').selectOption('3')
  await expect(page.getByTestId('device-logs-empty-filtered')).toContainText('No messages match these filters')
  await expect(page.getByTestId('device-logs-empty')).toHaveCount(0)
  await page.getByTestId('device-logs-empty-clear').click()
  await expect(page.getByTestId('device-logs-empty')).toBeVisible()
  expect(param(page, 'dlsev')).toBeNull()
  expectNoErrors(errors)
})

test('a failed request is shown as a failure, never as "no logs"', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const stub = await stubDevices(page, 'error')
  await page.goto(`/?tab=devices&device=${EXPORTER}&dsub=logs`)

  await expect(page.getByTestId('device-logs-error')).toContainText('500', { timeout: 15_000 })
  await expect(page.getByTestId('device-logs-empty')).toHaveCount(0)
  await expect(page.getByTestId('device-logs-empty-filtered')).toHaveCount(0)
  await expect(page.getByTestId('device-logs-table')).toHaveCount(0)

  // Nor with a filter set.
  await page.getByTestId('device-logs-severity').selectOption('3')
  await expect(page.getByTestId('device-logs-error')).toBeVisible({ timeout: 15_000 })
  await expect(page.getByTestId('device-logs-empty-filtered')).toHaveCount(0)
  expect(stub.seen.length).toBeGreaterThan(0)
  expectNoErrors(errors)
})

test('a device the api does not list says so in words', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubDevices(page, 'notfound')
  await page.goto(`/?tab=devices&device=${EXPORTER}&dsub=logs`)

  await expect(page.getByTestId('device-logs-error')).toContainText('this device is not listed', { timeout: 15_000 })
  await expect(page.getByTestId('device-logs-empty')).toHaveCount(0)
  expectNoErrors(errors)
})

test('a message is drawn as text and cannot widen the page', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const dialogs: string[] = []
  page.on('dialog', (d) => {
    dialogs.push(d.message())
    void d.dismiss()
  })
  const stub = await stubDevices(page)
  const markup = '<img src=x onerror=alert(1)><script>alert(2)</script>'
  const token = 'A'.repeat(1500)
  stub.rows = [
    log(T, 50, 3, '<b>app</b>', `${markup} ${token}`, { hostname: '<i>host</i>', truncated: true }),
    // Bytes an older api might pass through: an escape sequence, a
    // carriage return and a right-to-left override.
    log(T - 1_000, 49, 6, 'Cli', 'before\u001b[31mred\rafter\u202eend'),
  ]
  await page.setViewportSize({ width: 1100, height: 800 })
  await page.goto(`/?tab=devices&device=${EXPORTER}&dsub=logs`)
  await expect(rows(page)).toHaveCount(2)

  // The markup is on screen as the characters the device sent.
  const hostile = rows(page).nth(0)
  await expect(hostile.getByTestId('device-logs-row-message')).toContainText('<img src=x onerror=alert(1)>')
  await expect(hostile).toContainText('<b>app</b>')
  await expect(hostile.getByTestId('device-logs-row-detail')).toContainText('<i>host</i>')
  const made = await page
    .getByTestId('device-logs-table')
    .evaluate((el) => el.querySelectorAll('img, script, b, i').length)
  expect(made).toBe(0)
  expect(dialogs).toEqual([])
  await expect(hostile.getByTestId('device-logs-row-truncated')).toBeVisible()

  // Control characters are spaces by the time they are drawn.
  await expect(rows(page).nth(1).getByTestId('device-logs-row-message')).toHaveText('before [31mred after end')

  // 1500 characters with nowhere to break still fit the page, cut to
  // a few lines until opened.
  const fits = async () => {
    const doc = await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)
    const panel = await page.getByTestId('device-logs').evaluate((el) => el.scrollWidth <= el.clientWidth + 1)
    const cell = await hostile.getByTestId('device-logs-row-message').boundingBox()
    return doc && panel && cell !== null && cell.x + cell.width <= 1100 + 0.5
  }
  expect(await fits()).toBe(true)
  const expand = page.getByTestId(`device-logs-expand-${stub.rows[0].id}`)
  await expect(expand).toHaveAttribute('aria-expanded', 'false')
  const closed = await hostile.getByTestId('device-logs-row-message').boundingBox()
  await expand.click()
  await expect(expand).toHaveAttribute('aria-expanded', 'true')
  const open = await hostile.getByTestId('device-logs-row-message').boundingBox()
  expect(open?.height ?? 0).toBeGreaterThan(closed?.height ?? Infinity)
  expect(await fits()).toBe(true)
  expectNoErrors(errors)
})

test('the filter belongs to its device, and Logs leaves the address with the sub-tab and the tab', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const stub = await stubDevices(page)
  await page.goto(`/?tab=devices&device=${EXPORTER}&dsub=logs&dlsev=4&dlq=bgp`)
  await expect(page.getByTestId('device-logs-severity')).toHaveValue('4')
  await expect(page.getByTestId('device-logs-filter')).toHaveValue('bgp')
  await expect(rows(page)).toHaveCount(1)
  expect(lastSeen(stub).params.get('severity')).toBe('4')
  expect(lastSeen(stub).params.get('q')).toBe('bgp')

  // Another device: still on Logs, with no filter carried over.
  await page.getByTestId('device-row').nth(1).click()
  await expect(page.getByTestId('device-logs-empty')).toBeVisible()
  expect(param(page, 'device')).toBe(OTHER)
  expect(param(page, 'dsub')).toBe('logs')
  expect(param(page, 'dlsev')).toBeNull()
  expect(param(page, 'dlq')).toBeNull()
  await expect(page.getByTestId('device-logs-severity')).toHaveValue('')
  await expect(page.getByTestId('device-logs-filter')).toHaveValue('')
  expect(lastSeen(stub).exporter).toBe(OTHER)
  expect(lastSeen(stub).params.has('severity')).toBe(false)
  expect(lastSeen(stub).params.has('q')).toBe(false)

  // Another sub-tab: all three parameters go, and the requests stop.
  await page.getByTestId('device-row').nth(0).click()
  await expect(rows(page)).toHaveCount(NEWEST.length)
  await page.getByTestId('device-logs-severity').selectOption('3')
  await expect.poll(() => param(page, 'dlsev')).toBe('3')
  await page.getByTestId('devices-subtab-summary').click()
  await expect(page.getByTestId('device-logs')).toHaveCount(0)
  expect(param(page, 'dsub')).toBeNull()
  expect(param(page, 'dlsev')).toBeNull()
  expect(param(page, 'dlq')).toBeNull()
  expect(param(page, 'device')).toBe(EXPORTER)

  // Another tab: the same.
  await page.getByTestId('devices-subtab-logs').click()
  await page.getByTestId('device-logs-severity').selectOption('3')
  await expect.poll(() => param(page, 'dlsev')).toBe('3')
  await page.getByTestId('tab-alerts').click()
  await expect(page.getByTestId('tab-panel-alerts')).toBeVisible()
  expect(param(page, 'dsub')).toBeNull()
  expect(param(page, 'dlsev')).toBeNull()
  expect(param(page, 'dlq')).toBeNull()
  expectNoErrors(errors)
})

test('no other sub-tab asks for logs', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const stub = await stubDevices(page)
  await page.goto(`/?tab=devices&device=${EXPORTER}`)
  await expect(page.getByTestId('device-back')).toBeVisible()
  for (const sub of ['interfaces', 'neighbors', 'bgp', 'summary']) {
    await page.getByTestId(`devices-subtab-${sub}`).click()
    await page.waitForTimeout(300)
  }
  expect(stub.seen).toEqual([])
  expect(param(page, 'dsub')).toBeNull()
  expectNoErrors(errors)
})
