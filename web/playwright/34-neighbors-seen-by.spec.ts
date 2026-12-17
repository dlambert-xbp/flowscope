import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 34: neighbours the other end reported, and the SNMP badge of
// a device that is walked slowly.
//
// A firewall often serves no LLDP table over SNMP, so its own
// neighbour list is empty while the switches it is plugged into do
// report it. Its Neighbors sub-tab lists those links. Every answer the
// pages read is stubbed, so no real device is named.

const FW = '192.0.2.20'
const SW = '192.0.2.21'
const SERVER_TIME = '2026-12-17T10:16:00Z'
const EPOCH = '1970-01-01T00:00:00Z'

// Both were last walked ten minutes ago. The firewall's credential is
// walked every 15 minutes, so SNMP is working on it; the switch's is
// walked every minute, so its SNMP has stopped answering.
const walkedTenMinutesAgo = () => new Date(Date.now() - 10 * 60_000).toISOString()

function device(exporter: string, name: string, intervalSec: number) {
  return {
    exporter,
    sys_name: name,
    sys_location: '',
    sys_object_id: '',
    sys_descr: '',
    flows: 0,
    bytes: 0,
    packets: 0,
    first_seen: EPOCH,
    last_seen: EPOCH,
    iface_count: 0,
    last_walked: walkedTenMinutesAgo(),
    snmp_interval_sec: intervalSec,
    last_heard: new Date().toISOString(),
  }
}

const NEIGHBORS: Record<string, unknown> = {
  [FW]: {
    exporter: FW,
    count: 0,
    neighbors: [],
    seen_by: [
      {
        reporter: SW,
        reporter_name: 'sw-01',
        reporter_port: 'Ethernet7',
        reporter_ifindex: 7,
        port: 'eth1-01',
        ifindex: 4,
        discovery_proto: 'lldp',
        last_seen: '2026-12-17T10:15:00Z',
        reported_here: false,
      },
      {
        reporter: SW,
        reporter_name: 'sw-01',
        reporter_port: 'Ethernet8',
        reporter_ifindex: 8,
        port: 'eth1-02',
        ifindex: 5,
        discovery_proto: 'lldp',
        last_seen: '2026-12-17T10:15:00Z',
        reported_here: false,
      },
    ],
  },
  [SW]: {
    exporter: SW,
    count: 1,
    neighbors: [
      {
        last_seen: '2026-12-17T10:15:00Z',
        first_seen: '2026-12-17T09:00:00Z',
        local_exporter: SW,
        local_ifindex: 7,
        local_port_name: 'Ethernet7',
        discovery_proto: 'lldp',
        remote_chassis_id: '00:00:5e:00:53:01',
        remote_sys_name: 'fw-01',
        remote_sys_desc: '',
        remote_port_id: 'eth1-01',
        remote_capabilities: 'router',
        remote_management_addr: FW,
      },
    ],
    // The switch reported this link itself: it is in its own table and
    // is not listed a second time.
    seen_by: [
      {
        reporter: FW,
        reporter_name: 'fw-01',
        reporter_port: 'eth1-01',
        reporter_ifindex: 4,
        port: 'Ethernet7',
        ifindex: 7,
        discovery_proto: 'lldp',
        last_seen: '2026-12-17T10:15:00Z',
        reported_here: true,
      },
    ],
  },
}

async function stubAll(page: Page) {
  const devices = [device(FW, 'fw-01', 900), device(SW, 'sw-01', 60)]
  await page.route(
    (url) => url.pathname === '/api/config/effective',
    (route) => route.fulfill({ json: { default_theme: 'system', default_time_range: '5m', timezone: 'UTC' } }),
  )
  await page.route(
    (url) => url.pathname === '/api/devices',
    (route) =>
      route.fulfill({ json: { count: devices.length, devices, window: '5m0s', server_time: SERVER_TIME } }),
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
      const [, , , exporter, rest] = path.split('/')
      const dev = devices.find((d) => d.exporter === exporter)
      if (!dev) return route.fulfill({ status: 404, json: { error: 'not found' } })
      switch (rest ?? '') {
        case '':
          return route.fulfill({ json: dev })
        case 'resources':
          return route.fulfill({ json: { exporter, count: 0, rows: [], window: '5m0s' } })
        case 'neighbors':
          return route.fulfill({ json: NEIGHBORS[exporter] })
        case 'bgp':
          return route.fulfill({ json: { exporter, vrf_count: 0, peer_count: 0, vrfs: [] } })
        default:
          return route.fulfill({ status: 404, json: { error: 'not found' } })
      }
    },
  )
}

function expectNoErrors(errors: string[]) {
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
}

test('a device with no neighbour table of its own lists the links the other end reported', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubAll(page)
  await page.goto(`/?tab=devices&device=${FW}`)
  await page.getByTestId('devices-subtab-neighbors').click()

  await expect(page.getByTestId('neighbors-empty')).toBeVisible()
  await expect(page.getByTestId('neighbors-table')).toHaveCount(0)
  const rows = page.getByTestId('neighbors-seen-by-row')
  await expect(rows).toHaveCount(2)
  await expect(rows.nth(0)).toContainText('eth1-01')
  await expect(rows.nth(0)).toContainText('sw-01')
  await expect(rows.nth(0)).toContainText('Ethernet7')
  await expect(rows.nth(1)).toContainText('eth1-02')
  await expect(rows.nth(1)).toContainText('Ethernet8')

  // The reporting device opens from its name.
  await page.getByTestId('neighbors-seen-by-open').first().click()
  await expect.poll(() => new URL(page.url()).searchParams.get('device')).toBe(SW)
  expectNoErrors(errors)
})

test('a link the device reported itself is not listed a second time', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubAll(page)
  await page.goto(`/?tab=devices&device=${SW}`)
  await page.getByTestId('devices-subtab-neighbors').click()

  await expect(page.getByTestId('neighbors-table')).toBeVisible()
  await expect(page.getByTestId('neighbors-seen-by')).toHaveCount(0)
  expectNoErrors(errors)
})

test('the SNMP badge follows the walk interval of the device', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubAll(page)
  await page.goto('/?tab=devices')

  // The rail lists by name: fw-01, then sw-01.
  const rail = page.getByTestId('device-row')
  await expect(rail).toHaveCount(2)
  await expect(rail.nth(0)).toContainText('fw-01')
  await expect(rail.nth(0).getByTestId('source-badge-snmp')).toHaveCount(1)
  await expect(rail.nth(1)).toContainText('sw-01')
  await expect(rail.nth(1).getByTestId('source-badge-snmp')).toHaveCount(0)
  expectNoErrors(errors)
})
