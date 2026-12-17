import { describe, expect, it } from 'vitest'
import type { Alert, Device, ExporterHealthRow } from '../api'
import {
  DEFAULT_FLEET_VIEW,
  FLEET_CSV_COLUMNS,
  attentionOrder,
  buildFleetRows,
  countFleetRefinements,
  csvText,
  filterFleet,
  filterUnlisted,
  fleetCSV,
  fleetVendors,
  formatAgo,
  isPlainClick,
  pageCount,
  readFleetView,
  sortFleet,
  unlistedLoss,
  type FleetRow,
  type FleetView,
} from './fleet'

const NOW = Date.parse('2026-12-13T12:00:00Z')
const EPOCH = '1970-01-01T00:00:00Z'

function device(over: Partial<Device> & { exporter: string }): Device {
  return {
    sys_name: '',
    sys_location: '',
    flows: 0,
    bytes: 0,
    packets: 0,
    first_seen: EPOCH,
    last_seen: EPOCH,
    iface_count: 0,
    last_walked: EPOCH,
    ...over,
  }
}

function alert(over: Partial<Alert> & { id: string; exporter: string }): Alert {
  return {
    instance_id: over.id,
    rule_id: 'rule',
    severity: 'warning',
    state: 'opened',
    scope: '',
    scope_display: '',
    group_key: '',
    title: '',
    body: '',
    runbook: '',
    actor: '',
    opened_at: '2026-12-13T11:00:00Z',
    last_active_at: '2026-12-13T11:00:00Z',
    labels: {},
    ...over,
  } as Alert
}

// edge: reporting (heard 60s ago), an Arista that states its model, one
// acknowledged warning, 1% sequence loss.
const edge = device({
  exporter: '192.0.2.1',
  sys_name: 'edge-01',
  sys_location: 'Lab A',
  sys_object_id: '.1.3.6.1.4.1.30065.1.3011.7050.3741',
  sys_descr: 'Arista Networks EOS version 4.31.2F running on an Arista Networks DCS-7050SX3-48YC8',
  flows: 10,
  bytes: 1000,
  packets: 100,
  last_heard: '2026-12-13T11:59:00Z',
  iface_count: 48,
  last_walked: '2026-12-13T11:58:00Z',
})

// core: down (last heard an hour ago), a Cisco, one critical alert.
const core = device({
  exporter: '192.0.2.2',
  sys_name: 'core-02',
  sys_location: 'Lab B',
  sys_object_id: '1.3.6.1.4.1.9.1.2557',
  flows: 50,
  bytes: 5000,
  packets: 500,
  last_heard: '2026-12-13T11:00:00Z',
  iface_count: 24,
  last_walked: '2026-12-13T11:58:00Z',
})

// bare: never heard from and never walked.
const bare = device({ exporter: '192.0.2.3' })

const devices = [edge, core, bare]

const health: ExporterHealthRow[] = [
  { exporter: '192.0.2.1', sys_name: 'edge-01', source: 'sflow', datagrams: 990, seq_gaps: 10, loss_pct: 1, last_seen: '2026-12-13T11:59:00Z' },
  // A sender that is not a listed device.
  { exporter: '198.51.100.9', sys_name: '', source: 'netflow9', datagrams: 50, seq_gaps: 50, loss_pct: 50, last_seen: '2026-12-13T11:59:00Z' },
]

const alerts: Alert[] = [
  alert({ id: 'a1', exporter: '192.0.2.1', severity: 'warning', state: 'acknowledged', title: 'High loss' }),
  alert({ id: 'a2', exporter: '192.0.2.2', severity: 'critical', state: 'opened', title: 'Link down' }),
  // A closed alert counts for nothing.
  alert({ id: 'a3', exporter: '192.0.2.3', severity: 'critical', state: 'closed', title: 'Old' }),
]

const rows = buildFleetRows({ devices, nowMs: NOW, health, alerts, pinned: false })
const addresses = (rs: FleetRow[]) => rs.map((r) => r.device.exporter)
const view = (over: Partial<FleetView>): FleetView => ({ ...DEFAULT_FLEET_VIEW, ...over })

