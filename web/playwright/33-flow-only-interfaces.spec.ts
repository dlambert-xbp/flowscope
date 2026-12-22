import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 33: the Interfaces sub-tab of a device that sends flows but
// no interface counters (NetFlow / IPFIX).
//
// The api lists such a device's interfaces from its flow records and
// says so on every row and on the chart. The page must show the rows
// and label them as estimates, never as counter readings. Every answer
// is stubbed, so the rows are the same on any stack.

const FLOW_ONLY = '192.0.2.30'
const COUNTERS = '192.0.2.31'
const SERVER_TIME = '2026-12-17T10:16:00Z'
const EPOCH = '1970-01-01T00:00:00Z'

function device(exporter: string, sysName: string) {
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
    last_seen: '2026-12-17T10:15:55Z',
    iface_count: 2,
    last_walked: '2026-12-17T10:10:00Z',
    last_heard: '2026-12-17T10:15:55Z',
  }
}

const DEVICES = [device(FLOW_ONLY, 'fw-01'), device(COUNTERS, 'sw-01')]

function iface(exporter: string, ifindex: number, name: string, source: string) {
  return {
    exporter,
    sys_name: exporter === FLOW_ONLY ? 'fw-01' : 'sw-01',
    ifindex,
    if_descr: name,
    if_alias: '',
    last_seen: '2026-12-17T10:15:50Z',
    in_bps_latest: 8_000_000,
    out_bps_latest: 2_000_000,
    in_bps_peak: 16_000_000,
    out_bps_peak: 4_000_000,
    source,
  }
}

const IFACES: Record<string, ReturnType<typeof iface>[]> = {
  [FLOW_ONLY]: [iface(FLOW_ONLY, 41, 'bond0.3000', 'flows'), iface(FLOW_ONLY, 88, 'bond0.950', 'flows')],
  [COUNTERS]: [iface(COUNTERS, 1, 'Ethernet1', 'counters')],
}

async function stubAll(page: Page) {
  await page.route(
    (url) => url.pathname === '/api/config/effective',
    (route) => route.fulfill({ json: { default_theme: 'system', default_time_range: '5m', timezone: 'UTC' } }),
  )
  await page.route(
    (url) => url.pathname === '/api/devices',
    (route) =>
      route.fulfill({ json: { count: DEVICES.length, devices: DEVICES, window: '5m0s', server_time: SERVER_TIME } }),
  )
  await page.route(
    (url) => url.pathname === '/api/health/exporters',
    (route) => route.fulfill({ json: { count: 0, rows: [], window: '5m0s' } }),
  )
  await page.route(
    (url) => url.pathname === '/api/interfaces',
    (route) => {
      const exporter = new URL(route.request().url()).searchParams.get('exporter') ?? ''
      const rows = exporter ? (IFACES[exporter] ?? []) : Object.values(IFACES).flat()
      const source = rows.length > 0 && rows.every((r) => r.source === 'flows') ? 'flows' : 'counters'
      return route.fulfill({
        json: { count: rows.length, total: rows.length, interfaces: rows, source, window: '5m0s' },
      })
    },
  )
  await page.route(
    (url) => /^\/api\/interfaces\/[^/]+\/\d+\/timeseries$/.test(url.pathname),
    (route) => {
      const [, , , exporter, ifindex] = new URL(route.request().url()).pathname.split('/')
      const row = (IFACES[exporter] ?? []).find((r) => String(r.ifindex) === ifindex)
      return route.fulfill({
        json: {
          exporter,
          sys_name: row?.sys_name ?? '',
          ifindex: Number(ifindex),
          if_descr: row?.if_descr ?? '',
          if_alias: '',
          window_seconds: 300,
          source: row?.source ?? 'counters',
          step_seconds: row?.source === 'flows' ? 60 : 0,
          points: [
            { ts: '2026-12-17T10:12:00Z', in_bps: 8_000_000, out_bps: 2_000_000 },
            { ts: '2026-12-17T10:13:00Z', in_bps: 16_000_000, out_bps: 4_000_000 },
          ],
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
            server_time: SERVER_TIME,
          },
        })
      }
      const d = DEVICES.find((x) => path === `/api/devices/${x.exporter}` || path.startsWith(`/api/devices/${x.exporter}/`))
      if (!d) return route.fulfill({ status: 404, json: { error: 'device not found' } })
      switch (path.slice(`/api/devices/${d.exporter}`.length)) {
        case '':
          return route.fulfill({ json: d })
        case '/resources':
          return route.fulfill({ json: { exporter: d.exporter, count: 0, rows: [], window: '5m0s' } })
        case '/neighbors':
          return route.fulfill({ json: { exporter: d.exporter, count: 0, neighbors: [] } })
        case '/bgp':
          return route.fulfill({ json: { exporter: d.exporter, vrf_count: 0, peer_count: 0, vrfs: [] } })
        default:
          return route.fulfill({ status: 404, json: { error: 'not found' } })
      }
    },
  )
}

function expectNoErrors(errors: string[]) {
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
}

test('a flow-only device lists its interfaces, labelled as estimates from flow records', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubAll(page)
  await page.goto(`/?tab=devices&device=${FLOW_ONLY}`)
  await page.getByTestId('devices-subtab-interfaces').click()

  const rows = page.getByTestId('device-iface-row')
  await expect(rows).toHaveCount(2)
  // By name, numbers read as numbers: 950 before 3000.
  await expect(rows.nth(0)).toContainText('bond0.950')
  await expect(rows.nth(1)).toContainText('bond0.3000')
  await expect(page.getByTestId('device-ifaces-source')).toHaveText('SOURCE · FLOWS · ESTIMATE')
  await expect(page.getByTestId('device-ifaces-flows-note')).toContainText('estimated from its flow records')

  // Its chart says the same.
  await rows.nth(0).getByTestId('device-iface-chart').click()
  await expect(page.getByTestId('iface-chart-source')).toHaveText('SOURCE · FLOWS · ESTIMATE')
  expectNoErrors(errors)
})

test('a device with counters is still labelled as counters', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubAll(page)
  await page.goto(`/?tab=devices&device=${COUNTERS}`)
  await page.getByTestId('devices-subtab-interfaces').click()

  const rows = page.getByTestId('device-iface-row')
  await expect(rows).toHaveCount(1)
  await expect(page.getByTestId('device-ifaces-source')).toHaveText('SOURCE · COUNTERS')
  await expect(page.getByTestId('device-ifaces-flows-note')).toHaveCount(0)
  await rows.nth(0).getByTestId('device-iface-chart').click()
  await expect(page.getByTestId('iface-chart-source')).toHaveText('SOURCE · COUNTERS · PER SAMPLE')
  expectNoErrors(errors)
})
