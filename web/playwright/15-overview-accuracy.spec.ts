import { expect, test, type Page } from '@playwright/test'
import { recordConsoleErrors } from './helpers'

// Scenario 15: the Overview tells the truth about device state, flow
// retention, unresolved alerts, sequence gaps and ingest drops.
//
// Every response these figures come from is stubbed, so the numbers
// are known on CI's seeded stack and on a box full of real data alike.

// The server's clock in the stubbed answers. Device state and the
// retention figure must be aged against it, not the browser's clock,
// or the exact ages asserted below would not match.
const SERVER_TIME = '2026-12-13T16:00:00Z'
const EPOCH = '1970-01-01T00:00:00Z'

function device(exporter: string, sysName: string, flows: number, lastHeard?: string) {
  return {
    exporter,
    sys_name: sysName,
    sys_location: '',
    flows,
    bytes: flows * 100,
    packets: flows,
    first_seen: flows ? '2026-12-13T15:55:00Z' : EPOCH,
    last_seen: flows ? '2026-12-13T15:59:58Z' : EPOCH,
    iface_count: 0,
    last_walked: '2026-12-13T15:50:00Z',
    ...(lastHeard ? { last_heard: lastHeard } : {}),
  }
}

const DEVICES = [
  device('192.0.2.4', 'busy-switch', 5000, '2026-12-13T15:59:58Z'),
  // Heard from 10 s ago (counter samples), but no flow records in range.
  device('192.0.2.1', 'quiet-switch', 0, '2026-12-13T15:59:50Z'),
  // Last heard from two days ago.
  device('192.0.2.2', 'gone-switch', 0, '2026-12-11T16:00:00Z'),
  // Never heard from: SNMP walks it.
  device('192.0.2.3', 'snmp-switch', 0),
]

function lossRow(exporter: string, sysName: string, seqGaps: number) {
  return {
    exporter,
    sys_name: sysName,
    source: 'sflow',
    datagrams: 8000,
    seq_gaps: seqGaps,
    loss_pct: (seqGaps / (seqGaps + 8000)) * 100,
    last_seen: '2026-12-13T15:59:58Z',
  }
}

function alert(n: number, firstOpenedAt: string | undefined, openedAt: string) {
  return {
    id: `000000000000000${n}`,
    instance_id: 'seed_exporter_silent',
    rule_id: 'exporter_silent',
    severity: 'critical',
    state: 'acknowledged',
    scope: `192.0.2.${n}`,
    scope_display: '',
    group_key: `silent_192.0.2.${n}`,
    title: `exporter 192.0.2.${n} silent`,
    body: '',
    runbook: '',
    actor: 'tester',
    opened_at: openedAt,
    ...(firstOpenedAt ? { first_opened_at: firstOpenedAt } : {}),
    last_active_at: openedAt,
    labels: {},
  }
}

function ingestHealth(kernelDrops: number) {
  return {
    started_at: '2026-12-11T16:00:00Z',
    uptime_seconds: 172800,
    udp_received_total: { sflow: 1_000_000 },
    parse_records_total: [{ protocol: 'sflow.v5', label: 'flow', value: 900_000 }],
    parse_errors_total: [],
    emit_errors_total: {},
    dropped_unauthorized_total: 0,
    template_cache: { hits: 0, misses: 0, size: 0 },
    ring_size: 100,
    listener_up: { sflow: 1 },
    udp_socket_drops_total: { sflow: kernelDrops },
    batch_rows_dropped_total: [],
  }
}

// stubJSON answers every request for pathname. A later stub for the
// same path takes over: Playwright tries the newest route first.
async function stubJSON(page: Page, pathname: string, json: () => unknown) {
  await page.route(
    (url) => url.pathname === pathname,
    (route) => route.fulfill({ json: json() }),
  )
}

