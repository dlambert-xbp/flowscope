import { readFile } from 'node:fs/promises'
import { expect, test, type Page, type Route } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 10: Flows → Investigate → export CSV.
//
// The export has no row limit. The button first asks the api how many
// rows match and shows that and an approximate size; above a million
// rows it asks before going on. The file is then a download of the
// browser's own (a form posted into a hidden frame), named after the
// window it covers, and the note says it was started. An export that
// the api has not answered yet survives leaving the view and a second
// export. When the api turns the download down, its reason shows beside
// the button and the app stays where it is.
//
// CI seeds flows with cmd/synth before the suite runs; the first test
// holds with or without matches. The others stub the count and the
// export to pin down the paths a small stack never takes.

const HEADER =
  'observed,exporter,exporter_name,src_addr,src_port,dst_addr,dst_port,proto,' +
  'bytes,packets,input_ifindex,output_ifindex,src_as,dst_as,tcp_flags,source,sampling_rate'

const EXPORT = '**/api/flows/export.csv**'
const COUNT = '**/api/flows/export/count**'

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

const HANDED =
  'export started · the browser lists the download, and its progress, once the server answers'

test('investigate exports the filtered flows as CSV', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const button = await openInvestigate(page)

  const [download, counted, request] = await Promise.all([
    page.waitForEvent('download'),
    page.waitForResponse((r) => r.url().includes('/api/flows/export/count')),
    page.waitForRequest((r) => r.url().includes('/api/flows/export.csv')),
    button.click(),
  ])
  expect(counted.status()).toBe(200)
  const { rows: countedRows } = (await counted.json()) as { rows: number }
  // The browser fetches the file itself: a form post, with no token in
  // the URL whichever way the stack authenticates.
  expect(request.method()).toBe('POST')
  expect(request.url()).not.toContain('auth_token')
  // The name is the window asked for, with no row count.
  expect(download.suggestedFilename()).toMatch(/^flowscope-flows-\d{8}T\d{6}Z-\d{8}T\d{6}Z\.csv$/)

  const text = await readFile(await download.path(), 'utf8')
  const lines = text.trimEnd().split('\n')
  expect(lines[0]).toBe(HEADER)
  const rows = lines.slice(1).map(parseCSVLine)
  // Every row is complete, and the proto chip narrows the export as it
  // narrows the table.
  const bad = rows.flatMap((r, i) =>
    r.length === 17 && r[7] === '6' ? [] : [`row ${i + 1}: ${JSON.stringify(r)}`],
  )
  expect(bad.slice(0, 5), `${bad.length} of ${rows.length} rows are not 17-field TCP rows`).toEqual(
    [],
  )

  // The note is the count that was shown and where the download went.
  // (The count came a moment before the export, over a window that
  // keeps moving, so it is not compared with the file's rows.)
  const count = new Intl.NumberFormat('en-US').format(countedRows)
  await expect(page.getByTestId('flows-export-status')).toHaveText(
    countedRows === 0
      ? `no matching rows · the file holds the header only · ${HANDED}`
      : new RegExp(
          `^${count} ${countedRows === 1 ? 'row' : 'rows'} · about [\\d.]+ (KB|MB|GB) · ${HANDED}$`,
        ),
  )
  // The app is still there: the answer went to a frame, not the page.
  await expect(button).toBeEnabled()
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

const FILE_NAME = 'flowscope-flows-20261211T170000Z-20261211T180000Z.csv'

// A two-row file, answered the way the api answers.
function fulfilFile(route: Route) {
  return route.fulfill({
    status: 200,
    headers: {
      'Content-Type': 'text/csv; charset=utf-8',
      'Content-Disposition': `attachment; filename="${FILE_NAME}"`,
    },
    body:
      `${HEADER}\n` +
      '2026-12-11T17:59:58.000Z,192.0.2.10,edge-01,198.51.100.7,51515,203.0.113.9,443,6,1536000,1024,1,2,0,0,24,sflow.v5,1024\n' +
      '2026-12-11T17:59:59.000Z,192.0.2.10,edge-01,198.51.100.8,51516,203.0.113.9,443,6,921600,1024,1,2,0,0,24,sflow.v5,1024\n',
  })
}

function fulfilCount(rows: number) {
  return (route: Route) =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ rows }) })
}

