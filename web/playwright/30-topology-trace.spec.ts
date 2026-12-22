import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 30: Devices → Topology, the link map and the flow-path
// trace.
//
// The map draws the whole network until a device is picked, then that
// device and what is around it; the trace lists the devices that reported one flow, in path
// order where the links allow. Both keep their state in the address.
// /api/topology, /api/topology/trace, /api/devices and (for the way in
// from a flow) /api/flows/list are stubbed, so the picture is the same
// on any stack.

const NOW = '2026-12-11T18:00:00Z'

function node(id: string, label: string, over: Record<string, unknown> = {}) {
  return {
    id,
    label,
    address: id,
    sys_descr: 'Example switch',
    sys_location: 'Example DC',
    capabilities: ['bridge'],
    discovered: false,
    reachable: true,
    last_seen: NOW,
    ...over,
  }
}

function edge(source: string, sourceIf: number, target: string, targetIf: number, over: Record<string, unknown> = {}) {
  return {
    id: `${source}|${sourceIf}|${target}|${targetIf}`,
    source,
    target,
    source_port: `Ethernet${sourceIf}`,
    target_port: targetIf ? `Ethernet${targetIf}` : '',
    source_ifindex: sourceIf,
    target_ifindex: targetIf,
    both_ends: targetIf !== 0,
    discovery_proto: 'lldp',
    last_seen: NOW,
    ...over,
  }
}

const CORE = '192.0.2.1'
const LEAF2 = '192.0.2.2'
const LEAF3 = '192.0.2.3'
const LEAF4 = '192.0.2.4'
const SERVER = 'chassis:00:00:5e:00:53:01'

// core-01 joins leaf-02 (two parallel links) and leaf-03; leaf-04
// hangs off leaf-02; a server that is not monitored hangs off leaf-03.
const SMALL = {
  generated_at: NOW,
  nodes: [
    node(CORE, 'core-01'),
    node(LEAF2, 'leaf-02'),
    node(LEAF3, 'leaf-03'),
    node(LEAF4, 'leaf-04', { reachable: false }),
    node(SERVER, 'server-a', { address: '', discovered: true, reachable: false, last_seen: '', capabilities: [] }),
  ],
  edges: [
    edge(CORE, 1, LEAF2, 49),
    edge(CORE, 2, LEAF2, 50),
    edge(CORE, 3, LEAF3, 49),
    edge(LEAF2, 10, LEAF4, 49),
    edge(LEAF3, 7, SERVER, 0),
  ],
}

// One hub with 70 devices on it: more than the map draws at once.
function star(leaves: number) {
  const nodes = [node('198.51.100.1', 'hub-01')]
  const edges = []
  for (let i = 0; i < leaves; i++) {
    const id = `203.0.113.${i + 1}`
    nodes.push(node(id, `spoke-${String(i + 1).padStart(2, '0')}`))
    edges.push(edge('198.51.100.1', i + 1, id, 1))
  }
  return { generated_at: NOW, nodes, edges }
}

const SRC = '198.51.100.7'
const DST = '203.0.113.9'

function iface(inIf: number, outIf: number, bytes: number) {
  return {
    in_ifindex: inIf,
    out_ifindex: outIf,
    in_name: inIf ? `Ethernet${inIf}` : '',
    out_name: outIf ? `Ethernet${outIf}` : '',
    bytes,
    packets: bytes / 1000,
    flows: 3,
    first_seen: '2026-12-11T17:10:00Z',
    last_seen: '2026-12-11T17:50:00Z',
    sampling_rate_min: 4096,
    sampling_rate_max: 4096,
  }
}

function hop(id: string, label: string, kind: string, segment: number, rank: number, interfaces: ReturnType<typeof iface>[]) {
  const bytes = interfaces.reduce((s, i) => s + i.bytes, 0)
  return {
    id,
    exporter: kind === 'not_monitored' ? '' : id,
    label,
    kind,
    segment,
    rank,
    bytes,
    packets: bytes / 1000,
    flows: interfaces.length * 3,
    first_seen: interfaces.length ? '2026-12-11T17:10:00Z' : '',
    last_seen: interfaces.length ? '2026-12-11T17:50:00Z' : '',
    sampling_rate_min: interfaces.length ? 4096 : 0,
    sampling_rate_max: interfaces.length ? 4096 : 0,
    interfaces,
  }
}

