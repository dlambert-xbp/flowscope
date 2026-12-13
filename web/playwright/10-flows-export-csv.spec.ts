import { readFile } from 'node:fs/promises'
import { expect, test, type Page, type Route } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 10: Flows → Investigate → export CSV.
//
// The export downloads every row matching the page's filter chips as a
// CSV file named after the window it covers, and the note beside the
// button says how many rows it wrote. CI seeds flows with cmd/synth
// before the suite runs; the first test holds with or without matches.
// The other two stub the export (and, for the third, the table) to pin
// down the truncation warning, which a real export only shows past
// 100,000 rows.

const HEADER =
  'observed,exporter,exporter_name,src_addr,src_port,dst_addr,dst_port,proto,' +
  'bytes,packets,input_ifindex,output_ifindex,src_as,dst_as,tcp_flags,source,sampling_rate'

const EXPORT = '**/api/flows/export.csv**'

// A proto chip: Investigate needs at least one filter before it shows
// the table.
const VIEW = '/?tab=flows&fs=investigate&proto=6'

// parseCSVLine splits one CSV record, honouring quoted fields (a
// device's name may contain a comma).
function parseCSVLine(line: string): string[] {
  const out: string[] = []
  let field = ''
  let quoted = false
  for (let i = 0; i < line.length; i++) {
    const c = line[i]
    if (quoted) {
      if (c === '"' && line[i + 1] === '"') {
        field += '"'
        i++
      } else if (c === '"') {
        quoted = false
      } else {
        field += c
      }
    } else if (c === '"') {
      quoted = true
    } else if (c === ',') {
      out.push(field)
      field = ''
    } else {
      field += c
    }
  }
  out.push(field)
  return out
}

async function openInvestigate(page: Page) {
  await page.goto(VIEW)
  const button = page.getByTestId('flows-export-csv')
  await expect(button).toBeVisible({ timeout: 10_000 })
  return button
}

test('investigate exports the filtered flows as CSV', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const button = await openInvestigate(page)

  const [download, response] = await Promise.all([
    page.waitForEvent('download'),
    page.waitForResponse((r) => r.url().includes('/api/flows/export.csv')),
    button.click(),
  ])
  expect(response.status()).toBe(200)
  // Past the export limit the file holds only the first rows, and its
  // name says so.
  const truncated = response.headers()['x-flowscope-truncated'] === 'true'
  expect(download.suggestedFilename()).toMatch(
    truncated
      ? /^flowscope-flows-\d{8}T\d{6}Z-\d{8}T\d{6}Z-first-\d+-rows\.csv$/
      : /^flowscope-flows-\d{8}T\d{6}Z-\d{8}T\d{6}Z\.csv$/,
  )

  const text = await readFile(await download.path(), 'utf8')
  const lines = text.trimEnd().split('\n')
  expect(lines[0]).toBe(HEADER)
  const rows = lines.slice(1).map(parseCSVLine)
  expect(String(rows.length)).toBe(response.headers()['x-flowscope-rows'])
  // Every row is complete, and the proto chip narrows the export as it
  // narrows the table.
  const bad = rows.flatMap((r, i) =>
    r.length === 17 && r[7] === '6' ? [] : [`row ${i + 1}: ${JSON.stringify(r)}`],
  )
  expect(bad.slice(0, 5), `${bad.length} of ${rows.length} rows are not 17-field TCP rows`).toEqual(
    [],
  )

  const count = new Intl.NumberFormat('en-US').format(rows.length)
  await expect(page.getByTestId('flows-export-status')).toHaveText(
    truncated
      ? new RegExp(`^exported the first ${count} rows, the export limit`)
      : new RegExp(`^exported ${count} ${rows.length === 1 ? 'row' : 'rows'}$`),
  )
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

// A two-row file the server says was cut short at its limit.
const TRUNCATED_NAME = 'flowscope-flows-20261211T170000Z-20261211T180000Z-first-2-rows.csv'

function fulfilTruncated(route: Route) {
  return route.fulfill({
    status: 200,
    headers: {
      'Content-Type': 'text/csv; charset=utf-8',
      'Content-Disposition': `attachment; filename="${TRUNCATED_NAME}"`,
      'X-Flowscope-Rows': '2',
      'X-Flowscope-Limit': '2',
      'X-Flowscope-Truncated': 'true',
    },
    body:
      `${HEADER}\n` +
      '2026-12-11T17:59:58.000Z,192.0.2.10,edge-01,198.51.100.7,51515,203.0.113.9,443,6,1536000,1024,1,2,0,0,24,sflow.v5,1024\n' +
      '2026-12-11T17:59:59.000Z,192.0.2.10,edge-01,198.51.100.8,51516,203.0.113.9,443,6,921600,1024,1,2,0,0,24,sflow.v5,1024\n',
  })
}

test('a truncated export warns beside the button', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await page.route(EXPORT, fulfilTruncated)
  const button = await openInvestigate(page)

  const [download] = await Promise.all([page.waitForEvent('download'), button.click()])
  expect(download.suggestedFilename()).toBe(TRUNCATED_NAME)
  await expect(page.getByTestId('flows-export-status')).toHaveText(
    /^exported the first 2 rows, the export limit · narrow the filters or window for the rest$/,
  )
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('an export that lands after the view changed still warns, for the previous view', async ({
  page,
}) => {
  const errors = recordConsoleErrors(page)
  // One flow, so the table and its sort headers render whatever the
  // stack holds.
  await page.route('**/api/flows/list**', (route) =>
    route.fulfill({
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
            input_ifindex: 1,
            output_ifindex: 2,
            src_as: 0,
            dst_as: 0,
            tcp_flags: 24,
            source: 'sflow.v5',
          },
        ],
        limit: 50,
        offset: 0,
        sort: 'observed',
        dir: 'desc',
        window: '5m0s',
      }),
    }),
  )
  // The export answers only when the test says so.
  let release!: () => void
  const released = new Promise<void>((resolve) => {
    release = () => resolve()
  })
  await page.route(EXPORT, async (route) => {
    await released
    await fulfilTruncated(route)
  })
  const button = await openInvestigate(page)
  const sortByBytes = page.getByTestId('investigate-sort-bytes')
  await expect(sortByBytes).toBeVisible()

  await button.click()
  await expect(button).toBeDisabled()
  // Re-sorting while it runs changes the rows the view shows.
  await sortByBytes.click()
  const downloading = page.waitForEvent('download')
  release()
  const download = await downloading
  expect(download.suggestedFilename()).toBe(TRUNCATED_NAME)
  const status = page.getByTestId('flows-export-status')
  await expect(status).toHaveText(/^previous view · exported the first 2 rows, the export limit/)

  // The note describes that file only until the view changes again.
  await sortByBytes.click()
  await expect(status).toHaveCount(0)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})
