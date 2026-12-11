import { keepPreviousData, useQuery } from '@tanstack/react-query'
import type { ReactNode } from 'react'
import { api, fmt, isEpoch } from '../api'
import type {
  Alert,
  AlertSummary,
  Device,
  ExporterHealthRow,
  IngestHealth,
  StorageHealth,
  StreamRow,
  Summary,
} from '../api'
import { rangeLabel, rangeSeconds, toApi, useLiveInterval, type TimeRange } from '../timeRange'

// Overview — a glance-and-walk-away system-health dashboard.
//
// Five rails, in priority order for an operator's eye:
//   1. Ingest pipeline (flow rate, volume, lag).
//   2. Exporter freshness (online / silent / offline counts).
//   3. Streams (per-source breakdown — NetFlow / sFlow / gNMI).
//   4. Alerts (open by severity + most recent).
//   5. Storage / retention span (oldest / newest / window size).
//
// No flow rows here — that's deliberate. Live tail and per-flow
// inspection live on the Flows tab. This view answers "is my
// collector healthy and collecting accurate information."

export function Overview({
  range,
  rangeKey,
}: {
  range: TimeRange
  rangeKey: unknown
}) {
  const apiRange = toApi(range)
  const summary = useQuery({
    queryKey: ['summary', rangeKey],
    queryFn: () => api.summary(apiRange),
    refetchInterval: useLiveInterval(2000),
    placeholderData: keepPreviousData,
  })
  const streams = useQuery({
    queryKey: ['health-streams', rangeKey],
    queryFn: () => api.healthStreams(apiRange),
    refetchInterval: useLiveInterval(5000),
    placeholderData: keepPreviousData,
  })
  const devices = useQuery({
    queryKey: ['devices', rangeKey],
    queryFn: () => api.devices(apiRange),
    refetchInterval: useLiveInterval(5000),
    placeholderData: keepPreviousData,
  })
  const alertSummary = useQuery({
    queryKey: ['alerts', 'summary'],
    queryFn: () => api.alertSummary(),
    // Alerts aren't time-windowed; keep polling under a pinned range.
    refetchInterval: 5000,
  })
  const openAlerts = useQuery({
    queryKey: ['alerts', 'list', 'open'],
    queryFn: () => api.alerts('open'),
    refetchInterval: 5000,
  })
  const storage = useQuery({
    queryKey: ['health-storage'],
    queryFn: () => api.healthStorage(),
    refetchInterval: useLiveInterval(5000),
  })
  const exporterHealth = useQuery({
    queryKey: ['health-exporters', rangeKey],
    queryFn: () => api.healthExporters(apiRange),
    refetchInterval: useLiveInterval(10000),
    placeholderData: keepPreviousData,
  })
  // The ingest health endpoint returns 503 when the api service
  // isn't configured with FLOWSCOPE_INGEST_HEALTH_URL. Catch the
  // error so the panel can render a "not configured" empty state
  // instead of erroring at the page level.
  const ingestHealth = useQuery({
    queryKey: ['health-ingest'],
    queryFn: () =>
      api.healthIngest().catch((e: Error) => Promise.reject(e)),
    refetchInterval: useLiveInterval(5000),
    retry: false,
  })

  const deviceList = devices.data?.devices ?? []
  const exporterStatus = classifyExporters(deviceList)
  const enriched = deviceList.filter((d) => d.sys_name).length

  return (
    <div>
      <Banner
        summary={summary.data}
        loading={summary.isLoading}
        error={summary.error as Error | undefined}
        range={range}
      />
      <KpiGrid
        summary={summary.data}
        range={range}
        streams={streams.data?.rows ?? []}
        exporters={exporterStatus}
        enriched={enriched}
        totalDevices={deviceList.length}
        alertSummary={alertSummary.data}
      />
      <div className="border-b border-line">
        <StreamsPanel rows={streams.data?.rows ?? []} loading={streams.isLoading} range={range} />
      </div>
      <div className="border-b border-line">
        <ExportersPanel
          devices={deviceList}
          accuracy={exporterHealth.data?.rows ?? []}
          loading={devices.isLoading || exporterHealth.isLoading}
          status={exporterStatus}
          range={range}
        />
      </div>
      <div className="border-b border-line">
        <IngestPanel
          health={ingestHealth.data}
          loading={ingestHealth.isLoading}
          error={ingestHealth.error as Error | undefined}
        />
      </div>
      <div className="grid grid-cols-1 lg:grid-cols-2 border-b border-line">
        <AlertsPanel
          alerts={openAlerts.data?.alerts ?? []}
          summary={alertSummary.data}
          loading={openAlerts.isLoading}
        />
        <StoragePanel summary={summary.data} range={range} storage={storage.data} />
      </div>
    </div>
  )
}

/* ------------------------------- Banner ------------------------------- */

