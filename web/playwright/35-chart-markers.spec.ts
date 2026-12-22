import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 35: event markers on an interface's rate chart.
//
// The chart marks the device's alerts that opened in the charted
// window and the anomalies seen in it: a line with a glyph above the
// plot, one glyph for several that fall within a few pixels, and a
// note on hover or focus that says what each is. An "Events" switch on
// the chart header turns them off and is kept in the address, and a
// count under the chart links to the lists.
//
// The first test runs against whatever the stack holds, which may be
// no device, no interface or no event: it asserts the switch and the
// count, and glyphs only against the count. The others stub every
// answer, so the events are the same on any stack.

const EDGE = '192.0.2.50'
const QUIET = '192.0.2.51'
const BROKEN = '192.0.2.52'
// A device that is not listed: its alert must not be on anyone's chart.
const OTHER = '192.0.2.99'
const EPOCH = '1970-01-01T00:00:00Z'

const iso = (ms: number) => new Date(ms).toISOString()

function device(exporter: string, sysName: string, nowMs: number) {
  return {
    exporter,
    sys_name: sysName,
    sys_location: '',
    sys_object_id: '',
    sys_descr: '',
    flows: 10,
    bytes: 1000,
    packets: 10,
    first_seen: EPOCH,
    last_seen: iso(nowMs - 5_000),
    iface_count: 1,
    last_walked: iso(nowMs - 300_000),
    last_heard: iso(nowMs - 5_000),
  }
}

function alert(id: string, exporter: string, severity: string, state: string, openedMs: number, title: string) {
  return {
    id,
    instance_id: 'seed_interface_down',
    rule_id: 'interface_down',
    severity,
    state,
    scope: exporter,
    scope_display: '',
    group_key: id,
    title,
    body: 'stubbed for the chart-markers spec',
    runbook: '',
    actor: 'engine',
    opened_at: iso(openedMs),
    first_opened_at: iso(openedMs),
    last_active_at: iso(openedMs + 30_000),
    labels: { exporter },
    exporter,
  }
}

function anomaly(id: string, exporter: string, openedMs: number) {
  return {
    ...alert(id, exporter, 'warning', 'opened', openedMs, `e2e anomaly ${id}`),
    instance_id: 'seed_top_talker_baseline_anomaly',
    rule_id: 'top_talker_baseline_anomaly',
    scope: '198.51.100.7 → 203.0.113.9',
    labels: { exporter, src_addr: '198.51.100.7', dst_addr: '203.0.113.9', ratio: '5.00' },
    active: true,
    ended_at: null,
  }
}

// What the app asked /api/anomalies and /api/alerts for, newest last.
type Asked = {
  list: 'anomalies' | 'alerts'
  state?: string
  exporter: string | null
  from: string | null
  to: string | null
  hours: string | null
}

