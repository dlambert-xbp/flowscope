import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 21: port-channel (LAG) membership. A device usually reports
// the flows of a port-channel member under the port-channel, so the
// member an operator picks shows none. The SNMP walk reads membership,
// and:
//
//   - the Investigate interface picker lists a member with no flows of
//     its own under its port-channel, labelled "member of …";
//   - picking such a member filters on the port-channel instead, says
//     so in one line, and offers the member itself;
//   - a member that carries flows of its own is picked as before;
//   - flipping in/out on a swapped filter decides the swap again;
//   - the empty result for a member names its port-channel, also when
//     the totals are too long to prove the member had no flows;
//   - the device's interface table shows which port-channel a port is
//     in and which ports a port-channel is made of.
//
// Inventory, per-interface totals, the flow list and the device are
// stubbed: the names and numbers are known on any stack.

const EXPORTER = '192.0.2.10'
const PC = 1000010
const EPOCH = '1970-01-01T00:00:00Z'

function snmpIface(ifindex: number, if_descr: string, lag_ifindex = 0, lag_members?: number[]) {
  return {
    ifindex,
    if_descr,
    if_alias: '',
    if_type: ifindex === PC ? 161 : 6,
    if_speed_bps: 10_000_000_000,
    if_mtu: 9214,
    admin_status: 'up',
    oper_status: 'up',
    in_errors: 0,
    out_errors: 0,
    in_discards: 0,
    out_discards: 0,
    lag_ifindex,
    lag_name: lag_ifindex ? 'Port-Channel10' : '',
    ...(lag_members ? { lag_members } : {}),
  }
}

// SNMP order: the member ports first, as on a real switch.
const INVENTORY = {
  polled_at: '2026-12-13T15:55:00Z',
  exporter: EXPORTER,
  sys_descr: 'Arista Networks EOS',
  sys_object_id: '.1.3.6.1.4.1.30065.1.3011.7050',
  sys_uptime_ms: 1000,
  sys_name: 'edge-01',
  sys_location: '',
  sys_contact: '',
  iface_count: 4,
  poll_duration_ms: 100,
  poll_status: 'ok',
  snmp_version: 'v2c',
  interfaces: [
    snmpIface(1, 'Ethernet1', PC),
    snmpIface(2, 'Ethernet2', PC),
    snmpIface(3, 'Ethernet3'),
    snmpIface(PC, 'Port-Channel10', 0, [1, 2]),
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

// Ethernet1 is absent: no flows either way. Ethernet2 reports its own
// flows in but not out. Port-Channel10 has both; Ethernet3 only out.
const TOP = {
  count: 3,
  rows: [
    topRow(PC, 'Port-Channel10', 4_000_000, 9_000_000),
    topRow(3, 'Ethernet3', 0, 3_000_000),
    topRow(2, 'Ethernet2', 2_000_000, 0),
  ],
  source: 'flows',
  sort: 'bytes',
  window: '5m0s',
}

async function stubFlows(page: Page) {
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

function expectNoErrors(errors: string[]) {
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
}

test('picking a member with no flows of its own shows its port-channel and says so', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubFlows(page)
  await page.goto(`/?tab=flows&fs=investigate&exporter=${EXPORTER}`)

  // The totals are fetched when the list opens; the swap is decided
  // from them, so wait for the mark they produce.
  await page.getByTestId('filter-interface-input').focus()
  await expect(page.getByTestId('iface-option-flows-1000010')).toBeVisible()
  // Out is the default direction. Neither member has flows out, so both
  // are listed under the port-channel and say what they are members of.
  await expect(page.getByTestId('iface-option-lag-1')).toHaveText('member of Port-Channel10')
  await expect(page.getByTestId('iface-option-lag-2')).toHaveText('member of Port-Channel10')
  await expect(page.getByTestId('iface-option-1')).toHaveAttribute('data-under-lag', 'true')
  await expect(page.getByTestId('iface-option-2')).toHaveAttribute('data-under-lag', 'true')
  await expect(page.getByTestId('iface-option-lag-3')).toHaveCount(0)
  await expect(page.getByTestId('iface-option-lag-1000010')).toHaveCount(0)
  // A member is never disabled.
  await expect(page.getByTestId('iface-option-1')).toBeEnabled()

  await page.getByTestId('iface-option-1').click()
  await expect(page).toHaveURL(/[?&]output_ifindex=1000010(&|$)/)
  await expect(page).toHaveURL(/[?&]_via_output_ifindex=1(&|$)/)
  const note = page.getByTestId('lag-redirect-note')
  await expect(note).toHaveText(/Ethernet1 is a member of Port-Channel10; showing Port-Channel10/)
  // The port-channel has flows out, so nothing blames the interface.
  await expect(page.getByTestId('investigate-noflows-iface')).toHaveCount(0)

  // The note survives a reload: it is in the address.
  await page.reload()
  await expect(note).toHaveText(/Ethernet1 is a member of Port-Channel10; showing Port-Channel10/)

  // The member itself, anyway: the filter is Ethernet1, the note goes,
  // and the empty result names the port-channel and offers it.
  await page.getByTestId('lag-redirect-show-member').click()
  await expect(page).toHaveURL(/[?&]output_ifindex=1(&|$)/)
  await expect(page).not.toHaveURL(/_via_output_ifindex/)
  await expect(note).toHaveCount(0)
  await expect(page.getByTestId('investigate-noflows-iface')).toContainText('Ethernet1')
  await expect(page.getByTestId('investigate-noflows-lag')).toContainText('Port-Channel10')

  await page.getByTestId('investigate-noflows-lag-pick').click()
  await expect(page).toHaveURL(/[?&]output_ifindex=1000010(&|$)/)
  await expect(page).toHaveURL(/[?&]_via_output_ifindex=1(&|$)/)
  await expect(note).toBeVisible()
  expectNoErrors(errors)
})

test('a member that carries flows of its own is picked as before', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubFlows(page)
  await page.goto(`/?tab=flows&fs=investigate&exporter=${EXPORTER}`)

  await page.getByTestId('filter-iface-dir-in').click()
  await page.getByTestId('filter-interface-input').focus()
  // Ethernet2 reports its own flows in: it keeps its place in the list
  // (not under the port-channel) and still says what it is a member of.
  await expect(page.getByTestId('iface-option-flows-2')).toBeVisible()
  await expect(page.getByTestId('iface-option-lag-2')).toHaveText('member of Port-Channel10')
  await expect(page.getByTestId('iface-option-2')).not.toHaveAttribute('data-under-lag', 'true')
  await expect(page.getByTestId('iface-option-1')).toHaveAttribute('data-under-lag', 'true')

  await page.getByTestId('iface-option-2').click()
  await expect(page).toHaveURL(/[?&]input_ifindex=2(&|$)/)
  await expect(page).not.toHaveURL(/_via_/)
  await expect(page.getByTestId('lag-redirect-note')).toHaveCount(0)
  expectNoErrors(errors)
})

test('a note in the address that the device does not confirm is not shown', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubFlows(page)
  // Two swapped chips in one address. The in chip names Ethernet1, a
  // member, and its note is the proof that the inventory has reached
  // the page: both notes are decided in the same render. The out chip
  // names Ethernet3, which is in no port-channel, and gets none.
  await page.goto(
    `/?tab=flows&fs=investigate&exporter=${EXPORTER}` +
      `&input_ifindex=${PC}&_via_input_ifindex=1&output_ifindex=${PC}&_via_output_ifindex=3`,
  )
  const notes = page.getByTestId('lag-redirect-note')
  await expect(notes.and(page.locator('[data-direction="in"]'))).toHaveText(/Ethernet1 is a member of Port-Channel10/)
  await expect(notes).toHaveCount(1)
  await expect(notes.and(page.locator('[data-direction="out"]'))).toHaveCount(0)
  expectNoErrors(errors)
})

