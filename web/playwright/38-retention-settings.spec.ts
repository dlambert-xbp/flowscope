import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 38: retention in Settings → General.
//
// Saving a retention setting sets its tables' TTL in the same request
// (no restart). The section shows, per table, the TTL in force, the
// size on disk, "applying…" while ClickHouse removes the data past a
// new TTL, and an estimate of the size at the days entered. Lowering a
// retention asks first, in the app's own dialog, because it deletes
// data. Every answer is stubbed, so the figures are the same on any
// stack and nothing real is altered.

const SERVER_TIME = '2026-12-23T12:00:00Z'
const GIB = 1024 ** 3

type Table = {
  table: string
  ttl_days: number
  ttl_known: boolean
  applying: boolean
  bytes_on_disk: number
  rows: number
  oldest?: string
}

type Stub = {
  days: Record<string, number>
  tables: Record<string, Table>
  puts: { name: string; value: unknown }[]
  failPut: boolean
}

function newStub(): Stub {
  return {
    days: { flow_retention_days: 30, counter_retention_days: 30, log_retention_days: 14 },
    tables: {
      // 30 days held, 30 GiB: 1 GiB a day.
      flows: {
        table: 'flows',
        ttl_days: 30,
        ttl_known: true,
        applying: false,
        bytes_on_disk: 30 * GIB,
        rows: 1_000_000,
        oldest: '2026-11-23T12:00:00Z',
      },
      iface_counter_samples: {
        table: 'iface_counter_samples',
        ttl_days: 30,
        ttl_known: true,
        applying: false,
        bytes_on_disk: GIB,
        rows: 1000,
        oldest: '2026-11-23T12:00:00Z',
      },
      iface_counter_rollup_1m: {
        table: 'iface_counter_rollup_1m',
        ttl_days: 30,
        ttl_known: true,
        applying: false,
        bytes_on_disk: GIB,
        rows: 1000,
        oldest: '2026-11-23T12:00:00Z',
      },
      device_logs: {
        table: 'device_logs',
        ttl_days: 14,
        ttl_known: true,
        applying: false,
        bytes_on_disk: 0,
        rows: 0,
      },
    },
    puts: [],
    failPut: false,
  }
}

const SETTING_TABLES: Record<string, string[]> = {
  flow_retention_days: ['flows'],
  counter_retention_days: ['iface_counter_samples', 'iface_counter_rollup_1m'],
  log_retention_days: ['device_logs'],
}
const DEFAULTS: Record<string, number> = {
  flow_retention_days: 7,
  counter_retention_days: 30,
  log_retention_days: 14,
}

async function stubAll(page: Page, stub: Stub) {
  await page.route(
    (url) => url.pathname === '/api/config/effective',
    (route) => route.fulfill({ json: { default_theme: 'system', default_time_range: '5m', timezone: 'UTC' } }),
  )
  await page.route(
    (url) => url.pathname === '/api/settings/general',
    (route) =>
      route.fulfill({
        json: { rows: Object.entries(stub.days).map(([name, value]) => ({ name, value })) },
      }),
  )
  await page.route(
    (url) => url.pathname === '/api/settings/retention',
    (route) =>
      route.fulfill({
        json: {
          min_days: 1,
          max_days: 3650,
          server_time: SERVER_TIME,
          settings: Object.entries(SETTING_TABLES).map(([setting, tables]) => ({
            setting,
            days: stub.days[setting],
            stored: true,
            default_days: DEFAULTS[setting],
            tables: tables.map((t) => stub.tables[t]),
          })),
        },
      }),
  )
  await page.route(
    (url) => url.pathname.startsWith('/api/settings/general/'),
    (route) => {
      if (route.request().method() !== 'PUT') return route.abort()
      const name = new URL(route.request().url()).pathname.split('/').pop() ?? ''
      const value = (route.request().postDataJSON() as { value: unknown }).value
      stub.puts.push({ name, value })
      stub.days[name] = value as number
      const tables = SETTING_TABLES[name] ?? []
      if (stub.failPut) {
        return route.fulfill({
          status: 500,
          json: {
            name,
            value,
            applied: [],
            failed: tables.map((table) => ({ table, error: 'ALTER flows: timeout' })),
            error: `${name} was saved, but its TTL could not be set on flows: ALTER flows: timeout; save again to retry`,
          },
        })
      }
      const applied = tables.map((table) => {
        const before = stub.tables[table].ttl_days
        stub.tables[table] = { ...stub.tables[table], ttl_days: value as number, applying: before !== value }
        return { table, setting: name, days: value, before_days: before, before_known: true, rewriting: before !== value }
      })
      return route.fulfill({ json: { name, value, applied } })
    },
  )
}

