import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 21: column resizing and the pinned row action, on Flows →
// Investigate at 1280x800.
//
// A dragged column changes by exactly as far as the pointer moved and
// nothing to its left moves; the table grows instead and scrolls
// sideways. The drag is not a click on the sort button, the width
// survives a reload, a double-click fits the column to its content and
// Alt + double-click puts every column back. The "inspect →" button is
// pinned to the right edge, so it is in view however far the table is
// scrolled, and a click on a row outside its filter values opens the
// same drawer; a double-click there leaves it open. The handle beside
// the pinned column works across its whole width, a column narrowed
// with the table scrolled fully right still follows the pointer, and
// fitting a column there leaves the table scrolled. A header cell too
// narrow for its two sort buttons cuts them off instead of drawing
// them over the next header.
//
// /api/flows/list is stubbed, so the rows are the same on any stack.

test.use({ viewport: { width: 1280, height: 800 } })

const VIEW_WIDTH = 1280
// Eight columns: the key DataTable saves the Investigate widths under.
const WIDTHS_KEY = 'flowscope.table.flows-investigate.8'
// Wider than the page by a long way (2192px), so the table scrolls.
const WIDE = { w: [300, 400, 600, 200, 200, 200, 200, 92], f: 7 }
// The default widths with src → dst, the third column, at the 56px a
// drag stops at: too narrow for "src ↕ → dst ↕".
const NARROW_SRC = { w: [110, 240, 56, 70, 90, 90, 100, 92], f: 7 }

// clearTables empties the saved table widths once per test, then saves
// preset if given: the tests reload to prove a width persists, and the
// reload must not clear it again.
async function clearTables(page: Page, preset: string | null) {
  await page.addInitScript(
    ([key, value]) => {
      if (sessionStorage.getItem('e2e.21.cleared')) return
      sessionStorage.setItem('e2e.21.cleared', '1')
      for (const k of Object.keys(localStorage)) {
        if (k.startsWith('flowscope.table.')) localStorage.removeItem(k)
      }
      if (key && value) localStorage.setItem(key, value)
    },
    [WIDTHS_KEY, preset] as const,
  )
}

function flow(n: number) {
  return {
    observed: `2026-12-11T17:59:5${n}.000Z`,
    exporter: '192.0.2.10',
    exporter_name: 'edge-01',
    src_addr: `198.51.100.${n + 1}`,
    dst_addr: '203.0.113.9',
    src_port: 51515 + n,
    dst_port: 443,
    proto: 6,
    bytes: 1500 * (n + 1),
    packets: 3 * (n + 1),
    input_ifindex: 7,
    output_ifindex: 2,
    src_as: 0,
    dst_as: 0,
    tcp_flags: 24,
    sampling_rate: 0,
    source: 'sflow.v5',
  }
}

const FLOWS = [flow(0), flow(1), flow(2)]

// stubList answers every /api/flows/list with FLOWS and returns the
// "sort dir" of each request, in order.
async function stubList(page: Page): Promise<string[]> {
  const seen: string[] = []
  await page.route(
    (url) => url.pathname === '/api/flows/list',
    (route) => {
      const sp = new URL(route.request().url()).searchParams
      seen.push(`${sp.get('sort')} ${sp.get('dir')}`)
      return route.fulfill({
        json: {
          count: FLOWS.length,
          flows: FLOWS,
          limit: Number(sp.get('limit') ?? 50),
          offset: Number(sp.get('offset') ?? 0),
          sort: sp.get('sort') ?? 'observed',
          dir: sp.get('dir') ?? 'desc',
          window: '5m0s',
        },
      })
    },
  )
  return seen
}

async function openInvestigate(page: Page) {
  // A proto chip: Investigate needs at least one filter before it shows
  // the table.
  await page.goto('/?tab=flows&fs=investigate&proto=6')
  const table = page.getByTestId('table-flows-investigate')
  await expect(table).toBeVisible({ timeout: 10_000 })
  // The web fonts change the columns' natural widths when they swap in.
  await page.evaluate(async () => {
    await document.fonts.ready
  })
  return table
}

// A sort button fills its header cell, so its box tracks the column's
// left edge and width.
async function headerBox(page: Page, key: string) {
  const box = await page.getByTestId(`investigate-sort-${key}`).boundingBox()
  if (!box) throw new Error(`investigate-sort-${key} has no box`)
  return box
}

async function headerWidth(page: Page, key: string): Promise<number> {
  return (await headerBox(page, key)).width
}

