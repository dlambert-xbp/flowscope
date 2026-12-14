import { expect, test } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 5: Devices → Neighbors loads.
//
// Sanity-check the per-device LLDP/CDP neighbors table (PR #48
// surface). It renders the table when SNMP has walked neighbors for
// the selected device and an empty-state panel when it hasn't. We
// just want to confirm the sub-tab mounts, the neighbors request
// succeeds, and no JS errors fire.
//
// Skips on an empty Devices directory (no selected exporter → no
// Neighbors sub-tab to navigate to). Same caveat as scenario 4.

test('devices → neighbors sub-tab mounts', async ({ page }) => {
  const errors = recordConsoleErrors(page)

  await page.goto('/')
  await page.getByTestId('tab-devices').click()
  await expect(page.getByTestId('tab-panel-devices')).toBeVisible()

  const firstRow = page.getByTestId('device-row').first()
  const empty = page.getByTestId('devices-empty')
  await expect(firstRow.or(empty)).toBeVisible({ timeout: 10_000 })

  if (await empty.isVisible().catch(() => false)) {
    test.skip(true, 'empty stack: no devices → no Neighbors sub-tab')
  }

  // The Neighbors sub-tab only renders once an exporter is selected:
  // the tab opens on the fleet table, so open the first device in
  // the rail.
  await firstRow.click()
  await page.getByTestId('devices-subtab-neighbors').click()

  // NeighborsTable settles on the table (neighbors walked) or its
  // empty state (none yet), so this test is stable regardless of how
  // much data SNMP has walked. The loading and error branches carry
  // neither testid: a failed neighbors request fails the test.
  const neighborsTable = page.getByTestId('neighbors-table')
  const neighborsEmpty = page.getByTestId('neighbors-empty')
  await expect(neighborsTable.or(neighborsEmpty)).toBeVisible({
    timeout: 10_000,
  })

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})
