import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 29: anomalies where troubleshooting happens.
//
// An anomaly names the device it was seen on, so the Anomalies list
// can be narrowed to one device (in the address, shown as a chip), an
// alert's detail lists the anomalies on its device around its time,
// and Investigate says when its filters match some. Each of those
// links to the narrowed list. /api/anomalies, /api/alerts and the
// alert detail are stubbed, so the data is the same on any stack.

const SERVER_TIME = '2026-12-15T12:30:00Z'
const EDGE = '192.0.2.1'
const CORE = '192.0.2.2'

function anomaly(id: string, exporter: string, over: Record<string, unknown> = {}) {
  return {
    id,
    instance_id: 'seed_top_talker_baseline_anomaly',
    rule_id: 'top_talker_baseline_anomaly',
    severity: 'warning',
    state: 'opened',
    scope: `198.51.100.7 → 203.0.113.${id.replace(/\D/g, '') || '9'}`,
    scope_display: '',
    group_key: id,
    title: `e2e anomaly ${id}`,
    body: 'stubbed for the anomalies-in-context spec',
    runbook: '',
    actor: 'engine',
    opened_at: '2026-12-15T10:00:00Z',
    first_opened_at: '2026-12-15T10:00:00Z',
    last_active_at: '2026-12-15T12:29:00Z',
    labels: {
      src_addr: '198.51.100.7',
      dst_addr: `203.0.113.${id.replace(/\D/g, '') || '9'}`,
      bytes_now: '5368709120',
      baseline_bytes: '1073741824',
      ratio: '5.00',
      ...(exporter ? { exporter } : {}),
    },
    exporter,
    active: true,
    ended_at: null,
    ...over,
  }
}

// The list: two anomalies on the edge, one on the core, one recorded
// before anomalies named a device.
const LIST = [anomaly('n1', EDGE), anomaly('n2', CORE), anomaly('n3', EDGE), anomaly('n4', '')]

// Around the alert on the edge: seven, of which a section shows five.
const AROUND = ['r1', 'r2', 'r3', 'r4', 'r5', 'r6', 'r7'].map((id) => anomaly(id, EDGE))

// What the app asked /api/anomalies for, newest last.
type Asked = { exporter: string | null; addr: string | null; from: string | null; to: string | null; hours: string | null }

async function stubAnomalies(page: Page): Promise<Asked[]> {
  const asked: Asked[] = []
  await page.route(
    (url) => url.pathname === '/api/anomalies',
    (route) => {
      const q = new URL(route.request().url()).searchParams
      const a: Asked = {
        exporter: q.get('exporter'),
        addr: q.get('addr'),
        from: q.get('from'),
        to: q.get('to'),
        hours: q.get('hours'),
      }
      asked.push(a)
      const limit = Number(q.get('limit') ?? '100')
      let all: ReturnType<typeof anomaly>[]
      if (a.from && a.to) {
        // A window of its own: the sections and the Investigate notice.
        if (a.exporter === '192.0.2.8') return route.fulfill({ status: 500, json: { error: 'clickhouse is away' } })
        all = a.exporter === EDGE ? AROUND : []
      } else {
        all = a.exporter ? LIST.filter((x) => x.exporter === a.exporter) : LIST
      }
      return route.fulfill({
        json: {
          anomalies: all.slice(0, limit),
          total: all.length,
          hours: Number(a.hours ?? '24'),
          from: a.from ?? '2026-12-14T12:30:00Z',
          to: a.to ?? SERVER_TIME,
          server_time: SERVER_TIME,
        },
      })
    },
  )
  return asked
}

// The stubbed alerts are open, so the window the app asks for around
// one ends an hour from now and is held to the 90 days the api takes.
// Their times are therefore set against the clock of the run, in whole
// seconds: fixed dates would fall out of that span as they age, and
// the window would no longer start an hour before the alert opened.
const HOUR_MS = 3_600_000
const ALERT_OPENED_MS = Math.floor(Date.now() / 1000) * 1000 - 2 * HOUR_MS
const ALERT_OPENED_AT = new Date(ALERT_OPENED_MS).toISOString()
const ALERT_LAST_ACTIVE_AT = new Date(ALERT_OPENED_MS + 2 * HOUR_MS - 60_000).toISOString()

