import { expect, test } from '@playwright/test'

// The app has one page, at "/". Any other path is answered 404 and
// says so; it used to show the dashboard.

test('a path that is not the app says no such page and is answered 404', async ({ page }) => {
  const apiCalls: string[] = []
  page.on('request', (r) => {
    if (new URL(r.url()).pathname.startsWith('/api/')) apiCalls.push(r.url())
  })
  for (const path of ['/fruitbasket', '/login', '/nothing/at/all?tab=devices']) {
    const res = await page.goto(path)
    expect(res?.status(), path).toBe(404)
    await expect(page.getByTestId('not-found')).toBeVisible()
    await expect(page.getByTestId('not-found-path')).toHaveText(new URL(path, 'http://x').pathname)
    await expect(page.getByTestId('brand-name')).toHaveCount(0)
  }
  // The page asked the api for nothing.
  expect(apiCalls).toEqual([])

  await page.getByTestId('not-found-home').click()
  await expect(page).toHaveURL(/\/$/)
  await expect(page.getByTestId('not-found')).toHaveCount(0)
})

test('the root still serves the app, 200', async ({ page }) => {
  const res = await page.goto('/?tab=devices')
  expect(res?.status()).toBe(200)
  await expect(page.getByTestId('not-found')).toHaveCount(0)
})

// The one path besides "/" that is not the app: the health check a
// load balancer or ingress probes. It is answered by the api, through
// the web server, without a credential.
test('/healthcheck answers 200 with status ok, not the app or a 404', async ({ request }) => {
  const res = await request.get('/healthcheck')
  expect(res.status()).toBe(200)
  expect(res.headers()['content-type']).toContain('application/json')
  expect((await res.json()).status).toBe('ok')
  // Only that exact path.
  expect((await request.get('/healthcheck/x')).status()).toBe(404)
})
