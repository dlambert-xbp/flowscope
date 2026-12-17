import { readFile } from 'node:fs/promises'
import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 18: Overview and Devices for a large fleet. Overview
// summarises the devices (counts by state, the few that need attention
// and why, the few carrying the most traffic) and links into the
// Devices tab's fleet table, which lists every device a page at a time
// with each device's vendor and model, filters (a vendor among them),
// sort and page kept in the URL, and exports the filtered rows as CSV. The rail lists at most 50 devices of a group
// until asked for all of them.
//
// The device list, loss, alerts, the Discovered inbox and each
// device's detail are stubbed, so the figures are known on any stack
// and nothing here reaches a real device.

// The server's clock in the stubbed answers: device state and ages are
// measured against it, not the browser's clock.
const SERVER_TIME = '2026-12-13T16:00:00Z'
const SERVER_MS = Date.parse(SERVER_TIME)
const EPOCH = '1970-01-01T00:00:00Z'
const MINUTE = 60_000
const HOUR = 60 * MINUTE

type Device = {
  exporter: string
  sys_name: string
  sys_location: string
  flows: number
  bytes: number
  packets: number
  first_seen: string
  last_seen: string
  iface_count: number
  last_walked: string
  last_heard?: string
  sys_object_id?: string
  sys_descr?: string
}

// device is one /api/devices row. heardAgoMs undefined = never heard
// from (SNMP only).
function device(exporter: string, sysName: string, bytes: number, heardAgoMs: number | undefined, location = ''): Device {
  return {
    exporter,
    sys_name: sysName,
    sys_location: location,
    flows: bytes / 10,
    bytes,
    packets: bytes / 5,
    first_seen: bytes ? '2026-12-13T15:55:00Z' : EPOCH,
    last_seen: bytes ? '2026-12-13T15:59:58Z' : EPOCH,
    iface_count: 4,
    last_walked: EPOCH,
    ...(heardAgoMs === undefined ? {} : { last_heard: new Date(SERVER_MS - heardAgoMs).toISOString() }),
  }
}

function lossRow(exporter: string, datagrams: number, seqGaps: number, source = 'sflow') {
  return {
    exporter,
    sys_name: '',
    source,
    datagrams,
    seq_gaps: seqGaps,
    loss_pct: (seqGaps / (seqGaps + datagrams)) * 100,
    last_seen: '2026-12-13T15:59:58Z',
  }
}

// alert is one /api/alerts row. exporter is the api's statement of
// which device the alert is about; '' = about no one device.
function alert(n: number, exporter: string, severity: 'critical' | 'warning' | 'info', state: 'opened' | 'acknowledged', title: string, scope = exporter) {
  return {
    id: n.toString(16).padStart(16, '0'),
    instance_id: 'seed_rule',
    rule_id: 'rule',
    severity,
    state,
    scope,
    scope_display: '',
    group_key: `g${n}`,
    title,
    body: '',
    runbook: '',
    actor: 'engine',
    opened_at: '2026-12-13T15:00:00Z',
    first_opened_at: '2026-12-13T15:00:00Z',
    last_active_at: '2026-12-13T15:59:00Z',
    labels: exporter ? { exporter } : {},
    exporter,
  }
}

type Stubs = {
  devices: Device[]
  loss: ReturnType<typeof lossRow>[]
  alerts: ReturnType<typeof alert>[]
  pending: number
  // Answer the named request with a 500 instead.
  fail?: { devices?: boolean; alerts?: boolean; loss?: boolean }
}

async function stub(page: Page, s: Stubs) {
  const json = async (pathname: string, body: () => unknown, fail = () => false) => {
    await page.route(
      (url) => url.pathname === pathname,
      (route) => (fail() ? route.fulfill({ status: 500, json: { error: 'clickhouse is away' } }) : route.fulfill({ json: body() })),
    )
  }
  await json('/api/config/effective', () => ({
    display_name: 'FlowScope',
    default_theme: 'system',
    default_time_range: '5m',
    timezone: 'UTC',
    new_devices: 'approval',
  }))
  await json(
    '/api/devices',
    () => ({ count: s.devices.length, devices: s.devices, window: '5m0s', server_time: SERVER_TIME }),
    () => !!s.fail?.devices,
  )
  await json(
    '/api/health/exporters',
    () => ({ count: s.loss.length, rows: s.loss, window: '5m0s' }),
    () => !!s.fail?.loss,
  )
  await json(
    '/api/alerts',
    () => ({ count: s.alerts.length, alerts: s.alerts, state: '' }),
    () => !!s.fail?.alerts,
  )
  await json('/api/alerts/summary', () => ({
    open_critical: s.alerts.filter((a) => a.state === 'opened' && a.severity === 'critical').length,
    open_warning: s.alerts.filter((a) => a.state === 'opened' && a.severity === 'warning').length,
    open_info: s.alerts.filter((a) => a.state === 'opened' && a.severity === 'info').length,
    acknowledged: s.alerts.filter((a) => a.state === 'acknowledged').length,
    closed_last_24h: 0,
  }))
  // Everything under /api/devices/: the Discovered inbox, a device's
  // detail, and nothing walked for the rest. Only GETs are answered.
  await page.route(
    (url) => url.pathname.startsWith('/api/devices/'),
    (route) => {
      const url = new URL(route.request().url())
      if (route.request().method() !== 'GET') return route.abort()
      if (url.pathname === '/api/devices/discovered') {
        return route.fulfill({
          json: {
            mode: 'approval',
            state: 'pending',
            rows: Array.from({ length: s.pending }, (_, i) => ({
              exporter: `203.0.113.${i + 1}`,
              state: 'pending',
              sources: ['flows'],
              last_heard: '2026-12-13T15:59:50Z',
              flows_5m: 12,
            })),
            total: s.pending,
            pending_total: s.pending,
            ignored_total: 0,
            limit: 100,
            offset: 0,
            server_time: SERVER_TIME,
          },
        })
      }
      const d = s.devices.find((x) => url.pathname === `/api/devices/${x.exporter}`)
      if (d) return route.fulfill({ json: d })
      return route.fulfill({ status: 404, json: { error: 'not found' } })
    },
  )
}