// stubAll answers everything the device page reads. Times are set
// against the clock of the run, in whole seconds, because the chart's
// window is a trailing one: fixed dates would fall out of it.
//
// On the edge device, inside the charted points (the last 4.5 minutes):
//   -240 s and -239 s  two alerts, critical and warning  → one glyph, "2"
//   -180 s and -179 s  five anomalies                    → one glyph, "5"
//   -120 s             one closed info alert             → a triangle
//    -60 s             one anomaly                       → a diamond
// and outside what the chart may show: an alert on another device, and
// an alert on the edge that opened two hours ago.
async function stubAll(page: Page, opts: { alertsFail?: boolean } = {}): Promise<Asked[]> {
  const nowMs = Math.floor(Date.now() / 1000) * 1000
  const at = (secondsAgo: number) => nowMs - secondsAgo * 1000
  const devices = [device(EDGE, 'edge-01', nowMs), device(QUIET, 'quiet-01', nowMs), device(BROKEN, 'broken-01', nowMs)]
  const unresolved = [
    alert('a1', EDGE, 'critical', 'opened', at(240), 'e2e interface down'),
    alert('a2', EDGE, 'warning', 'acknowledged', at(239), 'e2e utilization high'),
    alert('a4', OTHER, 'critical', 'opened', at(200), 'e2e alert on another device'),
    alert('a5', EDGE, 'critical', 'opened', at(7200), 'e2e alert from two hours ago'),
    alert('a6', BROKEN, 'warning', 'opened', at(150), 'e2e alert on the broken device'),
  ]
  const closed = [alert('a3', EDGE, 'info', 'closed', at(120), 'e2e fan failed')]
  const anomalies = [
    anomaly('n1', EDGE, at(60)),
    anomaly('n2', EDGE, at(179)),
    anomaly('n3', EDGE, at(179)),
    anomaly('n4', EDGE, at(180)),
    anomaly('n5', EDGE, at(180)),
    anomaly('n6', EDGE, at(180)),
  ]
  const asked: Asked[] = []

  await page.route(
    (url) => url.pathname === '/api/config/effective',
    (route) => route.fulfill({ json: { default_theme: 'system', default_time_range: '1h', timezone: 'UTC' } }),
  )
  await page.route(
    (url) => url.pathname === '/api/devices',
    (route) =>
      route.fulfill({ json: { count: devices.length, devices, window: '1h0m0s', server_time: iso(nowMs) } }),
  )
  await page.route(
    (url) => url.pathname === '/api/health/exporters',
    (route) => route.fulfill({ json: { count: 0, rows: [], window: '1h0m0s' } }),
  )
  await page.route(
    (url) => url.pathname === '/api/interfaces',
    (route) => {
      const exporter = new URL(route.request().url()).searchParams.get('exporter') ?? ''
      const d = devices.find((x) => x.exporter === exporter)
      const rows = d
        ? [
            {
              exporter,
              sys_name: d.sys_name,
              ifindex: 1,
              if_descr: 'Ethernet1',
              if_alias: '',
              last_seen: iso(nowMs - 5_000),
              in_bps_latest: 8_000_000,
              out_bps_latest: 2_000_000,
              in_bps_peak: 16_000_000,
              out_bps_peak: 4_000_000,
              source: 'counters',
            },
          ]
        : []
      return route.fulfill({
        json: { count: rows.length, total: rows.length, interfaces: rows, source: 'counters', window: '1h0m0s' },
      })
    },
  )
  await page.route(
    (url) => /^\/api\/interfaces\/[^/]+\/\d+\/timeseries$/.test(url.pathname),
    (route) => {
      const [, , , exporter, ifindex] = new URL(route.request().url()).pathname.split('/')
      // A point every 15 s from 285 s ago to 15 s ago.
      const points = Array.from({ length: 19 }, (_, i) => ({
        ts: iso(at(285 - i * 15)),
        in_bps: 8_000_000 + i * 100_000,
        out_bps: 2_000_000 + i * 50_000,
      }))
      return route.fulfill({
        json: {
          exporter,
          sys_name: devices.find((d) => d.exporter === exporter)?.sys_name ?? '',
          ifindex: Number(ifindex),
          if_descr: 'Ethernet1',
          if_alias: '',
          window_seconds: 3600,
          source: 'counters',
          step_seconds: 0,
          points,
        },
      })
    },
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
            server_time: iso(nowMs),
          },
        })
      }
      const d = devices.find((x) => path === `/api/devices/${x.exporter}` || path.startsWith(`/api/devices/${x.exporter}/`))
      if (!d) return route.fulfill({ status: 404, json: { error: 'device not found' } })
      switch (path.slice(`/api/devices/${d.exporter}`.length)) {
        case '':
          return route.fulfill({ json: d })
        case '/resources':
          return route.fulfill({ json: { exporter: d.exporter, count: 0, rows: [], window: '1h0m0s' } })
        case '/neighbors':
          return route.fulfill({ json: { exporter: d.exporter, count: 0, neighbors: [] } })
        case '/bgp':
          return route.fulfill({ json: { exporter: d.exporter, vrf_count: 0, peer_count: 0, vrfs: [] } })
        default:
          return route.fulfill({ status: 404, json: { error: 'not found' } })
      }
    },
  )
  await page.route(
    (url) => url.pathname === '/api/alerts',
    (route) => {
      if (opts.alertsFail) return route.fulfill({ status: 500, json: { error: 'clickhouse is away' } })
      const q = new URL(route.request().url()).searchParams
      const state = q.get('state') ?? ''
      const exporter = q.get('exporter')
      asked.push({ list: 'alerts', state, exporter, from: q.get('from'), to: q.get('to'), hours: null })
      const inState =
        state === 'all'
          ? [...unresolved, ...closed]
          : state === 'closed'
            ? closed
            : state === 'open'
              ? unresolved.filter((a) => a.state === 'opened')
              : state === 'acknowledged'
                ? unresolved.filter((a) => a.state === 'acknowledged')
                : unresolved
      // The window is not applied: the chart keeps what opened in it,
      // and the two-hour-old alert must stay off it whatever the api says.
      const rows = exporter ? inState.filter((a) => a.exporter === exporter) : inState
      return route.fulfill({ json: { count: rows.length, alerts: rows, state, truncated: false } })
    },
  )
  // One alert by id, for the detail a marker opens.
  await page.route(
    (url) => /^\/api\/alerts\/a\d$/.test(url.pathname),
    (route) => {
      const id = new URL(route.request().url()).pathname.split('/').pop()
      const found = [...unresolved, ...closed].find((a) => a.id === id)
      if (!found) return route.fulfill({ status: 404, json: { error: 'alert not found' } })
      return route.fulfill({ json: { alert: found, timeline: [], flows: [], flows_source: 'none' } })
    },
  )
  await page.route(
    (url) => url.pathname === '/api/alerts/summary',
    (route) =>
      route.fulfill({
        json: { open_critical: 3, open_warning: 1, open_info: 0, acknowledged: 1, closed_last_24h: 1 },
      }),
  )
  await page.route(
    (url) => url.pathname === '/api/anomalies',
    (route) => {
      const q = new URL(route.request().url()).searchParams
      const a: Asked = { list: 'anomalies', exporter: q.get('exporter'), from: q.get('from'), to: q.get('to'), hours: q.get('hours') }
      asked.push(a)
      if (a.exporter === BROKEN) return route.fulfill({ status: 500, json: { error: 'clickhouse is away' } })
      const limit = Number(q.get('limit') ?? '100')
      const all = a.exporter ? anomalies.filter((x) => x.exporter === a.exporter) : anomalies
      return route.fulfill({
        json: {
          anomalies: all.slice(0, limit),
          total: all.length,
          hours: Number(a.hours ?? '24'),
          from: a.from ?? iso(nowMs - 86_400_000),
          to: a.to ?? iso(nowMs),
          server_time: iso(nowMs),
        },
      })
    },
  )
  return asked
}

