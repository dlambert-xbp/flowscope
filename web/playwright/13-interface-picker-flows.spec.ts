import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 13: picking an interface in Flows → Investigate. A device
// reports a port-channel member's traffic under the port-channel, so
// the physical port an operator reaches for first often has no flows
// of its own. The picker marks such interfaces and lists the busy ones
// first, and an empty result names the interface and offers the ones
// that did carry flows.
//
// Inventory, per-interface totals and the flow list are stubbed: the
// names and numbers are known on any stack.

const EXPORTER = '192.0.2.10'

// SNMP order: the idle member port first, as on a real switch.
const INVENTORY = {
  interfaces: [
    { ifindex: 1, if_descr: 'Ethernet1', if_alias: '' },
    { ifindex: 2, if_descr: 'Ethernet2', if_alias: 'uplink' },
    { ifindex: 1001000, if_descr: 'Port-Channel1000', if_alias: '' },
  ],
}

function topRow(ifindex: number, if_descr: string, inBytes: number, outBytes: number) {
  const inFlows = inBytes > 0 ? 10 : 0
  const outFlows = outBytes > 0 ? 20 : 0
  return {
    exporter: EXPORTER,
    sys_name: 'edge-01',
    ifindex,
    if_descr,
    if_alias: '',
    in_bytes: inBytes,
    out_bytes: outBytes,
    in_packets: inFlows,
    out_packets: outFlows,
    in_flows: inFlows,
    out_flows: outFlows,
    bytes: inBytes + outBytes,
    packets: inFlows + outFlows,
    flows: inFlows + outFlows,
  }
}

// Ethernet1 is absent: no flows either way. Ethernet2 has flows in
// only; Port-Channel1000 both ways.
const TOP = {
  count: 2,
  rows: [topRow(1001000, 'Port-Channel1000', 4_000_000, 9_000_000), topRow(2, 'Ethernet2', 2_000_000, 0)],
  source: 'flows',
  sort: 'bytes',
  window: '5m0s',
}

async function stub(page: Page) {
  await page.route(`**/api/devices/${EXPORTER}/inventory`, (route) => route.fulfill({ json: INVENTORY }))
  await page.route(
    (url) => url.pathname === '/api/top/interfaces',
    (route) => route.fulfill({ json: TOP }),
  )
  await page.route(
    (url) => url.pathname === '/api/flows/list',
    (route) => {
      const sp = new URL(route.request().url()).searchParams
      return route.fulfill({
        json: {
          count: 0,
          flows: [],
          limit: Number(sp.get('limit') ?? 50),
          offset: Number(sp.get('offset') ?? 0),
          sort: sp.get('sort') ?? 'observed',
          dir: sp.get('dir') ?? 'desc',
          window: '5m0s',
        },
      })
    },
  )
}

test('the interface picker marks interfaces without flows and follows the direction', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stub(page)
  await page.goto(`/?tab=flows&fs=investigate&exporter=${EXPORTER}`)

  await page.getByTestId('filter-interface-input').focus()
  // Out is the default direction: the port-channel carried flows out,
  // Ethernet1 none at all, Ethernet2 only in.
  await expect(page.getByTestId('iface-option-flows-1001000')).toBeVisible()
  await expect(page.getByTestId('iface-option-noflows-1')).toBeVisible()
  await expect(page.getByTestId('iface-option-noflows-2')).toBeVisible()

  await page.getByTestId('filter-iface-dir-in').click()
  // The list closes a moment after the input loses focus; reopen it
  // only once it has, or that close lands on the reopened list.
  await expect(page.getByTestId('iface-option-flows-1001000')).toBeHidden()
  await page.getByTestId('filter-interface-input').focus()
  await expect(page.getByTestId('iface-option-flows-2')).toBeVisible()
  await expect(page.getByTestId('iface-option-noflows-1')).toBeVisible()
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('an empty result for an interface without flows names it and offers the busy ones', async ({
  page,
}) => {
  const errors = recordConsoleErrors(page)
  await stub(page)
  await page.goto(`/?tab=flows&fs=investigate&exporter=${EXPORTER}&output_ifindex=1`)

  const hint = page.getByTestId('investigate-noflows-iface')
  await expect(hint).toContainText('Ethernet1')
  // Only interfaces with flows going out are offered: not Ethernet2.
  await expect(page.getByTestId('investigate-noflows-pick-2')).toHaveCount(0)

  await page.getByTestId('investigate-noflows-pick-1001000').click()
  await expect(page).toHaveURL(/output_ifindex=1001000/)
  // The port-channel has flows out, so the table being empty (the stub
  // returns no rows) is no longer this interface's doing.
  await expect(hint).toHaveCount(0)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})
