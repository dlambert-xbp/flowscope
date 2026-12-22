import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 32: the temperature unit.
//
// Sensors are stored, and returned by the api, in degrees Celsius. The
// site setting `temperature_unit` decides what is shown: Fahrenheit
// unless Celsius was chosen in Settings → General. Every answer the
// pages read is stubbed, so the readings are the same on any stack and
// no real device is named.

const EXPORTER = '192.0.2.10'
const SERVER_TIME = '2026-12-17T10:16:00Z'
const EPOCH = '1970-01-01T00:00:00Z'

const DEVICE = {
  exporter: EXPORTER,
  sys_name: 'edge-01',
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

function sensor(kind: string, component: string, unit: string, value: number) {
  const points = [0, 1, 2].map((i) => ({
    ts: new Date(Date.parse('2026-12-17T10:05:00Z') + i * 300_000).toISOString(),
    value_percent: 0,
    value_numeric: value,
  }))
  return {
    kind,
    component,
    source: 'entity-sensor',
    latest_ts: points[points.length - 1].ts,
    latest_percent: 0,
    latest_bytes: 0,
    max_bytes: 0,
    latest_numeric: value,
    unit,
    points,
  }
}

// 45 °C = 113 °F, 30 °C = 86 °F. The label is the one an Arista sends.
const RESOURCES = [
  sensor('temperature', 'Hotspot', 'Celsius', 45),
  sensor('temperature', 'Inlet', 'Celsius', 30),
  sensor('fan', 'Fan 1', 'RPM', 8400),
  // An optic's own sensors: hotter than the device, and "power" that
  // is light, not a power supply. None of it is device health.
  sensor('temperature', 'DOM Temperature Sensor for Ethernet1', 'Celsius', 70),
  sensor('power', 'DOM RX Power Sensor for Ethernet1', 'mW', 0.04),
  sensor('power', 'DOM TX Power Sensor for Ethernet1', 'mW', 0.5),
  // The two power supplies, as the walker reports their state.
  { ...sensor('power', 'PowerSupply1', 'state', 1), latest_percent: 0 },
  { ...sensor('power', 'PowerSupply2', 'state', 1), latest_percent: 0 },
]

type Stub = { unit: string | null; puts: { name: string; value: unknown }[] }

async function stubAll(page: Page, unit: string | null, resources: unknown[] = RESOURCES): Promise<Stub> {
  const stub: Stub = { unit, puts: [] }
  await page.route(
    (url) => url.pathname === '/api/config/effective',
    (route) =>
      route.fulfill({
        json: {
          default_theme: 'system',
          default_time_range: '5m',
          timezone: 'UTC',
          ...(stub.unit ? { temperature_unit: stub.unit } : {}),
        },
      }),
  )
  await page.route(
    (url) => url.pathname === '/api/settings/general',
    (route) =>
      route.fulfill({
        json: { rows: stub.unit ? [{ name: 'temperature_unit', value: stub.unit }] : [] },
      }),
  )
  await page.route(
    (url) => url.pathname.startsWith('/api/settings/general/'),
    (route) => {
      if (route.request().method() !== 'PUT') return route.abort()
      const name = new URL(route.request().url()).pathname.split('/').pop() ?? ''
      const value = (route.request().postDataJSON() as { value: unknown }).value
      stub.puts.push({ name, value })
      if (name === 'temperature_unit' && typeof value === 'string') stub.unit = value
      return route.fulfill({ json: { name, value } })
    },
  )
  await page.route(
    (url) => url.pathname === '/api/devices',
    (route) =>
      route.fulfill({ json: { count: 1, devices: [DEVICE], window: '5m0s', server_time: SERVER_TIME } }),
  )
  await page.route(
    (url) => url.pathname === '/api/health/exporters',
    (route) =>
      route.fulfill({
        json: {
          count: 1,
          // The device sends IPFIX, heard from just now.
          rows: [
            {
              exporter: EXPORTER,
              sys_name: 'edge-01',
              source: 'ipfix',
              datagrams: 100,
              seq_gaps: 0,
              loss_pct: 0,
              last_seen: new Date().toISOString(),
            },
          ],
          window: '5m0s',
        },
      }),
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
      switch (path.slice(`/api/devices/${EXPORTER}`.length)) {
        case '':
          return route.fulfill({ json: DEVICE })
        case '/resources':
          return route.fulfill({
            json: { exporter: EXPORTER, count: resources.length, rows: resources, window: '5m0s' },
          })
        case '/neighbors':
          return route.fulfill({ json: { exporter: EXPORTER, count: 0, neighbors: [] } })
        case '/bgp':
          return route.fulfill({ json: { exporter: EXPORTER, vrf_count: 0, peer_count: 0, vrfs: [] } })
        default:
          return route.fulfill({ status: 404, json: { error: 'not found' } })
      }
    },
  )
  return stub
}

const tileValue = (page: Page, kind: string) =>
  page.getByTestId(`resource-tile-${kind}`).getByTestId('resource-tile-value')

function expectNoErrors(errors: string[]) {
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
}