// Forward: leaf-02 → core-01 → leaf-03, where core-01 sampled nothing,
// so both steps rest on one device's records. Reverse: one device, on
// an interface that matches no link.
const TRACE = {
  from: '2026-12-11T12:00:00Z',
  to: NOW,
  clamped: true,
  max_window_seconds: 21600,
  truncated: false,
  generated_at: NOW,
  directions: [
    {
      direction: 'forward',
      src_addr: SRC,
      dst_addr: DST,
      ordering: 'full',
      ordering_reason: '',
      loop: false,
      hops: [
        hop(LEAF2, 'leaf-02', 'reported', 0, 0, [iface(10, 49, 8_000_000)]),
        hop(CORE, 'core-01', 'no_flows_seen', 0, 1, []),
        hop(LEAF3, 'leaf-03', 'reported', 0, 2, [iface(49, 7, 6_000_000), iface(49, 8, 1_000_000)]),
      ],
      links: [
        {
          from: CORE,
          to: LEAF3,
          state: 'inferred',
          edge_ids: [`${CORE}|3|${LEAF3}|49`],
          from_port: 'Ethernet3',
          to_port: 'Ethernet49',
          back: false,
        },
        {
          from: LEAF2,
          to: CORE,
          state: 'inferred',
          edge_ids: [`${CORE}|1|${LEAF2}|49`],
          from_port: 'Ethernet49',
          to_port: 'Ethernet1',
          back: false,
        },
      ],
    },
    {
      direction: 'reverse',
      src_addr: DST,
      dst_addr: SRC,
      ordering: 'none',
      ordering_reason: 'no_interface_match',
      loop: false,
      hops: [hop(LEAF3, 'leaf-03', 'reported', -1, -1, [iface(0, 0, 2_000_000)])],
      links: [],
    },
  ],
}

async function stubDevices(page: Page) {
  await page.route(
    (url) => url.pathname === '/api/devices',
    (route) => route.fulfill({ json: { count: 0, devices: [], window: '1h0m0s', server_time: NOW } }),
  )
}

// stubDiscovered answers the Discovered inbox as approval mode with
// nobody waiting, so the rail shows its Discovered entry on any stack.
async function stubDiscovered(page: Page) {
  await page.route(
    (url) => url.pathname === '/api/devices/discovered',
    (route) =>
      route.fulfill({
        json: {
          mode: 'approval',
          state: 'pending',
          rows: [],
          total: 0,
          pending_total: 0,
          ignored_total: 0,
          limit: 100,
          offset: 0,
          server_time: NOW,
        },
      }),
  )
}

async function stubTopology(page: Page, graph: unknown = SMALL) {
  await page.route(
    (url) => url.pathname === '/api/topology',
    (route) => route.fulfill({ json: graph }),
  )
}

// stubTrace answers every /api/topology/trace and returns the query
// string of each request, in order.
async function stubTrace(page: Page, answer: { status?: number; json: unknown } = { json: TRACE }): Promise<string[]> {
  const seen: string[] = []
  await page.route(
    (url) => url.pathname === '/api/topology/trace',
    (route) => {
      seen.push(new URL(route.request().url()).search)
      return route.fulfill({ status: answer.status ?? 200, json: answer.json })
    },
  )
  return seen
}

const param = (page: Page, name: string) => new URL(page.url()).searchParams.get(name)
const nodes = (page: Page) => page.getByTestId('topology-node')
const nodeOf = (page: Page, id: string) => page.locator(`[data-testid="topology-node"][data-node-id="${id}"]`)

