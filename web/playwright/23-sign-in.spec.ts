import { expect, test, type Page, type Route } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 23: the sign-in page.
//
// The compose stack these specs run against is open (no credential
// required), so "an api that requires one" is put in front of it here:
// /api/config/effective is stubbed to say auth is required, and every
// other /api/ request is answered 401 unless it carries the one token
// this spec accepts (or, after a stubbed SSO sign-in, the "session"),
// in which case it goes through to the real stack. The app that
// appears after signing in is therefore the real app with real
// answers.

const GOOD = 'fls_e2e_sign_in_good'
const TOKEN_KEY = 'flowscope:auth-token'
const CHECK = '/api/alerts/templates'
const DEEP_LINK = '/?tab=devices'

type Gate = {
  // Whether the api offers SSO.
  oidc: boolean
  // The api lets everyone in (and says so).
  open: boolean
  // GOOD stops being accepted: the session ends.
  revoked: boolean
  // A session cookie is as good as the token (after the stubbed SSO).
  session: boolean
  // The token check fails at the network instead of answering.
  cut: boolean
  // Paths of the gated requests seen, in order.
  seen: string[]
}

async function gateApi(page: Page, over: Partial<Gate> = {}): Promise<Gate> {
  const gate: Gate = { oidc: false, open: false, revoked: false, session: false, cut: false, seen: [], ...over }
  await page.route('**/api/**', async (route: Route) => {
    const req = route.request()
    const path = new URL(req.url()).pathname
    if (path === '/api/config/effective') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          default_theme: 'system',
          default_time_range: '5m',
          timezone: 'UTC',
          new_devices: 'auto',
          auth_mode: gate.open ? 'open' : 'required',
          auth_open: gate.open,
          oidc_enabled: gate.oidc,
        }),
      })
    }
    gate.seen.push(path)
    if (gate.open) return route.continue()
    const token = req.headers()['x-auth-token']
    if (gate.cut && token) return route.abort('connectionrefused')
    if (gate.session || (token === GOOD && !gate.revoked)) return route.continue()
    return route.fulfill({
      status: 401,
      contentType: 'text/plain',
      body: token ? 'invalid X-Auth-Token' : 'missing X-Auth-Token',
    })
  })
  // No SSO session unless the gate has one.
  await page.route('**/auth/me', (route) =>
    gate.session
      ? route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            subject: 'e2e',
            email: 'operator@example.com',
            scope: 'admin',
            id: '00000000-0000-4000-8000-000000000001',
            expires_at: '2099-01-01T00:00:00Z',
          }),
        })
      : route.fulfill({ status: 401, contentType: 'application/json', body: '{"error":"no session"}' }),
  )
  await page.route('**/auth/logout', (route) => {
    gate.session = false
    return route.fulfill({ status: 200, contentType: 'application/json', body: '{"ok":true}' })
  })
  return gate
}

function storedToken(page: Page) {
  return page.evaluate((k) => localStorage.getItem(k), TOKEN_KEY)
}

async function signInWithToken(page: Page, token: string) {
  await page.getByTestId('signin-token-input').fill(token)
  await page.getByTestId('signin-token-submit').click()
}

