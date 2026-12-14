import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 16: Devices → Discovered. In approval mode new senders wait
// in an inbox: one can be added or ignored from its row, several from
// a selection, a per-address failure is shown and leaves that sender
// waiting, and the ignored filter lists ignored senders with who
// ignored them and a way to stop. "Forget and ignore" sends the forget
// with ignore=1.
//
// The device list, the inbox, every decision and the DELETE are
// stubbed: no request from this test can change a real install.

const KEPT = '192.0.2.11'
const A = '192.0.2.20'
const B = '192.0.2.21'
const C = '192.0.2.22'
const D = '192.0.2.23'
const E = '192.0.2.30'
const SERVER_TIME = '2026-12-13T10:05:00Z'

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

type Inbox = {
  mode: 'auto' | 'approval'
  devices: string[]
  pending: string[]
  ignored: string[]
  // Addresses the next add refuses, each with this reason.
  refuseAdd: Record<string, string>
  // The next decision request fails as a whole with a 500.
  failNextPost: boolean
  posts: { action: string; exporters: string[] }[]
  deletes: string[]
}

function sender(exporter: string, state: 'pending' | 'ignored') {
  return {
    exporter,
    state,
    sources: exporter === A ? ['flows', 'counters'] : ['flows'],
    last_heard: '2026-12-13T10:04:50Z',
    flows_5m: 12,
    ...(state === 'ignored' ? { decided_by: 'alice', decided_at: '2026-12-13T09:05:00Z' } : {}),
  }
}

// stub answers the device list, the inbox and its decisions from
// `inbox`, and each device's detail. Anything else under /api/devices
// that is not a GET fails the test rather than reach the stack.
async function stub(page: Page, inbox: Inbox) {
  await page.route(
    (url) => url.pathname === '/api/config/effective',
    (route) =>
      route.fulfill({
        json: {
          display_name: 'FlowScope',
          default_theme: 'system',
          default_time_range: '5m',
          timezone: 'UTC',
          new_devices: inbox.mode,
        },
      }),
  )
  await page.route(
    (url) => url.pathname === '/api/devices',
    (route) => {
      const devices = inbox.devices.map((e) => device(e, `switch-${e}`))
      return route.fulfill({ json: { count: devices.length, devices, window: '5m0s', server_time: SERVER_TIME } })
    },
  )
  await page.route(
    (url) => url.pathname.startsWith('/api/devices/'),
    (route) => {
      const req = route.request()
      const url = new URL(req.url())
      const method = req.method()
      if (url.pathname === '/api/devices/discovered') {
        if (method !== 'GET') return route.abort()
        const state = url.searchParams.get('state') === 'ignored' ? 'ignored' : 'pending'
        const list = state === 'ignored' ? inbox.ignored : inbox.pending
        const limit = Number(url.searchParams.get('limit') ?? 100)
        const offset = Number(url.searchParams.get('offset') ?? 0)
        return route.fulfill({
          json: {
            mode: inbox.mode,
            state,
            rows: list.slice(offset, offset + limit).map((e) => sender(e, state)),
            total: list.length,
            pending_total: inbox.mode === 'approval' ? inbox.pending.length : 0,
            ignored_total: inbox.ignored.length,
            limit,
            offset,
            server_time: SERVER_TIME,
          },
        })
      }
      const decision = /^\/api\/devices\/discovered\/(add|ignore|clear)$/.exec(url.pathname)
      if (decision) {
        if (method !== 'POST') return route.abort()
        const action = decision[1]
        const exporters = (req.postDataJSON() as { exporters: string[] }).exporters
        inbox.posts.push({ action, exporters })
        if (inbox.failNextPost) {
          inbox.failNextPost = false
          return route.fulfill({ status: 500, json: { error: 'clickhouse is away' } })
        }
        const results = exporters.map((exporter) => {
          if (action === 'add' && inbox.refuseAdd[exporter]) {
            return { exporter, ok: false, error: inbox.refuseAdd[exporter] }
          }
          inbox.pending = inbox.pending.filter((e) => e !== exporter)
          inbox.ignored = inbox.ignored.filter((e) => e !== exporter)
          if (action === 'add') inbox.devices.push(exporter)
          if (action === 'ignore') inbox.ignored.push(exporter)
          if (action === 'clear') inbox.pending.push(exporter)
          return { exporter, ok: true }
        })
        const ok = results.filter((r) => r.ok).length
        return route.fulfill({
          json: { decision: action, ok, failed: results.length - ok, results },
        })
      }
      if (method === 'DELETE') {
        if (url.pathname !== `/api/devices/${KEPT}`) return route.abort()
        inbox.deletes.push(url.search)
        inbox.devices = inbox.devices.filter((e) => e !== KEPT)
        if (url.searchParams.get('ignore') === '1') inbox.ignored.push(KEPT)
        return route.fulfill({
          json: { ok: true, exporter: KEPT, forgotten_at: SERVER_TIME, ignored: url.searchParams.get('ignore') === '1' },
        })
      }
      if (method !== 'GET') return route.abort()
      const one = inbox.devices.find((e) => url.pathname === `/api/devices/${e}`)
      if (one) return route.fulfill({ json: device(one, `switch-${one}`) })
      // Inventory, resources, neighbors, BGP: nothing walked.
      return route.fulfill({ status: 404, json: { error: 'not found' } })
    },
  )
}