function alert(id: string, exporter: string, title: string) {
  return {
    id,
    instance_id: 'seed_interface_utilization_high',
    rule_id: 'interface_utilization_high',
    severity: 'warning',
    state: 'opened',
    scope: exporter || '198.51.100.7 → 203.0.113.9',
    scope_display: '',
    group_key: id,
    title,
    body: 'stubbed for the anomalies-in-context spec',
    runbook: '',
    actor: 'engine',
    opened_at: ALERT_OPENED_AT,
    first_opened_at: ALERT_OPENED_AT,
    last_active_at: ALERT_LAST_ACTIVE_AT,
    labels: exporter ? { exporter } : {},
    exporter,
  }
}

const ALERTS = [
  alert('a1', EDGE, 'e2e alert on the edge'),
  alert('a2', '', 'e2e alert about no device'),
  alert('a3', '192.0.2.9', 'e2e alert on a quiet device'),
  alert('a4', '192.0.2.8', 'e2e alert whose lookup fails'),
]

async function stubAlerts(page: Page) {
  await page.route(
    (url) => url.pathname === '/api/alerts',
    (route) => route.fulfill({ json: { count: ALERTS.length, alerts: ALERTS, state: 'open' } }),
  )
  await page.route(
    (url) => url.pathname.startsWith('/api/alerts/') && url.pathname !== '/api/alerts/summary',
    (route) => {
      const id = new URL(route.request().url()).pathname.split('/').pop()
      const found = ALERTS.find((a) => a.id === id)
      if (!found) return route.fulfill({ status: 404, json: { error: 'not found' } })
      return route.fulfill({ json: { alert: found, timeline: [], flows: [], flows_source: 'none' } })
    },
  )
  await page.route(
    (url) => url.pathname === '/api/alerts/summary',
    (route) =>
      route.fulfill({
        json: { open_critical: 0, open_warning: ALERTS.length, open_info: 0, acknowledged: 0, closed_last_24h: 0 },
      }),
  )
}

const rows = (page: Page) => page.getByTestId('anomaly-row')
const param = (page: Page, name: string) => new URL(page.url()).searchParams.get(name)

async function openAlert(page: Page, title: string) {
  await page.getByTestId('alert-row').filter({ hasText: title }).getByTestId('alert-row-open').click()
  await expect(page.getByTestId('alert-detail-modal')).toBeVisible()
}

