import { expect, test, type Page, type Request, type Route } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 11: sortable, resizable tables; the Devices rail fold; the
// Investigate interface in/out toggle.
//
// Every test stubs the API responses it depends on, so it holds the
// same against CI's freshly seeded stack and a box full of real data.
// Each test starts from a fresh browser context, so localStorage is
// already empty; the init script below clears the keys these tests
// touch anyway, so a change to context reuse can't leak saved widths
// or a folded rail into the next test. It clears only once per test:
// the resize and rail tests reload to prove their state persists.

const TOUCHED_KEYS = [
  'flowscope.devices.railCollapsed',
  'flowscope.devices.railWidth',
  'flowscope.investigate.collapsed',
]

test.beforeEach(async ({ page }) => {
  await page.addInitScript((keys: string[]) => {
    if (sessionStorage.getItem('e2e.11.cleared')) return
    sessionStorage.setItem('e2e.11.cleared', '1')
    for (const k of Object.keys(localStorage)) {
      if (k.startsWith('flowscope.table.')) localStorage.removeItem(k)
    }
    for (const k of keys) localStorage.removeItem(k)
  }, TOUCHED_KEYS)
})

// off is how far a measured width is from the one expected: layout can
// land a fraction of a pixel either side.
function off(width: number, expected: number): number {
  return Math.abs(width - expected)
}

function expectNoErrors(errors: string[]) {
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
}

/* ------------------------------ Investigate ------------------------------ */

const FLOWS_LIST = '**/api/flows/list**'

function listParams(req: Request): URLSearchParams | null {
  const url = new URL(req.url())
  return url.pathname.endsWith('/api/flows/list') ? url.searchParams : null
}

// One flow, echoing the order the page asked for, so the Investigate
// table and its sort headers render whatever the stack holds.
function fulfilOneFlow(route: Route) {
  const sp = new URL(route.request().url()).searchParams
  return route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      count: 1,
      flows: [
        {
          observed: '2026-12-11T17:59:58.000Z',
          exporter: '192.0.2.10',
          exporter_name: 'edge-01',
          src_addr: '198.51.100.7',
          dst_addr: '203.0.113.9',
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
        },
      ],
      limit: Number(sp.get('limit') ?? 50),
      offset: Number(sp.get('offset') ?? 0),
      sort: sp.get('sort') ?? 'observed',
      dir: sp.get('dir') ?? 'desc',
      window: '5m0s',
    }),
  })
}

test('investigate in/out toggle moves the interface chip between directions', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await page.route(FLOWS_LIST, fulfilOneFlow)
  // Not walked yet: the picker's name lookup resolves to nothing, which
  // the chip doesn't need — it carries its own label in the URL.
  await page.route('**/api/devices/192.0.2.10/inventory', (route) =>
    route.fulfill({ status: 404, contentType: 'text/plain', body: 'not found' }),
  )

  const firstList = page.waitForRequest((r) => {
    const sp = listParams(r)
    return !!sp && sp.get('exporter') === '192.0.2.10' && sp.get('output_ifindex') === '7'
  })
  await page.goto(
    '/?tab=flows&fs=investigate&exporter=192.0.2.10&_l_exporter=edge-01' +
      '&output_ifindex=7&_l_output_ifindex=Ethernet7',
  )
  await firstList
  const dirIn = page.getByTestId('filter-iface-dir-in')
  const dirOut = page.getByTestId('filter-iface-dir-out')
  await expect(dirOut).toHaveAttribute('aria-pressed', 'true')
  await expect(dirIn).toBeEnabled()

  // Same interface, now matched as ingress: the chip moves keys and
  // keeps its label, and the table re-queries with the new key only.
  const inList = page.waitForRequest((r) => {
    const sp = listParams(r)
    return !!sp && sp.get('input_ifindex') === '7' && !sp.has('output_ifindex')
  })
  await dirIn.click()
  await inList
  await expect(dirIn).toHaveAttribute('aria-pressed', 'true')
  await expect(page).toHaveURL((url) => {
    const sp = url.searchParams
    return (
      sp.get('input_ifindex') === '7' &&
      sp.get('_l_input_ifindex') === 'Ethernet7' &&
      !sp.has('output_ifindex') &&
      !sp.has('_l_output_ifindex') &&
      sp.get('exporter') === '192.0.2.10'
    )
  })

  // Back to egress. The page already fetched these exact filters, so
  // the query may come from cache without a request: the URL and the
  // pressed state are the proof.
  await dirOut.click()
  await expect(dirOut).toHaveAttribute('aria-pressed', 'true')
  await expect(page).toHaveURL((url) => {
    const sp = url.searchParams
    return (
      sp.get('output_ifindex') === '7' &&
      sp.get('_l_output_ifindex') === 'Ethernet7' &&
      !sp.has('input_ifindex') &&
      !sp.has('_l_input_ifindex')
    )
  })
  expectNoErrors(errors)
})