function expectNoErrors(errors: string[]) {
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
}

/* -------------------------------- Overview -------------------------------- */

// Nineteen devices. Fourteen need attention: two down, two alerting, ten
// with sequence gaps. Twelve carried traffic, 10,000 bytes in all.
function overviewFleet(): Stubs {
  const lossy = Array.from({ length: 8 }, (_, i) => i + 1)
  return {
    devices: [
      device('192.0.2.1', 'core-01', 5000, 5_000, 'Site A'),
      device('192.0.2.2', 'edge-02', 2500, 5_000, 'Site A'),
      device('192.0.2.3', 'edge-03', 1500, 5_000, 'Site B'),
      device('192.0.2.7', 'lossy-hi', 200, 5_000),
      ...lossy.map((i) => device(`192.0.2.${20 + i}`, `lossy-${20 + i}`, 100, 5_000)),
      device('192.0.2.4', 'gone-short', 0, 10 * MINUTE),
      device('192.0.2.5', 'gone-long', 0, 48 * HOUR),
      device('192.0.2.6', 'lossy-lo', 0, 5_000),
      device('192.0.2.8', 'snmp-only', 0, undefined),
      device('192.0.2.9', 'quiet-01', 0, 5_000),
      device('192.0.2.10', 'quiet-02', 0, 5_000),
      device('192.0.2.11', 'quiet-03', 0, 5_000),
    ],
    loss: [
      lossRow('192.0.2.1', 5000, 0),
      lossRow('192.0.2.6', 990, 10),
      // Two sources: 100 gaps against 1,900 datagrams in all, 5.00%.
      lossRow('192.0.2.7', 900, 100),
      lossRow('192.0.2.7', 1000, 0, 'ipfix'),
      // 0.1% to 0.8%.
      ...lossy.map((i) => lossRow(`192.0.2.${20 + i}`, 1000 - i, i)),
    ],
    alerts: [
      alert(1, '192.0.2.2', 'warning', 'opened', 'Interface Ethernet1 at 95%'),
      alert(2, '192.0.2.3', 'critical', 'acknowledged', 'BGP peer 198.51.100.1 down'),
      // The scope reads like core-01's address, but the api does not
      // say the alert is about that device: it is matched to none.
      alert(3, '', 'critical', 'opened', 'Heavy talker', '192.0.2.1'),
    ],
    pending: 3,
  }
}

test('overview summarises the fleet: counts, needs attention, top devices, and links into the fleet table', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stub(page, overviewFleet())
  await page.goto('/')
  await expect(page.getByTestId('overview-fleet-panel')).toBeVisible()

  // Counts by state, each a link to the fleet table in that state, and
  // the senders waiting under Discovered.
  await expect(page.getByTestId('overview-fleet-count-reporting-value')).toHaveText('16')
  await expect(page.getByTestId('overview-fleet-count-down-value')).toHaveText('2')
  await expect(page.getByTestId('overview-fleet-count-snmp_only-value')).toHaveText('1')
  await expect(page.getByTestId('overview-fleet-count-discovered-value')).toHaveText('3')
  await expect(page.getByTestId('overview-fleet-count-reporting')).toHaveAttribute('href', /tab=devices&dstate=reporting$/)
  await expect(page.getByTestId('overview-fleet-count-down')).toHaveAttribute('href', /tab=devices&dstate=down$/)
  await expect(page.getByTestId('overview-fleet-count-snmp_only')).toHaveAttribute('href', /tab=devices&dstate=snmp_only$/)
  await expect(page.getByTestId('overview-fleet-count-discovered')).toHaveAttribute('href', /tab=devices&discovered=1$/)

  // Needs attention: ten of the fourteen, worst first. Down devices
  // (longest silent first), then alerting ones (critical before
  // warning, acknowledged or not), then sequence loss (highest first).
  const attention = page.getByTestId('overview-attention-row')
  await expect(attention).toHaveCount(10)
  const want: [string, string][] = [
    ['gone-long', 'down · last heard 2d ago'],
    ['gone-short', 'down · last heard 10m ago'],
    ['edge-03', 'critical alert · BGP peer 198.51.100.1 down'],
    ['edge-02', 'warning alert · Interface Ethernet1 at 95%'],
    ['lossy-hi', 'loss 5.00% · 100 sequence gaps'],
    ['lossy-lo', 'loss 1.00% · 10 sequence gaps'],
    ['lossy-28', 'loss 0.80% · 8 sequence gaps'],
    ['lossy-27', 'loss 0.70% · 7 sequence gaps'],
    ['lossy-26', 'loss 0.60% · 6 sequence gaps'],
    ['lossy-25', 'loss 0.50% · 5 sequence gaps'],
  ]
  for (const [i, [who, reason]] of want.entries()) {
    await expect(attention.nth(i).getByTestId('overview-attention-name')).toHaveText(who)
    await expect(attention.nth(i).getByTestId('overview-attention-reason')).toHaveText(reason)
  }
  await expect(attention.nth(0)).toHaveAttribute('href', /tab=devices&device=192\.0\.2\.5$/)
  // The rest are counted, with a link to all fourteen.
  const more = page.getByTestId('overview-attention-more')
  await expect(more).toContainText('+4 more')
  await expect(more).toContainText('14')
  await expect(more).toHaveAttribute('href', /tab=devices&dattention=1$/)
  await expect(page.getByTestId('overview-attention-empty')).toHaveCount(0)

  // Top devices by traffic: ten of the twelve that carried any, with
  // bytes, share of the fleet's 10,000 bytes, and flows.
  const top = page.getByTestId('overview-top-row')
  await expect(top).toHaveCount(10)
  await expect(top.nth(0).getByTestId('overview-top-name')).toHaveText('core-01')
  await expect(top.nth(0).getByTestId('overview-top-bytes')).toHaveText('4.9 KiB')
  await expect(top.nth(0).getByTestId('overview-top-share')).toHaveText('50.0%')
  await expect(top.nth(0).getByTestId('overview-top-flows')).toHaveText('500 flows')
  await expect(top.nth(1).getByTestId('overview-top-name')).toHaveText('edge-02')
  await expect(top.nth(1).getByTestId('overview-top-share')).toHaveText('25.0%')
  await expect(top.nth(2).getByTestId('overview-top-name')).toHaveText('edge-03')
  await expect(top.nth(2).getByTestId('overview-top-share')).toHaveText('15.0%')
  await expect(top.nth(3).getByTestId('overview-top-name')).toHaveText('lossy-hi')
  await expect(top.nth(0)).toHaveAttribute('href', /tab=devices&device=192\.0\.2\.1$/)
  await expect(page.getByTestId('overview-top-all')).toHaveAttribute('href', /tab=devices&dsort=bytes&ddir=desc$/)

  // The loss header still names the devices with gaps.
  await expect(page.getByTestId('overview-loss-label')).toContainText('gaps on 10 exporters')

  // The "down" count lands on the fleet table showing the two down
  // devices, longest silent first.
  await page.getByTestId('overview-fleet-count-down').click()
  await expect(page).toHaveURL(/tab=devices/)
  await expect(page).toHaveURL(/dstate=down/)
  await expect(page.getByTestId('fleet-state-down')).toHaveAttribute('aria-pressed', 'true')
  const rows = page.getByTestId('fleet-row')
  await expect(rows).toHaveCount(2)
  await expect(rows.nth(0).getByTestId('fleet-name')).toHaveText('gone-long')
  await expect(rows.nth(1).getByTestId('fleet-name')).toHaveText('gone-short')

  // Back on Overview, the "more" link lands on all fourteen that need
  // attention, in the same order, and a top device opens that device.
  await page.getByTestId('tab-overview').click()
  await page.getByTestId('overview-attention-more').click()
  await expect(page).toHaveURL(/dattention=1/)
  await expect(page.getByTestId('fleet-toggle-attention')).toHaveAttribute('aria-pressed', 'true')
  await expect(rows).toHaveCount(14)
  await expect(rows.nth(0).getByTestId('fleet-name')).toHaveText('gone-long')
  await expect(rows.nth(2).getByTestId('fleet-name')).toHaveText('edge-03')
  await expect(rows.nth(13).getByTestId('fleet-name')).toHaveText('lossy-21')

  await page.getByTestId('tab-overview').click()
  await page.getByTestId('overview-top-row').nth(1).click()
  await expect(page).toHaveURL(/device=192\.0\.2\.2/)
  await expect(page.getByTestId('walk-now-button')).toBeVisible()
  await expect(page.getByTestId('fleet-table')).toHaveCount(0)

  await page.getByTestId('tab-overview').click()
  await page.getByTestId('overview-fleet-count-discovered').click()
  await expect(page).toHaveURL(/discovered=1/)
  await expect(page.getByTestId('discovered-panel')).toBeVisible()
  expectNoErrors(errors)
})

