import { expect, test } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 6: Settings → Auth & tokens loads.
//
// Click into Settings, navigate to the Auth & tokens section via
// the rail, and verify the form is interactive: the token input is
// enabled and the save button is present. This protects the
// SessionToken form's contract — the "paste a token and it
// becomes the X-Auth-Token for writes" UX — from accidental
// regressions.

test('settings → auth & tokens form is interactive', async ({ page }) => {
  const errors = recordConsoleErrors(page)

  await page.goto('/')
  await page.getByTestId('tab-settings').click()
  await expect(page.getByTestId('tab-panel-settings')).toBeVisible()

  // Settings sections are tabs within the Settings shell; the rail
  // on the left exposes one button per section.
  await page.getByTestId('settings-section-auth').click()
  await expect(page.getByTestId('auth-tokens-section')).toBeVisible()

  // Token input and save button: the regression target. If either
  // disappears or stops accepting input, this test fails.
  const input = page.getByTestId('auth-session-token-input')
  await expect(input).toBeVisible()
  await expect(input).toBeEnabled()

  const save = page.getByTestId('auth-session-token-save')
  await expect(save).toBeVisible()
  await expect(save).toBeEnabled()

  // Typing into the input must populate its value — proves the
  // controlled component is wired correctly. We don't click save:
  // setSettingsAuthToken writes to localStorage, which would
  // bleed between tests if we did.
  await input.fill('fls_e2e_smoke_dummy_not_used')
  await expect(input).toHaveValue('fls_e2e_smoke_dummy_not_used')

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

// Settings → Auth & tokens → OIDC SSO: who may sign in.
//
// The sign-in policy controls are present, and a refusal from the api
// lands under the field it is about. The save sent here is one the api
// refuses (an entry that is not a domain), so the stack's stored OIDC
// config is never changed by this test.
test('settings → OIDC sign-in policy: controls render and an api refusal shows inline', async ({ page }) => {
  const errors = recordConsoleErrors(page)

  await page.goto('/?tab=settings&s=auth')
  await expect(page.getByTestId('auth-tokens-section')).toBeVisible()

  const domains = page.getByTestId('oidc-allowed-domains')
  await expect(domains).toBeVisible()
  await expect(domains).toBeEnabled()
  await expect(page.getByTestId('oidc-default-scope')).toBeVisible()
  await expect(page.getByTestId('oidc-admin-emails')).toBeVisible()
  await expect(page.getByTestId('oidc-require-email-verified')).toBeVisible()
  await expect(page.getByTestId('oidc-session-note')).toBeVisible()
  await expect(page.getByTestId('oidc-allowed-domains-error')).toHaveCount(0)

  // The default access select offers exactly the three scopes.
  const scope = page.getByTestId('oidc-default-scope')
  await scope.selectOption('write')
  await expect(scope).toHaveValue('write')
  await scope.selectOption('read')

  await domains.fill('example.com, not a domain')
  const saved = page.waitForResponse(
    (r) => new URL(r.url()).pathname === '/api/settings/oidc' && r.request().method() === 'PUT',
  )
  await page.getByTestId('oidc-save').click()
  expect((await saved).status()).toBe(400)

  const inline = page.getByTestId('oidc-allowed-domains-error')
  await expect(inline).toBeVisible()
  await expect(inline).toContainText('not a domain')
  await expect(page.getByTestId('oidc-save-refused')).toBeVisible()
  // What was typed is still there to be corrected.
  await expect(domains).toHaveValue('example.com, not a domain')

  // Correcting the field takes the refusal away: the message was about
  // what was sent, not about what the box holds now.
  await domains.fill('example.com')
  await expect(page.getByTestId('oidc-allowed-domains-error')).toHaveCount(0)
  await expect(page.getByTestId('oidc-save-refused')).toHaveCount(0)
  await expect(domains).toHaveValue('example.com')

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

// A config that is enabled with no allowed domain (possible only for a
// row saved before allowed domains existed) says that sign-in is
// blocked. The api's answer is stubbed: the state cannot be saved
// through the api any more.
test('settings → OIDC says sign-in is blocked until a domain is added', async ({ page }) => {
  const errors = recordConsoleErrors(page)

  await page.route(
    (url) => url.pathname === '/api/settings/oidc',
    (route) => {
      if (route.request().method() !== 'GET') return route.fallback()
      return route.fulfill({
        json: {
          enabled: true,
          issuer: 'https://idp.example.com',
          client_id: 'client-1',
          has_secret: true,
          redirect_uri: 'https://flowscope.example.com/auth/callback',
          scopes: 'openid email profile',
          updated_at: '2026-01-01T00:00:00Z',
          allowed_domains: [],
          default_scope: 'read',
          admin_emails: [],
          require_email_verified: true,
          sign_in_blocked: true,
          login_flow_status: '',
        },
      })
    },
  )

  await page.goto('/?tab=settings&s=auth')
  await expect(page.getByTestId('oidc-sign-in-blocked')).toBeVisible()
  await expect(page.getByTestId('oidc-allowed-domains')).toHaveValue('')
  await expect(page.getByTestId('oidc-default-scope')).toHaveValue('read')

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

// A login the api refuses lands on /?auth_error=<reason>. The sign-in
// page shows the reason (spec 23); on a stack that asks for no
// credential there is no sign-in page, and the app must simply load.
test('the app loads when the api redirects a refused login to /?auth_error=', async ({ page }) => {
  const errors = recordConsoleErrors(page)

  await page.goto('/?auth_error=domain_not_allowed')
  await expect(page.getByTestId('tab-settings')).toBeVisible()
  await page.getByTestId('tab-settings').click()
  await expect(page.getByTestId('tab-panel-settings')).toBeVisible()

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})