test('the list can be narrowed to a device, from the address or from a row, and the chip removes it', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const asked = await stubAnomalies(page)
  await page.goto(`/?tab=flows&fs=anomalies&anomalies_device=${EDGE}`)

  // The address narrows the list, and the api was asked for that device.
  await expect(page.getByTestId('anomalies-device-chip')).toContainText(EDGE)
  await expect(rows(page)).toHaveCount(2)
  expect(asked[asked.length - 1].exporter).toBe(EDGE)
  // Every row is on that device, so no row repeats it.
  await expect(page.getByTestId('anomaly-device')).toHaveCount(0)

  // A reload keeps the device.
  await page.reload()
  await expect(page.getByTestId('anomalies-device-chip')).toContainText(EDGE)
  await expect(rows(page)).toHaveCount(2)

  // The window changes without losing it.
  await page.getByTestId('anomalies-range-7d').click()
  await expect(rows(page)).toHaveCount(2)
  expect(param(page, 'anomalies_device')).toBe(EDGE)
  expect(param(page, 'anomalies')).toBe('7d')
  await page.getByTestId('anomalies-range-24h').click()

  // Removing the chip shows every device again.
  await page.getByTestId('anomalies-device-clear').click()
  await expect(page.getByTestId('anomalies-device-chip')).toHaveCount(0)
  await expect(rows(page)).toHaveCount(4)
  expect(param(page, 'anomalies_device')).toBeNull()

  // A row names its device; one recorded without a device names none.
  await expect(page.getByTestId('anomaly-device')).toHaveCount(3)
  await rows(page).nth(1).getByTestId('anomaly-device').click()
  await expect(page.getByTestId('anomalies-device-chip')).toContainText(CORE)
  await expect(rows(page)).toHaveCount(1)
  expect(param(page, 'anomalies_device')).toBe(CORE)

  // A device with none says so, by name.
  await page.goto('/?tab=flows&fs=anomalies&anomalies_device=192.0.2.9')
  await expect(page.getByTestId('anomalies-empty')).toContainText('no anomalies on 192.0.2.9')

  // Leaving the tab takes the device out of the address.
  await page.getByTestId('tab-devices').click()
  await expect(page.getByTestId('tab-panel-devices')).toBeVisible()
  expect(param(page, 'anomalies_device')).toBeNull()

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test("an alert's detail lists the anomalies on its device around its time and links to them", async ({ page }) => {
  const asked = await stubAnomalies(page)
  await stubAlerts(page)
  await page.goto('/?tab=alerts&sev=warning')
  await expect(page.getByTestId('alert-row')).toHaveCount(ALERTS.length)

  await openAlert(page, 'e2e alert on the edge')
  const section = page.getByTestId('alert-anomalies')
  await expect(section.getByTestId('alert-anomalies-count')).toHaveText('7 anomalies')
  await expect(section.getByTestId('alert-anomalies-row')).toHaveCount(5)
  await expect(section.getByTestId('alert-anomalies-more')).toHaveText('+2 more')
  // When, which pair, and by how much.
  const first = section.getByTestId('alert-anomalies-row').first()
  await expect(first).toContainText('198.51.100.7 → 203.0.113.1')
  await expect(first).toContainText('5.0×')
  // Asked for that device, from an hour before the alert opened.
  const around = asked.filter((a) => a.from !== null && a.exporter === EDGE)
  expect(around.length).toBeGreaterThan(0)
  expect(around[0].from).toBe(new Date(ALERT_OPENED_MS - HOUR_MS).toISOString())
  expect(around[0].hours).toBeNull()

  // The link lands on the list narrowed to the device, and the Alerts
  // tab's own parameters do not follow it there.
  await section.getByTestId('alert-anomalies-link').click()
  await expect(page.getByTestId('alert-detail-modal')).toHaveCount(0)
  await expect(page.getByTestId('anomalies-view')).toBeVisible()
  await expect(page.getByTestId('anomalies-device-chip')).toContainText(EDGE)
  expect(param(page, 'tab')).toBe('flows')
  expect(param(page, 'fs')).toBe('anomalies')
  expect(param(page, 'anomalies_device')).toBe(EDGE)
  expect(param(page, 'sev')).toBeNull()
  await expect(rows(page)).toHaveCount(2)
})

test("an alert's anomalies section is absent, empty or failed, never wrong", async ({ page }) => {
  await stubAnomalies(page)
  await stubAlerts(page)
  await page.goto('/?tab=alerts')
  await expect(page.getByTestId('alert-row')).toHaveCount(ALERTS.length)

  // An alert about no one device has no section.
  await openAlert(page, 'e2e alert about no device')
  await expect(page.getByTestId('alert-anomalies')).toHaveCount(0)
  await page.keyboard.press('Escape')
  await expect(page.getByTestId('alert-detail-modal')).toHaveCount(0)

  // A device with none says none, plainly.
  await openAlert(page, 'e2e alert on a quiet device')
  await expect(page.getByTestId('alert-anomalies-empty')).toContainText('no anomalies on this device')
  await expect(page.getByTestId('alert-anomalies-row')).toHaveCount(0)
  await page.keyboard.press('Escape')

  // A lookup that failed says it failed, and does not say none. The
  // request is retried before it is given up on.
  await openAlert(page, 'e2e alert whose lookup fails')
  await expect(page.getByTestId('alert-anomalies-error')).toBeVisible({ timeout: 20_000 })
  await expect(page.getByTestId('alert-anomalies-error')).toContainText('could not be looked up')
  await expect(page.getByTestId('alert-anomalies-empty')).toHaveCount(0)
})

test('Investigate says when its device filter has anomalies in the range, and links to them', async ({ page }) => {
  const asked = await stubAnomalies(page)
  await page.goto(`/?tab=flows&fs=investigate&exporter=${EDGE}`)

  const notice = page.getByTestId('investigate-anomalies')
  await expect(notice).toBeVisible()
  await expect(page.getByTestId('investigate-anomalies-count')).toHaveText('7 anomalies')
  await expect(notice).toContainText(EDGE)
  // Asked over a window of its own, the page's range, not in hours.
  const lookups = asked.filter((a) => a.from !== null && a.exporter === EDGE)
  expect(lookups.length).toBeGreaterThan(0)
  expect(lookups[0].hours).toBeNull()

  await page.getByTestId('investigate-anomalies-link').click()
  await expect(page.getByTestId('anomalies-view')).toBeVisible()
  await expect(page.getByTestId('anomalies-device-chip')).toContainText(EDGE)
  expect(param(page, 'anomalies_device')).toBe(EDGE)

  // A device with none: no notice at all.
  await page.goto('/?tab=flows&fs=investigate&exporter=192.0.2.9')
  await expect(page.getByTestId('tab-panel-flows')).toBeVisible()
  // Once the lookup has been answered there is still nothing to show.
  await expect.poll(() => asked.some((a) => a.from !== null && a.exporter === '192.0.2.9')).toBe(true)
  await expect(page.getByTestId('investigate-anomalies')).toHaveCount(0)
})