test('overview and the fleet table never show a failed fetch as all clear or as no devices', async ({ page }) => {
  // Each step waits for a poll to fail: alerts every 5 s, loss every
  // 10 s, each with one retry.
  test.setTimeout(90_000)
  const errors = recordConsoleErrors(page)
  // Three healthy devices: nothing would need attention if every
  // figure had loaded.
  const s: Stubs = {
    devices: [
      device('192.0.2.1', 'core-01', 5000, 5_000),
      device('192.0.2.2', 'edge-02', 2500, 5_000),
      device('192.0.2.3', 'edge-03', 0, 5_000),
    ],
    loss: [lossRow('192.0.2.1', 5000, 0)],
    alerts: [],
    pending: 0,
  }
  await stub(page, s)
  await page.goto('/')
  await expect(page.getByTestId('overview-attention-empty')).toBeVisible({ timeout: 15_000 })
  await expect(page.getByTestId('overview-fleet-count-discovered')).toHaveCount(0)

  // Alerts stop answering: the list says so and no longer says that
  // nothing needs attention.
  s.fail = { alerts: true }
  await expect(page.getByTestId('overview-attention-alerts-error')).toContainText('alerts unavailable', { timeout: 30_000 })
  await expect(page.getByTestId('overview-attention-unchecked')).toContainText('alerts could not be checked')
  await expect(page.getByTestId('overview-attention-empty')).toHaveCount(0)

  // In the fleet table the alert column is blank, not zero, and the
  // error is named.
  await page.getByTestId('tab-devices').click()
  await expect(page.getByTestId('fleet-alerts-error')).toContainText('alerts unavailable')
  await expect(page.getByTestId('fleet-row')).toHaveCount(3)
  await expect(page.getByTestId('fleet-row').nth(0).getByTestId('fleet-alerts')).toHaveText('—')

  // Loss stops answering instead: Overview names it and does not say
  // that nothing needs attention, though the last good answer had no
  // gaps.
  s.fail = { loss: true }
  await page.getByTestId('tab-overview').click()
  await expect(page.getByTestId('overview-attention-loss-error')).toContainText('loss unavailable', { timeout: 30_000 })
  await expect(page.getByTestId('overview-attention-unchecked')).toContainText('loss could not be checked')
  await expect(page.getByTestId('overview-attention-empty')).toHaveCount(0)

  // In the fleet table the loss columns are blank, not the last good
  // 0.00%, and the error is named.
  await page.getByTestId('tab-devices').click()
  await expect(page.getByTestId('fleet-loss-error')).toContainText('loss and sequence gaps unavailable')
  await expect(page.getByTestId('fleet-row').nth(0).getByTestId('fleet-name')).toHaveText('core-01')
  await expect(page.getByTestId('fleet-row').nth(0).getByTestId('fleet-loss')).toHaveText('—')
  await expect(page.getByTestId('fleet-row').nth(0).getByTestId('fleet-seq-gaps')).toHaveText('—')

  // A device list that cannot be read at all is an error, not an
  // empty fleet.
  s.fail = { devices: true }
  await page.goto('/?tab=devices')
  await expect(page.getByTestId('fleet-error')).toContainText('500', { timeout: 30_000 })
  await expect(page.getByTestId('fleet-empty')).toHaveCount(0)
  await expect(page.getByTestId('fleet-row')).toHaveCount(0)
  expectNoErrors(errors)
})