// clickSort clicks an Investigate sort button and waits for the list
// request carrying that order: the order is the server's to apply, so
// the request is what proves the click took.
async function clickSort(page: Page, key: string, dir: 'asc' | 'desc') {
  const sent = page.waitForRequest((r) => {
    const sp = listParams(r)
    return !!sp && sp.get('sort') === key && sp.get('dir') === dir && sp.get('offset') === '0'
  })
  await page.getByTestId(`investigate-sort-${key}`).click()
  await sent
  // The table remounts once the new page lands; wait for it before
  // the next click.
  await expect(page.getByTestId(`investigate-sort-${key}`)).toBeVisible()
}

test('investigate sorts on the server: a first click picks the order, a second flips it', async ({
  page,
}) => {
  const errors = recordConsoleErrors(page)
  await page.route(FLOWS_LIST, fulfilOneFlow)

  const initial = page.waitForRequest((r) => {
    const sp = listParams(r)
    return !!sp && sp.get('sort') === 'observed' && sp.get('dir') === 'desc'
  })
  // A proto chip: Investigate needs at least one filter before it
  // shows the table.
  await page.goto('/?tab=flows&fs=investigate&proto=6')
  await initial
  await expect(page.getByTestId('table-flows-investigate')).toBeVisible({ timeout: 10_000 })

  // Text-like columns start A→Z. No (sort, dir) pair repeats, so every
  // click must reach the server rather than TanStack Query's cache.
  for (const key of ['proto', 'exporter', 'src', 'dst']) {
    await clickSort(page, key, 'asc')
    await clickSort(page, key, 'desc')
  }
  expectNoErrors(errors)
})

/* ------------------------- Client-sorted table ------------------------- */

// The allowlist in API order (by exporter, as the server sends it in
// byte order, so .100 before .3). Labels are unique words so the
// table's text shows the row order. The rows carry no data-testid, so
// order is read from the table's text rather than per-row locators.
const ALLOWLIST = [
  { exporter: '192.0.2.20', label: 'edge-bravo', enabled: true, notes: '' },
  { exporter: '192.0.2.100', label: 'edge-charlie', enabled: false, notes: 'maint' },
  { exporter: '192.0.2.3', label: 'edge-alpha', enabled: true, notes: '' },
]

const API_ORDER = /edge-bravo[\s\S]*edge-charlie[\s\S]*edge-alpha/
const ASC = /edge-alpha[\s\S]*edge-bravo[\s\S]*edge-charlie/
const DESC = /edge-charlie[\s\S]*edge-bravo[\s\S]*edge-alpha/

async function openAllowlist(page: Page) {
  await page.route('**/api/settings/exporters/allowlist', (route) => {
    if (route.request().method() !== 'GET') return route.fallback()
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ count: ALLOWLIST.length, rows: ALLOWLIST }),
    })
  })
  await page.goto('/?tab=settings&s=exporters')
  const table = page.getByTestId('table-settings-exporters')
  await expect(table).toBeVisible({ timeout: 10_000 })
  return table
}

test('settings exporters sorts client-side, keeping the API order until asked', async ({
  page,
}) => {
  const errors = recordConsoleErrors(page)
  const table = await openAllowlist(page)
  await expect(table).toHaveText(API_ORDER)

  // Natural order: 192.0.2.3 before .20 before .100.
  const byExporter = table.getByTestId('sort-exporter')
  await byExporter.click()
  await expect(table).toHaveText(ASC)
  await byExporter.click()
  await expect(table).toHaveText(DESC)
  expectNoErrors(errors)
})

/* --------------------- First allowlist row confirms --------------------- */

// The first row turns the allowlist on (deny-by-default), so saving it
// asks first: cancelling sends nothing; confirming sends the PUT. The
// list is stubbed empty and the PUT is answered here, so the stack's
// real allowlist is never touched.
test('the first allowlist row asks before switching ingest to deny-by-default', async ({
  page,
}) => {
  const errors = recordConsoleErrors(page)
  const puts: string[] = []
  await page.route('**/api/settings/exporters/allowlist', (route) =>
    route.request().method() === 'GET'
      ? route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({ count: 0, rows: [] }),
        })
      : route.fallback(),
  )
  await page.route('**/api/settings/exporters/allowlist/**', (route) => {
    if (route.request().method() !== 'PUT') return route.fallback()
    puts.push(route.request().url())
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: route.request().postData() ?? '{}',
    })
  })
  await page.goto('/?tab=settings&s=exporters')
  await page.getByTestId('allowlist-add').click()
  await page.getByTestId('allowlist-exporter').fill('192.0.2.50')

  // A muted first row is the dangerous one: the strong warning.
  await page.getByTestId('allowlist-state').selectOption('off')
  await page.getByTestId('allowlist-save').click()
  const body = page.getByTestId('app-confirm-body')
  await expect(body).toContainText('drops flows from every exporter')
  await page.getByTestId('app-confirm-cancel').click()
  await expect(body).toBeHidden()
  expect(puts).toEqual([])

  await page.getByTestId('allowlist-state').selectOption('on')
  await page.getByTestId('allowlist-save').click()
  await expect(body).toContainText('accepts flows only from 192.0.2.50')
  await page.getByTestId('app-confirm-ok').click()
  await expect.poll(() => puts.length).toBe(1)
  expect(puts[0]).toContain('/api/settings/exporters/allowlist/192.0.2.50')
  expectNoErrors(errors)
})