test('an api that wants a credential shows the sign-in page, not the app', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const gate = await gateApi(page)
  await page.goto(DEEP_LINK)

  await expect(page.getByTestId('signin-page')).toBeVisible()
  await expect(page.getByTestId('signin-brand')).toBeVisible()
  // The background is there, is decoration, and is not in the way.
  const bg = page.getByTestId('signin-background')
  await expect(bg).toHaveAttribute('aria-hidden', 'true')
  await expect(bg).toHaveCSS('pointer-events', 'none')
  // No app shell behind or beside it.
  await expect(page.getByTestId('brand-name')).toHaveCount(0)
  await expect(page.getByTestId('tab-devices')).toHaveCount(0)
  await expect(page.getByTestId('tab-panel-devices')).toHaveCount(0)
  // No SSO on this api: the token form is the page, with nothing to go back to.
  await expect(page.getByTestId('signin-sso')).toHaveCount(0)
  await expect(page.getByTestId('signin-token-input')).toBeVisible()
  await expect(page.getByTestId('signin-token-back')).toHaveCount(0)
  await expect(page.getByTestId('signin-session-ended')).toHaveCount(0)
  // One question was put to the api, not an app's worth of failing ones.
  expect(gate.seen).toEqual([CHECK])
  // The address asked for is still in the address bar.
  expect(new URL(page.url()).search).toBe('?tab=devices')

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('a wrong token says so inline and stores nothing', async ({ page }) => {
  await gateApi(page)
  await page.goto('/')
  await signInWithToken(page, 'fls_e2e_sign_in_wrong')

  const error = page.getByTestId('signin-token-error')
  await expect(error).toBeVisible()
  await expect(error).toHaveAttribute('data-kind', 'rejected')
  await expect(page.getByTestId('signin-page')).toBeVisible()
  await expect(page.getByTestId('tab-overview')).toHaveCount(0)
  expect(await storedToken(page)).toBeNull()
  // The token is in the password field and nowhere else on the page.
  await expect(page.getByTestId('signin-token-input')).toHaveAttribute('type', 'password')
  expect(page.url()).not.toContain('fls_e2e_sign_in_wrong')

  // An empty form asks for a token without asking the api.
  await page.getByTestId('signin-token-input').fill('   ')
  await page.getByTestId('signin-token-submit').click()
  await expect(error).toHaveAttribute('data-kind', 'empty')
  expect(await storedToken(page)).toBeNull()
})

test('an api that cannot be reached is not reported as a wrong token', async ({ page }) => {
  const gate = await gateApi(page)
  await page.goto('/')
  await expect(page.getByTestId('signin-page')).toBeVisible()
  gate.cut = true
  await signInWithToken(page, GOOD)

  await expect(page.getByTestId('signin-token-error')).toHaveAttribute('data-kind', 'unreachable')
  expect(await storedToken(page)).toBeNull()

  // The same token goes through once the api answers again.
  gate.cut = false
  await page.getByTestId('signin-token-submit').click()
  await expect(page.getByTestId('tab-panel-overview')).toBeVisible()
})

test('the right token shows the app at the address asked for, without a reload', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await gateApi(page)
  await page.goto(DEEP_LINK)
  await expect(page.getByTestId('signin-page')).toBeVisible()
  // A mark on this document: a reload would wipe it.
  await page.evaluate(() => {
    ;(window as unknown as { e2eSameDocument?: boolean }).e2eSameDocument = true
  })

  await signInWithToken(page, GOOD)

  await expect(page.getByTestId('tab-panel-devices')).toBeVisible()
  await expect(page.getByTestId('signin-page')).toHaveCount(0)
  await expect(page.getByTestId('brand-name')).toBeVisible()
  expect(new URL(page.url()).search).toBe('?tab=devices')
  expect(
    await page.evaluate(() => (window as unknown as { e2eSameDocument?: boolean }).e2eSameDocument),
  ).toBe(true)
  // Stored where the app has always kept its token, and never in the address.
  expect(await storedToken(page)).toBe(GOOD)
  expect(page.url()).not.toContain(GOOD)
  // The header says how this browser is signed in.
  await expect(page.getByTestId('user-chip')).toBeVisible()

  // A reload stays in: the stored token answers the bootstrap question.
  await page.reload()
  await expect(page.getByTestId('tab-panel-devices')).toBeVisible()
  await expect(page.getByTestId('signin-page')).toHaveCount(0)

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('a right token the browser will not store says so and signs nobody in', async ({ page }) => {
  await gateApi(page)
  // This browser refuses to keep the token (storage off, or full).
  await page.addInitScript((key) => {
    const setItem = Storage.prototype.setItem
    Storage.prototype.setItem = function (k: string, v: string) {
      if (k === key) throw new DOMException('refused', 'QuotaExceededError')
      return setItem.call(this, k, v)
    }
  }, TOKEN_KEY)
  await page.goto('/')
  await expect(page.getByTestId('signin-page')).toBeVisible()
  await signInWithToken(page, GOOD)

  await expect(page.getByTestId('signin-token-error')).toHaveAttribute('data-kind', 'unstored')
  await expect(page.getByTestId('signin-page')).toBeVisible()
  await expect(page.getByTestId('signin-session-ended')).toHaveCount(0)
  await expect(page.getByTestId('tab-panel-overview')).toHaveCount(0)
  expect(await storedToken(page)).toBeNull()
})

test('SSO is offered only when the api says it is on', async ({ page }) => {
  await gateApi(page, { oidc: false })
  await page.goto('/')
  await expect(page.getByTestId('signin-page')).toBeVisible()
  await expect(page.getByTestId('signin-sso')).toHaveCount(0)
  await expect(page.getByTestId('signin-use-token')).toHaveCount(0)
  await expect(page.getByTestId('signin-token-input')).toBeVisible()
})

test('with SSO on, the token form is behind "Use an API token", and SSO returns to the address asked for', async ({
  page,
}) => {
  const gate = await gateApi(page, { oidc: true })
  // The api's /auth/login would redirect to the identity provider.
  // Here it is a page that stands for it.
  let loginVisits = 0
  await page.route('**/auth/login', (route) => {
    loginVisits++
    return route.fulfill({
      status: 200,
      contentType: 'text/html',
      body: '<!doctype html><title>idp</title><p data-testid="e2e-idp">identity provider</p>',
    })
  })
  await page.goto(DEEP_LINK)

  await expect(page.getByTestId('signin-sso')).toBeVisible()
  await expect(page.getByTestId('signin-token-input')).toHaveCount(0)
  // Token form and back again.
  await page.getByTestId('signin-use-token').click()
  await expect(page.getByTestId('signin-token-input')).toBeVisible()
  await expect(page.getByTestId('signin-use-token')).toHaveCount(0)
  await page.getByTestId('signin-token-back').click()
  await expect(page.getByTestId('signin-token-input')).toHaveCount(0)
  await expect(page.getByTestId('signin-use-token')).toBeVisible()
  // Focus follows: it was on Back, which is gone.
  await expect(page.getByTestId('signin-use-token')).toBeFocused()

  // SSO: only a click goes to the identity provider, never the page by itself.
  expect(loginVisits).toBe(0)
  await page.getByTestId('signin-sso').click()
  await expect(page.getByTestId('e2e-idp')).toBeVisible()
  expect(new URL(page.url()).pathname).toBe('/auth/login')
  expect(loginVisits).toBe(1)

  // The api's callback sets the session cookie and redirects to "/".
  gate.session = true
  await page.goto('/')
  await expect(page.getByTestId('tab-panel-devices')).toBeVisible()
  expect(new URL(page.url()).search).toBe('?tab=devices')
  await expect(page.getByTestId('signin-page')).toHaveCount(0)

  // The note is used once: the next visit to "/" is the Overview.
  await page.goto('/')
  await expect(page.getByTestId('tab-panel-overview')).toBeVisible()
  expect(new URL(page.url()).search).toBe('')
})

// The api refuses a login its sign-in policy does not admit and sends
// the browser to /?auth_error=<reason>, with no session.
test('a login the api refused says why, and the reason leaves the address', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await gateApi(page, { oidc: true })
  await page.goto('/?tab=devices&auth_error=domain_not_allowed')

  const refused = page.getByTestId('signin-sso-refused')
  await expect(refused).toBeVisible()
  await expect(refused).toHaveAttribute('data-reason', 'domain_not_allowed')
  await expect(refused).toContainText('not allowed to sign in')
  // Both ways in are still offered.
  await expect(page.getByTestId('signin-sso')).toBeVisible()
  await expect(page.getByTestId('signin-use-token')).toBeVisible()
  // The reason is gone from the address; the rest of it is kept.
  await expect.poll(() => new URL(page.url()).search).toBe('?tab=devices')

  // A token still gets in, at the address asked for.
  await page.getByTestId('signin-use-token').click()
  await signInWithToken(page, GOOD)
  await expect(page.getByTestId('tab-panel-devices')).toBeVisible()
  expect(new URL(page.url()).searchParams.has('auth_error')).toBe(false)

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('a reason the page does not know is not repeated from the address', async ({ page }) => {
  await gateApi(page, { oidc: true })
  await page.goto('/?auth_error=call-0800-555-0100')

  const refused = page.getByTestId('signin-sso-refused')
  await expect(refused).toBeVisible()
  await expect(refused).toHaveAttribute('data-reason', 'unknown')
  await expect(refused).not.toContainText('0800')
  await expect(page.getByTestId('signin-page')).not.toContainText('0800')
})

test('an open api shows the app directly', async ({ page }) => {
  const gate = await gateApi(page, { open: true })
  await page.goto(DEEP_LINK)
  await expect(page.getByTestId('tab-panel-devices')).toBeVisible()
  await expect(page.getByTestId('signin-page')).toHaveCount(0)
  await expect(page.getByTestId('auth-open-marker')).toBeVisible()
  // Nothing was asked on the app's behalf before it started: the first
  // gated request is one of its own, not the sign-in check.
  expect(gate.seen[0]).not.toBe(CHECK)
})

test('the stack as it is (nothing stubbed) shows the app directly', async ({ page }) => {
  await page.goto('/')
  await expect(page.getByTestId('tab-panel-overview')).toBeVisible()
  await expect(page.getByTestId('signin-page')).toHaveCount(0)
})

test('a 401 in the middle of a session brings up the sign-in page with the session-ended line', async ({
  page,
}) => {
  const errors = recordConsoleErrors(page)
  const gate = await gateApi(page)
  await page.goto(DEEP_LINK)
  await signInWithToken(page, GOOD)
  await expect(page.getByTestId('tab-panel-devices')).toBeVisible()

  // The token is revoked. The header's own polling meets the 401.
  gate.revoked = true
  await expect(page.getByTestId('signin-session-ended')).toBeVisible({ timeout: 15_000 })
  await expect(page.getByTestId('signin-page')).toBeVisible()
  await expect(page.getByTestId('tab-panel-devices')).toHaveCount(0)
  await expect(page.getByTestId('brand-name')).toHaveCount(0)
  expect(new URL(page.url()).search).toBe('?tab=devices')

  // Signing in again carries on at the same address.
  gate.revoked = false
  await signInWithToken(page, GOOD)
  await expect(page.getByTestId('tab-panel-devices')).toBeVisible()
  await expect(page.getByTestId('signin-page')).toHaveCount(0)

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('signing out from the header lands on the sign-in page', async ({ page }) => {
  await gateApi(page)
  await page.goto('/')
  await signInWithToken(page, GOOD)
  await expect(page.getByTestId('tab-panel-overview')).toBeVisible()

  await page.getByTestId('user-chip').click()
  await page.getByTestId('user-sign-out').click()

  await expect(page.getByTestId('signin-page')).toBeVisible()
  await expect(page.getByTestId('tab-overview')).toHaveCount(0)
  expect(await storedToken(page)).toBeNull()
  // Signed out on purpose: nothing "ended".
  await expect(page.getByTestId('signin-session-ended')).toHaveCount(0)
})

test('with reduced motion the background is a still picture', async ({ page }) => {
  await page.emulateMedia({ reducedMotion: 'reduce' })
  await gateApi(page)
  await page.goto('/')
  await expect(page.getByTestId('signin-page')).toBeVisible()
  const bg = page.getByTestId('signin-background')
  await expect(bg).toBeVisible()
  // Drawn (the canvas has its pixels), and the same a moment later.
  const shot = () =>
    bg.evaluate((el) => {
      const cv = el as HTMLCanvasElement
      return cv.width > 0 && cv.height > 0 ? cv.toDataURL() : ''
    })
  const first = await shot()
  expect(first).not.toBe('')
  await page.mouse.move(200, 200)
  await page.mouse.down()
  await page.mouse.up()
  await page.waitForTimeout(300)
  expect(await shot()).toBe(first)
})
