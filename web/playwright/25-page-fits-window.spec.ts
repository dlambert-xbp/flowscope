import { expect, test } from '@playwright/test'

// The page is exactly as wide as the window. The header's tab list
// once pushed every row past the right edge by the width of its
// counts (10px at 1280 on a busy stack): the account group was cut
// off, and the tab panel changed width as the counts loaded.

for (const width of [1280, 1100]) {
  test(`at ${width}px the page is as wide as the window and the header is all in it`, async ({ page }) => {
    await page.setViewportSize({ width, height: 800 })
    for (const tab of ['overview', 'flows', 'devices', 'alerts']) {
      await page.goto(`/?tab=${tab}`)
      const panel = page.getByTestId(`tab-panel-${tab}`)
      await expect(panel).toBeVisible()
      // The counts in the tabs arrive after the first paint and widen
      // them: the last tab is the one that would be pushed.
      await expect(page.getByTestId('tab-settings')).toBeVisible()
      await expect
        .poll(async () => {
          const p = await panel.boundingBox()
          const a = await page.getByTestId('bar-account').boundingBox()
          if (!p || !a) return 'no box'
          if (Math.abs(p.width - width) > 0.5) return `panel ${p.width}`
          if (a.x + a.width > width + 0.5) return `account ends at ${a.x + a.width}`
          return 'fits'
        })
        .toBe('fits')
    }
    // And it still fits once the counts have had time to load.
    await page.waitForTimeout(3000)
    const panel = await page.getByTestId('tab-panel-alerts').boundingBox()
    const account = await page.getByTestId('bar-account').boundingBox()
    expect(panel?.width).toBeCloseTo(width, 0)
    expect((account?.x ?? 0) + (account?.width ?? 0)).toBeLessThanOrEqual(width + 0.5)
  })
}