function newInbox(over: Partial<Inbox> = {}): Inbox {
  return {
    mode: 'approval',
    devices: [KEPT],
    pending: [A, B, C, D],
    ignored: [E],
    refuseAdd: {},
    failNextPost: false,
    posts: [],
    deletes: [],
    ...over,
  }
}

test('discovered inbox: add, ignore, bulk and the ignored filter', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const inbox = newInbox()
  await stub(page, inbox)

  await page.goto('/?tab=devices')
  await expect(page.getByTestId('device-row')).toHaveCount(1)
  // The entry carries the number of senders waiting.
  await expect(page.getByTestId('devices-discovered-count')).toHaveText('4')
  await page.getByTestId('devices-discovered-entry').click()
  await expect(page).toHaveURL(/discovered=1/)
  await expect(page.getByTestId('discovered-mode')).toHaveAttribute('data-mode', 'approval')
  const rows = page.getByTestId('discovered-row')
  await expect(rows).toHaveCount(4)
  await expect(rows.nth(0).getByTestId('discovered-address')).toHaveText(A)
  await expect(rows.nth(0).getByTestId('discovered-sources')).toHaveText('flows · counters')

  // Add one: it leaves the inbox and joins the device list.
  await rows.nth(0).getByTestId('discovered-add').click()
  await expect(rows).toHaveCount(3)
  await expect(page.getByTestId('device-row')).toHaveCount(2)
  await expect(page.getByTestId('devices-discovered-count')).toHaveText('3')
  expect(inbox.posts).toEqual([{ action: 'add', exporters: [A] }])

  // Ignore one: asks first; cancel sends nothing.
  await rows.nth(0).getByTestId('discovered-ignore').click()
  await expect(page.getByTestId('app-confirm-body')).toBeVisible()
  await page.getByTestId('app-confirm-cancel').click()
  await expect(rows).toHaveCount(3)
  expect(inbox.posts).toHaveLength(1)
  await rows.nth(0).getByTestId('discovered-ignore').click()
  await page.getByTestId('app-confirm-ok').click()
  await expect(rows).toHaveCount(2)
  await expect(page.getByTestId('discovered-total-ignored')).toHaveText('2')
  expect(inbox.posts[1]).toEqual({ action: 'ignore', exporters: [B] })

  // Bulk add of the two left: one is refused, is named with the
  // reason, and stays waiting.
  inbox.refuseAdd[D] = 'this sender is ignored; stop ignoring it first'
  await expect(page.getByTestId('discovered-bulk-add')).toBeDisabled()
  await page.getByTestId('discovered-select-all').check()
  await expect(page.getByTestId('discovered-selected-count')).toHaveText('2 selected')
  await page.getByTestId('discovered-bulk-add').click()
  await expect(rows).toHaveCount(1)
  await expect(rows.nth(0).getByTestId('discovered-address')).toHaveText(D)
  await expect(page.getByTestId('discovered-failures')).toContainText(D)
  await expect(page.getByTestId('discovered-failures')).toContainText('stop ignoring it first')
  await expect(page.getByTestId('device-row')).toHaveCount(3)
  expect(inbox.posts[2]).toEqual({ action: 'add', exporters: [C, D] })

  // Bulk ignore of what is left empties the inbox, which says why
  // nothing is listed and where the mode is set.
  await rows.nth(0).getByTestId('discovered-select').check()
  await page.getByTestId('discovered-bulk-ignore').click()
  await page.getByTestId('app-confirm-ok').click()
  await expect(rows).toHaveCount(0)
  await expect(page.getByTestId('discovered-empty')).toContainText('require approval')
  await expect(page.getByTestId('discovered-settings-link')).toHaveAttribute('href', /tab=settings&s=general/)
  await expect(page.getByTestId('devices-discovered-count')).toHaveCount(0)
  expect(inbox.posts[3]).toEqual({ action: 'ignore', exporters: [D] })

  // The ignored filter: who ignored each, and "stop ignoring".
  await page.getByTestId('discovered-filter-ignored').click()
  await expect(rows).toHaveCount(3)
  await expect(rows.nth(0).getByTestId('discovered-address')).toHaveText(E)
  await expect(rows.nth(0).getByTestId('discovered-ignored-by')).toHaveText('alice')
  await expect(page.getByTestId('discovered-bulk-add')).toHaveCount(0)
  await rows.nth(0).getByTestId('discovered-clear').click()
  await expect(rows).toHaveCount(2)
  await expect(page.getByTestId('discovered-total-pending')).toHaveText('1')
  expect(inbox.posts[4]).toEqual({ action: 'clear', exporters: [E] })

  // It is pending again.
  await page.getByTestId('discovered-filter-pending').click()
  await expect(rows).toHaveCount(1)
  await expect(rows.nth(0).getByTestId('discovered-address')).toHaveText(E)

  // Picking a device leaves the inbox.
  await page.getByTestId('device-row').first().click()
  await expect(page.getByTestId('discovered-panel')).toHaveCount(0)
  await expect(page).not.toHaveURL(/discovered=1/)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('discovered inbox: hidden in auto mode with nothing ignored, and "forget and ignore" fills it', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const inbox = newInbox({ mode: 'auto', pending: [], ignored: [] })
  await stub(page, inbox)

  await page.goto(`/?tab=devices&device=${KEPT}`)
  await expect(page.getByTestId('device-row')).toHaveCount(1)
  await expect(page.getByTestId('forget-device-button')).toBeVisible()
  await expect(page.getByTestId('devices-discovered-entry')).toHaveCount(0)

  // The forget dialog offers the second choice, which sends ignore=1.
  await page.getByTestId('forget-device-button').click()
  await expect(page.getByTestId('app-confirm-body')).toContainText('Forget and ignore')
  await page.getByTestId('app-confirm-alt').click()
  await expect(page.getByTestId('device-row')).toHaveCount(0)
  expect(inbox.deletes).toEqual(['?ignore=1'])

  // An ignored sender is reason enough to show the entry, in auto
  // mode too; nothing is pending, so it has no count.
  await expect(page.getByTestId('devices-discovered-entry')).toBeVisible()
  await expect(page.getByTestId('devices-discovered-count')).toHaveCount(0)
  await page.getByTestId('devices-discovered-entry').click()
  await expect(page.getByTestId('discovered-mode')).toHaveAttribute('data-mode', 'auto')
  await expect(page.getByTestId('discovered-empty')).toContainText('added automatically')
  await page.getByTestId('discovered-filter-ignored').click()
  await expect(page.getByTestId('discovered-row')).toHaveCount(1)
  await expect(page.getByTestId('discovered-row').nth(0).getByTestId('discovered-address')).toHaveText(KEPT)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('discovered inbox: a failed request keeps the selection, an emptied later page steps back, and the folded rail and the forget dialog know about approval', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  // 101 senders waiting: a full first page and one sender on the second.
  const waiting = Array.from({ length: 101 }, (_, i) => `198.51.100.${i + 1}`)
  const inbox = newInbox({ pending: [...waiting], ignored: [] })
  await stub(page, inbox)

  await page.goto(`/?tab=devices&device=${KEPT}`)
  await expect(page.getByTestId('device-row')).toHaveCount(1)

  // In approval mode the forget dialog says a returning device waits
  // under Discovered, not that it comes back by itself.
  await page.getByTestId('forget-device-button').click()
  await expect(page.getByTestId('app-confirm-body')).toContainText('Discovered until you add it')
  await expect(page.getByTestId('app-confirm-body')).not.toContainText('comes back by itself')
  await page.getByTestId('app-confirm-cancel').click()
  expect(inbox.deletes).toEqual([])

  // Folded, the rail still shows that senders are waiting.
  await expect(page.getByTestId('devices-rail-pending-dot')).toHaveCount(0)
  await page.getByTestId('devices-rail-collapse').click()
  await expect(page.getByTestId('devices-rail-pending-dot')).toHaveCount(1)
  await page.getByTestId('devices-rail-expand').click()

  await page.getByTestId('devices-discovered-entry').click()
  const rows = page.getByTestId('discovered-row')
  await expect(rows).toHaveCount(100)

  // A request that fails as a whole puts the rows back still selected.
  await rows.nth(0).getByTestId('discovered-select').check()
  await rows.nth(1).getByTestId('discovered-select').check()
  inbox.failNextPost = true
  await page.getByTestId('discovered-bulk-add').click()
  await expect(page.getByTestId('discovered-error')).toContainText('clickhouse is away')
  await expect(rows).toHaveCount(100)
  await expect(page.getByTestId('discovered-selected-count')).toHaveText('2 selected')
  await expect(page.getByTestId('device-row')).toHaveCount(1)

  // The second page holds one sender. Adding it empties that page: the
  // panel goes back to the first, which is still full, and does not
  // say that nothing is waiting.
  await page.getByTestId('discovered-next').click()
  await expect(rows).toHaveCount(1)
  await expect(rows.nth(0).getByTestId('discovered-address')).toHaveText(waiting[100])
  await rows.nth(0).getByTestId('discovered-add').click()
  await expect(rows).toHaveCount(100)
  await expect(rows.nth(0).getByTestId('discovered-address')).toHaveText(waiting[0])
  await expect(page.getByTestId('discovered-empty')).toHaveCount(0)
  await expect(page.getByTestId('discovered-total-pending')).toHaveText('100')
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})
