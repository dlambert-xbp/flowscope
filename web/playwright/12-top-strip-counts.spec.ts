import { expect, test } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 12: the top strip's counts are the real ones. "interfaces"
// is every interface with counter samples, not the length of the
// capped /api/interfaces list, and "exporters" is the exporters heard
// from by any means over the devices known to the tab bar.
//
// The three responses are stubbed so the numbers are known on CI's
// seeded stack and on a box full of real data alike.

test('top strip shows the interface total and heard/known exporters', async ({ page }) => {
  const errors = recordConsoleErrors(page)

  await page.route(
    (url) => url.pathname === '/api/interfaces',
    (route) =>
      route.fulfill({
        json: { count: 50, total: 354, interfaces: [], source: 'counters', window: '1m0s' },
      }),
  )
  await page.route(
    (url) => url.pathname === '/api/exporters/heard',
    (route) => route.fulfill({ json: { heard: 12, window: '1m0s' } }),
  )
  await page.route(
    (url) => url.pathname === '/api/devices',
    (route) => route.fulfill({ json: { count: 15, devices: [], window: '5m0s' } }),
  )

  await page.goto('/')
  await expect(page.getByTestId('strip-interfaces')).toContainText('354')
  await expect(page.getByTestId('strip-exporters')).toContainText('12/15')

  // A failed heard read says so instead of showing a stale or made-up count.
  await page.unroute((url) => url.pathname === '/api/exporters/heard')
  await page.route(
    (url) => url.pathname === '/api/exporters/heard',
    (route) => route.fulfill({ status: 500, json: { error: 'boom' } }),
  )
  await expect(page.getByTestId('strip-exporters')).toContainText('error', { timeout: 20_000 })

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})