function Banner({
  summary,
  loading,
  error,
  range,
}: {
  summary?: Summary
  loading: boolean
  error?: Error
  range: TimeRange
}) {
  const winLabel = rangeLabel(range)
  const standfirstKind = range.kind === 'preset' ? `trailing ${winLabel}` : winLabel
  const refreshLabel = range.kind === 'preset' ? 'refresh · 2s' : 'absolute · static'
  return (
    <div className="flex items-stretch border-b border-line bg-surface" data-testid="overview-health-panel">
      <div className="flex-1 p-4 border-r border-line flex flex-col gap-1">
        <div className="flex items-center gap-3 text-[10.5px] uppercase tracking-[0.1em] font-semibold text-dim">
          <span>system health · {standfirstKind}</span>
          <span className="font-mono text-[10px] text-faint normal-case tracking-[0.02em]">
            {refreshLabel}
          </span>
        </div>
        <Standfirst summary={summary} loading={loading} error={error} range={range} />
      </div>
      <div className="flex">
        <BannerCol label="window" value={winLabel} mono />
        <BannerCol
          label="newest"
          value={summary ? fmt.time(summary.newest).slice(11, 19) + 'Z' : '—'}
          mono
        />
        <BannerCol
          label="oldest"
          value={summary ? fmt.time(summary.oldest).slice(11, 19) + 'Z' : '—'}
          mono
        />
      </div>
    </div>
  )
}

function Standfirst({
  summary,
  loading,
  error,
  range,
}: {
  summary?: Summary
  loading: boolean
  error?: Error
  range: TimeRange
}) {
  if (loading) return <p className="text-[14px] text-dim">Connecting…</p>
  if (error) {
    return (
      <p className="text-[14px] text-text leading-[1.5] max-w-[78ch]">
        <span className="text-crit font-semibold">Connection error.</span>{' '}
        <span className="text-dim font-mono text-[11px]">{error.message}</span>
      </p>
    )
  }
  const lead = range.kind === 'preset' ? `Trailing ${rangeLabel(range)}` : rangeLabel(range)
  if (!summary || summary.flows === 0) {
    return (
      <p className="text-[14px] text-text leading-[1.5] max-w-[78ch]">
        Connected to ClickHouse but the <span className="text-accent font-semibold">flows</span> table is empty.
        Drive synthetic traffic with{' '}
        <code className="bg-raise px-1.5 py-0.5 text-[12px] font-mono">
          go run ./cmd/synth -- --target localhost:2055 --rate 5000
        </code>
        {' '}to populate it.
      </p>
    )
  }
  return (
    <p className="text-[14px] text-text leading-[1.5] max-w-[78ch]">
      {lead}: <span className="text-accent font-semibold tabular">{fmt.num(summary.flows)}</span> flows from{' '}
      <span className="text-accent font-semibold tabular">{summary.exporters}</span> exporters carrying{' '}
      <span className="text-accent font-semibold">{fmt.bytes(summary.bytes)}</span> across{' '}
      <span className="text-accent font-semibold tabular">{fmt.num(summary.packets)}</span> packets.{' '}
      <span className="text-ok">Pipeline nominal.</span>
    </p>
  )
}

function BannerCol({
  label,
  value,
  mono,
}: {
  label: string
  value: string
  mono?: boolean
}) {
  return (
    <div className="p-4 min-w-[160px] border-r border-line last:border-r-0 flex flex-col gap-0.5 justify-center">
      <div className="text-[10px] uppercase tracking-[0.1em] text-faint font-semibold">{label}</div>
      <div
        className={`${mono ? 'font-mono' : ''} text-[22px] font-medium tabular leading-[1.1] tracking-[-0.01em] text-text`}
      >
        {value}
      </div>
    </div>
  )
}

/* ------------------------------ KPI grid ------------------------------ */

type Tile = {
  label: string
  value: string
  unit?: string
  state?: 'crit' | 'warn' | 'ok' | 'accent'
  micro?: string[]
  status?: { text: string; tone: 'crit' | 'warn' | 'ok' | 'dim' }
}

// ExporterStatus buckets exporters by their flow freshness. A
// "discovered" exporter is one that SNMP has walked but that hasn't
// produced flow records inside the active time window — distinct from
// "offline" (sent flows before but not lately).
type ExporterStatus = {
  online: number
  silent: number
  offline: number
  discovered: number
}

