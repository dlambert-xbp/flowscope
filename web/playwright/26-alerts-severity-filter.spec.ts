import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 26: the Alerts tab's severity filter.
//
// Beside Open / Acknowledged / Closed there is a severity filter (All /
// Critical / Warning / Info), and each summary tile goes to its list.
// The view is in the address. /api/alerts and /api/alerts/summary are
// stubbed, so the alerts are the same on any stack.

function alert(id: string, severity: string, state: string) {
  return {
    id,
    instance_id: '',
    rule_id: 'e2e_rule',
    severity,
    state,
    scope: '192.0.2.10',
    scope_display: 'edge-01',
    group_key: id,
    title: `e2e ${severity} ${id}`,
    body: 'stubbed for the severity filter spec',
    runbook: '',
    actor: 'engine',
    opened_at: '2026-12-11T17:00:00Z',
    first_opened_at: '2026-12-11T17:00:00Z',
    last_active_at: '2026-12-11T17:05:00Z',
    labels: {},
    exporter: '192.0.2.10',
  }
}

const BY_STATE: Record<string, ReturnType<typeof alert>[]> = {
  open: [
    alert('o1', 'warning', 'opened'),
    alert('o2', 'critical', 'opened'),
    alert('o3', 'warning', 'opened'),
    alert('o4', 'warning', 'opened'),
    alert('o5', 'critical', 'opened'),
  ],
  acknowledged: [alert('a1', 'warning', 'acknowledged')],
  closed: [alert('c1', 'critical', 'closed'), alert('c2', 'info', 'closed')],
}

async function stubAlerts(page: Page) {
  await page.route(
    (url) => url.pathname === '/api/alerts/summary',
    (route) =>
      route.fulfill({
        json: { open_critical: 2, open_warning: 3, open_info: 0, acknowledged: 1, closed_last_24h: 2 },
      }),
  )
  await page.route(
    (url) => url.pathname === '/api/alerts',
    (route) => {
      const state = new URL(route.request().url()).searchParams.get('state') ?? ''
      const alerts = BY_STATE[state] ?? [...BY_STATE.open, ...BY_STATE.acknowledged]
      return route.fulfill({ json: { count: alerts.length, alerts, state } })
    },
  )
}

const rows = (page: Page) => page.getByTestId('alert-row')
const search = (page: Page) => new URL(page.url()).search

test('the severity filter narrows the list, counts each severity, and is kept in the address', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubAlerts(page)
  await page.goto('/?tab=alerts')

  // Open, all severities: everything, with the count of each.
  await expect(rows(page)).toHaveCount(5)
  await expect(page.getByTestId('alerts-sev-all')).toHaveAttribute('aria-pressed', 'true')
  await expect(page.getByTestId('alerts-sev-all-count')).toHaveText('5')
  await expect(page.getByTestId('alerts-sev-critical-count')).toHaveText('2')
  await expect(page.getByTestId('alerts-sev-warning-count')).toHaveText('3')
  await expect(page.getByTestId('alerts-sev-info-count')).toHaveText('0')

  // Critical only.
  await page.getByTestId('alerts-sev-critical').click()
  await expect(rows(page)).toHaveCount(2)
  for (const row of await rows(page).all()) await expect(row).toHaveAttribute('data-severity', 'critical')
  await expect(page.getByTestId('alerts-sev-critical')).toHaveAttribute('aria-pressed', 'true')
  expect(search(page)).toBe('?tab=alerts&sev=critical')
  // The tile for that list is marked too.
  await expect(page.getByTestId('alerts-tile-critical')).toHaveAttribute('aria-pressed', 'true')

  // A severity with nothing in it says so, and offers the rest.
  await page.getByTestId('alerts-sev-info').click()
  await expect(rows(page)).toHaveCount(0)
  await expect(page.getByTestId('alerts-empty-filtered')).toContainText('no info alerts are open')
  await page.getByTestId('alerts-show-all-severities').click()
  await expect(rows(page)).toHaveCount(5)
  expect(search(page)).toBe('?tab=alerts')

  // The filter stays when the state changes, and the counts are the
  // new list's.
  await page.getByTestId('alerts-sev-critical').click()
  await page.getByTestId('alerts-state-closed').click()
  await expect(rows(page)).toHaveCount(1)
  await expect(page.getByTestId('alerts-sev-all-count')).toHaveText('2')
  await expect(page.getByTestId('alerts-sev-info-count')).toHaveText('1')
  expect(search(page)).toBe('?tab=alerts&alerts=closed&sev=critical')

  // A reload shows the same view.
  await page.reload()
  await expect(page.getByTestId('alerts-state-closed')).toHaveAttribute('aria-pressed', 'true')
  await expect(page.getByTestId('alerts-sev-critical')).toHaveAttribute('aria-pressed', 'true')
  await expect(rows(page)).toHaveCount(1)

  // Leaving the tab takes the view out of the address.
  await page.getByTestId('tab-devices').click()
  await expect(page.getByTestId('tab-panel-devices')).toBeVisible()
  expect(new URL(page.url()).searchParams.has('sev')).toBe(false)
  expect(new URL(page.url()).searchParams.has('alerts')).toBe(false)

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('a summary tile goes to its list', async ({ page }) => {
  await stubAlerts(page)
  await page.goto('/?tab=alerts&alerts=closed')
  await expect(rows(page)).toHaveCount(2)

  await page.getByTestId('alerts-tile-warning').click()
  await expect(page.getByTestId('alerts-state-open')).toHaveAttribute('aria-pressed', 'true')
  await expect(page.getByTestId('alerts-sev-warning')).toHaveAttribute('aria-pressed', 'true')
  await expect(rows(page)).toHaveCount(3)
  expect(search(page)).toBe('?tab=alerts&sev=warning')

  await page.getByTestId('alerts-tile-closed').click()
  await expect(page.getByTestId('alerts-state-closed')).toHaveAttribute('aria-pressed', 'true')
  await expect(page.getByTestId('alerts-sev-all')).toHaveAttribute('aria-pressed', 'true')
  await expect(rows(page)).toHaveCount(2)
})