test('loss from a sender that is not a listed device is counted on overview and shown under the fleet table', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  // edge-02 sends sFlow from 198.51.100.200 but reports 192.0.2.2 as
  // its agent address: it is listed under the one, its loss is counted
  // against the other. No listed device has a gap.
  const s: Stubs = {
    devices: [
      device('192.0.2.1', 'core-01', 5000, 5_000),
      device('192.0.2.2', 'edge-02', 2500, 5_000),
    ],
    loss: [lossRow('192.0.2.1', 5000, 0), lossRow('198.51.100.200', 900, 100)],
    alerts: [],
    pending: 0,
  }
  await stub(page, s)
  await page.goto('/')

  // The loss header counts the sender, so the list accounts for it
  // rather than saying that nothing needs attention.
  await expect(page.getByTestId('overview-loss-label')).toContainText('gaps on 1 exporter')
  const unlisted = page.getByTestId('overview-attention-unlisted')
  await expect(unlisted).toContainText('sequence gaps from 1 sender not listed as devices · worst 10.00%')
  await expect(unlisted).toHaveAttribute('href', /tab=devices&dloss=1$/)
  await expect(page.getByTestId('overview-attention-empty')).toHaveCount(0)
  await expect(page.getByTestId('overview-attention-row')).toHaveCount(0)

  // The link lands on the fleet table with loss only: no device
  // matches, and the sender is listed under it with its figures.
  await unlisted.click()
  await expect(page).toHaveURL(/dloss=1/)
  await expect(page.getByTestId('fleet-no-match')).toBeVisible()
  await expect(page.getByTestId('fleet-unlisted-count')).toHaveText('loss from 1 sender not listed as devices')
  const row = page.getByTestId('fleet-unlisted-row')
  await expect(row).toHaveCount(1)
  await expect(row.getByTestId('fleet-unlisted-address')).toHaveText('198.51.100.200')
  await expect(row.getByTestId('fleet-unlisted-source')).toHaveText('sflow')
  await expect(row.getByTestId('fleet-unlisted-datagrams')).toHaveText('900')
  await expect(row.getByTestId('fleet-unlisted-seq-gaps')).toHaveText('100')
  await expect(row.getByTestId('fleet-unlisted-loss')).toHaveText('10.00%')

  // The export carries it after the devices, with loss figures only.
  const [download] = await Promise.all([page.waitForEvent('download'), page.getByTestId('fleet-export-csv').click()])
  await expect(page.getByTestId('fleet-export-status')).toHaveText('exported 0 devices and 1 sender not listed as devices')
  const lines = (await readFile(await download.path(), 'utf8')).trimEnd().split('\r\n')
  expect(lines).toHaveLength(2)
  expect(lines[1]).toBe(
    ',198.51.100.200,,,,not listed as a device,,,,,,10.0000,100,900,sflow 10.00% (100 gaps / 900 datagrams),,,',
  )

  // With no filter it sits under both devices; a state or alert filter
  // is about devices, so it goes.
  await page.getByTestId('fleet-reset').click()
  await expect(page.getByTestId('fleet-row')).toHaveCount(2)
  await expect(row).toHaveCount(1)
  await page.getByTestId('fleet-state-reporting').click()
  await expect(page.getByTestId('fleet-row')).toHaveCount(2)
  await expect(page.getByTestId('fleet-unlisted')).toHaveCount(0)
  expectNoErrors(errors)
})

/* ------------------------------- Fleet table ------------------------------- */

const pad3 = (n: number) => String(n).padStart(3, '0')

// 120 devices, sw-001 to sw-120, listed most bytes first as the api
// does (sw-120 carries the most). Every tenth is down, sw-N last heard
// N hours ago; sw-118 and sw-119 were never heard from; the other 106
// are reporting. sw-001..040 are at Site A (sw-030 in a rack whose name
// has a comma), sw-041..080 at Site B, the rest nowhere. sw-020 has a
// name a spreadsheet would run as a formula.
//
// SNMP has read a sysObjectID and sysDescr from sw-001..070: sw-001..040
// are Arista (sw-040 with a sysDescr that names no model), sw-041..060
// Cisco, sw-061..069 Check Point, and sw-070 has an enterprise number
// that is not a listed vendor's. The other 50 have none.
const ARISTA_OID = '.1.3.6.1.4.1.30065.1.3011.7050.3741.48.2878.8'
const ARISTA_DESCR = 'Arista Networks EOS version 4.31.2F running on an Arista Networks DCS-7050SX3-48YC8'
const CISCO_DESCR = 'Cisco IOS Software [Cupertino], Catalyst L3 Switch Software (CAT9K_IOSXE), Version 17.9.4a'
const CHECKPOINT_DESCR = 'Linux gw-example 3.10.0-1160.15.2cpx86_64 #1 SMP x86_64'

