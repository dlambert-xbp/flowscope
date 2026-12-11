import { expect, test } from '@playwright/test'

// Scenario 8: a render crash stays inside its tab.
//
// React unmounts the whole app on an uncaught render error, so one bad
// payload used to blank every tab. Each tab now renders inside an error
// boundary (App.tsx). This feeds the Alerts tab's "Closed · 24h" list a
// payload whose `alerts` field isn't an array, which throws while the
// list renders, and checks that:
//   - the Alerts panel shows the crash panel instead of going blank,
//   - the tab bar and the other tabs keep working,
//   - Retry, once the api answers properly again, draws the view.
//
// The closed list is used because nothing else shares its query key
// (Overview's alert rail reads the open list), so the bad payload
// can't leak into the tab the test switches to. Nothing here writes
// to the server; the bad payload never leaves the browser.
//
// React logs the caught error to the console by design, so this spec
// does not assert a clean console.

const CLOSED_ALERTS = /\/api\/alerts\?state=closed/

test('a render crash is contained to its tab and Retry recovers', async ({ page }) => {
  let broken = true
  await page.route(CLOSED_ALERTS, (route) =>
    broken
      ? route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({ count: 1, alerts: { not: 'an array' }, state: 'closed' }),
        })
      : route.continue(),
  )

  await page.goto('/?tab=alerts')
  await expect(page.getByTestId('tab-panel-alerts')).toBeVisible()
  await page.getByRole('button', { name: /Closed · 24h/ }).click()

  const crashed = page.getByTestId('view-crashed')
  await expect(crashed).toBeVisible()
  await expect(crashed).toContainText('Alerts stopped rendering')
  // The shell survived the crash.
  await expect(page.getByTestId('tab-overview')).toBeVisible()

  // Another tab renders, and switching tabs clears the crash panel.
  await page.getByTestId('tab-overview').click()
  await expect(page.getByTestId('overview-health-panel')).toBeVisible()
  await expect(crashed).toBeHidden()

  // Back on Alerts the bad payload is still cached, so opening the
  // closed list crashes again...
  await page.getByTestId('tab-alerts').click()
  await page.getByRole('button', { name: /Closed · 24h/ }).click()
  await expect(crashed).toBeVisible()

  // ...until the api answers properly and the operator retries: Retry
  // drops the cached data and redraws the view from fresh fetches.
  broken = false
  await page.getByRole('button', { name: 'Retry' }).click()
  await expect(crashed).toBeHidden()
  await expect(
    page.getByTestId('alerts-list').or(page.getByTestId('alerts-empty')),
  ).toBeVisible()
})