test('the rail entry opens the whole network, a click centres on one device, and the state is in the address', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubDevices(page)
  await stubDiscovered(page)
  await stubTopology(page)
  await page.goto('/?tab=devices')

  await page.getByTestId('devices-topology-link').click()
  await expect(page.getByTestId('topology-view')).toBeVisible()
  await expect(page.getByTestId('topology-svg')).toBeVisible()
  expect(param(page, 'topo')).toBe('map')
  await expect(page.getByTestId('devices-topology-link')).toHaveAttribute('aria-pressed', 'true')

  // Topology is about every device: it sits under "All devices", above
  // the Discovered inbox, not under it.
  await expect(page.getByTestId('devices-discovered-entry')).toBeVisible()
  const railY = async (id: string) => (await page.getByTestId(id).boundingBox())?.y ?? -1
  expect(await railY('devices-rail-fleet')).toBeGreaterThanOrEqual(0)
  expect(await railY('devices-topology-link')).toBeGreaterThan(await railY('devices-rail-fleet'))
  expect(await railY('devices-discovered-entry')).toBeGreaterThan(await railY('devices-topology-link'))

  // With no device named, the map is the whole network: every device,
  // none of them the centre. The neighbour that is not monitored is
  // left out until asked for.
  await expect(nodes(page)).toHaveCount(4)
  await expect(page.locator('[data-testid="topology-node"][data-focus="1"]')).toHaveCount(0)
  await expect(nodeOf(page, LEAF4)).toHaveAttribute('data-state', 'unreachable')
  await expect(page.getByTestId('topology-whole-summary')).toBeVisible()
  await expect(page.getByTestId('topology-whole-devices')).toHaveText('4')
  await expect(page.getByTestId('topology-whole-unlinked')).toHaveText('0')
  await expect(page.getByTestId('topology-count')).toContainText('whole network')
  // Hops is about a centre; there is none yet.
  await expect(page.getByTestId('topology-hops')).toHaveCount(0)
  await expect(page.getByTestId('topology-focus-default')).toHaveCount(0)
  expect(param(page, 'tfocus')).toBeNull()

  // The unmonitored neighbour joins the whole picture on request, and
  // leaves it again.
  await page.getByTestId('topology-unmonitored-toggle').click()
  await expect(nodes(page)).toHaveCount(5)
  await expect(page.getByTestId('topology-whole-devices')).toHaveText('5')
  await page.getByTestId('topology-unmonitored-toggle').click()
  await expect(nodes(page)).toHaveCount(4)
  expect(param(page, 'tunmon')).toBeNull()

  // A pair with two links is one line; the panel lists both.
  await page.locator(`[data-testid="topology-link"][data-pair-id="${CORE}<>${LEAF2}"]`).click()
  await expect(page.getByTestId('topology-link-row')).toHaveCount(2)

  // A click on a device centres the map on it.
  await nodeOf(page, LEAF2).click()
  await expect(nodeOf(page, LEAF2)).toHaveAttribute('data-focus', '1')
  expect(param(page, 'tfocus')).toBe(LEAF2)
  await expect(nodes(page)).toHaveCount(4)
  await expect(page.getByTestId('topology-selection-title')).toHaveText('leaf-02')
  await expect(page.getByTestId('topology-whole-summary')).toHaveCount(0)

  // "Whole network" goes back, and the device is picked again.
  await page.getByTestId('topology-focus-default').click()
  expect(param(page, 'tfocus')).toBeNull()
  await expect(page.getByTestId('topology-whole-summary')).toBeVisible()
  await nodeOf(page, LEAF2).click()
  await expect(nodeOf(page, LEAF2)).toHaveAttribute('data-focus', '1')

  // Fewer hops, fewer devices.
  await page.getByTestId('topology-hops').selectOption('1')
  await expect(nodes(page)).toHaveCount(3)
  expect(param(page, 'thops')).toBe('1')

  // Search finds a device that is not in view and centres on it.
  await page.getByTestId('topology-search').fill('leaf-03')
  await expect(page.getByTestId('topology-search-result')).toHaveCount(1)
  await page.getByTestId('topology-search-result').click()
  expect(param(page, 'tfocus')).toBe(LEAF3)
  await expect(nodeOf(page, LEAF3)).toHaveAttribute('data-focus', '1')
  await expect(nodes(page)).toHaveCount(2)

  // Its unmonitored neighbour is drawn on request.
  await page.getByTestId('topology-unmonitored-toggle').click()
  expect(param(page, 'tunmon')).toBe('1')
  await expect(nodeOf(page, SERVER)).toHaveAttribute('data-state', 'unmonitored')
  await expect(nodes(page)).toHaveCount(3)

  // A reload shows the same view.
  await page.reload()
  await expect(nodeOf(page, LEAF3)).toHaveAttribute('data-focus', '1')
  await expect(page.getByTestId('topology-hops')).toHaveValue('1')
  await expect(nodes(page)).toHaveCount(3)

  // Zoom does not change what is drawn.
  await page.getByTestId('topology-zoom-in').click()
  await page.getByTestId('topology-zoom-out').click()
  await page.getByTestId('topology-zoom-reset').click()
  await expect(nodes(page)).toHaveCount(3)

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])

  // Leaving the tab takes the pane's state out of the address.
  await page.getByTestId('tab-alerts').click()
  await expect(page.getByTestId('tab-panel-alerts')).toBeVisible()
  for (const p of ['topo', 'tfocus', 'thops', 'tunmon']) expect(param(page, p)).toBeNull()
})