function walked(i: number): Pick<Device, 'sys_object_id' | 'sys_descr'> {
  if (i < 40) return { sys_object_id: ARISTA_OID, sys_descr: ARISTA_DESCR }
  if (i === 40) return { sys_object_id: ARISTA_OID, sys_descr: 'Arista Networks EOS' }
  if (i <= 60) return { sys_object_id: '.1.3.6.1.4.1.9.1.2557', sys_descr: CISCO_DESCR }
  if (i < 70) return { sys_object_id: '.1.3.6.1.4.1.2620.1.6.123.1.49', sys_descr: CHECKPOINT_DESCR }
  if (i === 70) return { sys_object_id: '.1.3.6.1.4.1.99999.1.2', sys_descr: 'Example OS 1.0' }
  return { sys_object_id: '', sys_descr: '' }
}
function bigFleet(location = (i: number) => (i === 30 ? 'Rack 3, Row B' : i <= 40 ? 'Site A' : i <= 80 ? 'Site B' : '')): Stubs {
  const devices: Device[] = []
  for (let i = 120; i >= 1; i--) {
    const heard = i % 10 === 0 ? i * HOUR : i === 118 || i === 119 ? undefined : 5_000
    devices.push({
      ...device(`198.51.100.${i}`, i === 20 ? '=cmd|x' : `sw-${pad3(i)}`, i * 1000, heard, location(i)),
      ...walked(i),
    })
  }
  return {
    devices,
    loss: [lossRow('198.51.100.5', 990, 10), lossRow('198.51.100.15', 900, 100), lossRow('198.51.100.120', 1000, 0)],
    alerts: [
      alert(1, '198.51.100.7', 'critical', 'opened', 'Interface Ethernet1 down'),
      alert(2, '198.51.100.10', 'warning', 'acknowledged', 'CPU at 91%'),
    ],
    pending: 0,
  }
}

function name(page: Page, n: number) {
  return page.getByTestId('fleet-row').nth(n).getByTestId('fleet-name')
}

test('fleet table: pages of 50 over 120 devices, sort and filters over all of them, state in the URL', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stub(page, bigFleet())
  await page.goto('/?tab=devices')
  const table = page.getByTestId('fleet-table')
  await expect(table).toBeVisible()
  const rows = page.getByTestId('fleet-row')

  // No device is picked for the operator: the tab opens on the table,
  // 50 rows of 120, by name.
  await expect(page).not.toHaveURL(/[?&]device=/)
  await expect(page.getByTestId('devices-rail-fleet')).toHaveAttribute('aria-pressed', 'true')
  await expect(rows).toHaveCount(50)
  await expect(page.getByTestId('fleet-range')).toHaveText('1–50')
  await expect(page.getByTestId('fleet-filtered-count')).toHaveText('120')
  await expect(page.getByTestId('fleet-page')).toHaveText('page 1 of 3')
  await expect(page.getByTestId('fleet-prev')).toBeDisabled()
  // By name, A to Z, whatever a device's state or traffic: the api
  // lists the busiest first (sw-120) and the table does not follow it.
  // The name header shows the order, and nothing is added to the URL.
  await expect(table.getByTestId('sort-name')).toContainText('▲')
  await expect(page).not.toHaveURL(/dsort=/)
  await expect(name(page, 0)).toHaveText('=cmd|x')
  await expect(name(page, 1)).toHaveText('sw-001')
  await expect(name(page, 2)).toHaveText('sw-002')
  await expect(name(page, 10)).toHaveText('sw-010')
  await expect(rows.nth(10).getByTestId('fleet-state')).toContainText('down')
  await expect(rows.nth(10).getByTestId('fleet-alerts')).toHaveText('1')
  await expect(name(page, 15)).toHaveText('sw-015')
  await expect(rows.nth(15).getByTestId('fleet-loss')).toHaveText('10.00%')
  await expect(rows.nth(15).getByTestId('fleet-seq-gaps')).toHaveText('100')
  await expect(name(page, 19)).toHaveText('sw-019')
  await expect(name(page, 20)).toHaveText('sw-021')

  // Paging: 50, 50, 20; the page is in the URL.
  await page.getByTestId('fleet-next').click()
  await expect(page).toHaveURL(/dpage=2/)
  await expect(rows).toHaveCount(50)
  await expect(page.getByTestId('fleet-range')).toHaveText('51–100')
  await page.getByTestId('fleet-next').click()
  await expect(page).toHaveURL(/dpage=3/)
  await expect(rows).toHaveCount(20)
  await expect(page.getByTestId('fleet-range')).toHaveText('101–120')
  await expect(page.getByTestId('fleet-next')).toBeDisabled()
  await expect(name(page, 19)).toHaveText('sw-120')
  await expect(rows.nth(19).getByTestId('fleet-state')).toContainText('down · 5d ago')

  // Sorting covers every row, not the page on screen, and goes back to
  // the first page: fewest bytes first brings sw-001 up from the last.
  await table.getByTestId('sort-bytes').click()
  await expect(page).toHaveURL(/dsort=bytes&ddir=desc/)
  await expect(page).not.toHaveURL(/dpage=/)
  await expect(name(page, 0)).toHaveText('sw-120')
  await table.getByTestId('sort-bytes').click()
  await expect(page).toHaveURL(/dsort=bytes&ddir=asc/)
  await expect(name(page, 0)).toHaveText('sw-001')
  await expect(rows.nth(0).getByTestId('fleet-bytes')).toHaveText('1000 B')
  await table.getByTestId('sort-address').click()
  await expect(page).toHaveURL(/dsort=address&ddir=asc/)
  await expect(rows.nth(0).getByTestId('fleet-address')).toHaveText('198.51.100.1')
  await expect(rows.nth(9).getByTestId('fleet-address')).toHaveText('198.51.100.10')
  await table.getByTestId('sort-state').click()
  await expect(name(page, 0)).toHaveText('sw-120')
  await table.getByTestId('sort-alerts').click()
  await expect(rows.nth(0).getByTestId('fleet-alerts')).toHaveText('1')
  await expect(rows.nth(2).getByTestId('fleet-alerts')).toHaveText('0')

  // The text filter matches name, address and location across every
  // device; both counts are shown.
  await page.getByTestId('fleet-filter-text').fill('site b')
  await expect(page).toHaveURL(/dq=site(\+|%20)b/)
  await expect(page.getByTestId('fleet-filtered-count')).toHaveText('40')
  await expect(page.getByTestId('fleet-total-count')).toHaveText('120')
  await expect(rows).toHaveCount(40)
  await page.getByTestId('fleet-filter-text').fill('198.51.100.11')
  // .11, and .110 to .119.
  await expect(page.getByTestId('fleet-filtered-count')).toHaveText('11')
  await page.getByTestId('fleet-filter-text').fill('SW-04')
  await expect(page.getByTestId('fleet-filtered-count')).toHaveText('10')
  await page.getByTestId('fleet-filter-text').fill('no such device')
  await expect(page.getByTestId('fleet-no-match')).toBeVisible()
  await expect(rows).toHaveCount(0)

  // "reset view" clears the filter and the sort, in the URL too.
  await page.getByTestId('fleet-reset').click()
  await expect(page).not.toHaveURL(/[?&]d(q|sort|dir|state|vendor|page|alerting|loss|attention)=/)
  await expect(rows).toHaveCount(50)
  await expect(page.getByTestId('fleet-reset')).toHaveCount(0)

  // State filter, then "show only alerting" on top of it.
  await page.getByTestId('fleet-state-down').click()
  await expect(page).toHaveURL(/dstate=down/)
  await expect(rows).toHaveCount(12)
  await page.getByTestId('fleet-toggle-alerting').click()
  await expect(page).toHaveURL(/dalerting=1/)
  await expect(rows).toHaveCount(1)
  await expect(name(page, 0)).toHaveText('sw-010')
  await page.getByTestId('fleet-state-all').click()
  await expect(rows).toHaveCount(2)
  await page.getByTestId('fleet-toggle-alerting').click()
  await page.getByTestId('fleet-state-snmp_only').click()
  await expect(rows).toHaveCount(2)
  await page.getByTestId('fleet-state-reporting').click()
  await expect(page.getByTestId('fleet-filtered-count')).toHaveText('106')

  // "show only with loss": the two devices with sequence gaps.
  await page.getByTestId('fleet-reset').click()
  await page.getByTestId('fleet-toggle-loss').click()
  await expect(page).toHaveURL(/dloss=1/)
  await expect(rows).toHaveCount(2)
  await expect(name(page, 0)).toHaveText('sw-005')
  await expect(name(page, 1)).toHaveText('sw-015')
  await expect(rows.nth(0).getByTestId('fleet-loss')).toHaveText('1.00%')

  // Each "show only" refinement says how many devices of the whole
  // fleet it matches on its own, whatever is filtered now: two
  // alerting (sw-007, sw-010), two with gaps (sw-005, sw-015), and
  // fifteen needing attention (the twelve down, of which sw-010 is
  // one, with sw-007, sw-005 and sw-015).
  await expect(page.getByTestId('fleet-toggle-alerting-count')).toHaveText('2')
  await expect(page.getByTestId('fleet-toggle-loss-count')).toHaveText('2')
  await expect(page.getByTestId('fleet-toggle-attention-count')).toHaveText('15')
  await expect(page.getByTestId('fleet-toggle-loss')).toHaveAttribute('aria-pressed', 'true')
  await expect(page.getByTestId('fleet-toggle-attention')).toHaveAttribute('aria-pressed', 'false')
  await page.getByTestId('fleet-toggle-loss').click()
  await page.getByTestId('fleet-toggle-attention').click()
  await expect(page.getByTestId('fleet-toggle-attention')).toHaveAttribute('aria-pressed', 'true')
  await expect(page).toHaveURL(/dattention=1/)
  await expect(page.getByTestId('fleet-filtered-count')).toHaveText('15')
  await expect(rows).toHaveCount(15)
  await expect(page.getByTestId('fleet-toggle-alerting-count')).toHaveText('2')

  // The selected state segment is shown whole: it lies inside the
  // group, and its right edge, which the next segment overlaps by a
  // pixel, is its own rather than painted over by that neighbour.
  await page.getByTestId('fleet-state-reporting').click()
  const selected = page.getByTestId('fleet-state-reporting')
  await expect(selected).toHaveAttribute('aria-pressed', 'true')
  const groupBox = await page.getByTestId('fleet-state-group').boundingBox()
  const selectedBox = await selected.boundingBox()
  expect(groupBox).not.toBeNull()
  expect(selectedBox).not.toBeNull()
  expect(selectedBox!.x).toBeGreaterThanOrEqual(groupBox!.x)
  expect(selectedBox!.x + selectedBox!.width).toBeLessThanOrEqual(groupBox!.x + groupBox!.width)
  expect(
    await selected.evaluate((el) => {
      const r = el.getBoundingClientRect()
      return el.contains(document.elementFromPoint(r.right - 0.5, r.top + r.height / 2))
    }),
  ).toBe(true)
  expectNoErrors(errors)
})