const markers = (page: Page) => page.getByTestId('chart-marker')
const param = (page: Page, name: string) => new URL(page.url()).searchParams.get(name)

// openChart opens the first interface's chart of the selected device.
async function openChart(page: Page) {
  await page.getByTestId('devices-subtab-interfaces').click()
  await page.getByTestId('device-iface-row').first().getByTestId('device-iface-chart').click()
  await expect(page.getByTestId('chart-events-toggle')).toBeVisible()
}

test('the Events switch and the count render on whatever the stack holds', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await page.goto('/?tab=devices')
  await expect(page.getByTestId('tab-panel-devices')).toBeVisible()

  const deviceRows = page.getByTestId('device-row')
  await expect(deviceRows.first().or(page.getByTestId('devices-empty'))).toBeVisible({ timeout: 10_000 })
  test.skip((await deviceRows.count()) === 0, 'no device on this stack')
  await deviceRows.first().click()
  await page.getByTestId('devices-subtab-interfaces').click()

  // A device may have no interface with samples in the window.
  const ifaceRows = page.getByTestId('device-iface-row')
  try {
    await expect(ifaceRows.first()).toBeVisible({ timeout: 10_000 })
  } catch {
    test.skip(true, 'the first device lists no interface in this window')
  }
  await ifaceRows.first().getByTestId('device-iface-chart').click()

  // On by default, and not in the address while it is.
  const toggle = page.getByTestId('chart-events-toggle')
  await expect(toggle).toBeVisible()
  await expect(toggle).toHaveAttribute('aria-pressed', 'true')
  expect(param(page, 'events')).toBeNull()

  // The count, or the note that it could not be read; never neither.
  const count = page.getByTestId('chart-events-count')
  const unavailable = page.getByTestId('chart-events-unavailable')
  await expect(count.or(unavailable).first()).toBeVisible({ timeout: 20_000 })
  if ((await count.count()) > 0 && (await unavailable.count()) === 0) {
    await expect(count).toContainText('in this window')
    const total = Number(await count.getAttribute('data-alerts')) + Number(await count.getAttribute('data-anomalies'))
    if (total === 0) {
      // Nothing happened: nothing is drawn.
      await expect(markers(page)).toHaveCount(0)
    } else {
      // A glyph stands for one event or several, never for more than
      // were counted. (An anomaly that opened before the window is
      // counted and has no glyph, so there may be fewer.)
      const held = await markers(page).evaluateAll((els) =>
        els.reduce((n, el) => n + Number(el.getAttribute('data-count') ?? '0'), 0),
      )
      expect(held).toBeLessThanOrEqual(total)
    }
  }

  // Off: in the address, and nothing drawn or counted.
  await toggle.click()
  await expect(toggle).toHaveAttribute('aria-pressed', 'false')
  expect(param(page, 'events')).toBe('0')
  await expect(markers(page)).toHaveCount(0)
  await expect(page.getByTestId('chart-events')).toHaveCount(0)
  await toggle.click()
  await expect(toggle).toHaveAttribute('aria-pressed', 'true')
  expect(param(page, 'events')).toBeNull()

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test("a chart marks its device's alerts and anomalies, and clusters those that are close", async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const asked = await stubAll(page)
  await page.goto(`/?tab=devices&device=${EDGE}`)
  await openChart(page)
  await expect(page.getByTestId('timeseries-chart')).toHaveAttribute('data-plot-theme', /.+/)

  // Three alerts in the window (not the one two hours old, not the
  // other device's) and six anomalies.
  const count = page.getByTestId('chart-events-count')
  await expect(count).toHaveAttribute('data-alerts', '3')
  await expect(count).toHaveAttribute('data-anomalies', '6')
  await expect(count).toHaveText('3 alerts · 6 anomalies in this window')
  await expect(page.getByTestId('chart-events-unavailable')).toHaveCount(0)

  // The anomalies were asked for this device over a window of its own.
  const lookups = asked.filter((a) => a.list === 'anomalies' && a.exporter === EDGE && a.from !== null && a.to !== null)
  expect(lookups.length).toBeGreaterThan(0)
  expect(lookups[0].hours).toBeNull()
  // So were the alerts: one request, every state, this device, the window.
  const alertLookups = asked.filter((a) => a.list === 'alerts' && a.exporter === EDGE)
  expect(alertLookups.length).toBeGreaterThan(0)
  expect(alertLookups[0].state).toBe('all')
  expect(alertLookups[0].from).not.toBeNull()
  expect(alertLookups[0].to).not.toBeNull()

  // Eleven events would be a wall; four glyphs, left to right.
  await expect(markers(page)).toHaveCount(4)
  const drawn = await markers(page).evaluateAll((els) =>
    els.map((el) => [el.getAttribute('data-kind'), el.getAttribute('data-count'), el.getAttribute('data-severity')].join('/')),
  )
  expect(drawn).toEqual(['alert/2/critical', 'anomaly/5/', 'alert/1/info', 'anomaly/1/'])

  // Hover says what a glyph is: both alerts of the first.
  const tip = page.getByTestId('chart-marker-tooltip')
  await expect(tip).toHaveCount(0)
  await markers(page).nth(0).hover()
  await expect(tip).toBeVisible()
  await expect(tip.getByTestId('chart-marker-tooltip-row')).toHaveCount(2)
  await expect(tip).toContainText('e2e interface down')
  await expect(tip).toContainText('e2e utilization high')
  await expect(tip.getByTestId('chart-marker-tooltip-more')).toHaveCount(0)

  // A larger cluster names its first three and counts the rest.
  await markers(page).nth(1).hover()
  await expect(tip.getByTestId('chart-marker-tooltip-row')).toHaveCount(3)
  await expect(tip.getByTestId('chart-marker-tooltip-more')).toHaveText('+2 more')
  await page.mouse.move(0, 0)
  await expect(tip).toHaveCount(0)

  // The keyboard reaches a glyph too, and Escape puts the note away.
  await markers(page).nth(2).focus()
  await expect(tip).toBeVisible()
  await expect(tip).toContainText('e2e fan failed')
  await page.keyboard.press('Escape')
  await expect(tip).toHaveCount(0)

  // A glyph for one event links to that event: an alert's opens its
  // detail over its state's list, narrowed to the device.
  await expect(markers(page).nth(2)).toHaveAttribute('href', /tab=alerts/)
  await expect(markers(page).nth(2)).toHaveAttribute('href', /alerts=closed/)
  await expect(markers(page).nth(2)).toHaveAttribute('href', /[?&]alert=a3(&|$)/)
  await expect(markers(page).nth(2)).toHaveAttribute('href', new RegExp(`alerts_device=${EDGE.replace(/\./g, '\\.')}`))
  await expect(markers(page).nth(3)).toHaveAttribute('href', new RegExp(`anomalies_device=${EDGE.replace(/\./g, '\\.')}`))

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('the Events switch hides the markers and stays off across a reload', async ({ page }) => {
  await stubAll(page)
  await page.goto(`/?tab=devices&device=${EDGE}`)
  await openChart(page)
  await expect(markers(page)).toHaveCount(4)

  const toggle = page.getByTestId('chart-events-toggle')
  await toggle.click()
  await expect(toggle).toHaveAttribute('aria-pressed', 'false')
  await expect(markers(page)).toHaveCount(0)
  await expect(page.getByTestId('chart-events')).toHaveCount(0)
  expect(param(page, 'events')).toBe('0')
  // The chart itself is still there.
  await expect(page.getByTestId('timeseries-chart')).toHaveAttribute('data-plot-theme', /.+/)

  await page.reload()
  await openChart(page)
  await expect(page.getByTestId('chart-events-toggle')).toHaveAttribute('aria-pressed', 'false')
  await expect(markers(page)).toHaveCount(0)

  await page.getByTestId('chart-events-toggle').click()
  await expect(page.getByTestId('chart-events-toggle')).toHaveAttribute('aria-pressed', 'true')
  expect(param(page, 'events')).toBeNull()
  await expect(markers(page)).toHaveCount(4)
})

test('the counts link to the lists', async ({ page }) => {
  await stubAll(page)
  await page.goto(`/?tab=devices&device=${EDGE}`)
  await openChart(page)

  // An alert of the window is still open, so the Alerts tab opens on
  // the open ones.
  await expect(page.getByTestId('chart-events-alerts-link')).toHaveAttribute('href', /tab=alerts/)
  await expect(page.getByTestId('chart-events-alerts-link')).not.toHaveAttribute('href', /alerts=closed/)
  // Narrowed to the device the chart is of.
  await expect(page.getByTestId('chart-events-alerts-link')).toHaveAttribute(
    'href',
    new RegExp(`alerts_device=${EDGE.replace(/\./g, '\\.')}`),
  )

  await page.getByTestId('chart-events-anomalies-link').click()
  await expect(page.getByTestId('anomalies-view')).toBeVisible()
  expect(param(page, 'tab')).toBe('flows')
  expect(param(page, 'fs')).toBe('anomalies')
  expect(param(page, 'anomalies_device')).toBe(EDGE)
  // The Devices tab's own parameters did not follow.
  expect(param(page, 'device')).toBeNull()
})

test("an alert's glyph opens that alert over the device's list", async ({ page }) => {
  await stubAll(page)
  await page.goto(`/?tab=devices&device=${EDGE}`)
  await openChart(page)
  await expect(markers(page)).toHaveCount(4)

  await markers(page).nth(2).click()
  await expect(page.getByTestId('tab-panel-alerts')).toBeVisible()
  const detail = page.getByTestId('alert-detail-modal')
  await expect(detail).toHaveAttribute('data-alert-id', 'a3')
  await expect(detail).toContainText('e2e fan failed')
  expect(param(page, 'alert')).toBe('a3')
  expect(param(page, 'alerts')).toBe('closed')
  expect(param(page, 'alerts_device')).toBe(EDGE)
  expect(param(page, 'device')).toBeNull()

  // Closing it leaves the list it was opened over.
  await page.getByTestId('alert-detail-close').click()
  await expect(detail).toHaveCount(0)
  expect(param(page, 'alert')).toBeNull()
  await expect(page.getByTestId('alerts-device-chip')).toContainText(EDGE)
})

test("a device's header links to its alerts", async ({ page }) => {
  await stubAll(page)
  await page.goto(`/?tab=devices&device=${EDGE}`)

  // Three of the edge's alerts are unresolved (one is two hours old).
  const link = page.getByTestId('device-alerts-link')
  await expect(link).toHaveAttribute('data-count', '3')
  await expect(link).toHaveText('3 open alerts →')
  await link.click()
  await expect(page.getByTestId('tab-panel-alerts')).toBeVisible()
  expect(param(page, 'alerts_device')).toBe(EDGE)
  expect(param(page, 'device')).toBeNull()
  await expect(page.getByTestId('alerts-device-chip')).toContainText(EDGE)
})

test('a device with no events says so and draws none', async ({ page }) => {
  await stubAll(page)
  await page.goto(`/?tab=devices&device=${QUIET}`)
  await openChart(page)

  await expect(page.getByTestId('chart-events-count')).toHaveText('0 alerts · 0 anomalies in this window')
  await expect(page.getByTestId('chart-events-alerts-link')).toHaveCount(0)
  await expect(page.getByTestId('chart-events-anomalies-link')).toHaveCount(0)
  await expect(page.getByTestId('timeseries-chart')).toHaveAttribute('data-plot-theme', /.+/)
  await expect(markers(page)).toHaveCount(0)
})

test('a lookup that fails leaves the chart and says events are unavailable', async ({ page }) => {
  await stubAll(page)
  await page.goto(`/?tab=devices&device=${BROKEN}`)
  await openChart(page)

  // The anomalies could not be read (the request is retried before it
  // is given up on); the alerts could, and theirs is still marked.
  const unavailable = page.getByTestId('chart-events-unavailable')
  await expect(unavailable).toBeVisible({ timeout: 20_000 })
  await expect(unavailable).toHaveText('anomalies unavailable')
  await expect(page.getByTestId('chart-events-count')).toHaveText('1 alert in this window')
  await expect(page.getByTestId('timeseries-chart')).toHaveAttribute('data-plot-theme', /.+/)
  await expect(page.getByTestId('iface-chart-source')).toHaveText('SOURCE · COUNTERS · PER SAMPLE')
  await expect(markers(page)).toHaveCount(1)
})

test('with neither lookup answering the chart is still drawn', async ({ page }) => {
  await stubAll(page, { alertsFail: true })
  await page.goto(`/?tab=devices&device=${BROKEN}`)
  await openChart(page)

  const unavailable = page.getByTestId('chart-events-unavailable')
  await expect(unavailable).toHaveText('events unavailable', { timeout: 20_000 })
  await expect(page.getByTestId('chart-events-count')).toHaveCount(0)
  await expect(page.getByTestId('timeseries-chart')).toHaveAttribute('data-plot-theme', /.+/)
  await expect(markers(page)).toHaveCount(0)
})