function KpiGrid({
  summary,
  range,
  streams,
  exporters,
  enriched,
  totalDevices,
  alertSummary,
}: {
  summary?: Summary
  range: TimeRange
  streams: StreamRow[]
  exporters: ExporterStatus
  enriched: number
  totalDevices: number
  alertSummary?: AlertSummary
}) {
  const empty = !summary || summary.flows === 0
  const seconds = Math.max(1, rangeSeconds(range))
  const flowRate = summary ? summary.flows / seconds : 0
  const ingestState =
    empty
      ? undefined
      : flowRate > 1
        ? 'accent'
        : 'warn'
  const exporterTone: Tile['status'] =
    exporters.offline > 0
      ? { text: `${exporters.offline} offline`, tone: 'crit' }
      : exporters.silent > 0
        ? { text: `${exporters.silent} silent`, tone: 'warn' }
        : exporters.online > 0
          ? { text: 'all reporting', tone: 'ok' }
          : exporters.discovered > 0
            ? { text: `${exporters.discovered} no flows`, tone: 'dim' }
            : { text: 'none seen', tone: 'dim' }
  const exporterState: Tile['state'] =
    exporters.offline > 0 ? 'crit' : exporters.silent > 0 ? 'warn' : undefined
  const enrichedPct =
    totalDevices > 0 ? Math.round((enriched / totalDevices) * 100) : 0
  const snmpStatus: Tile['status'] =
    totalDevices === 0
      ? { text: 'no exporters', tone: 'dim' }
      : enriched === 0
        ? { text: 'awaiting first walk', tone: 'warn' }
        : enriched < totalDevices
          ? { text: `${enriched}/${totalDevices} walked`, tone: 'warn' }
          : { text: 'all walked', tone: 'ok' }
  const alertOpen =
    (alertSummary?.open_critical ?? 0) +
    (alertSummary?.open_warning ?? 0) +
    (alertSummary?.open_info ?? 0)
  const alertState: Tile['state'] =
    (alertSummary?.open_critical ?? 0) > 0
      ? 'crit'
      : (alertSummary?.open_warning ?? 0) > 0
        ? 'warn'
        : 'ok'
  const alertStatus: Tile['status'] =
    alertOpen === 0
      ? { text: 'all clear', tone: 'ok' }
      : (alertSummary?.open_critical ?? 0) > 0
        ? { text: `${alertSummary?.open_critical} critical`, tone: 'crit' }
        : { text: `${alertSummary?.open_warning} warning`, tone: 'warn' }

  const tiles: Tile[] = [
    {
      label: 'ingest rate',
      value: summary ? fmt.num(Math.round(flowRate)) : '—',
      unit: 'flows / sec',
      state: ingestState,
      status: empty
        ? { text: 'idle', tone: 'dim' }
        : { text: 'live', tone: 'ok' },
      micro: summary
        ? [
            `${fmt.bytes(summary.bytes)} bytes`,
            `${fmt.num(summary.packets)} packets`,
          ]
        : [],
    },
    {
      label: 'exporters',
      value: fmt.num(
        exporters.online + exporters.silent + exporters.offline + exporters.discovered,
      ),
      unit: 'known',
      state: exporterState,
      status: exporterTone,
      micro: [
        `${exporters.online} online`,
        ...(exporters.silent ? [`${exporters.silent} silent`] : []),
        ...(exporters.offline ? [`${exporters.offline} offline`] : []),
        ...(exporters.discovered ? [`${exporters.discovered} no flows`] : []),
      ],
    },
    {
      label: 'sources',
      value: fmt.num(streams.length),
      unit: 'active',
      state: streams.length === 0 ? 'warn' : undefined,
      status:
        streams.length === 0
          ? { text: 'no streams', tone: 'dim' }
          : { text: 'streaming', tone: 'ok' },
      micro: streams.slice(0, 3).map((s) => s.source),
    },
    {
      label: 'snmp enrichment',
      value: totalDevices > 0 ? `${enrichedPct}%` : '—',
      unit: 'walked',
      state:
        totalDevices > 0 && enriched < totalDevices ? 'warn' : undefined,
      status: snmpStatus,
      micro: totalDevices > 0 ? [`${enriched}/${totalDevices} devices`] : [],
    },
    {
      label: 'open alerts',
      value: fmt.num(alertOpen),
      unit: 'unresolved',
      state: alertState,
      status: alertStatus,
      micro: alertSummary
        ? [
            ...(alertSummary.open_critical
              ? [`${alertSummary.open_critical} crit`]
              : []),
            ...(alertSummary.open_warning
              ? [`${alertSummary.open_warning} warn`]
              : []),
            ...(alertSummary.open_info
              ? [`${alertSummary.open_info} info`]
              : []),
            ...(alertSummary.acknowledged
              ? [`${alertSummary.acknowledged} ack'd`]
              : []),
          ]
        : [],
    },
    {
      label: 'retention',
      value: summary ? rangeSpan(summary) : '—',
      unit: 'flow span in window',
      state: 'ok',
      status: { text: 'clickhouse ok', tone: 'ok' },
    },
  ]
  return (
    <div className="grid grid-cols-2 md:grid-cols-3 lg:grid-cols-6 border-b border-line">
      {tiles.map((t, i) => (
        <Kpi key={i} tile={t} />
      ))}
    </div>
  )
}