function expectNoErrors(errors: string[]) {
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
}

test('retention shows the TTL in force, the size and an estimate at the days entered', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const stub = newStub()
  await stubAll(page, stub)
  await page.goto('/?tab=settings&s=general')

  await expect(page.getByTestId('retention-ttl-flows')).toHaveText('TTL 30d')
  await expect(page.getByTestId('retention-table-flows')).toContainText('30.0 GiB')
  await expect(page.getByTestId('retention-projection-flow_retention_days')).toContainText('at 30d ≈ 30.0 GiB')
  await expect(page.getByTestId('retention-projection-flow_retention_days')).toContainText('estimate')
  // The counter setting drives the samples and their rollup.
  await expect(page.getByTestId('retention-ttl-iface_counter_samples')).toHaveText('TTL 30d')
  await expect(page.getByTestId('retention-ttl-iface_counter_rollup_1m')).toHaveText('TTL 30d')
  await expect(page.getByTestId('retention-flow-warning')).toHaveCount(0)

  // The estimate follows the input; below 8 days the baseline warning shows.
  const flow = page.getByTestId('retention-input-flow_retention_days')
  await flow.fill('60')
  await expect(page.getByTestId('retention-projection-flow_retention_days')).toContainText('at 60d ≈ 60.0 GiB')
  await flow.fill('7')
  await expect(page.getByTestId('retention-flow-warning')).toContainText('baseline')
  await flow.fill('8')
  await expect(page.getByTestId('retention-flow-warning')).toHaveCount(0)

  // Out of range: the save button stays off.
  await flow.fill('0')
  await expect(page.getByTestId('retention-invalid-flow_retention_days')).toBeVisible()
  await expect(page.getByTestId('settings-general-save')).toBeDisabled()
  expect(stub.puts).toEqual([])
  expectNoErrors(errors)
})

test('lowering retention asks first, then applies it and shows the rewrite', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const stub = newStub()
  await stubAll(page, stub)
  await page.goto('/?tab=settings&s=general')
  await expect(page.getByTestId('retention-ttl-flows')).toHaveText('TTL 30d')

  const flow = page.getByTestId('retention-input-flow_retention_days')
  await flow.fill('8')
  await page.getByTestId('settings-general-save').click()
  await expect(page.getByTestId('retention-lower-confirm')).toContainText('30 → 8 days')
  await expect(page.getByTestId('retention-lower-confirm')).toContainText('flows')

  // Cancel: nothing is sent and the edit is kept.
  await page.getByTestId('app-confirm-cancel').click()
  await expect(page.getByTestId('retention-lower-confirm')).toHaveCount(0)
  expect(stub.puts).toEqual([])
  await expect(flow).toHaveValue('8')

  await page.getByTestId('settings-general-save').click()
  await page.getByTestId('app-confirm-ok').click()
  await expect.poll(() => stub.puts).toEqual([{ name: 'flow_retention_days', value: 8 }])
  await expect(page.getByTestId('retention-ttl-flows')).toHaveText('TTL 8d')
  await expect(page.getByTestId('retention-applying-flows')).toBeVisible()
  await expect(page.getByTestId('retention-mismatch-flows')).toHaveCount(0)

  // Raising it deletes nothing: no question.
  await flow.fill('90')
  await page.getByTestId('settings-general-save').click()
  await expect.poll(() => stub.puts.length).toBe(2)
  await expect(page.getByTestId('retention-lower-confirm')).toHaveCount(0)
  expect(stub.puts[1]).toEqual({ name: 'flow_retention_days', value: 90 })
  expectNoErrors(errors)
})

test('a TTL that could not be set is shown, and the setting can be saved again', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const stub = newStub()
  stub.failPut = true
  await stubAll(page, stub)
  await page.goto('/?tab=settings&s=general')
  await expect(page.getByTestId('retention-ttl-flows')).toHaveText('TTL 30d')

  await page.getByTestId('retention-input-flow_retention_days').fill('45')
  await page.getByTestId('settings-general-save').click()
  await expect(page.getByTestId('settings-general-save-error')).toContainText('could not be set on flows')
  // Saved, not applied: the table says so, and save is offered again.
  await expect(page.getByTestId('retention-mismatch-flows')).toContainText('TTL is 30d, the setting is 45d')
  await expect(page.getByTestId('settings-general-save')).toBeEnabled()
  expectNoErrors(errors)
})