test('flipping in/out on a swapped chip decides the swap again for that direction', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubFlows(page)
  await page.goto(`/?tab=flows&fs=investigate&exporter=${EXPORTER}`)
  const note = page.getByTestId('lag-redirect-note')

  // Ethernet2 has no flows out, so picking it out shows Port-Channel10.
  await page.getByTestId('filter-interface-input').focus()
  await expect(page.getByTestId('iface-option-flows-1000010')).toBeVisible()
  await page.getByTestId('iface-option-2').click()
  await expect(page).toHaveURL(/[?&]output_ifindex=1000010(&|$)/)
  await expect(page).toHaveURL(/[?&]_via_output_ifindex=2(&|$)/)
  await expect(note).toHaveText(/Ethernet2 is a member of Port-Channel10/)

  // It reports its own flows in. Flipped to in, the filter is Ethernet2
  // itself and nothing says its traffic is under the port-channel.
  await page.getByTestId('filter-iface-dir-in').click()
  await expect(page).toHaveURL(/[?&]input_ifindex=2(&|$)/)
  await expect(page).not.toHaveURL(/output_ifindex|_via_/)
  await expect(note).toHaveCount(0)

  // Ethernet1 has no flows either way: the swap and its note follow the
  // flip.
  await page.goto(`/?tab=flows&fs=investigate&exporter=${EXPORTER}`)
  await page.getByTestId('filter-interface-input').focus()
  await expect(page.getByTestId('iface-option-flows-1000010')).toBeVisible()
  await page.getByTestId('iface-option-1').click()
  await expect(page).toHaveURL(/[?&]_via_output_ifindex=1(&|$)/)
  await page.getByTestId('filter-iface-dir-in').click()
  await expect(page).toHaveURL(/[?&]input_ifindex=1000010(&|$)/)
  await expect(page).toHaveURL(/[?&]_via_input_ifindex=1(&|$)/)
  await expect(page).not.toHaveURL(/output_ifindex/)
  await expect(note).toHaveAttribute('data-direction', 'in')
  expectNoErrors(errors)
})

