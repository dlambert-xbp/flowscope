import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 37: a link to one alert, and the Alerts tab on one device.
//
// ?tab=alerts&alert=<id> opens that alert's detail on load, whether or
// not it is in the list on screen (a closed alert from days ago is
// fetched by id), and closing the detail takes the parameter out of the
// address. An id no alert has says so in the drawer. ?alerts_device=
// narrows the list to one device, asked of the api, shown as a chip
// that clears it. /api/alerts, its summary and the detail are stubbed,
// so the data is the same on any stack.

const EDGE = '192.0.2.10'
const CORE = '192.0.2.11'
// Ids are 16 hex digits, as the api renders them.
const OPEN_EDGE = '00000000000000e1'
const OPEN_CORE = '00000000000000c1'
const CLOSED_OLD = '00000000000000d1'
const MISSING = 'ffffffffffffffff'

const iso = (ms: number) => new Date(ms).toISOString()
const NOW = Math.floor(Date.now() / 1000) * 1000

function alert(id: string, exporter: string, state: string, openedMs: number, title: string) {
  return {
    id,
    instance_id: 'seed_interface_down',
    rule_id: 'interface_down',
    severity: 'critical',
    state,
    scope: exporter,
    scope_display: '',
    group_key: id,
    title,
    body: 'stubbed for the alerts deep-link spec',
    runbook: '',
    actor: 'engine',
    opened_at: iso(openedMs),
    first_opened_at: iso(openedMs),
    last_active_at: iso(openedMs + 60_000),
    labels: { exporter },
    exporter,
  }
}

const OPEN = [
  alert(OPEN_EDGE, EDGE, 'opened', NOW - 600_000, 'e2e edge interface down'),
  alert(OPEN_CORE, CORE, 'opened', NOW - 300_000, 'e2e core interface down'),
]
// Closed three days ago: in no list the tab shows by default.
const OLD = alert(CLOSED_OLD, EDGE, 'closed', NOW - 3 * 86_400_000, 'e2e edge fan failed three days ago')
const ALL = [...OPEN, OLD]

// What the app asked /api/alerts for, newest last.
type Asked = { state: string; exporter: string | null }

async function stub(page: Page): Promise<Asked[]> {
  const asked: Asked[] = []
  await page.route(
    (url) => url.pathname === '/api/alerts/summary',
    (route) =>
      route.fulfill({ json: { open_critical: OPEN.length, open_warning: 0, open_info: 0, acknowledged: 0, closed_last_24h: 0 } }),
  )
  await page.route(
    (url) => url.pathname === '/api/alerts',
    (route) => {
      const q = new URL(route.request().url()).searchParams
      const state = q.get('state') ?? ''
      const exporter = q.get('exporter')
      asked.push({ state, exporter })
      // Closed means the last 24 hours: the old alert is not in it.
      const inState = state === 'closed' || state === 'acknowledged' ? [] : OPEN
      const alerts = exporter ? inState.filter((a) => a.exporter === exporter) : inState
      return route.fulfill({ json: { count: alerts.length, alerts, state, truncated: false } })
    },
  )
  await page.route(
    (url) => /^\/api\/alerts\/[^/]+$/.test(url.pathname) && url.pathname !== '/api/alerts/summary' && url.pathname !== '/api/alerts/templates' && url.pathname !== '/api/alerts/instances',
    (route) => {
      const id = new URL(route.request().url()).pathname.split('/').pop()
      const found = ALL.find((a) => a.id === id)
      if (!found) return route.fulfill({ status: 404, json: { error: 'alert not found' } })
      return route.fulfill({
        json: {
          alert: found,
          timeline: [{ ts: found.opened_at, state: 'opened', severity: 'critical', title: found.title, body: '', actor: 'engine', labels: found.labels }],
          flows: [],
          flows_source: 'exporter',
        },
      })
    },
  )
  // The detail's "anomalies around this alert" section.
  await page.route(
    (url) => url.pathname === '/api/anomalies',
    (route) =>
      route.fulfill({
        json: { anomalies: [], total: 0, hours: 2, from: iso(NOW - 3_600_000), to: iso(NOW), server_time: iso(NOW) },
      }),
  )
  return asked
}