function Kpi({ tile }: { tile: Tile }) {
  const wash =
    tile.state === 'crit'
      ? 'bg-crit-wash'
      : tile.state === 'warn'
        ? 'bg-warn-wash'
        : tile.state === 'ok'
          ? 'bg-ok-wash'
          : ''
  const valueColor =
    tile.state === 'crit'
      ? 'text-crit'
      : tile.state === 'warn'
        ? 'text-warn'
        : tile.state === 'ok'
          ? 'text-ok'
          : tile.state === 'accent'
            ? 'text-accent'
            : 'text-text'
  return (
    <div
      className={`relative px-4 py-3.5 border-r border-line last:border-r-0 flex flex-col gap-1.5 min-h-[110px] ${wash}`}
    >
      <div className="flex items-center gap-2">
        <span className="text-[10px] uppercase tracking-[0.1em] text-faint font-semibold">
          {tile.label}
        </span>
        {tile.status && <Status status={tile.status} />}
      </div>
      <div
        className={`font-mono text-[24px] font-medium tabular leading-[1.1] tracking-[-0.02em] ${valueColor}`}
      >
        {tile.value}
        {tile.unit && (
          <span className="text-faint text-[11px] font-mono ml-1.5">{tile.unit}</span>
        )}
      </div>
      {tile.micro && tile.micro.length > 0 && (
        <div className="font-mono text-[11px] text-dim flex gap-2 flex-wrap mt-auto">
          {tile.micro.map((m, i) => (
            <span key={i}>{m}</span>
          ))}
        </div>
      )}
    </div>
  )
}

function Status({ status }: { status: NonNullable<Tile['status']> }) {
  const dotColor =
    status.tone === 'ok'
      ? 'bg-ok'
      : status.tone === 'crit'
        ? 'bg-crit'
        : status.tone === 'warn'
          ? 'bg-warn'
          : 'bg-faint'
  const textColor =
    status.tone === 'ok'
      ? 'text-ok'
      : status.tone === 'crit'
        ? 'text-crit'
        : status.tone === 'warn'
          ? 'text-warn'
          : 'text-faint'
  return (
    <span className="flex items-center gap-1.5">
      <span className={`w-1.5 h-1.5 rounded-full ${dotColor}`} />
      <span className={`text-[10px] uppercase tracking-[0.06em] ${textColor}`}>{status.text}</span>
    </span>
  )
}

/* ----------------------------- Streams panel ---------------------------- */

function StreamsPanel({
  rows,
  loading,
  range,
}: {
  rows: StreamRow[]
  loading: boolean
  range: TimeRange
}) {
  const seconds = Math.max(1, rangeSeconds(range))
  const totalFlows = rows.reduce((a, r) => a + r.flows, 0)
  return (
    <PanelShell
      title="Streams"
      sub={`per source · ${rangeLabel(range)}`}
      right="SOURCE · FLOWS"
    >
      {loading ? (
        <Loading />
      ) : rows.length === 0 ? (
        <Empty>no ingest activity in window</Empty>
      ) : (
        <ul>
          {rows.map((r) => {
            const pct = totalFlows > 0 ? (r.flows / totalFlows) * 100 : 0
            const rate = Math.round(r.flows / seconds)
            return (
              <li
                key={r.source}
                className="px-4 py-2.5 border-b border-line-soft last:border-b-0 hover:bg-surface"
              >
                <div className="flex items-baseline justify-between gap-3">
                  <div className="min-w-0 flex items-baseline gap-2">
                    <span className="w-1.5 h-1.5 rounded-full bg-ok shrink-0" />
                    <span className="font-mono text-[12.5px] text-text">
                      {prettySource(r.source)}
                    </span>
                    <span className="font-mono text-[10.5px] text-faint">
                      {r.exporters} exporter{r.exporters === 1 ? '' : 's'}
                    </span>
                  </div>
                  <div className="font-mono text-[12px] tabular text-text shrink-0 flex gap-3">
                    <span>{fmt.num(rate)}/s</span>
                    <span className="text-dim">{fmt.bytes(r.bytes)}</span>
                  </div>
                </div>
                <div className="mt-1.5 h-px bg-line w-full overflow-hidden">
                  <div
                    className="h-full bg-accent"
                    style={{ width: `${Math.min(100, Math.max(0, pct))}%` }}
                  />
                </div>
              </li>
            )
          })}
        </ul>
      )}
    </PanelShell>
  )
}

function prettySource(s: string): string {
  switch (s) {
    case 'netflow_v5':
      return 'NetFlow v5'
    case 'netflow_v9':
      return 'NetFlow v9'
    case 'ipfix':
      return 'IPFIX'
    case 'sflow':
      return 'sFlow'
    case 'gnmi':
      return 'gNMI'
    default:
      return s
  }
}

/* ---------------------------- Exporters panel --------------------------- */

