import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 14: Devices → "forget device". The button asks first, shows
// the server's refusal when the device is still reporting, and on
// success drops the device from the rail and goes back to the fleet
// table, which no longer lists it.
//
// The device list, the device detail and the DELETE are all stubbed:
// no request from this test can forget a real device.

const GONE = '192.0.2.10'
const KEPT = '192.0.2.11'

function device(exporter: string, sysName: string) {
  return {
    exporter,
    sys_name: sysName,
    sys_location: '',
    flows: 0,
    bytes: 0,
    packets: 0,
    first_seen: '1970-01-01T00:00:00Z',
    last_seen: '1970-01-01T00:00:00Z',
    iface_count: 0,
    last_walked: '2026-12-13T10:00:00Z',
  }
}

// stub answers the list and both devices' detail, and handles DELETE
// for the device being forgotten with `onDelete`. Any other DELETE
// under /api/devices fails the test rather than reach the stack.
async function stub(page: Page, state: { forgotten: boolean }, onDelete: () => { status: number; json: unknown }) {
  await page.route(
    (url) => url.pathname === '/api/devices',
    (route) => {
      const devices = state.forgotten ? [device(KEPT, 'kept-switch')] : [device(GONE, 'gone-switch'), device(KEPT, 'kept-switch')]
      return route.fulfill({ json: { count: devices.length, devices, window: '5m0s' } })
    },
  )
  await page.route(
    (url) => url.pathname.startsWith('/api/devices/'),
    (route) => {
      const path = new URL(route.request().url()).pathname
      const method = route.request().method()
      if (method === 'DELETE') {
        if (path !== `/api/devices/${GONE}`) return route.abort()
        const r = onDelete()
        return route.fulfill({ status: r.status, json: r.json })
      }
      if (method !== 'GET') return route.abort()
      if (path === `/api/devices/${GONE}`) return route.fulfill({ json: device(GONE, 'gone-switch') })
      if (path === `/api/devices/${KEPT}`) return route.fulfill({ json: device(KEPT, 'kept-switch') })
      // Inventory, resources, neighbors, BGP: nothing walked.
      return route.fulfill({ status: 404, json: { error: 'not found' } })
    },
  )
}

test('forget device asks first, shows a refusal, then drops the device from the rail', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const state = { forgotten: false }
  const deletes: number[] = []
  await stub(page, state, () => {
    deletes.push(Date.now())
    // The first attempt is refused: the device is still reporting.
    if (deletes.length === 1) {
      return { status: 409, json: { error: `${GONE} is still reporting (last heard from 10s ago), so it would come straight back.` } }
    }
    state.forgotten = true
    return { status: 200, json: { ok: true, exporter: GONE, forgotten_at: '2026-12-13T10:05:00Z' } }
  })

  await page.goto(`/?tab=devices&device=${GONE}`)
  await expect(page.getByTestId('device-row')).toHaveCount(2)
  const button = page.getByTestId('forget-device-button')

  // Cancel sends nothing.
  await button.click()
  await expect(page.getByTestId('app-confirm-body')).toContainText('SNMP credential')
  await page.getByTestId('app-confirm-cancel').click()
  await expect(page.getByTestId('app-confirm-body')).toBeHidden()
  expect(deletes).toHaveLength(0)

  // Refused: the reason is shown and the device stays.
  await button.click()
  await page.getByTestId('app-confirm-ok').click()
  await expect(page.getByTestId('forget-device-error')).toContainText('still reporting')
  await expect(page.getByTestId('device-row')).toHaveCount(2)
  await expect(page).toHaveURL(new RegExp(`device=${GONE.replaceAll('.', '\\.')}`))

  // Forgotten: gone from the rail; no device is selected, so the fleet
  // table shows, without it.
  await button.click()
  await page.getByTestId('app-confirm-ok').click()
  await expect(page.getByTestId('device-row')).toHaveCount(1)
  await expect(page).not.toHaveURL(/[?&]device=/)
  await expect(page.getByTestId('fleet-row')).toHaveCount(1)
  await expect(page.getByTestId('fleet-row').getByTestId('fleet-address')).toHaveText(KEPT)
  await expect(page.getByTestId('forget-device-error')).toHaveCount(0)
  expect(deletes).toHaveLength(2)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})
