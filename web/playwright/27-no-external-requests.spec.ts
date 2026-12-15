import { expect, test } from '@playwright/test'

// Scenario 27: the app asks nothing of any host but its own.
//
// FlowScope promises that nothing leaves the customer's network except
// what they configure. The page used to load its fonts from a font
// service, which told a third party each time an operator opened the
// app and left the app in fallback fonts on a network with no internet.
// The fonts now ship in the bundle. This walks every tab and fails on
// any request to another origin, and checks both typefaces loaded.

test('no tab makes a request to another host, and the bundled fonts load', async ({ page, baseURL }) => {
  const own = new URL(baseURL ?? 'http://localhost').origin
  const foreign: string[] = []
  page.on('request', (req) => {
    const url = req.url()
    if (url.startsWith('data:') || url.startsWith('blob:') || url.startsWith('about:')) return
    if (new URL(url).origin !== own) foreign.push(url)
  })

  await page.goto('/')
  for (const tab of ['overview', 'flows', 'devices', 'alerts', 'settings']) {
    await page.getByTestId(`tab-${tab}`).click()
    await expect(page.getByTestId(`tab-panel-${tab}`)).toBeVisible()
  }

  const loaded = await page.evaluate(async () => {
    await document.fonts.ready
    const faces = [...document.fonts].filter((f) => f.status === 'loaded').map((f) => f.family.replace(/["']/g, ''))
    return {
      sans: faces.includes('IBM Plex Sans'),
      mono: faces.includes('IBM Plex Mono'),
    }
  })
  expect(loaded).toEqual({ sans: true, mono: true })
  expect(foreign, `requests to other hosts:\n${foreign.join('\n')}`).toEqual([])
})