const param = (page: Page, name: string) => new URL(page.url()).searchParams.get(name)
const modal = (page: Page) => page.getByTestId('alert-detail-modal')

test('a link to an alert in the list opens its detail, and closing it drops the link', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stub(page)
  await page.goto(`/?tab=alerts&alert=${OPEN_EDGE}`)

  await expect(modal(page)).toBeVisible()
  await expect(modal(page)).toHaveAttribute('data-state', 'ready')
  await expect(modal(page)).toHaveAttribute('data-alert-id', OPEN_EDGE)
  await expect(modal(page)).toContainText('e2e edge interface down')
  // The list is behind it.
  await expect(page.getByTestId('alerts-list')).toBeAttached()

  await page.getByTestId('alert-detail-close').click()
  await expect(modal(page)).toHaveCount(0)
  expect(param(page, 'alert')).toBeNull()
  expect(param(page, 'tab')).toBe('alerts')

  // A row opens its alert and puts it in the address; Escape closes.
  await page.getByTestId('alert-row-open').filter({ hasText: 'e2e core interface down' }).click()
  await expect(modal(page)).toHaveAttribute('data-alert-id', OPEN_CORE)
  expect(param(page, 'alert')).toBe(OPEN_CORE)
  await page.keyboard.press('Escape')
  await expect(modal(page)).toHaveCount(0)
  expect(param(page, 'alert')).toBeNull()

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('a link to an alert closed days ago fetches it by id', async ({ page }) => {
  await stub(page)
  await page.goto(`/?tab=alerts&alert=${CLOSED_OLD}`)

  await expect(modal(page)).toHaveAttribute('data-state', 'ready')
  await expect(modal(page)).toHaveAttribute('data-alert-id', CLOSED_OLD)
  await expect(modal(page)).toContainText('e2e edge fan failed three days ago')
  await expect(modal(page)).toContainText('closed')
  // It is in no list on screen.
  await expect(page.getByTestId('alert-row-open').filter({ hasText: 'three days ago' })).toHaveCount(0)
})

test('a link to an id no alert has says so, and closes like any other', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stub(page)
  await page.goto(`/?tab=alerts&alert=${MISSING}`)

  await expect(modal(page)).toHaveAttribute('data-state', 'not-found')
  await expect(page.getByTestId('alert-detail-not-found')).toBeVisible()
  await expect(page.getByTestId('alert-detail-not-found')).toContainText(MISSING)

  await page.getByTestId('alert-detail-close').click()
  await expect(modal(page)).toHaveCount(0)
  expect(param(page, 'alert')).toBeNull()
  // The tab is still usable.
  await expect(page.getByTestId('alerts-list')).toBeVisible()

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('the device filter is asked of the api, shown as a chip, and cleared by it', async ({ page }) => {
  const asked = await stub(page)
  await page.goto(`/?tab=alerts&alerts_device=${EDGE}`)

  const chip = page.getByTestId('alerts-device-chip')
  await expect(chip).toBeVisible()
  await expect(chip).toContainText(EDGE)
  await expect(page.getByTestId('alert-row')).toHaveCount(1)
  await expect(page.getByTestId('alert-row')).toContainText('e2e edge interface down')
  expect(asked.some((a) => a.exporter === EDGE)).toBe(true)

  // Another state keeps the device.
  await page.getByTestId('alerts-state-closed').click()
  expect(param(page, 'alerts_device')).toBe(EDGE)
  await expect(page.getByTestId('alerts-empty')).toContainText(EDGE)
  await page.getByTestId('alerts-state-open').click()

  await page.getByTestId('alerts-device-clear').click()
  await expect(chip).toHaveCount(0)
  expect(param(page, 'alerts_device')).toBeNull()
  await expect(page.getByTestId('alert-row')).toHaveCount(2)
})

test('the device filter and the open alert are dropped when another tab is opened', async ({ page }) => {
  await stub(page)
  await page.goto(`/?tab=alerts&alerts_device=${EDGE}&alert=${OPEN_EDGE}`)
  await expect(modal(page)).toHaveAttribute('data-alert-id', OPEN_EDGE)
  await page.getByTestId('alert-detail-close').click()

  await page.getByTestId('tab-overview').click()
  expect(param(page, 'alerts_device')).toBeNull()
  expect(param(page, 'alert')).toBeNull()
})