test('temperatures read in Fahrenheit when no unit was chosen', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubAll(page, null)
  await page.goto(`/?tab=devices&device=${EXPORTER}`)

  // The hottest sensor, converted; a fan is shown as stored.
  await expect(tileValue(page, 'temperature')).toHaveText('113.0 °F')
  await expect(tileValue(page, 'fan')).toHaveText('8400 RPM')

  // The expanded chart's legend gives each sensor in the same unit.
  await page.getByTestId('resource-tile-temperature').click()
  const legend = page.getByTestId('resource-legend-row')
  await expect(legend).toHaveCount(2)
  await expect(legend.nth(0)).toContainText('Hotspot')
  await expect(legend.nth(0)).toContainText('113.0 °F')
  await expect(legend.nth(1)).toContainText('Inlet')
  await expect(legend.nth(1)).toContainText('86.0 °F')
  expectNoErrors(errors)
})

test('the power tile counts the power supplies, and optics are left out of device health', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubAll(page, 'C')
  await page.goto(`/?tab=devices&device=${EXPORTER}`)

  const power = page.getByTestId('resource-tile-power')
  await expect(power.getByTestId('resource-tile-value')).toHaveText('ALL OK')
  await expect(power.getByTestId('resource-tile-context')).toHaveText('2 supplies')
  // The optic at 70 °C does not become the device's temperature.
  await expect(tileValue(page, 'temperature')).toHaveText('45.0 °C')
  await expect(page.getByTestId('resources-optics-note')).toContainText('3 optic readings')

  await power.click()
  const legend = page.getByTestId('resource-legend-row')
  await expect(legend).toHaveCount(2)
  await expect(legend.nth(0)).toContainText('PowerSupply1')
  await expect(legend.nth(0)).toContainText('OK')
  expectNoErrors(errors)
})

test('a device that sends IPFIX is badged IPFIX, not NetFlow', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubAll(page, null)
  await page.goto('/?tab=devices')
  await expect(page.getByTestId('source-badge-ipfix').first()).toHaveText('IPFIX')
  await expect(page.getByTestId('source-badge-netflow')).toHaveCount(0)
  expectNoErrors(errors)
})

test('temperatures read in Celsius when the site setting says so', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubAll(page, 'C')
  await page.goto(`/?tab=devices&device=${EXPORTER}`)

  await expect(tileValue(page, 'temperature')).toHaveText('45.0 °C')
  await expect(tileValue(page, 'fan')).toHaveText('8400 RPM')
  await page.getByTestId('resource-tile-temperature').click()
  const legend = page.getByTestId('resource-legend-row')
  await expect(legend.nth(0)).toContainText('45.0 °C')
  await expect(legend.nth(1)).toContainText('30.0 °C')
  expectNoErrors(errors)
})

test('Settings → General offers the unit and saves the choice', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const stub = await stubAll(page, null)
  await page.goto('/?tab=settings&s=general')

  const select = page.getByTestId('settings-temperature-unit')
  await expect(select).toHaveValue('F')
  await select.selectOption('C')
  await page.getByTestId('settings-general-save').click()
  await expect.poll(() => stub.puts).toEqual([{ name: 'temperature_unit', value: 'C' }])
  await expect(select).toHaveValue('C')

  // The device page now reads in Celsius, with no reload.
  await page.goto(`/?tab=devices&device=${EXPORTER}`)
  await expect(tileValue(page, 'temperature')).toHaveText('45.0 °C')
  expectNoErrors(errors)
})

// A sensor that reports itself broken is stored as a fault row (unit
// 'fault', value_percent 100, no reading). It reads FAULT, never 0 rpm,
// and its faulted points are not drawn as readings.
test('a faulted fan reads FAULT, not 0 rpm', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const failed = sensor('fan', 'Fan 2', 'fault', 0)
  for (const p of failed.points) p.value_percent = 100
  failed.latest_percent = 100
  // An optic's faulted sensor is not device health either.
  const opticFault = { ...sensor('power', 'DOM TX Power Sensor for Ethernet2', 'fault', 0), latest_percent: 100 }
  await stubAll(page, 'C', [...RESOURCES, failed, opticFault])
  await page.goto(`/?tab=devices&device=${EXPORTER}`)

  const fan = page.getByTestId('resource-tile-fan')
  await expect(fan.getByTestId('resource-tile-value')).toHaveText('1 FAULT')
  await expect(fan.getByTestId('resource-tile-context')).toHaveText('1 of 2 faulted')
  await expect(page.getByTestId('resource-tile-power').getByTestId('resource-tile-value')).toHaveText('ALL OK')

  await fan.click()
  const legend = page.getByTestId('resource-legend-row')
  await expect(legend).toHaveCount(2)
  await expect(legend.nth(0)).toContainText('Fan 1')
  await expect(legend.nth(0)).toContainText('8400 RPM')
  await expect(legend.nth(1)).toContainText('Fan 2')
  await expect(legend.nth(1)).toContainText('FAULT')
  expectNoErrors(errors)
})