test('fleet table: a link restores the view, a row opens the device, and the way back keeps the view', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stub(page, bigFleet())
  // Reporting devices, by name Z to A, second page: sw-117 down to
  // sw-001 without the down ones, so the page starts at sw-062.
  await page.goto('/?tab=devices&dstate=reporting&dsort=name&ddir=desc&dpage=2')
  const rows = page.getByTestId('fleet-row')
  await expect(page.getByTestId('fleet-state-reporting')).toHaveAttribute('aria-pressed', 'true')
  await expect(page.getByTestId('fleet-page')).toHaveText('page 2 of 3')
  await expect(page.getByTestId('fleet-range')).toHaveText('51–100')
  await expect(page.getByTestId('fleet-filtered-count')).toHaveText('106')
  await expect(rows).toHaveCount(50)
  await expect(name(page, 0)).toHaveText('sw-062')

  // The view survives a reload.
  await page.reload()
  await expect(page.getByTestId('fleet-page')).toHaveText('page 2 of 3')
  await expect(name(page, 0)).toHaveText('sw-062')

  // A row opens its device.
  await rows.nth(0).click()
  await expect(page).toHaveURL(/device=198\.51\.100\.62/)
  await expect(page.getByTestId('fleet-table')).toHaveCount(0)
  await expect(page.getByTestId('walk-now-button')).toBeVisible()
  await expect(page.getByTestId('devices-rail-fleet')).toHaveAttribute('aria-pressed', 'false')

  // Back to the table, as it was left.
  await page.getByTestId('device-back').click()
  await expect(page).not.toHaveURL(/[?&]device=/)
  await expect(page).toHaveURL(/dstate=reporting/)
  await expect(page.getByTestId('fleet-page')).toHaveText('page 2 of 3')
  await expect(name(page, 0)).toHaveText('sw-062')

  // The rail's "All devices" entry does the same from a device.
  await rows.nth(1).click()
  await expect(page).toHaveURL(/device=198\.51\.100\.61/)
  await page.getByTestId('devices-rail-fleet').click()
  await expect(page.getByTestId('fleet-table')).toBeVisible()
  await expect(page).not.toHaveURL(/[?&]device=/)

  // A page past the end shows the last page there is.
  await page.goto('/?tab=devices&dstate=down&dpage=9')
  await expect(rows).toHaveCount(12)
  expectNoErrors(errors)
})

