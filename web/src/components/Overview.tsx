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
import {
  freshnessRefMs,
  rangeLabel,
  rangeSeconds,
  toApi,
  useLiveInterval,
  type TimeRange,
} from '../timeRange'
import { DataTable, Th, useTableSort, type SortColumns } from './sortable'

/* --------------------------- Storage health --------------------------- */

// useStorageHealth is the single /api/health/storage query. The
// Overview (storage panel, retention tile, standfirst) and the top
// strip's "ch lag" all read it through this hook, so they share one
// cache entry and can never disagree. Each caller sets how often it
// needs fresh data: the Overview polls every 5s, the strip (mounted on
// every tab) every 15s, and the shared entry refreshes at least as
// often as the fastest interval currently mounted.
export function useStorageHealth(intervalMs = 5000) {
  return useQuery({
    queryKey: ['health-storage'],
    queryFn: () => api.healthStorage(),
    refetchInterval: useLiveInterval(intervalMs),
  })
}

export type Tone = 'ok' | 'warn' | 'crit' | 'dim'

export const TONE_TEXT: Record<Tone, string> = {
  ok: 'text-ok',
  warn: 'text-warn',
  crit: 'text-crit',
  dim: 'text-dim',
}

// StorageStatus is the one classification of /api/health/storage that
// every surface maps to its own copy. 'empty' = newest_observed at the
// epoch, i.e. the flows table holds no rows at all (a feed that stopped
// days ago still reports its real newest row, and so a real lag);
// insert_lag_seconds is meaningless then (≈ now − 1970).
export type StorageStatus =
  | { kind: 'error'; error: Error }
  | { kind: 'unknown' }
  | { kind: 'empty' }
  | { kind: 'lag'; seconds: number; tone: 'ok' | 'warn' | 'crit' }

export function classifyStorage(
  storage: StorageHealth | undefined,
  error: Error | null,
): StorageStatus {
  if (error) return { kind: 'error', error }
  if (!storage) return { kind: 'unknown' }
  if (isEpoch(storage.newest_observed)) return { kind: 'empty' }
  const s = Math.max(0, storage.insert_lag_seconds)
  return { kind: 'lag', seconds: s, tone: s < 5 ? 'ok' : s < 30 ? 'warn' : 'crit' }
}