describe('buildFleetRows', () => {
  it('returns one row per device, in the order given', () => {
    expect(addresses(rows)).toEqual(['192.0.2.1', '192.0.2.2', '192.0.2.3'])
  })

  it('judges the state from last_heard against the server clock', () => {
    expect(rows.map((r) => r.state)).toEqual([
      { kind: 'reporting', since: 60 },
      { kind: 'down', since: 3600 },
      { kind: 'snmp_only' },
    ])
  })

  it('names vendor and model from the SNMP walk', () => {
    expect(rows.map((r) => [r.vendor, r.model])).toEqual([
      ['Arista', 'DCS-7050SX3-48YC8'],
      ['Cisco', 'Catalyst 9300'],
      ['', ''],
    ])
  })

  it('joins loss and unresolved alerts by address', () => {
    expect(rows[0].loss).toEqual({
      datagrams: 990,
      seq_gaps: 10,
      loss_pct: 1,
      sources: [{ source: 'sflow', datagrams: 990, seq_gaps: 10, loss_pct: 1 }],
    })
    expect(rows[1].loss).toBeNull()
    expect(rows[0].alerts?.total).toBe(1)
    expect(rows[1].alerts?.worst.id).toBe('a2')
    expect(rows[2].alerts).toBeNull()
  })

  it('says why a device needs attention, worst reason first', () => {
    expect(rows[0].reasons).toEqual([
      { kind: 'alerts', text: 'warning alert · High loss' },
      { kind: 'loss', text: 'loss 1.00% · 10 sequence gaps' },
    ])
    expect(rows[1].reasons).toEqual([
      { kind: 'down', text: 'down · last heard 1h ago' },
      { kind: 'alerts', text: 'critical alert · Link down' },
    ])
    expect(rows[2].reasons).toEqual([])
  })

  it('leaves figures that were not loaded undefined, not empty', () => {
    const unloaded = buildFleetRows({ devices, nowMs: NOW, health: undefined, alerts: undefined, pinned: false })
    expect(unloaded.map((r) => r.loss)).toEqual([undefined, undefined, undefined])
    expect(unloaded.map((r) => r.alerts)).toEqual([undefined, undefined, undefined])
    expect(unloaded[0].reasons).toEqual([])
  })

  it('counts several alerts on one device by severity', () => {
    const many = buildFleetRows({
      devices: [edge],
      nowMs: NOW,
      health: [],
      alerts: [
        alert({ id: 'b1', exporter: '192.0.2.1', severity: 'warning', opened_at: '2026-12-13T10:00:00Z' }),
        alert({ id: 'b2', exporter: '192.0.2.1', severity: 'critical', opened_at: '2026-12-13T09:00:00Z' }),
        alert({ id: 'b3', exporter: '192.0.2.1', severity: 'critical', opened_at: '2026-12-13T11:00:00Z' }),
      ],
      pinned: false,
    })
    expect(many[0].alerts?.bySeverity).toEqual({ critical: 2, warning: 1, info: 0 })
    // The most severe, and the newest of those.
    expect(many[0].alerts?.worst.id).toBe('b3')
    expect(many[0].reasons).toEqual([{ kind: 'alerts', text: '3 alerts · 2 critical · 1 warning' }])
  })
})

describe('formatAgo', () => {
  it('writes an age in the largest whole unit', () => {
    expect(formatAgo(42.9)).toBe('42s ago')
    expect(formatAgo(60)).toBe('1m ago')
    expect(formatAgo(3599)).toBe('59m ago')
    expect(formatAgo(3600)).toBe('1h ago')
    expect(formatAgo(86400 * 2)).toBe('2d ago')
    expect(formatAgo(NaN)).toBe('—')
  })
})

