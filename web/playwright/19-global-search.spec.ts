import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 19: the header search box. Devices and interfaces come from
// /api/search; flow searches (an address, a port, an AS number) are
// read from the typed text in the browser. Ctrl+K and "/" focus the
// box, the arrow keys and Enter (or a click) open a row, Escape leaves
// it. A device opens on the Devices tab, an interface on that device's
// Interfaces sub-tab, a flow search on Flows → Investigate.
//
// /api/search, the device list, the device's detail and its interfaces
// are stubbed, so the rows are known on any stack and nothing here
// reaches a real device.

const CORE = '192.0.2.1'
const EPOCH = '1970-01-01T00:00:00Z'

const coreDevice = {
  exporter: CORE,
  sys_name: 'core-01',
  sys_location: '',
  flows: 0,
  bytes: 0,
  packets: 0,
  first_seen: EPOCH,
  last_seen: EPOCH,
  iface_count: 1,
  last_walked: '2026-12-13T15:55:00Z',
  last_heard: '2026-12-13T15:59:55Z',
}

const coreIface = {
  exporter: CORE,
  sys_name: 'core-01',
  ifindex: 7,
  if_descr: 'Ethernet7',
  if_alias: 'uplink to edge-02',
}

type Stubs = {
  // Every q /api/search was asked for, in order.
  asked: string[]
  // The answer for "core-02" waits until this is called.
  release: () => void
}

// stub answers /api/search by its text: "core…" finds core-01 and its
// Ethernet7, "fail…" is a 500, "many…" is cut short, anything else
// finds nothing. The answer for "core-02" is held back until
// release().
async function stub(page: Page): Promise<Stubs> {
  let release = () => {}
  const held = new Promise<void>((resolve) => {
    release = resolve
  })
  const s: Stubs = { asked: [], release }
  await page.route(
    (url) => url.pathname === '/api/search',
    async (route) => {
      const q = new URL(route.request().url()).searchParams.get('q') ?? ''
      s.asked.push(q)
      if (q === 'core-02') await held
      if (q.startsWith('fail')) return route.fulfill({ status: 500, json: { error: 'clickhouse is away' } })
      const hit = q.toLowerCase().startsWith('co') || q.startsWith('many')
      return route.fulfill({
        json: {
          query: q,
          limit: 8,
          devices: hit ? [{ exporter: CORE, sys_name: 'core-01', last_heard: coreDevice.last_heard }] : [],
          interfaces: hit ? [coreIface] : [],
          truncated: { devices: q.startsWith('many'), interfaces: false },
        },
      })
    },
  )
  await page.route(
    (url) => url.pathname === '/api/devices',
    (route) =>
      route.fulfill({
        json: { count: 1, devices: [coreDevice], window: '5m0s', server_time: '2026-12-13T16:00:00Z' },
      }),
  )
  await page.route(
    (url) => url.pathname.startsWith('/api/devices/'),
    (route) => {
      const path = new URL(route.request().url()).pathname
      if (route.request().method() !== 'GET') return route.abort()
      if (path === `/api/devices/${CORE}`) return route.fulfill({ json: coreDevice })
      // The Discovered inbox, inventory, resources, neighbors, BGP:
      // nothing there.
      return route.fulfill({ status: 404, json: { error: 'not found' } })
    },
  )
  // core-01's interface list and Ethernet7's chart; the top strip's
  // fleet-wide interface count goes to the stack.
  await page.route(
    (url) => url.pathname === '/api/interfaces',
    (route) => {
      if (new URL(route.request().url()).searchParams.get('exporter') !== CORE) return route.fallback()
      return route.fulfill({
        json: {
          count: 1,
          total: 1,
          interfaces: [
            {
              ...coreIface,
              last_seen: '2026-12-13T15:59:58Z',
              in_bps_latest: 1000,
              out_bps_latest: 2000,
              in_bps_peak: 3000,
              out_bps_peak: 4000,
              source: 'counters',
            },
          ],
          source: 'counters',
          window: '5m0s',
        },
      })
    },
  )
  await page.route(
    (url) => url.pathname === `/api/interfaces/${CORE}/7/timeseries`,
    (route) =>
      route.fulfill({
        json: { ...coreIface, window_seconds: 300, source: 'counters', points: [] },
      }),
  )
  return s
}

function expectNoErrors(errors: string[]) {
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
}

