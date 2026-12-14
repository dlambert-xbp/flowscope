import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 9: switching the theme repaints the page and redraws every
// chart.
//
// Each useTheme() caller used to keep its own copy of the theme, so the
// header toggle repainted the page but not the charts: they kept the
// old theme's colours until they remounted. The theme is now one state
// for the whole page. This checks the switch end to end:
//   - <html data-theme> and the colour tokens change at once, and the
//     choice survives a reload;
//   - a chart drawn before the switch is drawn again in the new theme,
//     without a reload. TimeseriesChart records the theme it drew in as
//     data-plot-theme on its host.
//
// The chart half needs a device with interface counters. On an empty
// stack (CI today) only the first half runs, and the test says so.

const ink = (page: Page) =>
  page.evaluate(() =>
    getComputedStyle(document.documentElement).getPropertyValue('--color-ink').trim(),
  )

async function pick(page: Page, theme: 'Light' | 'Dark') {
  await page.getByRole('radiogroup', { name: 'Theme' }).getByRole('radio', { name: theme }).click()
}

test('theme switch repaints the page and redraws every chart', async ({ page }) => {
  const errors = recordConsoleErrors(page)

  await page.goto('/')
  await pick(page, 'Dark')
  await expect(page.locator('html')).toHaveAttribute('data-theme', 'dark')
  expect(await ink(page)).toBe('#0c0d0e')

  // Open an interface chart, if this stack has a device with one.
  await page.getByTestId('tab-devices').click()
  const firstRow = page.getByTestId('device-row').first()
  const empty = page.getByTestId('devices-empty')
  await expect(firstRow.or(empty)).toBeVisible({ timeout: 10_000 })
  const plots = page.locator('[data-plot-theme]')
  let charted = false
  if (!(await empty.isVisible())) {
    // The tab opens on the fleet table: open the first device.
    await firstRow.click()
    await page.getByTestId('devices-subtab-interfaces').click()
    const chartButton = page.getByRole('button', { name: 'chart →' }).first()
    if (await chartButton.waitFor({ timeout: 10_000 }).then(() => true, () => false)) {
      await chartButton.click()
      await expect(plots.first()).toHaveAttribute('data-plot-theme', 'dark', { timeout: 15_000 })
      charted = true
    }
  }

  await pick(page, 'Light')
  await expect(page.locator('html')).toHaveAttribute('data-theme', 'light')
  expect(await ink(page)).toBe('#e4e2dd')
  if (charted) {
    for (const plot of await plots.all()) {
      await expect(plot).toHaveAttribute('data-plot-theme', 'light')
    }
  } else {
    test.info().annotations.push({
      type: 'note',
      description: 'no interface chart on this stack, so the chart redraw was not checked',
    })
  }

  await page.reload()
  await expect(page.locator('html')).toHaveAttribute('data-theme', 'light')

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})