describe('filterFleet', () => {
  it('keeps every row with the default view', () => {
    expect(filterFleet(rows, DEFAULT_FLEET_VIEW)).toHaveLength(3)
  })

  it('matches text against name, address, location, vendor and model, ignoring case', () => {
    expect(addresses(filterFleet(rows, view({ q: 'EDGE' })))).toEqual(['192.0.2.1'])
    expect(addresses(filterFleet(rows, view({ q: '0.2.3' })))).toEqual(['192.0.2.3'])
    expect(addresses(filterFleet(rows, view({ q: ' lab b ' })))).toEqual(['192.0.2.2'])
    expect(addresses(filterFleet(rows, view({ q: 'arista' })))).toEqual(['192.0.2.1'])
    expect(addresses(filterFleet(rows, view({ q: 'catalyst' })))).toEqual(['192.0.2.2'])
    expect(filterFleet(rows, view({ q: 'no such device' }))).toEqual([])
  })

  it('filters by state', () => {
    expect(addresses(filterFleet(rows, view({ state: 'reporting' })))).toEqual(['192.0.2.1'])
    expect(addresses(filterFleet(rows, view({ state: 'down' })))).toEqual(['192.0.2.2'])
    expect(addresses(filterFleet(rows, view({ state: 'snmp_only' })))).toEqual(['192.0.2.3'])
  })

  it('filters by vendor, with devices of no known vendor as "unknown"', () => {
    expect(addresses(filterFleet(rows, view({ vendor: 'Cisco' })))).toEqual(['192.0.2.2'])
    expect(addresses(filterFleet(rows, view({ vendor: 'unknown' })))).toEqual(['192.0.2.3'])
  })

  it('filters to alerting, losing or attention-needing devices', () => {
    expect(addresses(filterFleet(rows, view({ alerting: true })))).toEqual(['192.0.2.1', '192.0.2.2'])
    expect(addresses(filterFleet(rows, view({ loss: true })))).toEqual(['192.0.2.1'])
    expect(addresses(filterFleet(rows, view({ attention: true })))).toEqual(['192.0.2.1', '192.0.2.2'])
  })

  it('applies every filter at once', () => {
    expect(filterFleet(rows, view({ alerting: true, state: 'down', q: 'edge' }))).toEqual([])
    expect(addresses(filterFleet(rows, view({ alerting: true, state: 'down', q: 'core' })))).toEqual(['192.0.2.2'])
  })
})

describe('countFleetRefinements', () => {
  it('counts the devices each refinement matches on its own', () => {
    // edge and core have an unresolved alert; edge alone has sequence
    // gaps; core is down as well. bare is none of these.
    expect(countFleetRefinements(rows)).toEqual({ alerting: 2, loss: 1, attention: 2 })
    expect(countFleetRefinements(rows).alerting).toBe(filterFleet(rows, view({ alerting: true })).length)
    expect(countFleetRefinements(rows).loss).toBe(filterFleet(rows, view({ loss: true })).length)
    expect(countFleetRefinements(rows).attention).toBe(filterFleet(rows, view({ attention: true })).length)
  })

  it('is zero for no devices', () => {
    expect(countFleetRefinements([])).toEqual({ alerting: 0, loss: 0, attention: 0 })
  })

  it('does not count from figures that were not loaded', () => {
    const unloaded = buildFleetRows({ devices, nowMs: NOW, health: undefined, alerts: undefined, pinned: false })
    expect(countFleetRefinements(unloaded)).toEqual({ alerting: null, loss: null, attention: null })
    // Loss loaded, alerts not: the loss count stands; the attention
    // count would miss the alerting devices, so it is not given.
    const noAlerts = buildFleetRows({ devices, nowMs: NOW, health, alerts: undefined, pinned: false })
    expect(countFleetRefinements(noAlerts)).toEqual({ alerting: null, loss: 1, attention: null })
    const noLoss = buildFleetRows({ devices, nowMs: NOW, health: undefined, alerts, pinned: false })
    expect(countFleetRefinements(noLoss)).toEqual({ alerting: 2, loss: null, attention: null })
  })
})

describe('fleetVendors', () => {
  it('counts devices per vendor, the unknown ones last', () => {
    expect(fleetVendors(rows)).toEqual([
      { vendor: 'Arista', count: 1 },
      { vendor: 'Cisco', count: 1 },
      { vendor: 'unknown', count: 1 },
    ])
  })
})