test('header search finds a device and an interface and opens them from the keyboard and the mouse', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const s = await stub(page)
  await page.goto('/')
  await expect(page.getByTestId('brand-name')).toBeVisible()

  const box = page.getByTestId('global-search')
  const list = page.getByTestId('global-search-results')
  const items = page.getByTestId('global-search-item')
  await expect(box).toBeEnabled()
  await expect(box).toHaveAttribute('placeholder', 'search devices, interfaces, IPs')
  await expect(box).toHaveAttribute('role', 'combobox')
  await expect(box).toHaveAttribute('aria-expanded', 'false')
  await expect(list).toHaveCount(0)

  // Ctrl+K focuses the box from anywhere.
  await expect(box).not.toBeFocused()
  await page.keyboard.press('Control+k')
  await expect(box).toBeFocused()

  // One character is not searched for.
  await page.keyboard.type('c')
  await expect(list).toBeVisible()
  await expect(page.getByTestId('global-search-status')).toContainText('type at least 2 characters')
  await expect(items).toHaveCount(0)

  await page.keyboard.type('ore')
  await expect(items).toHaveCount(2)
  await expect(box).toHaveAttribute('aria-expanded', 'true')
  await expect(items.nth(0)).toHaveAttribute('data-kind', 'device')
  await expect(items.nth(0)).toContainText('core-01')
  await expect(items.nth(0)).toContainText(CORE)
  await expect(items.nth(1)).toHaveAttribute('data-kind', 'interface')
  await expect(items.nth(1)).toContainText('Ethernet7')
  await expect(items.nth(1)).toContainText('uplink to edge-02')
  await expect(items.nth(1)).toContainText('core-01')
  // The text went to the server, and never as a single character.
  await expect.poll(() => s.asked[s.asked.length - 1]).toBe('core')
  expect(s.asked.every((q) => q.length >= 2)).toBe(true)

  // The arrow keys move the active row, wrapping at the ends; the box
  // names it for a screen reader.
  await expect(items.nth(0)).toHaveAttribute('aria-selected', 'true')
  await page.keyboard.press('ArrowDown')
  await expect(items.nth(1)).toHaveAttribute('aria-selected', 'true')
  await expect(items.nth(0)).toHaveAttribute('aria-selected', 'false')
  await expect(box).toHaveAttribute('aria-activedescendant', (await items.nth(1).getAttribute('id')) ?? 'missing')
  await page.keyboard.press('ArrowDown')
  await expect(items.nth(0)).toHaveAttribute('aria-selected', 'true')
  await page.keyboard.press('ArrowUp')
  await expect(items.nth(1)).toHaveAttribute('aria-selected', 'true')
  await page.keyboard.press('ArrowUp')
  await expect(items.nth(0)).toHaveAttribute('aria-selected', 'true')

  // Enter opens the device on the Devices tab; the box clears and the
  // list closes.
  await page.keyboard.press('Enter')
  await expect(page).toHaveURL(/tab=devices/)
  await expect(page).toHaveURL(/device=192\.0\.2\.1/)
  await expect(page).not.toHaveURL(/[?&]iface=/)
  await expect(page.getByTestId('tab-panel-devices')).toBeVisible()
  await expect(page.getByTestId('walk-now-button')).toBeVisible()
  await expect(page.getByTestId('fleet-table')).toHaveCount(0)
  await expect(box).toHaveValue('')
  await expect(box).not.toBeFocused()
  await expect(list).toHaveCount(0)

  // "/" focuses the box when the focus is not in a field. A click on
  // the interface opens its device on the Interfaces sub-tab with that
  // interface marked, while the Devices tab is already showing.
  await page.keyboard.press('/')
  await expect(box).toBeFocused()
  await expect(box).toHaveValue('')
  await page.keyboard.type('core')
  await expect(items).toHaveCount(2)
  await items.nth(1).click()
  await expect(page).toHaveURL(/device=192\.0\.2\.1/)
  await expect(page).toHaveURL(/iface=7/)
  const row = page.getByTestId('device-iface-row')
  await expect(row).toHaveCount(1)
  await expect(row).toHaveAttribute('data-focused', 'true')
  await expect(row).toContainText('Ethernet7')
  await expect(page.getByTestId('device-iface-focus-missing')).toHaveCount(0)
  await expect(box).toHaveValue('')
  await expect(list).toHaveCount(0)

  // Leaving the Interfaces sub-tab drops the interface from the URL.
  await page.getByTestId('devices-subtab-summary').click()
  await expect(page).not.toHaveURL(/[?&]iface=/)
  await expect(page).toHaveURL(/device=192\.0\.2\.1/)

  // In a field "/" is a character. Escape closes the list, leaves the
  // box and keeps the text; coming back shows the list again.
  await page.keyboard.press('Control+k')
  await page.keyboard.type('co/')
  await expect(box).toHaveValue('co/')
  await expect(list).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(list).toHaveCount(0)
  await expect(box).not.toBeFocused()
  await expect(box).toHaveValue('co/')
  await page.keyboard.press('Control+k')
  await expect(list).toBeVisible()

  // A click outside closes it too.
  await page.getByTestId('brand-name').click()
  await expect(list).toHaveCount(0)
  expectNoErrors(errors)
})