// ExportersPanel unifies last-seen freshness (one row per exporter) with
// per-(exporter, source) datagram-loss stats from the ingest tracker.
// Each row in the body keys on (exporter, source). Exporters seen in
// flows but without any ingest-tracker snapshots yet get a single row
// with "—" in the source/datagrams/gaps/loss columns so the operator
// still sees they exist and how long since last seen.
function ExportersPanel({
  devices,
  accuracy,
  loading,
  status,
  range,
}: {
  devices: Device[]
  accuracy: ExporterHealthRow[]
  loading: boolean
  status: ExporterStatus
  range: TimeRange
}) {
  const winLabel = rangeLabel(range)
  const worstLoss = accuracy.reduce((m, r) => (r.loss_pct > m ? r.loss_pct : m), 0)
  const lossTone =
    worstLoss >= 5 ? 'text-crit' : worstLoss >= 0.5 ? 'text-warn' : 'text-ok'
  const lossLabel =
    accuracy.length === 0
      ? 'no datagrams'
      : worstLoss >= 5
        ? 'lossy ingest'
        : worstLoss >= 0.5
          ? 'minor loss'
          : 'no loss'
  // Build merged rows. Use accuracy as the primary source so multi-source
  // exporters get one row per source. For exporters present in the device
  // list but missing from accuracy, emit a single "—" row so they still
  // surface their last-seen tone.
  const byExporter = new Map<string, Device>()
  for (const d of devices) byExporter.set(d.exporter, d)
  const covered = new Set<string>()
  type Row = {
    exporter: string
    sys_name: string
    source: string | null
    datagrams: number
    seq_gaps: number
    loss_pct: number
    last_seen: string
  }
  const rows: Row[] = []
  for (const a of accuracy) {
    covered.add(a.exporter)
    const d = byExporter.get(a.exporter)
    rows.push({
      exporter: a.exporter,
      sys_name: a.sys_name || d?.sys_name || '',
      source: a.source,
      datagrams: a.datagrams,
      seq_gaps: a.seq_gaps,
      loss_pct: a.loss_pct,
      last_seen: d?.last_seen ?? a.last_seen,
    })
  }
  for (const d of devices) {
    if (covered.has(d.exporter)) continue
    rows.push({
      exporter: d.exporter,
      sys_name: d.sys_name ?? '',
      source: null,
      datagrams: 0,
      seq_gaps: 0,
      loss_pct: 0,
      last_seen: d.last_seen,
    })
  }
  // Sort: offline first, then silent, then online, then discovered
  // (walked but no flows in window — they go to the bottom because they
  // aren't actively reporting). Within each tier sort by worst loss
  // desc so the noisy ingest gets attention.
  rows.sort((a, b) => {
    const aTier = tierFor(a.last_seen)
    const bTier = tierFor(b.last_seen)
    if (aTier !== bTier) return aTier - bTier
    return b.loss_pct - a.loss_pct
  })
  return (
    <PanelShell
      title="Exporters"
      sub={`freshness · per-source loss · ${winLabel}`}
      right={
        <span className="font-mono text-[10px] tracking-[0.06em] flex gap-3">
          <span className="text-ok">{status.online} online</span>
          {status.silent > 0 && <span className="text-warn">{status.silent} silent</span>}
          {status.offline > 0 && <span className="text-crit">{status.offline} offline</span>}
          {status.discovered > 0 && (
            <span className="text-faint">{status.discovered} no flows</span>
          )}
          <span className={lossTone}>{lossLabel}</span>
        </span>
      }
    >
      {loading ? (
        <Loading />
      ) : rows.length === 0 ? (
        <Empty>no exporters seen in window</Empty>
      ) : (
        <table className="w-full">
          <colgroup>
            <col />
            <col style={{ width: '110px' }} />
            <col style={{ width: '120px' }} />
            <col style={{ width: '100px' }} />
            <col style={{ width: '90px' }} />
            <col style={{ width: '110px' }} />
          </colgroup>
          <thead>
            <tr>
              <th>exporter</th>
              <th>source</th>
              <th className="r">datagrams</th>
              <th className="r">seq gaps</th>
              <th className="r">loss</th>
              <th className="r">last seen</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r, i) => {
              const discovered = isEpoch(r.last_seen)
              const since = secondsSince(r.last_seen)
              const fresh = freshnessTone(since, discovered)
              const tone =
                r.loss_pct >= 5
                  ? 'text-crit'
                  : r.loss_pct >= 0.5
                    ? 'text-warn'
                    : r.source
                      ? 'text-ok'
                      : 'text-faint'
              return (
                <tr key={i} className="hover:bg-surface">
                  <td>
                    <div className="flex items-center gap-2 min-w-0">
                      <span className={`w-1.5 h-1.5 rounded-full shrink-0 ${fresh.dot}`} />
                      <div className="min-w-0 flex-1">
                        <div className="font-mono truncate">
                          {r.sys_name || r.exporter}
                        </div>
                        {r.sys_name && (
                          <div className="font-mono italic text-faint text-[10.5px] truncate">
                            {r.exporter}
                          </div>
                        )}
                      </div>
                    </div>
                  </td>
                  <td className="font-mono text-dim">{r.source ?? '—'}</td>
                  <td className="r n">{r.source ? fmt.num(r.datagrams) : '—'}</td>
                  <td className={`r n ${r.seq_gaps > 0 ? 'text-warn' : 'text-faint'}`}>
                    {r.source ? fmt.num(r.seq_gaps) : '—'}
                  </td>
                  <td className={`r n ${tone}`}>
                    {r.source ? `${r.loss_pct.toFixed(2)}%` : '—'}
                  </td>
                  <td className={`r n tabular ${fresh.text}`}>
                    {discovered ? 'no flows' : formatSince(since)}
                  </td>
                </tr>
              )
            })}
          </tbody>
        </table>
      )}
    </PanelShell>
  )
}