describe('sortFleet', () => {
  it('by default lists devices by name, whatever order they came in', () => {
    const byName = addresses(sortFleet(rows, 'name', 'asc'))
    expect(addresses(sortFleet(rows, null, 'desc'))).toEqual(byName)
    expect(addresses(sortFleet([...rows].reverse(), null, 'desc'))).toEqual(byName)
    expect(addresses(sortFleet(rows, null, 'asc'))).toEqual(byName)
  })

  it('narrowed to the devices that need attention it is worst first: down, then alerting, then the rest', () => {
    expect(addresses(sortFleet(rows, null, 'desc', true))).toEqual(['192.0.2.2', '192.0.2.1', '192.0.2.3'])
    expect(addresses(attentionOrder(rows))).toEqual(['192.0.2.2', '192.0.2.1'])
  })

  it('sorts text both ways, rows with no value last either way', () => {
    expect(addresses(sortFleet(rows, 'name', 'asc'))).toEqual(['192.0.2.2', '192.0.2.1', '192.0.2.3'])
    expect(addresses(sortFleet(rows, 'name', 'desc'))).toEqual(['192.0.2.1', '192.0.2.2', '192.0.2.3'])
  })

  it('sorts numbers both ways', () => {
    expect(addresses(sortFleet(rows, 'bytes', 'desc'))).toEqual(['192.0.2.2', '192.0.2.1', '192.0.2.3'])
    expect(addresses(sortFleet(rows, 'bytes', 'asc'))).toEqual(['192.0.2.3', '192.0.2.1', '192.0.2.2'])
  })

  it('sorts state ascending as down, reporting, SNMP only', () => {
    expect(addresses(sortFleet(rows, 'state', 'asc'))).toEqual(['192.0.2.2', '192.0.2.1', '192.0.2.3'])
  })

  it('sorts devices with no loss figure last', () => {
    // core and bare have none (null): they keep their order after edge.
    expect(addresses(sortFleet(rows, 'loss', 'desc'))).toEqual(['192.0.2.1', '192.0.2.2', '192.0.2.3'])
    expect(addresses(sortFleet(rows, 'loss', 'asc'))).toEqual(['192.0.2.1', '192.0.2.2', '192.0.2.3'])
  })

  it('sorts addresses numerically', () => {
    const two = buildFleetRows({
      devices: [device({ exporter: '192.0.2.10' }), device({ exporter: '192.0.2.9' })],
      nowMs: NOW,
      health: [],
      alerts: [],
      pinned: false,
    })
    expect(addresses(sortFleet(two, 'address', 'asc'))).toEqual(['192.0.2.9', '192.0.2.10'])
  })

  it('does not reorder the rows it was given', () => {
    sortFleet(rows, 'bytes', 'desc')
    expect(addresses(rows)).toEqual(['192.0.2.1', '192.0.2.2', '192.0.2.3'])
  })
})

describe('pageCount', () => {
  it('is at least one page, 50 rows to a page', () => {
    expect(pageCount(0)).toBe(1)
    expect(pageCount(50)).toBe(1)
    expect(pageCount(51)).toBe(2)
  })
})

describe('readFleetView', () => {
  it('is the default view for an empty query', () => {
    expect(readFleetView('')).toEqual(DEFAULT_FLEET_VIEW)
  })

  it('reads every parameter', () => {
    expect(
      readFleetView('?dq=edge&dstate=down&dvendor=Cisco&dalerting=1&dloss=1&dattention=1&dsort=name&ddir=desc&dpage=3'),
    ).toEqual({
      q: 'edge',
      state: 'down',
      vendor: 'Cisco',
      alerting: true,
      loss: true,
      attention: true,
      sort: 'name',
      dir: 'desc',
      page: 3,
    })
  })

  it('sorts a column its own first way when no direction is given', () => {
    expect(readFleetView('?dsort=name').dir).toBe('asc')
    expect(readFleetView('?dsort=bytes').dir).toBe('desc')
  })

  it('ignores values it does not know', () => {
    expect(readFleetView('?dstate=broken&dsort=nope&ddir=sideways&dpage=0&dalerting=yes')).toEqual(DEFAULT_FLEET_VIEW)
    expect(readFleetView('?dpage=1.5').page).toBe(1)
  })
})

describe('unlistedLoss and filterUnlisted', () => {
  const unlisted = unlistedLoss(devices, health)

  it('returns the loss of senders that are not listed devices', () => {
    expect(unlisted).toEqual([
      {
        exporter: '198.51.100.9',
        loss: {
          datagrams: 50,
          seq_gaps: 50,
          loss_pct: 50,
          sources: [{ source: 'netflow9', datagrams: 50, seq_gaps: 50, loss_pct: 50 }],
        },
      },
    ])
  })

  it('matches the text filter by address, and no state, vendor or alert filter', () => {
    expect(filterUnlisted(unlisted, DEFAULT_FLEET_VIEW)).toHaveLength(1)
    expect(filterUnlisted(unlisted, view({ q: '198.51' }))).toHaveLength(1)
    expect(filterUnlisted(unlisted, view({ loss: true }))).toHaveLength(1)
    expect(filterUnlisted(unlisted, view({ q: '192.0.2' }))).toEqual([])
    expect(filterUnlisted(unlisted, view({ state: 'down' }))).toEqual([])
    expect(filterUnlisted(unlisted, view({ vendor: 'Cisco' }))).toEqual([])
    expect(filterUnlisted(unlisted, view({ alerting: true }))).toEqual([])
  })
})