test('header search turns an address, a port or an AS number into flow searches', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stub(page)
  await page.goto('/')
  const box = page.getByTestId('global-search')
  const items = page.getByTestId('global-search-item')
  await expect(box).toBeEnabled()

  // An address: flows from it and flows to it, before the server has
  // answered, and nothing else once it has (no device matches).
  await box.fill('192.0.2.7')
  await expect(items).toHaveCount(2)
  await expect(items.nth(0)).toHaveAttribute('data-kind', 'flow')
  await expect(items.nth(0)).toContainText('flows from 192.0.2.7')
  await expect(items.nth(1)).toHaveAttribute('data-kind', 'flow')
  await expect(items.nth(1)).toContainText('flows to 192.0.2.7')
  await expect(page.getByTestId('global-search-status')).toContainText('no matching devices or interfaces')
  await expect(items).toHaveCount(2)

  // Not an address: no flow rows.
  await box.fill('192.0.2')
  await expect(page.getByTestId('global-search-status')).toContainText('no matches')
  await expect(items).toHaveCount(0)
  await box.fill('192.0.2.700')
  await expect(page.getByTestId('global-search-status')).toContainText('no matches')
  await expect(items).toHaveCount(0)

  // A port, an AS number, an IPv6 address.
  await box.fill('443')
  await expect(items).toHaveCount(1)
  await expect(items.nth(0)).toContainText('flows to port 443')
  await box.fill('65536')
  await expect(page.getByTestId('global-search-status')).toContainText('no matches')
  await expect(items).toHaveCount(0)
  await box.fill('as 64500')
  await expect(items).toHaveCount(2)
  await expect(items.nth(0)).toContainText('flows from AS64500')
  await expect(items.nth(1)).toContainText('flows to AS64500')
  await box.fill('2001:DB8::7')
  await expect(items).toHaveCount(2)
  await expect(items.nth(0)).toContainText('flows from 2001:db8::7')

  // Text that is none of those lists only what the server finds.
  await box.fill('co')
  await expect(items).toHaveCount(2)
  await expect(items.nth(0)).toHaveAttribute('data-kind', 'device')

  // Picking "flows from" opens Flows → Investigate with the address as
  // the source filter.
  await box.fill('192.0.2.7')
  await expect(items).toHaveCount(2)
  await expect(items.nth(0)).toContainText('flows from 192.0.2.7')
  await expect(items.nth(0)).toHaveAttribute('aria-selected', 'true')
  await box.press('Enter')
  await expect(page).toHaveURL(/tab=flows/)
  await expect(page).toHaveURL(/src_addr=192\.0\.2\.7/)
  await expect(page).toHaveURL(/fs=investigate/)
  await expect(page).not.toHaveURL(/dst_addr=/)
  await expect(page.getByTestId('tab-panel-flows')).toBeVisible()
  await expect(box).toHaveValue('')
  await expect(page.getByTestId('global-search-results')).toHaveCount(0)

  // Again while Flows is already showing: the filter is replaced.
  await box.fill('192.0.2.7')
  await expect(items).toHaveCount(2)
  await items.nth(1).click()
  await expect(page).toHaveURL(/dst_addr=192\.0\.2\.7/)
  await expect(page).not.toHaveURL(/src_addr=/)
  await expect(page).toHaveURL(/tab=flows/)
  expectNoErrors(errors)
})