/* ----------------------------- Alerts panel ----------------------------- */

function AlertsPanel({
  alerts,
  summary,
  loading,
}: {
  alerts: Alert[]
  summary?: AlertSummary
  loading: boolean
}) {
  const top = alerts.slice(0, 5)
  const open =
    (summary?.open_critical ?? 0) +
    (summary?.open_warning ?? 0) +
    (summary?.open_info ?? 0)
  return (
    <PanelShell
      title="Open alerts"
      sub={open === 0 ? 'all clear' : `${open} unresolved`}
      right={
        summary && (
          <span className="font-mono text-[10px] tracking-[0.06em] flex gap-3">
            {summary.open_critical > 0 && (
              <span className="text-crit">{summary.open_critical} crit</span>
            )}
            {summary.open_warning > 0 && (
              <span className="text-warn">{summary.open_warning} warn</span>
            )}
            {summary.open_info > 0 && (
              <span className="text-dim">{summary.open_info} info</span>
            )}
            {!summary.open_critical && !summary.open_warning && !summary.open_info && (
              <span className="text-ok">no open alerts</span>
            )}
          </span>
        )
      }
      borderRight
    >
      {loading ? (
        <Loading />
      ) : top.length === 0 ? (
        <Empty>no open alerts · pipeline nominal</Empty>
      ) : (
        <ul>
          {top.map((a) => (
            <li
              key={a.id}
              className="px-4 py-2 border-b border-line-soft last:border-b-0 hover:bg-surface"
            >
              <div className="flex items-baseline gap-2.5">
                <SeverityBadge sev={a.severity} />
                <span className="font-mono text-[12.5px] text-text truncate flex-1">
                  {a.title}
                </span>
                <span className="font-mono text-[10.5px] text-faint shrink-0 tabular">
                  {formatSince(secondsSince(a.opened_at))}
                </span>
              </div>
              <div className="font-mono text-[11px] text-dim truncate ml-[58px]">
                {a.scope_display || a.scope}
              </div>
            </li>
          ))}
        </ul>
      )}
    </PanelShell>
  )
}

function SeverityBadge({ sev }: { sev: Alert['severity'] }) {
  const cls =
    sev === 'critical'
      ? 'text-crit'
      : sev === 'warning'
        ? 'text-warn'
        : 'text-dim'
  return (
    <span
      className={`font-mono text-[10px] uppercase tracking-[0.08em] font-semibold w-[48px] shrink-0 ${cls}`}
    >
      {sev}
    </span>
  )
}

/* ----------------------------- Storage panel ---------------------------- */

/* ----------------------------- Ingest panel ----------------------------- */

// IngestPanel surfaces ingest-side counters fetched from the
// ingest service via /api/health/ingest. Five tiles + two row
// stacks (parse records by source, parse errors by reason). The
// 503 case (api not configured to reach ingest) renders a tight
// empty state with the env-var hint.
function IngestPanel({
  health,
  loading,
  error,
}: {
  health?: IngestHealth
  loading: boolean
  error?: Error
}) {
  const notConfigured = error?.message.includes('503') ?? false
  const totalErrors = health
    ? health.parse_errors_total.reduce((a, p) => a + p.value, 0)
    : 0
  const totalRecords = health
    ? health.parse_records_total.reduce((a, p) => a + p.value, 0)
    : 0
  const errRate = totalRecords > 0 ? (totalErrors / (totalErrors + totalRecords)) * 100 : 0
  const errTone =
    errRate >= 5 ? 'text-crit' : errRate >= 0.5 ? 'text-warn' : 'text-ok'
  const tcMissRate =
    health && health.template_cache.hits + health.template_cache.misses > 0
      ? (health.template_cache.misses /
          (health.template_cache.hits + health.template_cache.misses)) *
        100
      : 0
  const tcTone =
    tcMissRate >= 5 ? 'text-crit' : tcMissRate >= 0.5 ? 'text-warn' : 'text-ok'
  return (
    <PanelShell
      title="Ingest pipeline"
      sub="UDP receive, parse, template cache · since process start"
      right={
        notConfigured ? (
          <span className="font-mono text-[10px] tracking-[0.06em] text-faint">
            NOT CONFIGURED
          </span>
        ) : error ? (
          <span className="font-mono text-[10px] tracking-[0.06em] text-crit">
            FETCH ERROR
          </span>
        ) : (
          <span className={`font-mono text-[10px] tracking-[0.06em] ${errTone}`}>
            {errRate < 0.5 ? 'PARSE OK' : errRate < 5 ? 'PARSE LAGGING' : 'PARSE ERRORS'}
          </span>
        )
      }
    >
      {loading && !health ? (
        <Loading />
      ) : notConfigured ? (
        <div className="px-4 py-5 text-[12px] font-mono text-dim leading-[1.6]">
          Set{' '}
          <code className="bg-raise px-1 text-text">FLOWSCOPE_INGEST_HEALTH_URL</code> on
          the api service to the ingest service's health URL (typical:{' '}
          <code className="bg-raise px-1 text-text">
            http://flowscope-ingest:9100/health/ingest
          </code>
          ) and restart. Until then this panel shows the placeholder you're reading.
        </div>
      ) : error ? (
        <div className="px-4 py-5 text-[12px] font-mono text-crit leading-[1.5]">
          ingest health: {error.message}
        </div>
      ) : health ? (
        <>
          <div className="grid grid-cols-2 md:grid-cols-3 lg:grid-cols-6 border-l border-t border-line-soft">
            <Cell
              k="udp v9/v5/v10"
              v={fmt.num(
                (health.udp_received_total['netflow'] ?? 0),
              )}
            />
            <Cell
              k="udp sflow"
              v={fmt.num(health.udp_received_total['sflow'] ?? 0)}
            />
            <Cell k="records" v={fmt.num(totalRecords)} />
            <Cell
              k="parse errors"
              v={fmt.num(totalErrors)}
              tone={errTone}
            />
            <Cell
              k="template miss"
              v={
                health.template_cache.hits + health.template_cache.misses > 0
                  ? `${tcMissRate.toFixed(2)}%`
                  : '—'
              }
              tone={tcTone}
            />
            <Cell k="ring size" v={fmt.num(Math.round(health.ring_size))} />
          </div>
          <div className="grid grid-cols-1 lg:grid-cols-2 border-t border-line-soft">
            <PairList
              title="Records by source"
              rows={health.parse_records_total}
              borderRight
            />
            <PairList title="Parse errors" rows={health.parse_errors_total} />
          </div>
        </>
      ) : null}
    </PanelShell>
  )
}