test('“Open device” leaves the topology for that device', async ({ page }) => {
  await stubDevices(page)
  await stubTopology(page)
  await page.goto(`/?tab=devices&topo=map&tfocus=${LEAF2}`)
  await expect(page.getByTestId('topology-selection-title')).toHaveText('leaf-02')
  await page.getByTestId('topology-open-device').click()
  await expect(page.getByTestId('topology-view')).toHaveCount(0)
  expect(param(page, 'device')).toBe(LEAF2)
  expect(param(page, 'topo')).toBeNull()
  expect(param(page, 'tfocus')).toBeNull()
})

test('a link and a device are picked from the keyboard, and Escape lets go of the link', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubDevices(page)
  await stubTopology(page)
  await page.goto('/?tab=devices&topo=map')
  await expect(page.getByTestId('topology-whole-summary')).toBeVisible()

  // A link is a button that says both ends and both ports.
  const link = page.locator(`[data-testid="topology-link"][data-pair-id="${CORE}<>${LEAF3}"]`)
  await expect(link).toHaveAttribute('tabindex', '0')
  await expect(link).toHaveAttribute('role', 'button')
  await expect(link).toHaveAttribute('aria-label', 'Link between core-01 and leaf-03: Ethernet3 to Ethernet49')
  await expect(link).toHaveAttribute('aria-pressed', 'false')

  // Enter on it shows its details, as a click does.
  await link.focus()
  await expect(link).toBeFocused()
  await page.keyboard.press('Enter')
  await expect(page.getByTestId('topology-selection-title')).toHaveText('core-01 – leaf-03')
  await expect(page.getByTestId('topology-link-row')).toHaveCount(1)
  await expect(link).toHaveAttribute('aria-pressed', 'true')

  // Escape lets go of it; the keyboard stays where it was, and Space
  // picks it again.
  await page.keyboard.press('Escape')
  await expect(page.getByTestId('topology-whole-summary')).toBeVisible()
  await expect(page.getByTestId('topology-link-row')).toHaveCount(0)
  await expect(link).toBeFocused()
  await page.keyboard.press('Space')
  await expect(page.getByTestId('topology-link-row')).toHaveCount(1)
  await page.keyboard.press('Escape')
  await expect(page.getByTestId('topology-link-row')).toHaveCount(0)

  // A device is a button too. Enter centres the map on it, and the
  // keyboard is still on it in the picture drawn around it.
  const leaf = nodeOf(page, LEAF2)
  await expect(leaf).toHaveAttribute('tabindex', '0')
  await expect(leaf).toHaveAttribute('role', 'button')
  await expect(leaf).toHaveAttribute('aria-label', /^leaf-02 .*centre the map on it$/)
  await leaf.focus()
  await page.keyboard.press('Enter')
  await expect(nodeOf(page, LEAF2)).toHaveAttribute('data-focus', '1')
  expect(param(page, 'tfocus')).toBe(LEAF2)
  await expect(nodeOf(page, LEAF2)).toBeFocused()

  // Every device drawn has its name next to it.
  await expect(page.getByTestId('topology-node-label')).toHaveCount(4)
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('a network larger than the map says how many devices it left out', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubDevices(page)
  await stubTopology(page, star(70))
  await page.goto('/?tab=devices&topo=map')
  // The whole network: the hub is drawn, 60 devices in all.
  await expect(nodeOf(page, '198.51.100.1')).toBeVisible()
  await expect(nodes(page)).toHaveCount(60)
  await expect(page.getByTestId('topology-omitted')).toContainText('11 more devices are not drawn')
  await expect(page.getByTestId('topology-whole-devices')).toHaveText('71')
  // Centred on the hub it is the same: 60 drawn, 11 said to be left out.
  await nodeOf(page, '198.51.100.1').click()
  await expect(nodeOf(page, '198.51.100.1')).toHaveAttribute('data-focus', '1')
  await expect(nodes(page)).toHaveCount(60)
  await expect(page.getByTestId('topology-omitted')).toContainText('11 more')
  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('a graph that cannot be loaded is an error, and one with no devices says so', async ({ page }) => {
  await stubDevices(page)
  let failing = true
  await page.route(
    (url) => url.pathname === '/api/topology',
    (route) =>
      failing
        ? route.fulfill({ status: 500, json: { error: 'topology query failed' } })
        : route.fulfill({ json: { generated_at: NOW, nodes: [], edges: [] } }),
  )
  await page.goto('/?tab=devices&topo=map')
  // The request is retried before it is given up on.
  await expect(page.getByTestId('topology-error')).toBeVisible({ timeout: 20_000 })
  await expect(page.getByTestId('topology-svg')).toHaveCount(0)
  await expect(page.getByTestId('topology-empty')).toHaveCount(0)

  failing = false
  await page.reload()
  await expect(page.getByTestId('topology-empty')).toBeVisible()
})

test('a trace from the address lists the hops, the inferred steps, the gap and the caveats', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  await stubDevices(page)
  await stubTopology(page)
  const asked = await stubTrace(page)
  await page.goto(`/?tab=devices&topo=trace&tsrc=${SRC}&tdst=${DST}&tproto=6&tdport=443&window=24h`)

  await expect(page.getByTestId('topology-subtab-trace')).toHaveAttribute('aria-pressed', 'true')
  await expect(page.getByTestId('trace-diagram')).toBeVisible()
  // The flow and the page's time range are what was asked for.
  const q = new URLSearchParams(asked[0])
  expect(q.get('src_addr')).toBe(SRC)
  expect(q.get('dst_addr')).toBe(DST)
  expect(q.get('proto')).toBe('6')
  expect(q.get('dst_port')).toBe('443')
  expect(q.has('src_port')).toBe(false)
  expect(q.get('window')).toBe('24h')
  // The form shows it.
  await expect(page.getByTestId('trace-src')).toHaveValue(SRC)
  await expect(page.getByTestId('trace-dst')).toHaveValue(DST)
  await expect(page.getByTestId('trace-proto')).toHaveValue('tcp')
  await expect(page.getByTestId('trace-dport')).toHaveValue('443')

  // Three devices, one of them a gap; both steps inferred.
  await expect(page.getByTestId('trace-hop')).toHaveCount(3)
  await expect(page.locator('[data-testid="trace-hop"][data-kind="no_flows_seen"]')).toHaveCount(1)
  await expect(page.locator('[data-testid="trace-link"][data-state="inferred"]')).toHaveCount(2)
  await expect(page.getByTestId('trace-ordering')).toHaveAttribute('data-ordering', 'full')
  // One table line per interface pair, one for the gap.
  await expect(page.getByTestId('trace-hop-row')).toHaveCount(4)
  await expect(page.locator('[data-testid="trace-hop-row"][data-kind="no_flows_seen"]')).toHaveCount(1)
  // What a trace cannot tell is always on the page, and so is the
  // range having been cut short.
  await expect(page.getByTestId('trace-caveats')).toContainText('NAT')
  await expect(page.getByTestId('trace-caveats')).toContainText('never added across devices')
  await expect(page.getByTestId('trace-clamped')).toBeVisible()
  await expect(page.getByTestId('trace-truncated')).toHaveCount(0)
  await expect(page.getByTestId('trace-loop')).toHaveCount(0)

  // The other direction, kept in the address, without asking again.
  await expect(page.getByTestId('trace-direction-forward')).toHaveAttribute('aria-pressed', 'true')
  await page.getByTestId('trace-direction-reverse').click()
  await expect(page.getByTestId('trace-direction-reverse')).toHaveAttribute('aria-pressed', 'true')
  expect(param(page, 'tdir')).toBe('rev')
  await expect(page.getByTestId('trace-hop')).toHaveCount(1)
  await expect(page.getByTestId('trace-ordering')).toHaveAttribute('data-ordering', 'none')
  await page.getByTestId('trace-direction-forward').click()
  expect(param(page, 'tdir')).toBeNull()

  // The map marks the path: its three devices and the two links.
  await page.getByTestId('topology-subtab-map').click()
  expect(param(page, 'topo')).toBe('map')
  expect(param(page, 'tsrc')).toBe(SRC)
  await expect(page.locator('[data-testid="topology-node"][data-on-trace="1"]')).toHaveCount(3)
  await expect(page.locator('[data-testid="topology-link"][data-on-trace="1"]')).toHaveCount(2)
  await expect(nodeOf(page, LEAF4)).toHaveAttribute('data-on-trace', '0')
  await page.getByTestId('topology-subtab-trace').click()
  await expect(page.getByTestId('trace-hop')).toHaveCount(3)
  expect(asked).toHaveLength(1)

  // A mistyped address is refused in the page, not sent.
  await page.getByTestId('trace-src').fill('not-an-address')
  await page.getByTestId('trace-apply').click()
  await expect(page.getByTestId('trace-form-error')).toBeVisible()
  expect(param(page, 'tsrc')).toBe(SRC)
  expect(asked).toHaveLength(1)

  // "Run again" is the only thing that reads the records again.
  await page.getByTestId('trace-rerun').click()
  await expect.poll(() => asked.length).toBe(2)

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('in a short window the pane scrolls down to the hop table', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 560 })
  await stubDevices(page)
  await stubTopology(page)
  await stubTrace(page)
  await page.goto(`/?tab=devices&topo=trace&tsrc=${SRC}&tdst=${DST}`)
  const table = page.getByTestId('trace-hops-table')
  await expect(table).toBeAttached()
  await expect(table).not.toBeInViewport()
  // The wheel, not scrollIntoView: a box that cannot be scrolled by
  // the operator can still be scrolled by a script.
  await page.getByTestId('topology-view').hover()
  await page.mouse.wheel(0, 5000)
  await expect(table).toBeInViewport()
})