describe('csvText', () => {
  it('leaves ordinary text alone', () => {
    expect(csvText('edge-01')).toBe('edge-01')
    expect(csvText('Lab A, row 3')).toBe('Lab A, row 3')
  })

  it('puts an apostrophe before text a spreadsheet would read as a formula', () => {
    expect(csvText('=SUM(A1)')).toBe("'=SUM(A1)")
    expect(csvText('+1')).toBe("'+1")
    expect(csvText('-1')).toBe("'-1")
    expect(csvText('@cmd')).toBe("'@cmd")
    expect(csvText('  =1+1')).toBe("'  =1+1")
  })

  it('does not treat such a character later in the text as a formula', () => {
    expect(csvText('a=b')).toBe('a=b')
  })

  it('drops control characters and turns a semicolon into a comma', () => {
    expect(csvText('a\tb\r\nc\x7fd')).toBe('abcd')
    expect(csvText('a;b')).toBe('a,b')
    expect(csvText('\t=1')).toBe("'=1")
  })
})

describe('fleetCSV', () => {
  const HEADER =
    'name,address,location,vendor,model,state,last_heard,flows,bytes,packets,interfaces,' +
    'loss_pct,seq_gaps,datagrams,loss_by_source,open_alerts,worst_alert_severity,last_snmp_walk'

  it('has a header naming every column', () => {
    expect(FLEET_CSV_COLUMNS.join(',')).toBe(HEADER)
    expect(fleetCSV([])).toBe(HEADER + '\r\n')
  })

  it('writes one CRLF-ended row per device, times in UTC', () => {
    expect(fleetCSV(rows).split('\r\n')).toEqual([
      HEADER,
      'edge-01,192.0.2.1,Lab A,Arista,DCS-7050SX3-48YC8,reporting,2026-12-13T11:59:00.000Z,10,1000,100,48,' +
        '1.0000,10,990,sflow 1.00% (10 gaps / 990 datagrams),1,warning,2026-12-13T11:58:00.000Z',
      'core-02,192.0.2.2,Lab B,Cisco,Catalyst 9300,down,2026-12-13T11:00:00.000Z,50,5000,500,24,' +
        ',,,,1,critical,2026-12-13T11:58:00.000Z',
      ',192.0.2.3,,,,SNMP only,,0,0,0,0,,,,,0,,',
      '',
    ])
  })

  it('leaves figures that were not loaded empty, never zero', () => {
    const unloaded = buildFleetRows({ devices: [bare], nowMs: NOW, health: undefined, alerts: undefined, pinned: false })
    expect(fleetCSV(unloaded).split('\r\n')[1]).toBe(',192.0.2.3,,,,SNMP only,,0,0,0,0,,,,,,,')
  })

  it('quotes a cell with a comma, a quote or a line end, doubling the quotes', () => {
    const tricky = buildFleetRows({
      devices: [device({ exporter: '192.0.2.4', sys_name: 'edge "west", spare', sys_location: '=HYPERLINK("x")' })],
      nowMs: NOW,
      health: [],
      alerts: [],
      pinned: false,
    })
    expect(fleetCSV(tricky).split('\r\n')[1]).toBe(
      '"edge ""west"", spare",192.0.2.4,"\'=HYPERLINK(""x"")",,,SNMP only,,0,0,0,0,,,,,0,,',
    )
  })

  it('adds a row per unlisted sender with its address, what it is and its loss', () => {
    const csv = fleetCSV([], unlistedLoss(devices, health))
    expect(csv.split('\r\n')[1]).toBe(
      ',198.51.100.9,,,,not listed as a device,,,,,,50.0000,50,50,netflow9 50.00% (50 gaps / 50 datagrams),,,',
    )
  })
})

describe('isPlainClick', () => {
  const click = { button: 0, metaKey: false, ctrlKey: false, shiftKey: false, altKey: false }

  it('holds for an unmodified left click only', () => {
    expect(isPlainClick(click)).toBe(true)
    expect(isPlainClick({ ...click, button: 1 })).toBe(false)
    expect(isPlainClick({ ...click, metaKey: true })).toBe(false)
    expect(isPlainClick({ ...click, ctrlKey: true })).toBe(false)
    expect(isPlainClick({ ...click, shiftKey: true })).toBe(false)
    expect(isPlainClick({ ...click, altKey: true })).toBe(false)
  })
})