test('header search says when it failed, found nothing, or found more than it lists', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stub(page)
  await page.goto('/')
  const box = page.getByTestId('global-search')
  const items = page.getByTestId('global-search-item')
  await expect(box).toBeEnabled()

  // A failed search is an error row, never "no matches".
  await box.fill('fail-01')
  await expect(page.getByTestId('global-search-error')).toContainText('search failed')
  await expect(page.getByTestId('global-search-error')).toContainText('500')
  await expect(page.getByTestId('global-search-status')).toHaveCount(0)
  await expect(items).toHaveCount(0)

  await box.fill('nothing-here')
  await expect(page.getByTestId('global-search-status')).toHaveText('no matches')
  await expect(page.getByTestId('global-search-error')).toHaveCount(0)

  await box.fill('many')
  await expect(items).toHaveCount(2)
  await expect(page.getByTestId('global-search-status')).toContainText('more matches')
  expectNoErrors(errors)
})

test('header search lists no row the typed text rules out while its answer is on the way', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const s = await stub(page)
  await page.goto('/')
  const box = page.getByTestId('global-search')
  const items = page.getByTestId('global-search-item')
  await expect(box).toBeEnabled()

  await box.fill('core')
  await expect(items).toHaveCount(2)
  // core-01 and Ethernet7 answered "core"; neither is "core-02", and
  // its own answer is held back. Enter opens nothing.
  await box.fill('core-02')
  await expect(items).toHaveCount(0)
  await expect(page.getByTestId('global-search-status')).toContainText('searching')
  await box.press('Enter')
  await expect.poll(() => s.asked.includes('core-02')).toBe(true)
  await expect(items).toHaveCount(0)
  await expect(box).toHaveValue('core-02')
  await expect(page).not.toHaveURL(/tab=devices/)

  // The answer for the text in the box is listed as the server gave it.
  s.release()
  await expect(items).toHaveCount(2)
  expectNoErrors(errors)
})

test('header search keeps its keys to itself: Enter does not open a flow, a drawer keeps the focus', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stub(page)
  // One flow whatever the filter, so Investigate always has a row for
  // its own Enter to open.
  await page.route(
    (url) => url.pathname === '/api/flows/list',
    (route) => {
      const sp = new URL(route.request().url()).searchParams
      return route.fulfill({
        json: {
          count: 1,
          flows: [
            {
              observed: '2026-12-13T15:59:58.000Z',
              exporter: CORE,
              exporter_name: 'core-01',
              src_addr: '198.51.100.7',
              dst_addr: '198.51.100.9',
              src_port: 51515,
              dst_port: 443,
              proto: 6,
              bytes: 1500,
              packets: 3,
              input_ifindex: 7,
              output_ifindex: 2,
              src_as: 0,
              dst_as: 0,
              tcp_flags: 24,
              source: 'sflow.v5',
              sampling_rate: 0,
            },
          ],
          limit: Number(sp.get('limit') ?? 50),
          offset: Number(sp.get('offset') ?? 0),
          sort: sp.get('sort') ?? 'observed',
          dir: sp.get('dir') ?? 'desc',
          window: '5m0s',
        },
      })
    },
  )
  // A proto chip: Investigate needs a filter before it shows the table.
  await page.goto('/?tab=flows&fs=investigate&proto=6')
  const table = page.getByTestId('table-flows-investigate')
  const drawer = page.getByTestId('flow-drawer')
  const box = page.getByTestId('global-search')
  const items = page.getByTestId('global-search-item')
  await expect(table).toBeVisible({ timeout: 10_000 })

  // Enter on a search row is the search's alone: the filter changes
  // and the highlighted flow's drawer stays shut.
  await page.keyboard.press('Control+k')
  await expect(box).toBeFocused()
  await page.keyboard.type('192.0.2.7')
  await expect(items.nth(0)).toContainText('flows from 192.0.2.7')
  await page.keyboard.press('Enter')
  await expect(page).toHaveURL(/src_addr=192\.0\.2\.7/)
  await expect(box).not.toBeFocused()
  await expect(table).toBeVisible()
  await expect(drawer).toHaveCount(0)

  // With the box left, Enter is Investigate's again and opens the
  // drawer. Under it the search shortcuts leave the focus alone, and
  // Escape closes the drawer.
  await page.keyboard.press('Enter')
  await expect(drawer).toBeVisible()
  await page.keyboard.press('/')
  await expect(box).not.toBeFocused()
  await page.keyboard.press('Control+k')
  await expect(box).not.toBeFocused()
  await page.keyboard.press('Escape')
  await expect(drawer).toHaveCount(0)
  expectNoErrors(errors)
})