// How far the first row's inspect button reaches outside the page's
// width: 0 when all of it is in view.
async function inspectOutside(page: Page): Promise<number> {
  const box = await page.getByTestId('investigate-inspect').first().boundingBox()
  if (!box) throw new Error('investigate-inspect has no box')
  return Math.max(0, -box.x) + Math.max(0, box.x + box.width - VIEW_WIDTH)
}

function saved(page: Page) {
  return page.evaluate((k) => localStorage.getItem(k), WIDTHS_KEY)
}

test('the inspect button stays in view however far the table is scrolled', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await clearTables(page, JSON.stringify(WIDE))
  await stubList(page)
  await openInvestigate(page)

  const scroll = page.getByTestId('table-flows-investigate-scroll')
  const inspect = page.getByTestId('investigate-inspect').first()
  // The saved widths make the table far wider than its wrapper.
  await expect
    .poll(() => scroll.evaluate((el) => el.scrollWidth - el.clientWidth))
    .toBeGreaterThan(200)

  // Without scrolling: the button is on screen, not past the right edge.
  await expect(inspect).toBeVisible()
  expect(await inspectOutside(page)).toBe(0)

  // Scrolled fully right, the first column has left the page and the
  // button has not moved off it.
  await scroll.evaluate((el) => {
    el.scrollLeft = el.scrollWidth
  })
  await expect.poll(async () => (await headerBox(page, 'observed')).x).toBeLessThan(0)
  expect(await inspectOutside(page)).toBe(0)

  // And back.
  await scroll.evaluate((el) => {
    el.scrollLeft = 0
  })
  await expect.poll(async () => (await headerBox(page, 'observed')).x).toBeGreaterThanOrEqual(0)
  expect(await inspectOutside(page)).toBe(0)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])

  // The button opens the flow's drawer.
  await inspect.click()
  const drawer = page.getByTestId('flow-drawer')
  await expect(drawer).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(drawer).toBeHidden()

  // So does a click on the row away from its filter values: here the
  // time cell, which is plain text.
  await page.getByTestId('investigate-row').first().click({ position: { x: 20, y: 8 } })
  await expect(drawer).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(drawer).toBeHidden()

  // A double-click there opens it and leaves it open: the second click
  // lands on the drawer's backdrop, which does not take it for a close.
  await page.getByTestId('investigate-row').first().dblclick({ position: { x: 20, y: 8 } })
  await expect(drawer).toBeVisible()
})

