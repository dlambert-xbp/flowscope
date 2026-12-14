import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 20: Flows → Live tail follows the page's filter chips. The
// chips go to /api/flows/recent as query parameters, the tail says
// whether it is filtered, a click on a row value narrows the tail in
// place, and a filtered tail with no rows says nothing matched rather
// than "no flows yet".
//
// /api/flows/recent is stubbed and its request URLs recorded: the rows
// are known on any stack, and the spec reads what the page asked for.

const EXPORTER = '192.0.2.10'
const SRC = '198.51.100.1'

// The tail sorts newest first, so each stub row carries its own age: the
// row order must not depend on two clock reads landing in one millisecond.
const NOW = Date.now()

function flow(src: string, srcPort: number, dstPort: number, proto: number, ageMs: number) {
  return {
    observed: new Date(NOW - ageMs).toISOString(),
    exporter: EXPORTER,
    exporter_name: 'edge-01',
    src_addr: src,
    dst_addr: '198.51.100.200',
    src_port: srcPort,
    dst_port: dstPort,
    proto,
    bytes: 1500,
    packets: 3,
    input_ifindex: 1,
    output_ifindex: 2,
    src_as: 0,
    dst_as: 0,
    tcp_flags: 0,
    source: 'sflow.v5',
    sampling_rate: 0,
  }
}

// SRC is the newest row, so it is the first one rendered.
const FLOWS = [flow(SRC, 50001, 443, 6, 0), flow('198.51.100.2', 50002, 53, 17, 1000)]

// stubRecent answers every /api/flows/recent with flows and returns
// the query parameters of each request, in order.
async function stubRecent(page: Page, flows: unknown[]): Promise<URLSearchParams[]> {
  const seen: URLSearchParams[] = []
  await page.route(
    (url) => url.pathname === '/api/flows/recent',
    (route) => {
      seen.push(new URL(route.request().url()).searchParams)
      return route.fulfill({ json: { count: flows.length, flows, window_seconds: 600 } })
    },
  )
  return seen
}

test('live tail sends the filter chips and says it is filtered', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const seen = await stubRecent(page, FLOWS)
  await page.goto(`/?tab=flows&fs=live&exporter=${EXPORTER}`)

  await expect(page.getByTestId('table-flows-live-tail')).toBeVisible({ timeout: 10_000 })
  await expect(page.getByTestId('live-tail-scope')).toHaveText('filtered · 1 chip', {
    ignoreCase: true,
  })
  await expect.poll(() => seen.some((sp) => sp.get('exporter') === EXPORTER)).toBe(true)
  // Never a request without the chip: the unfiltered rows must not be
  // fetched first and shown as if they matched.
  expect(seen.every((sp) => sp.get('exporter') === EXPORTER)).toBe(true)
  // The tail takes the chips, not the page time range.
  expect(seen.some((sp) => sp.has('window') || sp.has('from') || sp.has('to'))).toBe(false)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('live tail without chips shows all exporters', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const seen = await stubRecent(page, FLOWS)
  await page.goto('/?tab=flows&fs=live')

  await expect(page.getByTestId('table-flows-live-tail')).toBeVisible({ timeout: 10_000 })
  await expect(page.getByTestId('live-tail-scope')).toHaveText('all exporters', {
    ignoreCase: true,
  })
  await expect.poll(() => seen.length).toBeGreaterThan(0)
  expect(seen.some((sp) => sp.has('exporter') || sp.has('src_addr'))).toBe(false)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('clicking a value in a live tail row narrows the tail in place', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const seen = await stubRecent(page, FLOWS)
  await page.goto(`/?tab=flows&fs=live&exporter=${EXPORTER}`)

  await expect(page.getByTestId('live-tail-scope')).toHaveText('filtered · 1 chip', {
    ignoreCase: true,
  })
  await expect(page.getByTestId('table-flows-live-tail')).toBeVisible({ timeout: 10_000 })
  // Pause first, as an operator would to click a moving row: adding a
  // chip resumes the tail, or the new filter would never load.
  await page.getByTestId('live-tail-pause').click()
  await expect(page.getByTestId('live-tail-pause')).toHaveAttribute('aria-pressed', 'true')
  await page.getByTestId('live-tail-src').first().click()

  // Still on Live tail (not sent to Investigate), now with two chips.
  await expect(page.getByTestId('live-tail-scope')).toHaveText('filtered · 2 chips', {
    ignoreCase: true,
  })
  await expect(page).toHaveURL(/fs=live/)
  await expect(page).toHaveURL(new RegExp(`src_addr=${SRC.replace(/\./g, '\\.')}`))
  await expect(page.getByTestId('live-tail-pause')).toHaveAttribute('aria-pressed', 'false')
  await expect
    .poll(() =>
      seen.some((sp) => sp.get('exporter') === EXPORTER && sp.get('src_addr') === SRC),
    )
    .toBe(true)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('a filtered live tail with no rows says nothing matched', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubRecent(page, [])
  await page.goto(`/?tab=flows&fs=live&exporter=${EXPORTER}&proto=6`)

  await expect(page.getByTestId('live-tail-empty')).toHaveText(
    'no flows matched these filters in the last 10 minutes',
  )
  await expect(page.getByTestId('live-tail-scope')).toHaveText('filtered · 2 chips', {
    ignoreCase: true,
  })
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})