test('a failed trace is shown as a failure with the server’s reason', async ({ page }) => {
  await stubDevices(page)
  await stubTopology(page)
  await stubTrace(page, { status: 504, json: { error: 'trace took too long; narrow the time range' } })
  await page.goto(`/?tab=devices&topo=trace&tsrc=${SRC}&tdst=${DST}`)
  await expect(page.getByTestId('trace-error')).toContainText('trace took too long')
  await expect(page.getByTestId('trace-empty')).toHaveCount(0)
  await expect(page.getByTestId('trace-diagram')).toHaveCount(0)
  // The caveats stay.
  await expect(page.getByTestId('trace-caveats')).toBeVisible()
})

test('a trace no device reported says so, and without a flow the page asks for one', async ({ page }) => {
  await stubDevices(page)
  await stubTopology(page)
  const none = (direction: string, src: string, dst: string) => ({
    direction,
    src_addr: src,
    dst_addr: dst,
    ordering: 'none',
    ordering_reason: '',
    loop: false,
    hops: [],
    links: [],
  })
  const asked = await stubTrace(page, {
    json: { ...TRACE, clamped: false, directions: [none('forward', SRC, DST), none('reverse', DST, SRC)] },
  })
  await page.goto('/?tab=devices&topo=trace')
  await expect(page.getByTestId('trace-prompt')).toBeVisible()
  await expect(page.getByTestId('trace-caveats')).toBeVisible()
  expect(asked).toHaveLength(0)

  await page.getByTestId('trace-src').fill(SRC)
  await page.getByTestId('trace-dst').fill(DST)
  await page.getByTestId('trace-apply').click()
  expect(param(page, 'tsrc')).toBe(SRC)
  expect(param(page, 'tdst')).toBe(DST)
  await expect(page.getByTestId('trace-empty')).toBeVisible()
  await expect(page.getByTestId('trace-clamped')).toHaveCount(0)
})

