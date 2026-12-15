import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 28: Flows → Anomalies.
//
// Anomalies are the alerts whose rule has the class "anomaly". They
// are listed under Flows, over a window of their own that is kept in
// the address, and a row leads into Investigate for its pair.
// /api/anomalies is stubbed, so the list is the same on any stack: the
// 24 hour window has three anomalies, the last hour has none, and the
// 7 day window fails.

// The server's clock in every stubbed answer; durations are measured
// against it, not against the browser's.
const SERVER_TIME = '2026-12-15T12:30:00Z'

function anomaly(id: string, over: Record<string, unknown>) {
  return {
    id,
    instance_id: 'seed_top_talker_baseline_anomaly',
    rule_id: 'top_talker_baseline_anomaly',
    severity: 'warning',
    state: 'opened',
    scope: '192.0.2.10 → 198.51.100.20',
    scope_display: '',
    group_key: id,
    title: `e2e anomaly ${id}`,
    body: 'stubbed for the anomalies spec',
    runbook: '',
    actor: 'engine',
    opened_at: '2026-12-15T10:00:00Z',
    first_opened_at: '2026-12-15T10:00:00Z',
    last_active_at: '2026-12-15T12:29:00Z',
    labels: {
      src_addr: '192.0.2.10',
      dst_addr: '198.51.100.20',
      bytes_now: '5368709120',
      baseline_bytes: '1073741824',
      ratio: '5.00',
    },
    exporter: '',
    active: true,
    ended_at: null,
    ...over,
  }
}

const DAY = [
  // Ongoing for two and a half hours.
  anomaly('n1', {}),
  // Lasted 45 minutes.
  anomaly('n2', {
    state: 'closed',
    scope: '192.0.2.30 → 203.0.113.40',
    opened_at: '2026-12-15T06:00:00Z',
    first_opened_at: '2026-12-15T06:00:00Z',
    last_active_at: '2026-12-15T06:45:00Z',
    labels: {
      src_addr: '192.0.2.30',
      dst_addr: '203.0.113.40',
      bytes_now: '3221225472',
      baseline_bytes: '1073741824',
      ratio: '3.00',
    },
    active: false,
    ended_at: '2026-12-15T06:45:00Z',
  }),
  // A rule of another kind that was made an anomaly: no pair, no
  // baseline.
  anomaly('n3', {
    instance_id: 'inst_e2e',
    rule_id: 'device_cpu_high',
    state: 'closed',
    scope: '192.0.2.1 · CPU',
    scope_display: 'edge-01 · CPU',
    opened_at: '2026-12-15T03:00:00Z',
    first_opened_at: '2026-12-15T03:00:00Z',
    last_active_at: '2026-12-15T03:10:00Z',
    labels: { exporter: '192.0.2.1' },
    exporter: '192.0.2.1',
    active: false,
    ended_at: '2026-12-15T03:10:00Z',
  }),
]

async function stubAnomalies(page: Page) {
  await page.route(
    (url) => url.pathname === '/api/anomalies',
    (route) => {
      const hours = Number(new URL(route.request().url()).searchParams.get('hours'))
      if (hours === 168) return route.fulfill({ status: 500, json: { error: 'clickhouse is away' } })
      const anomalies = hours === 24 ? DAY : []
      return route.fulfill({ json: { anomalies, total: anomalies.length, hours, server_time: SERVER_TIME } })
    },
  )
}

const rows = (page: Page) => page.getByTestId('anomaly-row')
const search = (page: Page) => new URL(page.url()).search
const param = (page: Page, name: string) => new URL(page.url()).searchParams.get(name)