function PairList({
  title,
  rows,
  borderRight,
}: {
  title: string
  rows: { protocol: string; label: string; value: number }[]
  borderRight?: boolean
}) {
  const hasRows = rows.some((r) => r.value > 0)
  return (
    <div className={borderRight ? 'lg:border-r lg:border-line-soft' : ''}>
      <div className="px-4 py-2 text-[10.5px] uppercase tracking-[0.1em] text-faint font-semibold border-b border-line-soft">
        {title}
      </div>
      {!hasRows ? (
        <div className="px-4 py-3 text-[12px] font-mono text-dim">
          {title === 'Parse errors' ? 'no errors' : 'no records'}
        </div>
      ) : (
        <ul>
          {rows
            .filter((r) => r.value > 0)
            .map((r, i) => (
              <li
                key={`${r.protocol}_${r.label}_${i}`}
                className="flex items-baseline gap-3 px-4 py-1.5 border-b border-line-soft last:border-b-0"
              >
                <span className="font-mono text-[11.5px] text-text">{r.protocol}</span>
                <span className="font-mono text-[11px] text-dim">{r.label}</span>
                <span className="ml-auto font-mono text-[11.5px] tabular text-text">
                  {fmt.num(r.value)}
                </span>
              </li>
            ))}
        </ul>
      )}
    </div>
  )
}

function StoragePanel({
  summary,
  range,
  storage,
}: {
  summary?: Summary
  range: TimeRange
  storage?: StorageHealth
}) {
  const winLabel = rangeLabel(range)
  const newest = summary ? fmt.time(summary.newest) : '—'
  const oldest = summary ? fmt.time(summary.oldest) : '—'
  const span = summary ? rangeSpan(summary) : '—'
  const lag = storage?.insert_lag_seconds ?? null
  const lagTone =
    lag === null
      ? 'text-dim'
      : lag < 5
        ? 'text-ok'
        : lag < 30
          ? 'text-warn'
          : 'text-crit'
  const rightLabel =
    lag === null
      ? 'CLICKHOUSE …'
      : lag < 5
        ? 'CLICKHOUSE OK'
        : lag < 30
          ? 'INGEST LAGGING'
          : 'STALE'
  return (
    <PanelShell
      title="Storage / retention"
      sub={`flow span across the ${winLabel}`}
      right={
        <span
          className={`font-mono text-[10px] tracking-[0.06em] ${lagTone}`}
        >
          {rightLabel}
        </span>
      }
    >
      <div className="grid grid-cols-3 border-l border-t border-line-soft">
        <Cell
          k="insert lag"
          v={lag === null ? '—' : `${lag.toFixed(1)}s`}
          tone={lagTone}
        />
        <Cell
          k="rows / sec (60s)"
          v={
            storage
              ? `${fmt.num(Math.round(storage.rows_per_sec_recent))}`
              : '—'
          }
        />
        <Cell
          k="rows last 60s"
          v={storage ? fmt.num(storage.rows_last_60s) : '—'}
        />
      </div>
      <div className="grid grid-cols-3 border-l border-line-soft">
        <Cell k="newest" v={newest.slice(0, 19) + 'Z'} />
        <Cell k="oldest" v={oldest.slice(0, 19) + 'Z'} />
        <Cell k="span" v={span} />
      </div>
      <div className="grid grid-cols-3 border-l border-line-soft">
        <Cell
          k="flows rows"
          v={storage ? fmt.num(storage.flows_rows_estimate) : '—'}
        />
        <Cell
          k="counter samples"
          v={storage ? fmt.num(storage.iface_counter_samples_rows_estimate) : '—'}
        />
        <Cell
          k="device inventory"
          v={storage ? fmt.num(storage.device_inventory_rows_estimate) : '—'}
        />
      </div>
      <div className="px-4 py-3 text-[11.5px] text-faint border-t border-line-soft leading-[1.5]">
        Insert lag is the gap between now and the most recent flow row's observed timestamp.
        Rows/sec is computed over the trailing 60s. Per-table row counts come from{' '}
        <code className="bg-raise px-1 font-mono text-text">system.tables.total_rows</code> and
        are estimates on replicated clusters. Batcher queue depth + parser drop counters live on
        the ingest service's <code className="bg-raise px-1 font-mono text-text">/metrics</code>{' '}
        Prometheus endpoint — that signal needs its own ingest-side health endpoint to surface
        here.
      </div>
    </PanelShell>
  )
}