function flow() {
  return {
    observed: '2026-12-11T17:59:50.000Z',
    exporter: LEAF2,
    exporter_name: 'leaf-02',
    src_addr: SRC,
    dst_addr: DST,
    src_port: 51515,
    dst_port: 443,
    proto: 6,
    bytes: 1500,
    packets: 3,
    input_ifindex: 10,
    output_ifindex: 49,
    src_as: 0,
    dst_as: 0,
    tcp_flags: 24,
    sampling_rate: 4096,
    source: 'sflow.v5',
  }
}

test('a flow’s drawer goes to the trace with the flow and the time range filled in', async ({ page }) => {
  await stubDevices(page)
  await stubTopology(page)
  const asked = await stubTrace(page)
  await page.route(
    (url) => url.pathname === '/api/flows/list',
    (route) => {
      const sp = new URL(route.request().url()).searchParams
      return route.fulfill({
        json: {
          count: 1,
          flows: [flow()],
          limit: Number(sp.get('limit') ?? 50),
          offset: Number(sp.get('offset') ?? 0),
          sort: sp.get('sort') ?? 'observed',
          dir: sp.get('dir') ?? 'desc',
          window: '6h0m0s',
        },
      })
    },
  )
  await page.goto('/?tab=flows&fs=investigate&proto=6&window=6h')
  await expect(page.getByTestId('investigate-row')).toHaveCount(1, { timeout: 10_000 })
  await page.getByTestId('investigate-inspect').first().click()
  await expect(page.getByTestId('flow-drawer')).toBeVisible()

  await page.getByTestId('flow-drawer-trace').click()
  await expect(page.getByTestId('flow-drawer')).toHaveCount(0)
  await expect(page.getByTestId('tab-panel-devices')).toBeVisible()
  await expect(page.getByTestId('topology-view')).toBeVisible()
  expect(param(page, 'tab')).toBe('devices')
  expect(param(page, 'topo')).toBe('trace')
  expect(param(page, 'tsrc')).toBe(SRC)
  expect(param(page, 'tdst')).toBe(DST)
  expect(param(page, 'tproto')).toBe('6')
  expect(param(page, 'tsport')).toBe('51515')
  expect(param(page, 'tdport')).toBe('443')

  await expect(page.getByTestId('trace-src')).toHaveValue(SRC)
  await expect(page.getByTestId('trace-dst')).toHaveValue(DST)
  await expect(page.getByTestId('trace-hop')).toHaveCount(3)
  const q = new URLSearchParams(asked[0])
  expect(q.get('src_addr')).toBe(SRC)
  expect(q.get('dst_addr')).toBe(DST)
  expect(q.get('src_port')).toBe('51515')
  expect(q.get('dst_port')).toBe('443')
  // The time range came along.
  expect(q.get('window')).toBe('6h')
})