test('overview shows device state, retention, unresolved alerts and gaps as they are', async ({ page }) => {
  // Times are asserted in UTC whatever zone the install is set to.
  await stubJSON(page, '/api/config/effective', () => ({
    default_theme: 'system',
    default_time_range: '5m',
    timezone: 'UTC',
  }))
  test.setTimeout(90_000)
  const errors = recordConsoleErrors(page)

  await stubJSON(page, '/api/devices', () => ({
    count: DEVICES.length,
    devices: DEVICES,
    window: '5m0s',
    server_time: SERVER_TIME,
  }))
  // No senders waiting under Discovered.
  await stubJSON(page, '/api/devices/discovered', () => ({
    mode: 'auto',
    state: 'pending',
    rows: [],
    total: 0,
    pending_total: 0,
    ignored_total: 0,
    limit: 100,
    offset: 0,
    server_time: SERVER_TIME,
  }))
  await stubJSON(page, '/api/health/exporters', () => ({
    count: 2,
    rows: [lossRow('192.0.2.4', 'busy-switch', 4), lossRow('192.0.2.1', 'quiet-switch', 0)],
    window: '5m0s',
  }))
  await stubJSON(page, '/api/health/storage', () => ({
    insert_lag_seconds: 1,
    rows_per_sec_recent: 405,
    rows_last_60s: 24300,
    newest_observed: '2026-12-13T15:59:59Z',
    oldest_observed: '2026-12-06T00:00:00Z',
    server_time: SERVER_TIME,
    flows_ttl_days: 7,
    flows_rows_estimate: 668_000_000,
    iface_counter_samples_rows_estimate: 1_000_000,
    device_inventory_rows_estimate: 378_674,
  }))
  // Six alerts, every one acknowledged: none is "open", all are still
  // firing. Alert ages are measured from the browser's clock.
  const ago = (ms: number) => new Date(Date.now() - ms).toISOString()
  const HOUR = 3_600_000
  const alerts = [
    // Re-opened an hour ago, first opened three days ago.
    alert(1, ago(72 * HOUR + 60_000), ago(HOUR + 60_000)),
    // An api that does not say when it first opened.
    alert(2, undefined, ago(2 * HOUR + 60_000)),
    alert(3, ago(3 * HOUR), ago(3 * HOUR)),
    alert(4, ago(4 * HOUR), ago(4 * HOUR)),
    alert(5, ago(5 * HOUR), ago(5 * HOUR)),
    alert(6, ago(6 * HOUR), ago(6 * HOUR)),
  ]
  await stubJSON(page, '/api/alerts/summary', () => ({
    open_critical: 0,
    open_warning: 0,
    open_info: 0,
    acknowledged: alerts.length,
    closed_last_24h: 0,
  }))
  await stubJSON(page, '/api/alerts', () => ({ count: alerts.length, alerts, state: '' }))
  // The first poll reports 100 kernel drops since ingest started, every
  // later one 107: seven happened while the page was watching.
  let ingestPolls = 0
  await stubJSON(page, '/api/health/ingest', () => ingestHealth(ingestPolls++ === 0 ? 100 : 107))

  await page.goto('/')
  await expect(page.getByTestId('overview-health-panel')).toBeVisible()

  // 1. Device state comes from last_heard and the server's clock. A
  // device heard from without flows in range is reporting; one last
  // heard two days ago is down; one never heard from is SNMP only.
  await expect(page.getByTestId('overview-fleet-count-reporting-value')).toHaveText('2')
  await expect(page.getByTestId('overview-fleet-count-down-value')).toHaveText('1')
  await expect(page.getByTestId('overview-fleet-count-snmp_only-value')).toHaveText('1')
  // The down device leads the needs-attention list with its age on
  // the server's clock; the reporting and SNMP-only ones without
  // gaps are not on it.
  const attention = page.getByTestId('overview-attention-row')
  await expect(attention).toHaveCount(2)
  await expect(attention.nth(0).getByTestId('overview-attention-name')).toHaveText('gone-switch')
  await expect(attention.nth(0).getByTestId('overview-attention-reason')).toContainText('down · last heard 2d ago')
  await expect(attention.nth(1).getByTestId('overview-attention-name')).toHaveText('busy-switch')
  const status = page.getByTestId('overview-exporters-status')
  await expect(status).toContainText('2 reporting')
  await expect(status).toContainText('1 down')
  await expect(status).toContainText('1 SNMP only')
  const exportersTile = page.getByTestId('overview-kpi-exporters')
  await expect(exportersTile).toContainText('1 down', { ignoreCase: true })
  await expect(exportersTile).toContainText('2 reporting')

  // 2. The ingest tile is the trailing-60-second rate.
  await expect(page.getByTestId('overview-kpi-ingest')).toContainText('405')

  // 3. Retention is the flow history kept (7 days 16 hours on the
  // server's clock), marked approximate, with the table's TTL.
  const retentionTile = page.getByTestId('overview-kpi-retention')
  await expect(retentionTile).toContainText('about 7.7d')
  await expect(retentionTile).toContainText('TTL 7d')
  await expect(page.getByTestId('overview-storage-history')).toContainText('about 7.7d of 7d TTL')
  await expect(page.getByTestId('overview-storage-oldest')).toContainText('about 2026-12-06 00:00:00 UTC')

  // 4. Acknowledged alerts are unresolved: counted, listed and marked,
  // with the rows the list leaves out counted too.
  const alertsTile = page.getByTestId('overview-kpi-alerts')
  await expect(alertsTile).toContainText('6')
  await expect(alertsTile).toContainText('all acknowledged', { ignoreCase: true })
  await expect(alertsTile).not.toContainText('all clear', { ignoreCase: true })
  const alertsPanel = page.getByTestId('overview-alerts-panel')
  await expect(alertsPanel).toContainText('6 unresolved')
  await expect(alertsPanel).not.toContainText('all clear')
  await expect(page.getByTestId('overview-alert-row')).toHaveCount(5)
  await expect(page.getByTestId('overview-alert-acknowledged')).toHaveCount(5)
  await expect(page.getByTestId('overview-alerts-more')).toContainText('+1 more')

  // 5. Age is since the alert first opened; without that, the newest
  // open is labelled a re-open.
  const ages = page.getByTestId('overview-alert-age')
  await expect(ages.nth(0)).toContainText('opened 3d ago')
  await expect(ages.nth(0)).not.toContainText('re-opened')
  await expect(ages.nth(1)).toContainText('re-opened 2h ago')

  // 6. One exporter shows sequence gaps, so the header does not say
  // "no loss".
  await expect(page.getByTestId('overview-loss-label')).toContainText('gaps on 1 exporter')

  // 7. Drops are the change between polls, with the total underneath.
  const kernelDrops = page.getByTestId('overview-ingest-kernel-drops')
  await expect(kernelDrops).toContainText('+7', { timeout: 20_000 })
  await expect(kernelDrops).toContainText('107 since start')
  await expect(page.getByTestId('overview-parse-badge')).toContainText('PARSE OK')
  // This stubbed ingest is older than the syslog listener and reports
  // nothing about it: "n/a", not a zero that would read as "no loss".
  await expect(page.getByTestId('overview-syslog-received')).toContainText('n/a')
  await expect(page.getByTestId('overview-syslog-malformed')).toContainText('n/a')
  await expect(page.getByTestId('overview-syslog-dropped')).toContainText('n/a')
  await expect(page.getByTestId('overview-syslog-off')).toHaveCount(0)

  // 8. The inventory figure is labelled as rows.
  await expect(page.getByTestId('overview-storage-inventory-rows')).toContainText('inventory rows', {
    ignoreCase: true,
  })

  // With nothing open or acknowledged, and no gaps, the page says so.
  await stubJSON(page, '/api/alerts/summary', () => ({
    open_critical: 0,
    open_warning: 0,
    open_info: 0,
    acknowledged: 0,
    closed_last_24h: 0,
  }))
  await stubJSON(page, '/api/alerts', () => ({ count: 0, alerts: [], state: '' }))
  await stubJSON(page, '/api/health/exporters', () => ({
    count: 2,
    rows: [lossRow('192.0.2.4', 'busy-switch', 0), lossRow('192.0.2.1', 'quiet-switch', 0)],
    window: '5m0s',
  }))
  await expect(alertsPanel).toContainText('all clear', { timeout: 20_000 })
  await expect(alertsTile).toContainText('all clear', { ignoreCase: true })
  await expect(page.getByTestId('overview-alert-row')).toHaveCount(0)
  await expect(page.getByTestId('overview-loss-label')).toContainText('no loss', { timeout: 30_000 })

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

// syslogBlock is the device syslog listener's part of the ingest
// answer. received = parsed + malformed + dropped.
function syslogBlock(noPri: number, rateLimited: number) {
  return {
    received_total: 5000 + noPri + rateLimited + 4,
    parsed_total: 5000,
    malformed_total: { no_pri: noPri, empty: 0 },
    dropped_total: { rate_limited: rateLimited, ignored: 4, unauthorized: 0, sender_table_full: 0 },
    truncated_total: 2,
  }
}

test('overview shows syslog datagrams that were malformed or dropped, apart from the flow figures', async ({ page }) => {
  test.setTimeout(60_000)
  const errors = recordConsoleErrors(page)
  // The first poll reports 10 malformed and 40 rate-limited datagrams
  // since ingest started, every later one 13 and 45.
  let polls = 0
  await stubJSON(page, '/api/health/ingest', () => {
    const first = polls++ === 0
    return {
      ...ingestHealth(0),
      listener_up: { sflow: 1, syslog: 1 },
      dropped_ignored_total: 4,
      syslog: first ? syslogBlock(10, 40) : syslogBlock(13, 45),
    }
  })

  await page.goto('/')
  await expect(page.getByTestId('overview-syslog')).toBeVisible()
  const malformed = page.getByTestId('overview-syslog-malformed')
  await expect(malformed).toContainText('+3', { timeout: 20_000 })
  await expect(malformed).toContainText('13 since start')
  const dropped = page.getByTestId('overview-syslog-dropped')
  await expect(dropped).toContainText('+5')
  await expect(dropped).toContainText('49 since start')
  const received = page.getByTestId('overview-syslog-received')
  await expect(received).toContainText('+8')
  await expect(received).toContainText('5,062 since start')
  // Every reason that has counted anything, and the messages cut short.
  const reasons = page.getByTestId('overview-syslog-reasons')
  await expect(reasons).toContainText('no_pri')
  await expect(reasons).toContainText('rate_limited')
  await expect(reasons).toContainText('ignored')
  await expect(reasons).not.toContainText('sender_table_full')
  await expect(reasons).toContainText('stored, cut at the length cap')
  await expect(page.getByTestId('overview-syslog-off')).toHaveCount(0)
  // Junk on the syslog port is not a flow parse error.
  await expect(page.getByTestId('overview-parse-badge')).toContainText('PARSE OK')
  await expect(page.getByTestId('overview-ingest-parse-errors')).toContainText('+0')

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})

test('overview says when the syslog listener is switched off', async ({ page }) => {
  const errors = recordConsoleErrors(page)
  // An ingest that knows about syslog (it reports the block) but has
  // no syslog listener: FLOWSCOPE_SYSLOG_ADDR=off.
  await stubJSON(page, '/api/health/ingest', () => ({ ...ingestHealth(0), syslog: syslogBlock(0, 0) }))

  await page.goto('/')
  await expect(page.getByTestId('overview-syslog-off')).toContainText('syslog listener is off')
  await expect(page.getByTestId('overview-syslog-received')).toHaveCount(0)
  await expect(page.getByTestId('overview-syslog-malformed')).toHaveCount(0)
  await expect(page.getByTestId('overview-syslog-dropped')).toHaveCount(0)

  expect(errors, `unexpected console errors:\n${errors.join('\n')}`).toEqual([])
})