test('an export of more than a million rows asks first, stating the size', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await page.route(COUNT, fulfilCount(2_500_000))
  let exports = 0
  await page.route(EXPORT, (route) => {
    exports++
    return fulfilFile(route)
  })
  const button = await openInvestigate(page)

  // Cancel: nothing is downloaded and the note goes.
  await button.click()
  const body = page.getByTestId('app-confirm-body')
  await expect(body).toContainText('2,500,000 rows')
  await expect(body).toContainText('about 375 MB')
  await expect(page.getByTestId('flows-export-status')).toHaveText('2,500,000 rows · about 375 MB')
  await page.getByTestId('app-confirm-cancel').click()
  await expect(page.getByTestId('flows-export-status')).toHaveCount(0)
  await expect(button).toBeEnabled()
  expect(exports).toBe(0)

  // Confirm: the download starts.
  await button.click()
  const [download] = await Promise.all([
    page.waitForEvent('download'),
    page.getByTestId('app-confirm-ok').click(),
  ])
  expect(download.suggestedFilename()).toBe(FILE_NAME)
  expect(exports).toBe(1)
  await expect(page.getByTestId('flows-export-status')).toHaveText(
    `2,500,000 rows · about 375 MB · ${HANDED}`,
  )
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('a million rows or fewer start at once', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await page.route(COUNT, fulfilCount(1_000_000))
  await page.route(EXPORT, fulfilFile)
  const button = await openInvestigate(page)

  const [download] = await Promise.all([page.waitForEvent('download'), button.click()])
  expect(download.suggestedFilename()).toBe(FILE_NAME)
  await expect(page.getByTestId('app-confirm-ok')).toHaveCount(0)
  await expect(page.getByTestId('flows-export-status')).toHaveText(
    `1,000,000 rows · about 150 MB · ${HANDED}`,
  )
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('a count that fails says why and still offers the download', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await page.route(COUNT, (route) =>
    route.fulfill({
      status: 400,
      contentType: 'application/json',
      body: JSON.stringify({ error: 'filter src_addr: not an address' }),
    }),
  )
  let exports = 0
  await page.route(EXPORT, (route) => {
    exports++
    return fulfilFile(route)
  })
  const button = await openInvestigate(page)

  await button.click()
  await expect(page.getByTestId('flows-export-status')).toHaveText(
    'could not count the rows · filter src_addr: not an address',
  )
  expect(exports).toBe(0)

  const [download] = await Promise.all([
    page.waitForEvent('download'),
    page.getByTestId('flows-export-anyway').click(),
  ])
  expect(download.suggestedFilename()).toBe(FILE_NAME)
  await expect(page.getByTestId('flows-export-status')).toHaveText(HANDED)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('a download the api refuses shows its reason and leaves the app in place', async ({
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
  await page.route(COUNT, fulfilCount(12))
  // The api answers a form post in plain text.
  await page.route(EXPORT, (route) =>
    route.fulfill({
      status: 429,
      contentType: 'text/plain; charset=utf-8',
      body: 'another flow export is running; try again when it finishes\n',
    }),
  )
  const button = await openInvestigate(page)

  await button.click()
  await expect(page.getByTestId('flows-export-status')).toHaveText(
    'export refused · another flow export is running; try again when it finishes',
  )
  // Still on Investigate, and the button works again.
  expect(page.url()).toContain('fs=investigate')
  await expect(button).toBeEnabled()

  // The note describes that attempt only until the view changes.
  await page.getByTestId('investigate-sort-bytes').click()
  await expect(page.getByTestId('flows-export-status')).toHaveCount(0)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('an export the api has not answered yet survives another export and leaving the view', async ({
  page,
}) => {
  const errors = recordConsoleErrors(page)
  await page.route(COUNT, fulfilCount(12))
  // The api answers an export only when ClickHouse has rows for it:
  // both are held until the test lets them go.
  let release: () => void = () => {}
  const held = new Promise<void>((resolve) => {
    release = resolve
  })
  let exports = 0
  await page.route(EXPORT, async (route) => {
    exports++
    await held
    await fulfilFile(route)
  })
  const button = await openInvestigate(page)

  // Two exports of the same view, the first still unanswered when the
  // second starts, then away from Flows altogether.
  await button.click()
  await expect(page.getByTestId('flows-export-status')).toContainText(HANDED)
  await expect.poll(() => exports).toBe(1)
  await button.click()
  await expect.poll(() => exports).toBe(2)
  await page.getByTestId('tab-devices').click()
  await expect(page.getByTestId('tab-panel-devices')).toBeVisible()
  await expect(button).toHaveCount(0)

  const downloads: string[] = []
  page.on('download', (d) => downloads.push(d.suggestedFilename()))
  release()
  await expect.poll(() => downloads, { timeout: 10_000 }).toEqual([FILE_NAME, FILE_NAME])
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})