// parseCSVLine splits one CSV record, honouring quoted fields.
function parseCSVLine(line: string): string[] {
  const out: string[] = []
  let field = ''
  let quoted = false
  for (let i = 0; i < line.length; i++) {
    const c = line[i]
    if (quoted) {
      if (c === '"' && line[i + 1] === '"') {
        field += '"'
        i++
      } else if (c === '"') {
        quoted = false
      } else {
        field += c
      }
    } else if (c === '"') {
      quoted = true
    } else if (c === ',') {
      out.push(field)
      field = ''
    } else {
      field += c
    }
  }
  out.push(field)
  return out
}

test('fleet table: export csv writes the filtered rows, in order, safe to open in a spreadsheet', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stub(page, bigFleet())
  // The twelve down devices by address: .10, .20 … .120.
  await page.goto('/?tab=devices&dstate=down&dsort=address&ddir=asc')
  await expect(page.getByTestId('fleet-row')).toHaveCount(12)
  // The alert and loss figures are in before the file is written.
  await expect(page.getByTestId('fleet-row').nth(0).getByTestId('fleet-alerts')).toHaveText('1')
  await expect(page.getByTestId('fleet-row').nth(11).getByTestId('fleet-loss')).toHaveText('0.00%')

  const [download] = await Promise.all([page.waitForEvent('download'), page.getByTestId('fleet-export-csv').click()])
  expect(download.suggestedFilename()).toMatch(/^flowscope-devices-\d{8}T\d{6}Z\.csv$/)
  await expect(page.getByTestId('fleet-export-status')).toHaveText('exported 12 devices')
  const path = await download.path()
  const text = await readFile(path, 'utf8')
  const lines = text.trimEnd().split('\r\n')
  expect(lines[0]).toBe(
    'name,address,location,vendor,model,state,last_heard,flows,bytes,packets,interfaces,loss_pct,seq_gaps,datagrams,' +
      'loss_by_source,open_alerts,worst_alert_severity,last_snmp_walk',
  )
  // Every filtered row and no other, though the fleet has 120.
  expect(lines).toHaveLength(13)
  const records = lines.slice(1).map(parseCSVLine)
  expect(records.map((r) => r[1])).toEqual(
    [10, 20, 30, 40, 50, 60, 70, 80, 90, 100, 110, 120].map((i) => `198.51.100.${i}`),
  )
  const heard = (i: number) => new Date(SERVER_MS - i * HOUR).toISOString()
  // An alerting device: one alert, the worst a warning; no datagram
  // counts, so the loss cells are empty rather than zero.
  expect(records[0]).toEqual([
    'sw-010', '198.51.100.10', 'Site A', 'Arista', 'DCS-7050SX3-48YC8', 'down', heard(10), '1000', '10000', '2000', '4',
    '', '', '', '', '1', 'warning', '',
  ])
  // A name that starts a formula gets a leading apostrophe.
  expect(records[1][0]).toBe("'=cmd|x")
  expect(lines[2].startsWith("'=cmd|x,198.51.100.20,")).toBe(true)
  // A location with a comma is one quoted field.
  expect(records[2][2]).toBe('Rack 3, Row B')
  expect(lines[3]).toContain('"Rack 3, Row B"')
  // Loss figures, when there are datagram counts.
  expect(records[11].slice(11, 15)).toEqual(['0.0000', '0', '1000', 'sflow 0.00% (0 gaps / 1000 datagrams)'])
  expectNoErrors(errors)
})

