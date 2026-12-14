import { expect, test } from '@playwright/test'

// Scenario 17: the timezone chosen in Settings > General is the zone
// every time on screen is shown in.
//
// /api/config/effective is stubbed, so the spec does not depend on or
// change the install's own setting. The top strip's clock is the
// simplest place to read the zone back: it ends with the zone's short
// name.

const CONFIG = '**/api/config/effective'

function stubConfig(timezone: string) {
  return {
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({ default_theme: 'system', default_time_range: '5m', timezone }),
  }
}

test('times are shown in the configured zone', async ({ page }) => {
  await page.route(CONFIG, (route) => route.fulfill(stubConfig('America/New_York')))
  await page.goto('/')
  // "2026-12-13 16:37:36 EST" (EDT in summer).
  await expect(page.getByTestId('strip-clock')).toHaveText(
    /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} E[SD]T$/,
  )
})

test('a zone the browser does not know falls back to UTC', async ({ page }) => {
  await page.route(CONFIG, (route) => route.fulfill(stubConfig('Nowhere/Invalid')))
  await page.goto('/')
  await expect(page.getByTestId('strip-clock')).toHaveText(
    /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} UTC$/,
  )
  // The page still renders: a bad zone name must not take the app down.
  await expect(page.getByTestId('tab-panel-overview')).toBeVisible()
})