test('the handle beside the pinned column follows the pointer with the table scrolled right', async ({
  page,
}) => {
  const errors = recordConsoleErrors(page)
  await clearTables(page, JSON.stringify(WIDE))
  await stubList(page)
  const table = await openInvestigate(page)

  const scroll = page.getByTestId('table-flows-investigate-scroll')
  await expect
    .poll(() => scroll.evaluate((el) => el.scrollWidth - el.clientWidth))
    .toBeGreaterThan(200)
  await scroll.evaluate((el) => {
    el.scrollLeft = el.scrollWidth
  })
  await expect.poll(async () => (await headerBox(page, 'observed')).x).toBeLessThan(0)

  const handle = table.getByTestId('col-resize-bytes')
  const before = await handle.boundingBox()
  if (!before) throw new Error('col-resize-bytes has no box')
  const bytesBefore = await headerWidth(page, 'bytes')

  // Pressed two pixels inside the strip's right end: the pinned header
  // cell starts at this column's edge and must not lie over the strip.
  const x = before.x + before.width - 2
  const y = before.y + before.height / 2
  await page.mouse.move(x, y)
  await page.mouse.down()
  await page.mouse.move(x - 30, y, { steps: 5 })
  await page.mouse.move(x - 60, y, { steps: 5 })

  // Mid-drag the column is 60px narrower and its handle has moved 60px
  // left with the pointer: the wrapper has not scrolled back under it.
  await expect
    .poll(async () => Math.abs((await headerWidth(page, 'bytes')) - (bytesBefore - 60)))
    .toBeLessThanOrEqual(2)
  const during = await handle.boundingBox()
  if (!during) throw new Error('col-resize-bytes has no box mid-drag')
  // Within 4px: on the test box the handle sits 3px from the pointer on
  // some runs (cause not found; sub-pixel widths in a wrapper scrolled
  // to its end are the suspect). A wrapper that scrolled back would be
  // 60px out.
  expect(Math.abs(during.x - (before.x - 60))).toBeLessThanOrEqual(4)
  await page.mouse.up()

  await expect
    .poll(async () => Math.abs((await headerWidth(page, 'bytes')) - (bytesBefore - 60)))
    .toBeLessThanOrEqual(2)
  expect(await inspectOutside(page)).toBe(0)

  // Fitting the column from here leaves the table scrolled to its
  // right end, not thrown back toward the start.
  await handle.dblclick()
  await expect.poll(() => headerWidth(page, 'bytes')).toBeLessThan(bytesBefore - 62)
  await expect
    .poll(() => scroll.evaluate((el) => el.scrollWidth - el.clientWidth - el.scrollLeft))
    .toBeLessThanOrEqual(1)
  expect(await scroll.evaluate((el) => el.scrollLeft)).toBeGreaterThan(200)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('a header too narrow for its two sort buttons does not run into the next', async ({
  page,
}) => {
  const errors = recordConsoleErrors(page)
  await clearTables(page, JSON.stringify(NARROW_SRC))
  await stubList(page)
  await openInvestigate(page)

  // Fixed at the saved widths: the first button of each of the two
  // cells starts one 56px column apart (224px before any are fixed).
  await expect
    .poll(async () => (await headerBox(page, 'proto')).x - (await headerBox(page, 'src')).x)
    .toBeLessThanOrEqual(58)
  const dst = await headerBox(page, 'dst')
  const proto = await headerBox(page, 'proto')
  expect(dst.x + dst.width).toBeLessThanOrEqual(proto.x + 1)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('a dragged column follows the pointer, keeps the sort, and survives a reload', async ({
  page,
}) => {
  const errors = recordConsoleErrors(page)
  await clearTables(page, null)
  const seen = await stubList(page)
  const table = await openInvestigate(page)

  const exporterBefore = await headerWidth(page, 'exporter')
  const timeBefore = await headerBox(page, 'observed')
  const requests = seen.length

  const handle = table.getByTestId('col-resize-exporter')
  const box = await handle.boundingBox()
  if (!box) throw new Error('col-resize-exporter has no box')
  const x = box.x + box.width / 2
  const y = box.y + box.height / 2
  await page.mouse.move(x, y)
  await page.mouse.down()
  await page.mouse.move(x + 45, y, { steps: 5 })
  await page.mouse.move(x + 90, y, { steps: 5 })
  await page.mouse.up()

  // The column is 90px wider, to the pixel or two layout rounds by.
  await expect
    .poll(async () => Math.abs((await headerWidth(page, 'exporter')) - (exporterBefore + 90)))
    .toBeLessThanOrEqual(2)
  // The column before it has not moved or changed.
  const timeAfter = await headerBox(page, 'observed')
  expect(Math.abs(timeAfter.width - timeBefore.width)).toBeLessThanOrEqual(1)
  expect(Math.abs(timeAfter.x - timeBefore.x)).toBeLessThanOrEqual(1)
  // The table grew instead, and the pinned button is still in view.
  expect(await inspectOutside(page)).toBe(0)

  // A drag on the handle is not a click on the sort button beside it:
  // no new list request, and every one so far asked for the default
  // order.
  expect(seen.length).toBe(requests)
  expect(seen.every((s) => s === 'observed desc')).toBe(true)
  await expect(page.getByTestId('flow-drawer')).toHaveCount(0)

  // Saved when the drag ends, and taken up again after a reload.
  await expect.poll(() => saved(page)).not.toBeNull()
  await page.reload()
  await expect(table).toBeVisible({ timeout: 10_000 })
  await expect
    .poll(async () => Math.abs((await headerWidth(page, 'exporter')) - (exporterBefore + 90)))
    .toBeLessThanOrEqual(2)

  // Double-click fits the column to its content: "edge-01" over its
  // address needs far less than the 240px the column opened with.
  await table.getByTestId('col-resize-exporter').dblclick()
  await expect.poll(() => headerWidth(page, 'exporter')).toBeLessThan(exporterBefore - 20)
  await expect.poll(() => saved(page)).not.toBeNull()

  // Alt + double-click puts every column back and forgets the widths.
  await table.getByTestId('col-resize-exporter').dblclick({ modifiers: ['Alt'] })
  await expect
    .poll(async () => Math.abs((await headerWidth(page, 'exporter')) - exporterBefore))
    .toBeLessThanOrEqual(2)
  await expect.poll(() => saved(page)).toBeNull()
  expect(seen.every((s) => s === 'observed desc')).toBe(true)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})