/* ---------------------------- Column resizing ---------------------------- */

// Six columns: the key DataTable saves widths under.
const EXPORTERS_WIDTHS = 'flowscope.table.settings-exporters.6'

// The sort button fills its header cell (.th-sort is width:100%), so
// its width tracks the column's.
async function exporterColWidth(page: Page): Promise<number> {
  const box = await page
    .getByTestId('table-settings-exporters')
    .getByTestId('sort-exporter')
    .boundingBox()
  if (!box) throw new Error('sort-exporter has no box')
  return box.width
}

function savedWidths(page: Page) {
  return page.evaluate((k) => localStorage.getItem(k), EXPORTERS_WIDTHS)
}

test('a dragged column keeps its width across a reload; Alt + double-click restores it', async ({
  page,
}) => {
  const errors = recordConsoleErrors(page)
  const table = await openAllowlist(page)
  await expect(table).toHaveText(API_ORDER)
  // The web fonts swap in after first paint and change the columns'
  // natural widths, so measure only once they have loaded: a width
  // taken in the fallback font is not the one a reset returns to.
  await page.evaluate(async () => {
    await document.fonts.ready
  })
  const before = await exporterColWidth(page)

  const handle = table.getByTestId('col-resize-exporter')
  const box = await handle.boundingBox()
  if (!box) throw new Error('col-resize-exporter has no box')
  const x = box.x + box.width / 2
  const y = box.y + box.height / 2
  await page.mouse.move(x, y)
  await page.mouse.down()
  await page.mouse.move(x + 40, y, { steps: 4 })
  await page.mouse.move(x + 80, y, { steps: 4 })
  await page.mouse.up()

  await expect.poll(() => exporterColWidth(page)).toBeGreaterThan(before + 60)
  const widened = await exporterColWidth(page)
  // A drag on the handle is not a click on the sort button beside it.
  await expect(table).toHaveText(API_ORDER)
  // Saved on the frame after the drag ends.
  await expect.poll(() => savedWidths(page)).not.toBeNull()

  await page.reload()
  await expect(table).toBeVisible({ timeout: 10_000 })
  await expect.poll(async () => off(await exporterColWidth(page), widened)).toBeLessThanOrEqual(2)

  // A plain double-click fits the column to its content (spec 21);
  // with Alt it puts every column back to the automatic layout.
  await table.getByTestId('col-resize-exporter').dblclick({ modifiers: ['Alt'] })
  await expect.poll(async () => off(await exporterColWidth(page), before)).toBeLessThanOrEqual(2)
  await expect.poll(() => savedWidths(page)).toBeNull()
  expectNoErrors(errors)
})

/* ------------------------------ Devices rail ------------------------------ */

async function railWidth(page: Page): Promise<number> {
  const box = await page.getByTestId('devices-rail').boundingBox()
  if (!box) throw new Error('devices-rail has no box')
  return box.width
}

test('devices rail folds to a strip, stays folded across a reload, and unfolds', async ({
  page,
}) => {
  const errors = recordConsoleErrors(page)
  // The fold never reads device data; an empty list keeps the rail's
  // contents the same on every stack.
  await page.route(
    (url) => url.pathname === '/api/devices',
    (route) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ count: 0, devices: [], window: '1h0m0s' }),
      }),
  )
  await page.goto('/?tab=devices')
  const rail = page.getByTestId('devices-rail')
  await expect(rail).toHaveAttribute('data-collapsed', 'false', { timeout: 10_000 })
  const open = await railWidth(page)
  expect(open).toBeGreaterThanOrEqual(220)

  await page.getByTestId('devices-rail-collapse').click()
  await expect(rail).toHaveAttribute('data-collapsed', 'true')
  await expect.poll(() => railWidth(page)).toBeLessThan(60)
  await expect(page.getByTestId('devices-rail-collapse')).toHaveCount(0)

  await page.reload()
  await expect(rail).toHaveAttribute('data-collapsed', 'true', { timeout: 10_000 })
  await expect.poll(() => railWidth(page)).toBeLessThan(60)

  // Unfolding brings back the width it had, not a default.
  await page.getByTestId('devices-rail-expand').click()
  await expect(rail).toHaveAttribute('data-collapsed', 'false')
  await expect.poll(async () => off(await railWidth(page), open)).toBeLessThanOrEqual(2)
  await expect(page.getByTestId('devices-rail-collapse')).toBeVisible()
  expectNoErrors(errors)
})