test('a member the totals may have left out still names its port-channel', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubFlows(page)
  // A full-length reply (200 rows) without Ethernet1: nothing proves it
  // carried no flows, so the picker does not swap it.
  const full = {
    ...TOP,
    count: 200,
    rows: Array.from({ length: 200 }, (_, n) => topRow(5000 + n, `Ethernet9/${n + 1}`, 1_000_000, 1_000_000)),
  }
  await page.route(
    (url) => url.pathname === '/api/top/interfaces',
    (route) => route.fulfill({ json: full }),
  )
  await page.goto(`/?tab=flows&fs=investigate&exporter=${EXPORTER}&output_ifindex=1`)

  // The empty table does not claim Ethernet1 had no flows, but it does
  // say where a member's flows usually are, and offers it.
  const hint = page.getByTestId('investigate-lag-hint')
  await expect(hint).toContainText('Ethernet1 is a member of Port-Channel10')
  await expect(page.getByTestId('investigate-noflows-iface')).toHaveCount(0)
  await page.getByTestId('investigate-noflows-lag-pick').click()
  await expect(page).toHaveURL(/[?&]output_ifindex=1000010(&|$)/)
  await expect(page).toHaveURL(/[?&]_via_output_ifindex=1(&|$)/)
  await expect(page.getByTestId('lag-redirect-note')).toHaveText(/Ethernet1 is a member of Port-Channel10/)
  expectNoErrors(errors)
})

test('the device interface table shows port-channel membership', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  const device = {
    exporter: EXPORTER,
    sys_name: 'edge-01',
    sys_location: '',
    sys_object_id: INVENTORY.sys_object_id,
    sys_descr: INVENTORY.sys_descr,
    flows: 0,
    bytes: 0,
    packets: 0,
    first_seen: EPOCH,
    last_seen: EPOCH,
    iface_count: 4,
    last_walked: '2026-12-13T15:55:00Z',
    last_heard: '2026-12-13T15:59:55Z',
  }
  await page.route(
    (url) => url.pathname === '/api/devices',
    (route) =>
      route.fulfill({
        json: { count: 1, devices: [device], window: '5m0s', server_time: '2026-12-13T16:00:00Z' },
      }),
  )
  await page.route(
    (url) => url.pathname.startsWith('/api/devices/'),
    (route) => {
      const path = new URL(route.request().url()).pathname
      if (route.request().method() !== 'GET') return route.abort()
      if (path === `/api/devices/${EXPORTER}`) return route.fulfill({ json: device })
      if (path === `/api/devices/${EXPORTER}/inventory`) return route.fulfill({ json: INVENTORY })
      // The Discovered inbox, resources, neighbors, BGP: nothing there.
      return route.fulfill({ status: 404, json: { error: 'not found' } })
    },
  )
  await page.route(
    (url) => url.pathname === '/api/interfaces',
    (route) => {
      if (new URL(route.request().url()).searchParams.get('exporter') !== EXPORTER) return route.fallback()
      const row = (ifindex: number, if_descr: string) => ({
        exporter: EXPORTER,
        sys_name: 'edge-01',
        ifindex,
        if_descr,
        if_alias: '',
        last_seen: '2026-12-13T15:59:58Z',
        in_bps_latest: 1000,
        out_bps_latest: 2000,
        in_bps_peak: 3000,
        out_bps_peak: 4000,
        source: 'counters',
      })
      return route.fulfill({
        json: {
          count: 3,
          total: 3,
          interfaces: [row(1, 'Ethernet1'), row(3, 'Ethernet3'), row(PC, 'Port-Channel10')],
          source: 'counters',
          window: '5m0s',
        },
      })
    },
  )

  await page.goto(`/?tab=devices&device=${EXPORTER}`)
  await page.getByTestId('devices-subtab-interfaces').click()
  await expect(page.getByTestId('device-iface-row')).toHaveCount(3)
  await expect(page.getByTestId('device-iface-lag-1')).toHaveText('→ Port-Channel10')
  await expect(page.getByTestId('device-iface-lag-members-1000010')).toHaveText('members · Ethernet1, Ethernet2')
  await expect(page.getByTestId('device-iface-lag-3')).toHaveCount(0)
  await expect(page.getByTestId('device-iface-lag-members-3')).toHaveCount(0)
  expectNoErrors(errors)
})