function Cell({ k, v, tone }: { k: string; v: string; tone?: string }) {
  return (
    <div className="px-3 py-2.5 border-r border-b border-line-soft min-w-0 overflow-hidden">
      <div className="text-[10px] uppercase tracking-[0.1em] text-faint font-semibold mb-0.5">
        {k}
      </div>
      <div
        title={v}
        className={`font-mono text-[13px] truncate tabular ${tone ?? 'text-text'}`}
      >
        {v}
      </div>
    </div>
  )
}

/* ----------------------------- Panel chrome ----------------------------- */

function PanelShell({
  title,
  sub,
  right,
  borderRight,
  children,
}: {
  title: string
  sub?: string
  right?: ReactNode
  borderRight?: boolean
  children: ReactNode
}) {
  return (
    <section className={borderRight ? 'lg:border-r lg:border-line' : ''}>
      <div className="flex items-baseline gap-3 px-4 py-3 border-b border-line bg-surface">
        <span className="text-[11px] uppercase tracking-[0.1em] text-dim font-semibold">{title}</span>
        {sub && <span className="font-mono text-[11px] text-faint">{sub}</span>}
        {right && <span className="ml-auto">{right}</span>}
      </div>
      <div>{children}</div>
    </section>
  )
}

function Loading() {
  return <div className="px-4 py-6 text-faint font-mono text-[12px]">loading…</div>
}

function Empty({ children }: { children: ReactNode }) {
  return (
    <div className="px-4 py-8 text-center text-[12px] font-mono text-dim">{children}</div>
  )
}

/* ----------------------------- Helpers ----------------------------- */

function secondsSince(iso: string): number {
  const t = new Date(iso).getTime()
  if (Number.isNaN(t)) return Infinity
  return Math.max(0, (Date.now() - t) / 1000)
}

// tierFor orders rows for the Exporters panel: offline first
// (loudest), then silent, then online, then discovered (SNMP-walked
// but no flow records in the window — at the bottom because they
// aren't actively reporting).
function tierFor(lastSeen: string): number {
  if (isEpoch(lastSeen)) return 3
  const since = secondsSince(lastSeen)
  if (since >= 300) return 0
  if (since >= 60) return 1
  return 2
}

function classifyExporters(devices: Device[]): ExporterStatus {
  let online = 0
  let silent = 0
  let offline = 0
  let discovered = 0
  for (const d of devices) {
    if (isEpoch(d.last_seen)) {
      discovered++
      continue
    }
    const since = secondsSince(d.last_seen)
    if (since < 60) online++
    else if (since < 300) silent++
    else offline++
  }
  return { online, silent, offline, discovered }
}

// freshnessTone maps "seconds since last flow" to a status dot color +
// label tone. Pass discovered=true for SNMP-walked-but-silent rows so
// they render neutral instead of crit.
function freshnessTone(
  since: number,
  discovered = false,
): { dot: string; text: string } {
  if (discovered) return { dot: 'bg-faint', text: 'text-faint' }
  if (since < 60) return { dot: 'bg-ok', text: 'text-faint' }
  if (since < 300) return { dot: 'bg-warn', text: 'text-warn' }
  return { dot: 'bg-crit', text: 'text-crit' }
}

function formatSince(seconds: number): string {
  if (!Number.isFinite(seconds)) return '—'
  if (seconds < 60) return `${Math.floor(seconds)}s ago`
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ago`
  if (seconds < 86400) return `${Math.floor(seconds / 3600)}h ago`
  return `${Math.floor(seconds / 86400)}d ago`
}

function rangeSpan(summary: Summary): string {
  const a = new Date(summary.oldest).getTime()
  const b = new Date(summary.newest).getTime()
  if (!Number.isFinite(a) || !Number.isFinite(b) || b <= a) return '—'
  const sec = (b - a) / 1000
  if (sec < 60) return `${Math.round(sec)}s`
  if (sec < 3600) return `${Math.round(sec / 60)}m`
  if (sec < 86400) return `${(sec / 3600).toFixed(1)}h`
  return `${(sec / 86400).toFixed(1)}d`
}