test('the list shows when, what and by how much, and its window is kept in the address', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubAnomalies(page)
  await page.goto('/?tab=flows')

  // Anomalies is a sub-view of Flows, beside the others.
  await page.getByTestId('flows-subtab-anomalies').click()
  await expect(page.getByTestId('anomalies-view')).toBeVisible()
  expect(search(page)).toBe('?tab=flows&fs=anomalies')

  // The default window is 24 hours.
  await expect(page.getByTestId('anomalies-range-24h')).toHaveAttribute('aria-pressed', 'true')
  await expect(rows(page)).toHaveCount(3)

  // An ongoing baseline anomaly: the pair, how long, and how far off.
  const ongoing = rows(page).nth(0)
  await expect(ongoing).toHaveAttribute('data-active', 'true')
  await expect(ongoing.getByTestId('anomaly-scope')).toHaveText('192.0.2.10 → 198.51.100.20')
  await expect(ongoing.getByTestId('anomaly-duration')).toHaveText('ongoing · 2 h 30 min')
  await expect(ongoing.getByTestId('anomaly-magnitude')).toContainText('5.0× the baseline')
  await expect(ongoing.getByTestId('anomaly-magnitude')).toContainText('5.0 GiB now · 1.0 GiB baseline')
  await expect(ongoing.getByTestId('anomaly-rule')).toHaveText('top_talker_baseline_anomaly')

  // One that has ended says how long it lasted.
  const ended = rows(page).nth(1)
  await expect(ended).toHaveAttribute('data-active', 'false')
  await expect(ended.getByTestId('anomaly-duration')).toHaveText('lasted 45 min')
  await expect(ended.getByTestId('anomaly-magnitude')).toContainText('3.0× the baseline')

  // A rule with no pair and no baseline has neither a ratio nor a way
  // into Investigate.
  const other = rows(page).nth(2)
  await expect(other.getByTestId('anomaly-scope')).toHaveText('edge-01 · CPU')
  await expect(other.getByTestId('anomaly-magnitude')).toHaveText('—')
  await expect(other.getByTestId('anomaly-investigate')).toHaveCount(0)
  await expect(ongoing.getByTestId('anomaly-investigate')).toHaveCount(1)

  // A window with nothing in it says so.
  await page.getByTestId('anomalies-range-1h').click()
  await expect(page.getByTestId('anomalies-range-1h')).toHaveAttribute('aria-pressed', 'true')
  await expect(page.getByTestId('anomalies-empty')).toContainText('no anomalies in the last hour')
  await expect(rows(page)).toHaveCount(0)
  expect(search(page)).toBe('?tab=flows&fs=anomalies&anomalies=1h')

  // A reload shows the same window.
  await page.reload()
  await expect(page.getByTestId('anomalies-range-1h')).toHaveAttribute('aria-pressed', 'true')
  await expect(page.getByTestId('anomalies-empty')).toBeVisible()

  // Back to the default, which is left out of the address.
  await page.getByTestId('anomalies-range-24h').click()
  await expect(rows(page)).toHaveCount(3)
  expect(search(page)).toBe('?tab=flows&fs=anomalies')

  // Leaving the tab takes the window out of the address.
  await page.getByTestId('anomalies-range-1h').click()
  expect(param(page, 'anomalies')).toBe('1h')
  await page.getByTestId('tab-devices').click()
  await expect(page.getByTestId('tab-panel-devices')).toBeVisible()
  expect(param(page, 'anomalies')).toBeNull()

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('a failed request is shown as a failure, never as no anomalies', async ({ page }) => {
  await stubAnomalies(page)
  await page.goto('/?tab=flows&fs=anomalies&anomalies=7d')

  await expect(page.getByTestId('anomalies-range-7d')).toHaveAttribute('aria-pressed', 'true')
  // The request is tried twice before it is given up on.
  await expect(page.getByTestId('anomalies-error')).toBeVisible({ timeout: 15_000 })
  await expect(page.getByTestId('anomalies-error')).toContainText('failed to load')
  await expect(page.getByTestId('anomalies-empty')).toHaveCount(0)
  await expect(rows(page)).toHaveCount(0)

  // Another window still loads.
  await page.getByTestId('anomalies-range-24h').click()
  await expect(rows(page)).toHaveCount(3)
  await expect(page.getByTestId('anomalies-error')).toHaveCount(0)
})

test('a row leads into Investigate for its pair, over the time of the anomaly', async ({ page }) => {
  await stubAnomalies(page)
  // A chip from earlier work must not narrow what the row opens.
  await page.goto('/?tab=flows&fs=anomalies&dst_port=443')
  await expect(rows(page)).toHaveCount(3)

  // The one that ended: its window is fixed, an hour before it opened
  // to when it ended.
  await rows(page).nth(1).getByTestId('anomaly-investigate').click()
  await expect(page.getByTestId('anomalies-view')).toHaveCount(0)
  await expect.poll(() => param(page, 'fs')).toBe('investigate')
  await expect.poll(() => param(page, 'src_addr')).toBe('192.0.2.30')
  await expect.poll(() => param(page, 'dst_addr')).toBe('203.0.113.40')
  await expect.poll(() => param(page, 'dst_port')).toBeNull()
  await expect.poll(() => param(page, 'from')).toBe('2026-12-15T05:00:00.000Z')
  await expect.poll(() => param(page, 'to')).toBe('2026-12-15T06:45:00.000Z')
})