test('fleet table: vendor and model per device, a vendor filter kept in the URL, and both in the csv', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stub(page, bigFleet())
  await page.goto('/?tab=devices&dsort=address&ddir=asc')
  const rows = page.getByTestId('fleet-row')
  const model = (n: number) => rows.nth(n).getByTestId('fleet-model')
  await expect(rows).toHaveCount(50)

  // Arista: the model the device names in its sysDescr; the family
  // from its sysObjectID when the sysDescr names none. Cisco: the
  // product its sysObjectID is listed as. The whole sysDescr is the
  // cell's title.
  await expect(name(page, 0)).toHaveText('sw-001')
  await expect(model(0)).toHaveText('Arista DCS-7050SX3-48YC8')
  await expect(model(0)).toHaveAttribute('title', ARISTA_DESCR)
  // The model is shown whole: in a cell short of room it is the vendor
  // that gives way, not the end of the model.
  const modelName = model(0).getByTestId('fleet-model-name')
  await expect(modelName).toHaveText('DCS-7050SX3-48YC8')
  expect(await modelName.evaluate((el) => el.scrollWidth <= el.clientWidth + 1)).toBe(true)
  await expect(model(39)).toHaveText('Arista 7050 series')
  await expect(model(40)).toHaveText('Cisco Catalyst 9300')
  await expect(model(40)).toHaveAttribute('title', CISCO_DESCR)

  // The filter lists the vendors present, most devices first, and the
  // devices of no known vendor last.
  const vendor = page.getByTestId('fleet-vendor-filter')
  await expect(vendor).toHaveValue('')
  await expect(page.getByTestId('fleet-vendor-option')).toHaveText([
    'Arista · 40',
    'Cisco · 20',
    'Check Point · 9',
    'unknown vendor · 51',
  ])

  // Choosing one narrows the rows and is written to the URL.
  await vendor.selectOption('Cisco')
  await expect(page).toHaveURL(/dvendor=Cisco/)
  await expect(page.getByTestId('fleet-filtered-count')).toHaveText('20')
  await expect(page.getByTestId('fleet-total-count')).toHaveText('120')
  await expect(rows).toHaveCount(20)
  await expect(name(page, 0)).toHaveText('sw-041')
  await expect(model(0)).toHaveText('Cisco Catalyst 9300')
  await expect(model(19)).toHaveText('Cisco Catalyst 9300')

  // A vendor with no listed product is named alone.
  await vendor.selectOption('Check Point')
  await expect(page).toHaveURL(/dvendor=Check(\+|%20)Point/)
  await expect(rows).toHaveCount(9)
  await expect(model(0)).toHaveText('Check Point')
  await expect(model(0)).toHaveAttribute('title', CHECKPOINT_DESCR)

  // No vendor: an enterprise number that is not listed (sw-070), and
  // the 50 SNMP has not walked.
  await vendor.selectOption('unknown')
  await expect(page).toHaveURL(/dvendor=unknown/)
  await expect(page.getByTestId('fleet-filtered-count')).toHaveText('51')
  await expect(name(page, 0)).toHaveText('sw-070')
  await expect(model(0)).toHaveText('—')
  await expect(model(0)).toHaveAttribute('title', 'Example OS 1.0')
  await expect(model(1)).toHaveText('—')
  await expect(model(1)).toHaveAttribute('title', 'SNMP has not walked this device')

  // The filter stacks with the others, and "reset view" clears it.
  await vendor.selectOption('Arista')
  await page.getByTestId('fleet-state-down').click()
  await expect(page).toHaveURL(/dvendor=Arista/)
  await expect(rows).toHaveCount(4)
  await page.getByTestId('fleet-reset').click()
  await expect(page).not.toHaveURL(/[?&]dvendor=/)
  await expect(vendor).toHaveValue('')
  await expect(page.getByTestId('fleet-filtered-count')).toHaveText('120')

  // The text filter matches vendor and model too.
  await page.getByTestId('fleet-filter-text').fill('dcs-7050')
  await expect(page.getByTestId('fleet-filtered-count')).toHaveText('39')
  await page.getByTestId('fleet-filter-text').fill('catalyst')
  await expect(page.getByTestId('fleet-filtered-count')).toHaveText('20')
  await page.getByTestId('fleet-filter-text').fill('arista')
  await expect(page.getByTestId('fleet-filtered-count')).toHaveText('40')
  await page.getByTestId('fleet-filter-text').fill('')

  // The column sorts over every row; devices with no model sort last
  // either way.
  const table = page.getByTestId('fleet-table')
  await table.getByTestId('sort-model').click()
  await expect(page).toHaveURL(/dsort=model&ddir=asc/)
  await expect(model(0)).toHaveText('Arista 7050 series')
  await expect(model(1)).toHaveText('Arista DCS-7050SX3-48YC8')
  await table.getByTestId('sort-model').click()
  await expect(page).toHaveURL(/dsort=model&ddir=desc/)
  await expect(model(0)).toHaveText('Cisco Catalyst 9300')
  await page.getByTestId('fleet-next').click()
  await page.getByTestId('fleet-next').click()
  await expect(model(19)).toHaveText('—')

  // A link with a vendor restores it, and the export carries vendor
  // and model for the rows it filters to.
  await page.goto('/?tab=devices&dvendor=Cisco&dsort=address&ddir=asc')
  await expect(vendor).toHaveValue('Cisco')
  await expect(rows).toHaveCount(20)
  const [download] = await Promise.all([page.waitForEvent('download'), page.getByTestId('fleet-export-csv').click()])
  await expect(page.getByTestId('fleet-export-status')).toHaveText('exported 20 devices')
  const lines = (await readFile(await download.path(), 'utf8')).trimEnd().split('\r\n')
  expect(lines[0].startsWith('name,address,location,vendor,model,state,')).toBe(true)
  expect(lines).toHaveLength(21)
  const records = lines.slice(1).map(parseCSVLine)
  expect(records[0].slice(0, 6)).toEqual(['sw-041', '198.51.100.41', 'Site B', 'Cisco', 'Catalyst 9300', 'reporting'])
  expect(records.map((r) => r[3])).toEqual(Array.from({ length: 20 }, () => 'Cisco'))
  expect(records.map((r) => r[4])).toEqual(Array.from({ length: 20 }, () => 'Catalyst 9300'))
  expectNoErrors(errors)
})
/* ---------------------------------- Rail ---------------------------------- */

test('devices rail: a group lists 50 devices until asked for all, and its filter searches every device', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  // No locations: all 120 devices are in one group.
  await stub(page, bigFleet(() => ''))
  await page.goto('/?tab=devices')
  const railRows = page.getByTestId('device-row')
  await expect(railRows).toHaveCount(50)
  const showAll = page.getByTestId('devices-group-show-all-uncategorized')
  await expect(showAll).toContainText('120')

  // The filter narrows across all 120, not the 50 listed: by name
  // sw-120 is the last and far past the cut.
  await page.getByTestId('devices-rail-filter').fill('sw-120')
  await expect(railRows).toHaveCount(1)
  await page.getByTestId('devices-rail-filter').fill('sw-11')
  await expect(railRows).toHaveCount(10)
  await expect(showAll).toHaveCount(0)
  await page.getByTestId('devices-rail-filter').fill('')
  await expect(railRows).toHaveCount(50)

  // A selected device past the cut is still listed.
  await page.goto('/?tab=devices&device=198.51.100.120')
  await expect(page.getByTestId('walk-now-button')).toBeVisible()
  await expect(railRows).toHaveCount(51)

  await showAll.click()
  await expect(railRows).toHaveCount(120)
  await showAll.click()
  await expect(railRows).toHaveCount(51)
  expectNoErrors(errors)
})