// fmtLag renders an insert lag compactly ("<1s", "12s", "4m", "3h").
// precise keeps one decimal under a minute for the Storage panel.
export function fmtLag(seconds: number, precise = false): string {
  if (precise && seconds < 60) return `${seconds.toFixed(1)}s`
  if (seconds < 1) return '<1s'
  if (seconds < 60) return `${Math.round(seconds)}s`
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m`
  return `${Math.floor(seconds / 3600)}h`
}

// ingestNotConfigured: /api/health/ingest answers 503 when the api
// service has no FLOWSCOPE_INGEST_HEALTH_URL — a deployment choice,
// not a failure.
function ingestNotConfigured(error: Error | null | undefined): boolean {
  return error?.message.includes('503') ?? false
}

// parseErrorRate is parse errors as a % of all parse attempts since
// the ingest process started (same figure the Ingest panel shows).
// Guarded on attempts, not on successes: a listener that has only ever
// received garbage is 100% errors, not 0%.
function parseErrorRate(health: IngestHealth): number {
  const errors = health.parse_errors_total.reduce((a, p) => a + p.value, 0)
  const records = health.parse_records_total.reduce((a, p) => a + p.value, 0)
  const attempts = errors + records
  return attempts > 0 ? (errors / attempts) * 100 : 0
}

// pipelineHealth is the standfirst's closing verdict. It only claims
// "nominal" when ClickHouse insert lag is low AND ingest reports every
// listener up and a low parse-error rate; unknown or failed inputs are
// said out loud.
function pipelineHealth(
  storage: StorageStatus,
  ingest: IngestHealth | undefined,
  ingestError: Error | null,
): { text: string; tone: Tone } {
  switch (storage.kind) {
    case 'error':
      return { text: 'Storage health unavailable.', tone: 'crit' }
    case 'unknown':
      return { text: 'Checking pipeline health…', tone: 'dim' }
    case 'empty':
      return { text: 'No flow rows written in the last 24h.', tone: 'crit' }
  }
  if (storage.tone === 'crit') {
    return { text: `Ingest stale: newest row is ${fmtLag(storage.seconds)} old.`, tone: 'crit' }
  }
  if (storage.tone === 'warn') {
    return { text: `Ingest lagging: ${fmtLag(storage.seconds)} insert lag.`, tone: 'warn' }
  }
  if (ingestError) {
    return ingestNotConfigured(ingestError)
      ? { text: 'Storage nominal; ingest health not configured.', tone: 'ok' }
      : { text: 'Storage nominal; ingest health unavailable.', tone: 'warn' }
  }
  if (!ingest) return { text: 'Storage nominal; checking ingest…', tone: 'dim' }
  // listener_up is a current state (unlike the cumulative drop
  // counters, which stay on their tiles), so it belongs in the verdict.
  const down = Object.entries(ingest.listener_up ?? {})
    .filter(([, up]) => up === 0)
    .map(([name]) => name)
  if (down.length > 0) {
    return { text: `Storage nominal; ingest listener down (${down.join(', ')}).`, tone: 'crit' }
  }
  const rate = parseErrorRate(ingest)
  if (rate >= 5) return { text: 'Storage nominal; parse errors elevated.', tone: 'crit' }
  if (rate >= 0.5) return { text: 'Storage nominal; some parse errors.', tone: 'warn' }
  return { text: 'Pipeline nominal.', tone: 'ok' }
}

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
  const storage = useStorageHealth()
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
  // Freshness is measured against the range end when the range is
  // pinned, so a past window doesn't read as all-offline.
  const refMs = freshnessRefMs(range)
  const exporterStatus = classifyExporters(deviceList, refMs)
  const enriched = deviceList.filter((d) => d.sys_name).length
  const storageStatus = classifyStorage(storage.data, storage.error)
  const health = pipelineHealth(storageStatus, ingestHealth.data, ingestHealth.error)
  // A failed summary refetch keeps the last good data in the cache;
  // don't present it as current next to the error.
  const summaryData = summary.error ? undefined : summary.data

  return (
    <div>
      <Banner
        summary={summaryData}
        loading={summary.isLoading}
        error={summary.error}
        range={range}
        health={health}
        storage={storageStatus}
      />
      <KpiGrid
        summary={summary.data}
        summaryError={summary.error}
        range={range}
        streams={streams.data?.rows ?? []}
        streamsLoading={streams.isLoading}
        streamsError={streams.error}
        exporters={exporterStatus}
        enriched={enriched}
        totalDevices={deviceList.length}
        devicesLoading={devices.isLoading}
        devicesError={devices.error}
        alertSummary={alertSummary.data}
        alertsError={alertSummary.error}
        storage={storageStatus}
      />
      <div className="border-b border-line">
        <StreamsPanel
          rows={streams.data?.rows ?? []}
          loading={streams.isLoading}
          error={streams.error}
          range={range}
        />
      </div>
      <div className="border-b border-line">
        <ExportersPanel
          devices={deviceList}
          accuracy={exporterHealth.data?.rows ?? []}
          loading={devices.isLoading || exporterHealth.isLoading}
          devicesError={devices.error}
          accuracyError={exporterHealth.error}
          status={exporterStatus}
          range={range}
          refMs={refMs}
        />
      </div>
      <div className="border-b border-line">
        <IngestPanel
          health={ingestHealth.data}
          loading={ingestHealth.isLoading}
          error={ingestHealth.error}
        />
      </div>
      <div className="grid grid-cols-1 lg:grid-cols-2 border-b border-line">
        <AlertsPanel
          alerts={openAlerts.data?.alerts ?? []}
          summary={alertSummary.data}
          loading={openAlerts.isLoading}
          error={openAlerts.error}
          summaryError={alertSummary.error}
        />
        <StoragePanel
          summary={summaryData}
          range={range}
          storage={storage.data}
          status={storageStatus}
        />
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
  health,
  storage,
}: {
  summary?: Summary
  loading: boolean
  error: Error | null
  range: TimeRange
  health: { text: string; tone: Tone }
  storage: StorageStatus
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
        <Standfirst
          summary={summary}
          loading={loading}
          error={error}
          range={range}
          health={health}
          storage={storage}
        />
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
  health,
  storage,
}: {
  summary?: Summary
  loading: boolean
  error: Error | null
  range: TimeRange
  health: { text: string; tone: Tone }
  storage: StorageStatus
}) {
  // The error check comes first: the caller drops summary when the
  // query has failed, so "no summary" would otherwise hide the error.
  if (error) {
    return (
      <p className="text-[14px] text-text leading-[1.5] max-w-[78ch]">
        <span className="text-crit font-semibold">Connection error.</span>{' '}
        <span className="text-dim font-mono text-[11px]">{error.message}</span>
      </p>
    )
  }
  // No summary without loading or an error means the query is paused
  // (browser offline) or hasn't started: nothing to report yet.
  if (loading || !summary) return <p className="text-[14px] text-dim">Connecting…</p>
  const lead = range.kind === 'preset' ? `Trailing ${rangeLabel(range)}` : rangeLabel(range)
  // Only an empty flows table (storage health, not this window's
  // count) gets the "empty" copy. A window with no flows — a stopped
  // feed, a pinned range before the first row — says so and keeps the
  // pipeline verdict, which is what explains why it's empty.
  if (summary.flows === 0 && storage.kind === 'empty') {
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
  if (summary.flows === 0) {
    return (
      <p className="text-[14px] text-text leading-[1.5] max-w-[78ch]">
        {lead}: no flows in this window.{' '}
        <span className={TONE_TEXT[health.tone]}>{health.text}</span>
      </p>
    )
  }
  return (
    <p className="text-[14px] text-text leading-[1.5] max-w-[78ch]">
      {lead}: <span className="text-accent font-semibold tabular">{fmt.num(summary.flows)}</span> flows from{' '}
      <span className="text-accent font-semibold tabular">{summary.exporters}</span> exporters carrying{' '}
      <span className="text-accent font-semibold">{fmt.bytes(summary.bytes)}</span> across{' '}
      <span className="text-accent font-semibold tabular">{fmt.num(summary.packets)}</span> packets.{' '}
      <span className={TONE_TEXT[health.tone]}>{health.text}</span>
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

// FETCH_ERROR is what a tile shows when the query behind it failed —
// never a zero or an "all clear" that would read as real data.
const FETCH_ERROR: NonNullable<Tile['status']> = { text: 'fetch error', tone: 'crit' }

// storageTile maps the shared StorageStatus onto the retention tile.
// Unknown (first fetch in flight) shows no status rather than a guess.
function storageTile(s: StorageStatus): Pick<Tile, 'state' | 'status'> {
  switch (s.kind) {
    case 'error':
      return { state: undefined, status: FETCH_ERROR }
    case 'unknown':
      return { state: undefined, status: undefined }
    case 'empty':
      return { state: 'crit', status: { text: 'no rows 24h', tone: 'crit' } }
    case 'lag':
      return s.tone === 'ok'
        ? { state: 'ok', status: { text: 'clickhouse ok', tone: 'ok' } }
        : s.tone === 'warn'
          ? { state: 'warn', status: { text: 'ingest lagging', tone: 'warn' } }
          : { state: 'crit', status: { text: 'stale', tone: 'crit' } }
  }
}

function KpiGrid({
  summary,
  summaryError,
  range,
  streams,
  streamsLoading,
  streamsError,
  exporters,
  enriched,
  totalDevices,
  devicesLoading,
  devicesError,
  alertSummary,
  alertsError,
  storage,
}: {
  summary?: Summary
  summaryError: Error | null
  range: TimeRange
  streams: StreamRow[]
  streamsLoading: boolean
  streamsError: Error | null
  exporters: ExporterStatus
  enriched: number
  totalDevices: number
  devicesLoading: boolean
  devicesError: Error | null
  alertSummary?: AlertSummary
  alertsError: Error | null
  storage: StorageStatus
}) {
  // A failed summary fetch blanks the summary-derived tiles instead of
  // presenting the last good numbers as current.
  const sum = summaryError ? undefined : summary
  const empty = !sum || sum.flows === 0
  const seconds = Math.max(1, rangeSeconds(range))
  const flowRate = sum ? sum.flows / seconds : 0
  const ingestState =
    empty
      ? undefined
      : flowRate > 1
        ? 'accent'
        : 'warn'
  // A pinned (absolute) range is a frozen snapshot — the value is the
  // window average, not a live reading — so it never says "live".
  const ingestStatus: Tile['status'] = summaryError
    ? FETCH_ERROR
    : !sum
      ? undefined
      : range.kind === 'absolute'
        ? { text: 'fixed range', tone: 'dim' }
        : empty
          ? { text: 'idle', tone: 'dim' }
          : { text: 'live', tone: 'ok' }
  // Device-derived tiles (exporters, snmp enrichment) have nothing
  // trustworthy to show until /api/devices has answered.
  const devicesUnknown = !!devicesError || devicesLoading
  const streamsUnknown = !!streamsError || streamsLoading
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
  const openCrit = alertSummary?.open_critical ?? 0
  const openWarn = alertSummary?.open_warning ?? 0
  const openInfo = alertSummary?.open_info ?? 0
  const alertOpen = openCrit + openWarn + openInfo
  // Until /api/alerts/summary answers, "0 · all clear" would be a lie.
  const alertsKnown = !alertsError && !!alertSummary
  const alertState: Tile['state'] = !alertsKnown
    ? undefined
    : openCrit > 0
      ? 'crit'
      : openWarn > 0
        ? 'warn'
        : 'ok'
  const alertStatus: Tile['status'] = alertsError
    ? FETCH_ERROR
    : !alertSummary
      ? undefined
      : alertOpen === 0
        ? { text: 'all clear', tone: 'ok' }
        : openCrit > 0
          ? { text: `${openCrit} critical`, tone: 'crit' }
          : openWarn > 0
            ? { text: `${openWarn} warning`, tone: 'warn' }
            : { text: `${openInfo} info`, tone: 'dim' }
  const retention = storageTile(storage)

  const tiles: Tile[] = [
    {
      label: 'ingest rate',
      value: sum ? fmt.num(Math.round(flowRate)) : '—',
      unit: 'flows / sec',
      state: ingestState,
      status: ingestStatus,
      micro: sum
        ? [
            `${fmt.bytes(sum.bytes)} bytes`,
            `${fmt.num(sum.packets)} packets`,
          ]
        : [],
    },
    {
      label: 'exporters',
      value: devicesUnknown
        ? '—'
        : fmt.num(
            exporters.online + exporters.silent + exporters.offline + exporters.discovered,
          ),
      unit: 'known',
      state: devicesUnknown ? undefined : exporterState,
      status: devicesError ? FETCH_ERROR : devicesLoading ? undefined : exporterTone,
      micro: devicesUnknown
        ? []
        : [
            `${exporters.online} online`,
            ...(exporters.silent ? [`${exporters.silent} silent`] : []),
            ...(exporters.offline ? [`${exporters.offline} offline`] : []),
            ...(exporters.discovered ? [`${exporters.discovered} no flows`] : []),
          ],
    },
    {
      label: 'sources',
      value: streamsUnknown ? '—' : fmt.num(streams.length),
      unit: 'active',
      state: !streamsUnknown && streams.length === 0 ? 'warn' : undefined,
      status: streamsError
        ? FETCH_ERROR
        : streamsLoading
          ? undefined
          : streams.length === 0
            ? { text: 'no streams', tone: 'dim' }
            : { text: 'streaming', tone: 'ok' },
      micro: streamsUnknown ? [] : streams.slice(0, 3).map((s) => s.source),
    },
    {
      label: 'snmp enrichment',
      value: !devicesUnknown && totalDevices > 0 ? `${enrichedPct}%` : '—',
      unit: 'walked',
      state:
        !devicesUnknown && totalDevices > 0 && enriched < totalDevices ? 'warn' : undefined,
      status: devicesError ? FETCH_ERROR : devicesLoading ? undefined : snmpStatus,
      micro:
        !devicesUnknown && totalDevices > 0 ? [`${enriched}/${totalDevices} devices`] : [],
    },
    {
      label: 'open alerts',
      value: alertsKnown ? fmt.num(alertOpen) : '—',
      unit: 'unresolved',
      state: alertState,
      status: alertStatus,
      micro: alertSummary && !alertsError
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
      value: sum ? rangeSpan(sum) : '—',
      unit: 'flow span in window',
      state: retention.state,
      status: retention.status,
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
  error,
  range,
}: {
  rows: StreamRow[]
  loading: boolean
  error: Error | null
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
      ) : error ? (
        <PanelError what="streams" error={error} />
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

type ExporterPanelRow = {
  exporter: string
  sys_name: string
  source: string | null
  datagrams: number
  seq_gaps: number
  loss_pct: number
  last_seen: string
}

// EXPORTER_COLS sorts the Exporters panel by what each column shows. A
// row without a source shows "—" for its datagram stats, and a
// discovered exporter shows "no flows" for last seen: no value, so
// those sort last either way.
const EXPORTER_COLS: SortColumns<ExporterPanelRow> = {
  exporter: (r) => r.sys_name || r.exporter,
  source: (r) => r.source || null,
  datagrams: (r) => (r.source ? r.datagrams : null),
  seq_gaps: (r) => (r.source ? r.seq_gaps : null),
  loss: (r) => (r.source ? r.loss_pct : null),
  last_seen: (r) => (isEpoch(r.last_seen) ? null : new Date(r.last_seen).getTime()),
}

// ExportersPanel unifies last-seen freshness (one row per exporter) with
// per-(exporter, source) datagram-loss stats from the ingest tracker.
// Each row in the body keys on (exporter, source). Exporters seen in
// flows but without any ingest-tracker snapshots yet get a single row
// with "—" in the source/datagrams/gaps/loss columns so the operator
// still sees they exist and how long since last seen.
function ExportersPanel({
  devices,
  accuracy: accuracyRows,
  loading,
  devicesError,
  accuracyError,
  status,
  range,
  refMs,
}: {
  devices: Device[]
  accuracy: ExporterHealthRow[]
  loading: boolean
  devicesError: Error | null
  accuracyError: Error | null
  status: ExporterStatus
  range: TimeRange
  refMs: number
}) {
  const winLabel = rangeLabel(range)
  // A failed /api/health/exporters fetch must not leave the last good
  // loss figures on screen as if current: drop them and say so.
  const accuracy = accuracyError ? [] : accuracyRows
  const worstLoss = accuracy.reduce((m, r) => (r.loss_pct > m ? r.loss_pct : m), 0)
  const lossTone = accuracyError
    ? 'text-crit'
    : worstLoss >= 5
      ? 'text-crit'
      : worstLoss >= 0.5
        ? 'text-warn'
        : 'text-ok'
  const lossLabel = accuracyError
    ? 'loss unavailable'
    : accuracy.length === 0
      ? 'no datagrams'
      : worstLoss >= 5
        ? 'lossy ingest'
        : worstLoss >= 0.5
          ? 'minor loss'
          : 'no loss'
  // Pinned range: "Ns ago" measured from the range end would read as
  // measured from now, so show the wall-clock time instead.
  const pinned = range.kind === 'absolute'
  // Build merged rows. Use accuracy as the primary source so multi-source
  // exporters get one row per source. For exporters present in the device
  // list but missing from accuracy, emit a single "—" row so they still
  // surface their last-seen tone.
  const byExporter = new Map<string, Device>()
  for (const d of devices) byExporter.set(d.exporter, d)
  const covered = new Set<string>()
  const rows: ExporterPanelRow[] = []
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
  // desc so the noisy ingest gets attention. That is the order until
  // the operator sorts by a column.
  rows.sort((a, b) => {
    const aTier = tierFor(a.last_seen, refMs)
    const bTier = tierFor(b.last_seen, refMs)
    if (aTier !== bTier) return aTier - bTier
    return b.loss_pct - a.loss_pct
  })
  const { sortedRows, thProps } = useTableSort(rows, EXPORTER_COLS)
  return (
    <PanelShell
      title="Exporters"
      sub={`freshness · per-source loss · ${winLabel}`}
      right={
        devicesError ? (
          <FetchErrorLabel />
        ) : (
          <span className="font-mono text-[10px] tracking-[0.06em] flex gap-3">
            <span className="text-ok">{status.online} online</span>
            {status.silent > 0 && <span className="text-warn">{status.silent} silent</span>}
            {status.offline > 0 && <span className="text-crit">{status.offline} offline</span>}
            {status.discovered > 0 && (
              <span className="text-faint">{status.discovered} no flows</span>
            )}
            <span className={lossTone}>{lossLabel}</span>
          </span>
        )
      }
    >
      {loading ? (
        <Loading />
      ) : devicesError ? (
        <PanelError what="exporters" error={devicesError} />
      ) : (
        <>
          {accuracyError && <PanelError what="datagram loss" error={accuracyError} />}
          {rows.length === 0 ? (
            <Empty>no exporters seen in window</Empty>
          ) : (
            <DataTable id="overview-exporters" className="w-full">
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
                  <Th {...thProps('exporter')}>exporter</Th>
                  <Th {...thProps('source')}>source</Th>
                  <Th {...thProps('datagrams')} align="r">datagrams</Th>
                  <Th {...thProps('seq_gaps')} align="r">seq gaps</Th>
                  <Th {...thProps('loss')} align="r">loss</Th>
                  <Th {...thProps('last_seen')} align="r">last seen</Th>
                </tr>
              </thead>
              <tbody>
                {sortedRows.map((r) => {
                  const discovered = isEpoch(r.last_seen)
                  const since = secondsSince(r.last_seen, refMs)
                  const fresh = freshnessTone(since, discovered)
                  const tone =
                    r.loss_pct >= 5
                      ? 'text-crit'
                      : r.loss_pct >= 0.5
                        ? 'text-warn'
                        : r.source
                          ? 'text-ok'
                          : 'text-faint'
                  // (exporter, source) is unique: the loss rows are one
                  // per pair, and an exporter only gets a source-less
                  // row when it has none.
                  return (
                    <tr key={`${r.exporter}|${r.source ?? ''}`} className="hover:bg-surface">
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
                      <td
                        className={`r n tabular ${fresh.text}`}
                        title={discovered ? undefined : fmt.time(r.last_seen)}
                      >
                        {discovered
                          ? 'no flows'
                          : pinned
                            ? fmt.time(r.last_seen).slice(11, 19) + 'Z'
                            : formatSince(since)}
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </DataTable>
          )}
        </>
      )}
    </PanelShell>
  )
}

/* ----------------------------- Alerts panel ----------------------------- */

function AlertsPanel({
  alerts,
  summary,
  loading,
  error,
  summaryError,
}: {
  alerts: Alert[]
  summary?: AlertSummary
  loading: boolean
  error: Error | null
  summaryError: Error | null
}) {
  const top = alerts.slice(0, 5)
  const open =
    (summary?.open_critical ?? 0) +
    (summary?.open_warning ?? 0) +
    (summary?.open_info ?? 0)
  // "all clear" only once /api/alerts/summary has actually answered.
  const sub = summaryError
    ? 'counts unavailable'
    : !summary
      ? '…'
      : open === 0
        ? 'all clear'
        : `${open} unresolved`
  return (
    <PanelShell
      title="Open alerts"
      sub={sub}
      right={
        summaryError ? (
          <FetchErrorLabel />
        ) : (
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
        )
      }
      borderRight
    >
      {loading ? (
        <Loading />
      ) : error ? (
        <PanelError what="open alerts" error={error} />
      ) : top.length === 0 ? (
        <Empty>no open alerts</Empty>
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
                  {formatSince(secondsSince(a.opened_at, Date.now()))}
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
// ingest service via /api/health/ingest. Nine tiles in pipeline
// order (listen → receive → parse → write) + three row stacks
// (parse records by source, parse errors by reason, write drops by
// table). The 503 case (api not configured to reach ingest) renders
// a tight empty state with the env-var hint.
//
// listener_up, udp_socket_drops_total and batch_rows_dropped_total
// are newer than the endpoint: an older ingest omits them, and those
// tiles say "n/a" rather than a zero that would read as "no drops".
function IngestPanel({
  health,
  loading,
  error,
}: {
  health?: IngestHealth
  loading: boolean
  error: Error | null
}) {
  const notConfigured = ingestNotConfigured(error)
  const listeners = Object.entries(health?.listener_up ?? {})
  const listenersDown = listeners.filter(([, up]) => up === 0).map(([name]) => name)
  // Empty or missing map = kernel counters unavailable (non-Linux).
  const kernelDrops = Object.values(health?.udp_socket_drops_total ?? {})
  const kernelDropsTotal = kernelDrops.reduce((a, v) => a + v, 0)
  const writeDrops = health?.batch_rows_dropped_total
  const writeDropsTotal = (writeDrops ?? []).reduce((a, p) => a + p.value, 0)
  const totalErrors = health
    ? health.parse_errors_total.reduce((a, p) => a + p.value, 0)
    : 0
  const totalRecords = health
    ? health.parse_records_total.reduce((a, p) => a + p.value, 0)
    : 0
  const errRate = health ? parseErrorRate(health) : 0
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
      sub="listeners, UDP receive, parse, ClickHouse writes · since process start"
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
          <div className="grid grid-cols-2 md:grid-cols-3 xl:grid-cols-9 border-l border-t border-line-soft">
            <Cell
              k="listeners"
              v={
                listeners.length === 0
                  ? 'n/a'
                  : `${listeners.length - listenersDown.length}/${listeners.length} up`
              }
              tone={
                listeners.length === 0
                  ? 'text-faint'
                  : listenersDown.length > 0
                    ? 'text-crit'
                    : 'text-ok'
              }
              title={
                listeners.length === 0
                  ? 'not reported by this ingest version'
                  : listeners.map(([name, up]) => `${name} ${up === 0 ? 'DOWN' : 'up'}`).join(' · ')
              }
            />
            <Cell
              k="udp v9/v5/v10"
              v={fmt.num(
                (health.udp_received_total['netflow'] ?? 0) +
                  (health.udp_received_total['ipfix'] ?? 0),
              )}
            />
            <Cell
              k="udp sflow"
              v={fmt.num(health.udp_received_total['sflow'] ?? 0)}
            />
            <Cell
              k="kernel drops"
              v={kernelDrops.length === 0 ? 'n/a' : fmt.num(kernelDropsTotal)}
              tone={
                kernelDrops.length === 0
                  ? 'text-faint'
                  : kernelDropsTotal > 0
                    ? 'text-warn'
                    : undefined
              }
              title={
                kernelDrops.length === 0
                  ? 'kernel UDP socket drop counters are not available on this platform'
                  : undefined
              }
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
            <Cell
              k="rows dropped"
              v={writeDrops === undefined ? 'n/a' : fmt.num(writeDropsTotal)}
              tone={
                writeDrops === undefined
                  ? 'text-faint'
                  : writeDropsTotal > 0
                    ? 'text-crit'
                    : undefined
              }
              title={
                writeDrops === undefined ? 'not reported by this ingest version' : undefined
              }
            />
            <Cell k="ring size" v={fmt.num(Math.round(health.ring_size))} />
          </div>
          <div className="grid grid-cols-1 lg:grid-cols-3 border-t border-line-soft">
            <PairList
              title="Records by source"
              rows={health.parse_records_total}
              empty="no records"
              borderRight
            />
            <PairList
              title="Parse errors"
              rows={health.parse_errors_total}
              empty="no errors"
              borderRight
            />
            <PairList
              title="Write drops"
              rows={writeDrops ?? []}
              empty={writeDrops === undefined ? 'not reported by this ingest version' : 'no drops'}
            />
          </div>
        </>
      ) : null}
    </PanelShell>
  )
}

function PairList({
  title,
  rows,
  empty,
  borderRight,
}: {
  title: string
  rows: { protocol: string; label: string; value: number }[]
  empty: string
  borderRight?: boolean
}) {
  const hasRows = rows.some((r) => r.value > 0)
  return (
    <div className={borderRight ? 'lg:border-r lg:border-line-soft' : ''}>
      <div className="px-4 py-2 text-[10.5px] uppercase tracking-[0.1em] text-faint font-semibold border-b border-line-soft">
        {title}
      </div>
      {!hasRows ? (
        <div className="px-4 py-3 text-[12px] font-mono text-dim">{empty}</div>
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
  storage: storageData,
  status,
}: {
  summary?: Summary
  range: TimeRange
  storage?: StorageHealth
  status: StorageStatus
}) {
  const winLabel = rangeLabel(range)
  const newest = summary ? fmt.time(summary.newest) : '—'
  const oldest = summary ? fmt.time(summary.oldest) : '—'
  const span = summary ? rangeSpan(summary) : '—'
  // On a failed refetch the last good figures would read as current.
  const storage = status.kind === 'error' ? undefined : storageData
  const lagTone =
    status.kind === 'lag'
      ? TONE_TEXT[status.tone]
      : status.kind === 'unknown'
        ? 'text-dim'
        : 'text-crit'
  const rightLabel =
    status.kind === 'error'
      ? 'FETCH ERROR'
      : status.kind === 'unknown'
        ? 'CLICKHOUSE …'
        : status.kind === 'empty'
          ? 'NO ROWS · 24H'
          : status.tone === 'ok'
            ? 'CLICKHOUSE OK'
            : status.tone === 'warn'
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
      {status.kind === 'error' && <PanelError what="storage health" error={status.error} />}
      <div className="grid grid-cols-3 border-l border-t border-line-soft">
        <Cell
          k="insert lag"
          v={
            status.kind === 'lag'
              ? fmtLag(status.seconds, true)
              : status.kind === 'empty'
                ? 'no rows 24h'
                : '—'
          }
          tone={status.kind === 'error' ? 'text-dim' : lagTone}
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

function Cell({
  k,
  v,
  tone,
  title,
}: {
  k: string
  v: string
  tone?: string
  // title overrides the default tooltip (the value itself).
  title?: string
}) {
  return (
    <div className="px-3 py-2.5 border-r border-b border-line-soft min-w-0 overflow-hidden">
      <div className="text-[10px] uppercase tracking-[0.1em] text-faint font-semibold mb-0.5">
        {k}
      </div>
      <div
        title={title ?? v}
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

// PanelError stands in for a panel body whose query failed, so an
// empty panel always means "no data", never "the request failed".
function PanelError({ what, error }: { what: string; error: Error }) {
  return (
    <div className="px-4 py-5 text-[12px] font-mono text-crit leading-[1.5]">
      {what}: {error.message}
    </div>
  )
}

function FetchErrorLabel() {
  return (
    <span className="font-mono text-[10px] tracking-[0.06em] text-crit">FETCH ERROR</span>
  )
}

/* ----------------------------- Helpers ----------------------------- */

// secondsSince measures from refMs: now for a live range, the range
// end for a pinned one (see freshnessRefMs).
function secondsSince(iso: string, refMs: number): number {
  const t = new Date(iso).getTime()
  if (Number.isNaN(t)) return Infinity
  return Math.max(0, (refMs - t) / 1000)
}

// tierFor orders rows for the Exporters panel: offline first
// (loudest), then silent, then online, then discovered (SNMP-walked
// but no flow records in the window — at the bottom because they
// aren't actively reporting).
function tierFor(lastSeen: string, refMs: number): number {
  if (isEpoch(lastSeen)) return 3
  const since = secondsSince(lastSeen, refMs)
  if (since >= 300) return 0
  if (since >= 60) return 1
  return 2
}

function classifyExporters(devices: Device[], refMs: number): ExporterStatus {
  let online = 0
  let silent = 0
  let offline = 0
  let discovered = 0
  for (const d of devices) {
    if (isEpoch(d.last_seen)) {
      discovered++
      continue
    }
    const since = secondsSince(d.last_seen, refMs)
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
