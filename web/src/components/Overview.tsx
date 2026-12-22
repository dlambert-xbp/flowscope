import { keepPreviousData, useQuery } from '@tanstack/react-query'
import { useState, type ReactNode } from 'react'
import { api, fmt, isEpoch, timeQuery } from '../api'
import { useStreamed } from '../stream'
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
  rangeLabel,
  rangeSeconds,
  toApi,
  useLiveInterval,
  type TimeRange,
} from '../timeRange'
import {
  countDeviceStates,
  DEVICE_STATE_LABEL,
  type DeviceState,
  type DeviceStateCounts,
} from '../lib/deviceState'
import {
  attentionOrder,
  buildFleetRows,
  devicesHref,
  fleetName,
  fmtLossPct,
  isPlainClick,
  unlistedLoss,
  type AttentionKind,
  type DevicesTarget,
  type FleetRow,
  type UnlistedLoss,
} from '../lib/fleet'
import { useDiscovered } from './Discovered'
import {
  ingestRecent,
  ingestTotals,
  pushSample,
  recentParseErrorPct,
  type IngestRecent,
  type IngestSample,
  type IngestTotals,
} from '../lib/ingestRecent'

/* --------------------------- Storage health --------------------------- */

// useStorageHealth is the single /api/health/storage query. The
// Overview (storage panel, retention tile, standfirst) and the top
// strip's "ch lag" all read it through this hook, so they share one
// cache entry and can never disagree. Each caller sets how often it
// needs fresh data: the Overview polls every 5s, the strip (mounted on
// every tab) every 15s, and the shared entry refreshes at least as
// often as the fastest interval currently mounted.
//
// While the live stream (WS /api/stream) is delivering it, the entry
// is fed by the stream every 5s and no caller polls.
export function useStorageHealth(intervalMs = 5000) {
  const interval = useLiveInterval(intervalMs)
  const pushed = useStreamed('storage', interval === false ? null : '', ['health-storage'])
  return useQuery({
    queryKey: ['health-storage'],
    queryFn: () => api.healthStorage(),
    refetchInterval: pollUnless(pushed, interval),
  })
}

// pollUnless is a query's refetchInterval when the live stream may be
// feeding it: no polling while the stream delivers (pushed), the usual
// interval the moment it does not.
function pollUnless(pushed: boolean, interval: number | false): number | false {
  return pushed ? false : interval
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

// useIngestRecent holds the last minute of /api/health/ingest polls and
// returns the change in the counters over them: what ingest is doing
// now, where the counters themselves are totals since it started. Null
// until two polls of one ingest process are in. `at` identifies the
// poll (the query's dataUpdatedAt).
function useIngestRecent(health: IngestHealth | undefined, at: number): IngestRecent | null {
  const [samples, setSamples] = useState<IngestSample[]>([])
  const last = samples[samples.length - 1]
  if (health && at > 0 && last?.at !== at) {
    setSamples(pushSample(samples, { at, health }))
  }
  return ingestRecent(samples)
}

// pipelineHealth is the standfirst's closing verdict. It only claims
// "nominal" when ClickHouse insert lag is low AND ingest reports every
// listener up and a low parse-error rate over the last minute; unknown
// or failed inputs are said out loud.
function pipelineHealth(
  storage: StorageStatus,
  ingest: IngestHealth | undefined,
  ingestError: Error | null,
  recent: IngestRecent | null,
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
  if (!recent) return { text: 'Storage nominal; checking ingest…', tone: 'dim' }
  const rate = recentParseErrorPct(recent)
  if (rate >= 5) return { text: 'Storage nominal; parse errors elevated.', tone: 'crit' }
  if (rate >= 0.5) return { text: 'Storage nominal; some parse errors.', tone: 'warn' }
  return { text: 'Pipeline nominal.', tone: 'ok' }
}

// Overview — a glance-and-walk-away system-health dashboard.
//
// Five rails, in priority order for an operator's eye:
//   1. Ingest pipeline (flow rate, volume, lag).
//   2. Devices (reporting / down / SNMP only counts, the few that need
//      attention, the few carrying the most traffic).
//   3. Streams (per-source breakdown — NetFlow / sFlow / gNMI).
//   4. Alerts (open by severity + most recent).
//   5. Storage / retention (insert lag, flow history kept).
//
// No flow rows here — that's deliberate. Live tail and per-flow
// inspection live on the Flows tab. This view answers "is my
// collector healthy and collecting accurate information."

export function Overview({
  range,
  rangeKey,
  onOpenDevices,
}: {
  range: TimeRange
  rangeKey: unknown
  // onOpenDevices switches to the Devices tab at the address a link on
  // this page points to (a device, the fleet table in some view, or
  // the Discovered inbox).
  onOpenDevices: (href: string) => void
}) {
  const apiRange = toApi(range)
  // Every query below is also a stream of WS /api/stream. While the
  // socket delivers one, its frames go into the same cache entry and
  // the polling stops (pollUnless); when it does not, the query polls
  // as it always has. The ranged ones are streamed for a trailing
  // window only, with the query string their REST call sends: a fixed
  // past range does not change, and is not polled either.
  const rangeQuery = range.kind === 'preset' ? timeQuery(apiRange) : null
  const summaryPushed = useStreamed('summary', rangeQuery, ['summary', rangeKey])
  const summary = useQuery({
    queryKey: ['summary', rangeKey],
    queryFn: () => api.summary(apiRange),
    refetchInterval: pollUnless(summaryPushed, useLiveInterval(2000)),
    placeholderData: keepPreviousData,
  })
  const streamsPushed = useStreamed('streams', rangeQuery, ['health-streams', rangeKey])
  const streams = useQuery({
    queryKey: ['health-streams', rangeKey],
    queryFn: () => api.healthStreams(apiRange),
    refetchInterval: pollUnless(streamsPushed, useLiveInterval(5000)),
    placeholderData: keepPreviousData,
  })
  const devicesPushed = useStreamed('devices', rangeQuery, ['devices', rangeKey])
  const devices = useQuery({
    queryKey: ['devices', rangeKey],
    queryFn: () => api.devices(apiRange),
    refetchInterval: pollUnless(devicesPushed, useLiveInterval(5000)),
    placeholderData: keepPreviousData,
  })
  const alertSummaryPushed = useStreamed('alert_summary', '', ['alerts', 'summary'])
  const alertSummary = useQuery({
    queryKey: ['alerts', 'summary'],
    queryFn: () => api.alertSummary(),
    // Alerts aren't time-windowed; keep polling under a pinned range.
    refetchInterval: pollUnless(alertSummaryPushed, 5000),
  })
  // Opened and acknowledged: an acknowledged alert is still firing.
  const openAlertsPushed = useStreamed('alerts', '', ['alerts', 'list', 'unresolved'])
  const openAlerts = useQuery({
    queryKey: ['alerts', 'list', 'unresolved'],
    queryFn: () => api.alerts(),
    refetchInterval: pollUnless(openAlertsPushed, 5000),
  })
  const storage = useStorageHealth()
  const exportersPushed = useStreamed('exporters', rangeQuery, ['health-exporters', rangeKey])
  const exporterHealth = useQuery({
    queryKey: ['health-exporters', rangeKey],
    queryFn: () => api.healthExporters(apiRange),
    refetchInterval: pollUnless(exportersPushed, useLiveInterval(10000)),
    placeholderData: keepPreviousData,
  })
  // The ingest health endpoint returns 503 when the api service
  // isn't configured with FLOWSCOPE_INGEST_HEALTH_URL. Catch the
  // error so the panel can render a "not configured" empty state
  // instead of erroring at the page level. It describes ingest now,
  // not the selected range, and the panel shows the change between
  // polls, so it keeps polling under a pinned range.
  // Over the stream a 503 arrives as a frame with that status, which
  // counts as "not delivered": the query polls and gets the 503 itself.
  const ingestPushed = useStreamed('ingest', '', ['health-ingest'])
  const ingestHealth = useQuery({
    queryKey: ['health-ingest'],
    queryFn: () =>
      api.healthIngest().catch((e: Error) => Promise.reject(e)),
    refetchInterval: pollUnless(ingestPushed, 5000),
    retry: false,
  })
  const recent = useIngestRecent(ingestHealth.data, ingestHealth.dataUpdatedAt)

  const deviceList = devices.data?.devices ?? []
  // Device state is aged against the server's clock, from the same
  // response as the last_heard times.
  const serverTime = devices.data?.server_time
  const nowMs = serverTime ? new Date(serverTime).getTime() : Date.now()
  const exporterStatus = countDeviceStates(deviceList, nowMs)
  const enriched = deviceList.filter((d) => d.sys_name).length
  const storageStatus = classifyStorage(storage.data, storage.error)
  // On a failed refetch the last good figures would read as current.
  const storageData = storageStatus.kind === 'error' ? undefined : storage.data
  const health = pipelineHealth(storageStatus, ingestHealth.data, ingestHealth.error, recent)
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
        storageData={storageData}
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
        <FleetPanel
          devices={deviceList}
          devicesLoading={devices.isLoading}
          devicesError={devices.error}
          accuracy={exporterHealth.data?.rows ?? []}
          accuracyLoading={exporterHealth.isLoading}
          accuracyError={exporterHealth.error}
          alerts={openAlerts.data?.alerts}
          alertsLoading={openAlerts.isLoading}
          alertsError={openAlerts.error}
          status={exporterStatus}
          range={range}
          nowMs={nowMs}
          onOpenDevices={onOpenDevices}
        />
      </div>
      <div className="border-b border-line">
        <IngestPanel
          health={ingestHealth.data}
          recent={recent}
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
        <StoragePanel storage={storageData} status={storageStatus} />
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
        <BannerCol label="newest" value={bannerTime(summary, summary?.newest)} mono />
        <BannerCol label="oldest" value={bannerTime(summary, summary?.oldest)} mono />
      </div>
    </div>
  )
}

// bannerTime is the time of day of the newest / oldest flow in the
// range; a dash when the range holds no flows (the api then answers
// with the 1970 epoch).
function bannerTime(summary: Summary | undefined, iso: string | undefined): string {
  if (!summary || summary.flows === 0 || !iso || isEpoch(iso)) return '—'
  return fmt.clock(iso)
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
  id: string
  label: string
  value: string
  unit?: string
  state?: 'crit' | 'warn' | 'ok' | 'accent'
  micro?: string[]
  status?: { text: string; tone: 'crit' | 'warn' | 'ok' | 'dim' }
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
  storageData,
}: {
  summary?: Summary
  summaryError: Error | null
  range: TimeRange
  streams: StreamRow[]
  streamsLoading: boolean
  streamsError: Error | null
  exporters: DeviceStateCounts
  enriched: number
  totalDevices: number
  devicesLoading: boolean
  devicesError: Error | null
  alertSummary?: AlertSummary
  alertsError: Error | null
  storage: StorageStatus
  storageData?: StorageHealth
}) {
  // A failed summary fetch blanks the summary-derived tiles instead of
  // presenting the last good numbers as current.
  const sum = summaryError ? undefined : summary
  const seconds = Math.max(1, rangeSeconds(range))
  const rangeRate = sum ? sum.flows / seconds : 0
  // Under a trailing range the tile is the rate over the last 60
  // seconds, from storage health. A pinned (absolute) range is a
  // frozen snapshot, so there it is the range's average and never
  // says "live".
  const pinned = range.kind === 'absolute'
  const liveRate = storageData?.rows_per_sec_recent
  const flowRate = pinned ? (sum ? rangeRate : undefined) : liveRate
  const ingestState: Tile['state'] =
    flowRate === undefined || flowRate === 0 ? undefined : flowRate > 1 ? 'accent' : 'warn'
  const ingestStatus: Tile['status'] = pinned
    ? summaryError
      ? FETCH_ERROR
      : sum
        ? { text: 'fixed range', tone: 'dim' }
        : undefined
    : storage.kind === 'error'
      ? FETCH_ERROR
      : liveRate === undefined
        ? undefined
        : liveRate > 0
          ? { text: 'live', tone: 'ok' }
          : { text: 'idle', tone: 'dim' }
  // Device-derived tiles (exporters, snmp enrichment) have nothing
  // trustworthy to show until /api/devices has answered.
  const devicesUnknown = !!devicesError || devicesLoading
  const streamsUnknown = !!streamsError || streamsLoading
  const exporterTone: Tile['status'] =
    exporters.down > 0
      ? { text: `${exporters.down} ${DEVICE_STATE_LABEL.down}`, tone: 'crit' }
      : exporters.reporting > 0
        ? {
            text:
              exporters.snmp_only === 0
                ? `all ${DEVICE_STATE_LABEL.reporting}`
                : `${exporters.reporting} ${DEVICE_STATE_LABEL.reporting}`,
            tone: 'ok',
          }
        : exporters.snmp_only > 0
          ? { text: `${exporters.snmp_only} ${DEVICE_STATE_LABEL.snmp_only}`, tone: 'dim' }
          : { text: 'none known', tone: 'dim' }
  const exporterState: Tile['state'] = exporters.down > 0 ? 'crit' : undefined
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
  const acked = alertSummary?.acknowledged ?? 0
  // An acknowledged alert is still firing: it counts as unresolved.
  const unresolved = openCrit + openWarn + openInfo + acked
  // Until /api/alerts/summary answers, "0 · all clear" would be a lie.
  const alertsKnown = !alertsError && !!alertSummary
  const alertState: Tile['state'] = !alertsKnown
    ? undefined
    : openCrit > 0
      ? 'crit'
      : openWarn > 0
        ? 'warn'
        : unresolved === 0
          ? 'ok'
          : undefined
  const alertStatus: Tile['status'] = alertsError
    ? FETCH_ERROR
    : !alertSummary
      ? undefined
      : unresolved === 0
        ? { text: 'all clear', tone: 'ok' }
        : openCrit > 0
          ? { text: `${openCrit} critical`, tone: 'crit' }
          : openWarn > 0
            ? { text: `${openWarn} warning`, tone: 'warn' }
            : openInfo > 0
              ? { text: `${openInfo} info`, tone: 'dim' }
              : { text: 'all acknowledged', tone: 'dim' }
  const retention = storageTile(storage)
  const history = flowHistory(storageData)

  const tiles: Tile[] = [
    {
      id: 'ingest',
      label: 'ingest rate',
      value: flowRate === undefined ? '—' : fmt.num(Math.round(flowRate)),
      unit: pinned ? 'flows / sec · range avg' : 'flows / sec · last 60s',
      state: ingestState,
      status: ingestStatus,
      micro: sum
        ? [
            ...(pinned ? [] : [`avg ${fmt.num(Math.round(rangeRate))}/s over ${rangeLabel(range)}`]),
            `${fmt.bytes(sum.bytes)} bytes`,
            `${fmt.num(sum.packets)} packets`,
          ]
        : [],
    },
    {
      id: 'exporters',
      label: 'exporters',
      value: devicesUnknown ? '—' : fmt.num(totalDevices),
      unit: 'known',
      state: devicesUnknown ? undefined : exporterState,
      status: devicesError ? FETCH_ERROR : devicesLoading ? undefined : exporterTone,
      micro: devicesUnknown
        ? []
        : [
            `${exporters.reporting} ${DEVICE_STATE_LABEL.reporting}`,
            ...(exporters.down ? [`${exporters.down} ${DEVICE_STATE_LABEL.down}`] : []),
            ...(exporters.snmp_only
              ? [`${exporters.snmp_only} ${DEVICE_STATE_LABEL.snmp_only}`]
              : []),
          ],
    },
    {
      id: 'sources',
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
      id: 'snmp',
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
      id: 'alerts',
      label: 'open alerts',
      value: alertsKnown ? fmt.num(unresolved) : '—',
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
              ? [`${alertSummary.acknowledged} acknowledged`]
              : []),
          ]
        : [],
    },
    {
      // How much flow history is kept, not the selected range.
      id: 'retention',
      label: 'retention',
      value: history ? `about ${fmtSpan(history.seconds)}` : '—',
      unit: 'of flow history kept',
      state: retention.state,
      status: retention.status,
      micro: history?.ttlDays ? [`TTL ${history.ttlDays}d`] : [],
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
      data-testid={`overview-kpi-${tile.id}`}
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
                <div className="mt-1.5 h-0.5 bg-line w-full overflow-hidden">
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

/* ------------------------------ Fleet panel ----------------------------- */

const STATE_KINDS: DeviceState['kind'][] = ['reporting', 'down', 'snmp_only']

const STATE_COUNT_TONE: Record<DeviceState['kind'], string> = {
  reporting: 'text-ok',
  down: 'text-crit',
  snmp_only: 'text-dim',
}

const REASON_TONE: Record<AttentionKind, string> = {
  down: 'text-crit',
  alerts: 'text-warn',
  loss: 'text-warn',
}

// How many devices each of the two lists names. The fleet table on the
// Devices tab has every device.
const FLEET_LIST_ROWS = 10

// DevicesLink is a link to a place on the Devices tab. A plain click
// switches tab in the page; any other click is left to the browser, so
// the link also opens in a new tab.
function DevicesLink({
  target,
  onOpen,
  testId,
  className,
  title,
  children,
}: {
  target: DevicesTarget
  onOpen: (href: string) => void
  testId?: string
  className?: string
  title?: string
  children: ReactNode
}) {
  const href = devicesHref(target)
  return (
    <a
      href={href}
      data-testid={testId}
      title={title}
      className={className}
      onClick={(e) => {
        if (!isPlainClick(e)) return
        e.preventDefault()
        onOpen(href)
      }}
    >
      {children}
    </a>
  )
}

// FleetPanel summarises the devices instead of listing them: how many
// are in each state, the few that need attention, and the few carrying
// the most traffic. Every figure links to the fleet table on the
// Devices tab, which has the per-device detail (loss and sequence gaps
// included) for all of them.
function FleetPanel({
  devices,
  devicesLoading,
  devicesError,
  accuracy: accuracyRows,
  accuracyLoading,
  accuracyError,
  alerts,
  alertsLoading,
  alertsError,
  status,
  range,
  nowMs,
  onOpenDevices,
}: {
  devices: Device[]
  devicesLoading: boolean
  devicesError: Error | null
  accuracy: ExporterHealthRow[]
  accuracyLoading: boolean
  accuracyError: Error | null
  // Opened and acknowledged alerts; undefined until they have loaded.
  alerts: Alert[] | undefined
  alertsLoading: boolean
  alertsError: Error | null
  status: DeviceStateCounts
  range: TimeRange
  nowMs: number
  onOpenDevices: (href: string) => void
}) {
  const winLabel = rangeLabel(range)
  // A failed /api/health/exporters fetch must not leave the last good
  // loss figures on screen as if current: drop them and say so.
  const accuracy = accuracyError ? [] : accuracyRows
  const worstLoss = accuracy.reduce((m, r) => (r.loss_pct > m ? r.loss_pct : m), 0)
  // "no loss" only when no row shows a sequence gap: a loss % averaged
  // over the range rounds short bursts away.
  const gapExporters = new Set(accuracy.filter((r) => r.seq_gaps > 0).map((r) => r.exporter)).size
  const lossTone = accuracyError
    ? 'text-crit'
    : accuracy.length === 0
      ? 'text-faint'
      : gapExporters === 0
        ? 'text-ok'
        : worstLoss >= 5
          ? 'text-crit'
          : 'text-warn'
  const lossLabel = accuracyError
    ? 'loss unavailable'
    : accuracy.length === 0
      ? 'no datagrams'
      : gapExporters === 0
        ? 'no loss'
        : `gaps on ${gapExporters} exporter${gapExporters === 1 ? '' : 's'}`
  const pinned = range.kind === 'absolute'
  // Loss and alerts that failed to load, or have not loaded yet, are
  // unknown to the rows, never "none".
  const lossKnown = !accuracyError && !accuracyLoading
  const alertsKnown = !alertsError && alerts !== undefined
  const rows = buildFleetRows({
    devices,
    nowMs,
    health: lossKnown ? accuracyRows : undefined,
    alerts: alertsKnown ? alerts : undefined,
    pinned,
  })
  // Senders with sequence gaps that are not listed devices: the loss
  // header counts them, so the list below has to account for them.
  const unlistedGaps = lossKnown
    ? unlistedLoss(devices, accuracyRows).filter((u) => u.loss.seq_gaps > 0)
    : []
  // Senders waiting under Devices → Discovered: the same cache entry
  // as the Devices rail reads.
  const discovered = useDiscovered('pending', 0)
  const pending = discovered.data?.pending_total ?? 0
  return (
    <PanelShell
      title="Devices"
      sub={`state ${pinned ? 'when loaded' : 'now'} · traffic and loss over ${winLabel}`}
      testId="overview-fleet-panel"
      right={
        devicesError ? (
          <FetchErrorLabel />
        ) : (
          <span
            data-testid="overview-exporters-status"
            className="font-mono text-[10px] tracking-[0.06em] flex gap-3"
          >
            <span className="text-ok">
              {status.reporting} {DEVICE_STATE_LABEL.reporting}
            </span>
            {status.down > 0 && (
              <span className="text-crit">
                {status.down} {DEVICE_STATE_LABEL.down}
              </span>
            )}
            {status.snmp_only > 0 && (
              <span className="text-faint">
                {status.snmp_only} {DEVICE_STATE_LABEL.snmp_only}
              </span>
            )}
            <span data-testid="overview-loss-label" className={lossTone}>
              {lossLabel}
            </span>
          </span>
        )
      }
    >
      {devicesLoading ? (
        <Loading />
      ) : devicesError ? (
        <PanelError what="devices" error={devicesError} />
      ) : (
        <>
          <div
            data-testid="overview-fleet-counts"
            className="flex flex-wrap border-b border-line-soft"
          >
            {STATE_KINDS.map((kind) => (
              <DevicesLink
                key={kind}
                target={{ fleet: { state: kind } }}
                onOpen={onOpenDevices}
                testId={`overview-fleet-count-${kind}`}
                title={`Show the ${DEVICE_STATE_LABEL[kind]} devices`}
                className="px-4 py-3 min-w-[150px] border-r border-line-soft hover:bg-surface flex items-baseline gap-2"
              >
                <span
                  data-testid={`overview-fleet-count-${kind}-value`}
                  className={`font-mono text-[22px] font-medium tabular leading-[1.1] ${
                    status[kind] > 0 ? STATE_COUNT_TONE[kind] : 'text-faint'
                  }`}
                >
                  {fmt.num(status[kind])}
                </span>
                <span className="text-[10px] uppercase tracking-[0.1em] text-faint font-semibold">
                  {DEVICE_STATE_LABEL[kind]}
                </span>
              </DevicesLink>
            ))}
            {pending > 0 && (
              <DevicesLink
                target={{ discovered: true }}
                onOpen={onOpenDevices}
                testId="overview-fleet-count-discovered"
                title="Senders waiting under Devices → Discovered to be added or ignored"
                className="px-4 py-3 min-w-[150px] border-r border-line-soft hover:bg-surface flex items-baseline gap-2"
              >
                <span
                  data-testid="overview-fleet-count-discovered-value"
                  className="font-mono text-[22px] font-medium tabular leading-[1.1] text-warn"
                >
                  {fmt.num(pending)}
                </span>
                <span className="text-[10px] uppercase tracking-[0.1em] text-faint font-semibold">
                  waiting in Discovered
                </span>
              </DevicesLink>
            )}
            {/* A list that cannot be read is not "nobody waiting". */}
            {discovered.error && !discovered.data && (
              <span
                data-testid="overview-fleet-discovered-error"
                title={discovered.error.message}
                className="px-4 py-3 self-center font-mono text-[11px] text-crit"
              >
                Discovered unavailable
              </span>
            )}
          </div>
          {devices.length === 0 ? (
            <Empty>no devices known</Empty>
          ) : (
            <div className="grid grid-cols-1 lg:grid-cols-2">
              <NeedsAttention
                rows={rows}
                loading={accuracyLoading || alertsLoading}
                alertsKnown={alertsKnown}
                lossKnown={lossKnown}
                alertsError={alertsError}
                lossError={accuracyError}
                unlistedGaps={unlistedGaps}
                onOpenDevices={onOpenDevices}
              />
              <TopDevices rows={rows} range={range} onOpenDevices={onOpenDevices} />
            </div>
          )}
        </>
      )}
    </PanelShell>
  )
}

function SubHead({ title, sub }: { title: string; sub?: string }) {
  return (
    <div className="flex items-baseline gap-3 px-4 py-2 border-b border-line-soft">
      <span className="text-[10.5px] uppercase tracking-[0.1em] text-faint font-semibold">
        {title}
      </span>
      {sub && <span className="font-mono text-[10.5px] text-faint">{sub}</span>}
    </div>
  )
}

// NeedsAttention names the devices an operator should look at first,
// worst first (lib/fleet attentionOrder), each with why. It only says
// nothing needs attention when devices, alerts and loss all loaded: a
// failed fetch is named, and what it would have shown is not guessed.
function NeedsAttention({
  rows,
  loading,
  alertsKnown,
  lossKnown,
  alertsError,
  lossError,
  unlistedGaps,
  onOpenDevices,
}: {
  rows: FleetRow[]
  // Alerts or loss still on their first fetch.
  loading: boolean
  // Whether the rows carry current alert and loss figures.
  alertsKnown: boolean
  lossKnown: boolean
  alertsError: Error | null
  lossError: Error | null
  // Senders with sequence gaps that are not listed devices, most loss
  // first. They are no device's row, so they are counted in one line
  // under the list, which links to where each is shown.
  unlistedGaps: UnlistedLoss[]
  onOpenDevices: (href: string) => void
}) {
  const all = attentionOrder(rows)
  const top = all.slice(0, FLEET_LIST_ROWS)
  const more = all.length - top.length
  const unchecked = [alertsKnown ? '' : 'alerts', lossKnown ? '' : 'loss'].filter(Boolean)
  return (
    <div data-testid="overview-attention" className="lg:border-r lg:border-line-soft min-w-0">
      <SubHead
        title="Needs attention"
        sub={loading ? undefined : `${fmt.num(all.length)} of ${fmt.num(rows.length)} devices`}
      />
      {alertsError && (
        <div
          data-testid="overview-attention-alerts-error"
          className="px-4 py-2 text-[12px] font-mono text-crit leading-[1.5] border-b border-line-soft"
        >
          alerts unavailable, so devices with alerts are not listed: {alertsError.message}
        </div>
      )}
      {lossError && (
        <div
          data-testid="overview-attention-loss-error"
          className="px-4 py-2 text-[12px] font-mono text-crit leading-[1.5] border-b border-line-soft"
        >
          loss unavailable, so devices with sequence loss are not listed: {lossError.message}
        </div>
      )}
      {loading ? (
        <Loading />
      ) : all.length === 0 && unlistedGaps.length === 0 ? (
        unchecked.length > 0 ? (
          <div
            data-testid="overview-attention-unchecked"
            className="px-4 py-8 text-center text-[12px] font-mono text-warn"
          >
            no device is down · {unchecked.join(' and ')} could not be checked
          </div>
        ) : (
          <div
            data-testid="overview-attention-empty"
            className="px-4 py-8 text-center text-[12px] font-mono text-ok"
          >
            no device needs attention
          </div>
        )
      ) : (
        <ul>
          {top.map((r) => (
            <li key={r.device.exporter} className="border-b border-line-soft last:border-b-0">
              <DevicesLink
                target={{ device: r.device.exporter }}
                onOpen={onOpenDevices}
                testId="overview-attention-row"
                className="block px-4 py-2 hover:bg-surface"
              >
                <div className="flex items-baseline gap-2 min-w-0">
                  <span
                    className={`w-1.5 h-1.5 rounded-full shrink-0 ${
                      r.reasons[0].kind === 'down' ? 'bg-crit' : 'bg-warn'
                    }`}
                  />
                  <span
                    data-testid="overview-attention-name"
                    className="font-mono text-[12.5px] text-text truncate"
                  >
                    {fleetName(r)}
                  </span>
                  {r.device.sys_name && (
                    <span className="font-mono italic text-[10.5px] text-faint shrink-0">
                      {r.device.exporter}
                    </span>
                  )}
                </div>
                <div
                  data-testid="overview-attention-reason"
                  className="font-mono text-[11px] ml-3.5 flex flex-wrap gap-x-3"
                >
                  {r.reasons.map((reason) => (
                    <span key={reason.kind} className={`${REASON_TONE[reason.kind]} truncate max-w-full`}>
                      {reason.text}
                    </span>
                  ))}
                </div>
              </DevicesLink>
            </li>
          ))}
          {more > 0 && (
            <li className="px-4 py-2 font-mono text-[11px] text-dim">
              <DevicesLink
                target={{ fleet: { attention: true } }}
                onOpen={onOpenDevices}
                testId="overview-attention-more"
                className="text-accent hover:underline"
              >
                +{fmt.num(more)} more need attention · show all {fmt.num(all.length)}
              </DevicesLink>
            </li>
          )}
          {unlistedGaps.length > 0 && (
            <li className="px-4 py-2 font-mono text-[11px] text-dim">
              <DevicesLink
                target={{ fleet: { loss: true } }}
                onOpen={onOpenDevices}
                testId="overview-attention-unlisted"
                title="Datagrams from an address no device is listed under, usually a device that sends sFlow from another address than its agent address"
                className="text-warn hover:underline"
              >
                sequence gaps from {fmt.num(unlistedGaps.length)}{' '}
                {unlistedGaps.length === 1 ? 'sender' : 'senders'} not listed as devices · worst{' '}
                {fmtLossPct(unlistedGaps[0].loss.loss_pct)}
              </DevicesLink>
            </li>
          )}
        </ul>
      )}
    </div>
  )
}

// TopDevices lists the devices that carried the most bytes in the
// selected range, each with its share of what all listed devices
// carried. /api/devices lists devices most bytes first, so the first
// rows are the top ones.
function TopDevices({
  rows,
  range,
  onOpenDevices,
}: {
  rows: FleetRow[]
  range: TimeRange
  onOpenDevices: (href: string) => void
}) {
  const total = rows.reduce((a, r) => a + r.device.bytes, 0)
  const top = [...rows]
    .filter((r) => r.device.bytes > 0)
    .sort((a, b) => b.device.bytes - a.device.bytes)
    .slice(0, FLEET_LIST_ROWS)
  return (
    <div data-testid="overview-top-devices" className="min-w-0">
      <SubHead title="Top devices by traffic" sub={`${rangeLabel(range)} · bytes · share · flows`} />
      {top.length === 0 ? (
        <Empty>no flow traffic from any device in this range</Empty>
      ) : (
        <ul>
          {top.map((r) => {
            const share = total > 0 ? (r.device.bytes / total) * 100 : 0
            return (
              <li key={r.device.exporter} className="border-b border-line-soft">
                <DevicesLink
                  target={{ device: r.device.exporter }}
                  onOpen={onOpenDevices}
                  testId="overview-top-row"
                  className="block px-4 py-2 hover:bg-surface"
                >
                  <div className="flex items-baseline justify-between gap-3">
                    <div className="min-w-0 flex items-baseline gap-2">
                      <span
                        data-testid="overview-top-name"
                        className="font-mono text-[12.5px] text-text truncate"
                      >
                        {fleetName(r)}
                      </span>
                      {r.device.sys_name && (
                        <span className="font-mono italic text-[10.5px] text-faint shrink-0">
                          {r.device.exporter}
                        </span>
                      )}
                    </div>
                    <div className="font-mono text-[12px] tabular shrink-0 flex gap-3">
                      <span data-testid="overview-top-bytes" className="text-text">
                        {fmt.bytes(r.device.bytes)}
                      </span>
                      <span data-testid="overview-top-share" className="text-dim w-[52px] text-right">
                        {share.toFixed(1)}%
                      </span>
                      <span
                        data-testid="overview-top-flows"
                        className="text-dim min-w-[92px] text-right whitespace-nowrap"
                      >
                        {fmt.num(r.device.flows)} flows
                      </span>
                    </div>
                  </div>
                  <div className="mt-1.5 h-0.5 bg-line w-full overflow-hidden">
                    <div
                      className="h-full bg-accent"
                      style={{ width: `${Math.min(100, Math.max(0, share))}%` }}
                    />
                  </div>
                </DevicesLink>
              </li>
            )
          })}
        </ul>
      )}
      <div className="px-4 py-2 font-mono text-[11px]">
        <DevicesLink
          target={{ fleet: { sort: 'bytes', dir: 'desc' } }}
          onOpen={onOpenDevices}
          testId="overview-top-all"
          className="text-accent hover:underline"
        >
          all {fmt.num(rows.length)} devices by traffic
        </DevicesLink>
      </div>
    </div>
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
  // Unacknowledged alerts first, so acknowledged ones never push one
  // off the list. The sort is stable: newest first within each group.
  const top = [...alerts]
    .sort((a, b) => Number(a.state === 'acknowledged') - Number(b.state === 'acknowledged'))
    .slice(0, 5)
  const more = alerts.length - top.length
  const acked = summary?.acknowledged ?? 0
  // An acknowledged alert is still firing: it counts as unresolved.
  const unresolved =
    (summary?.open_critical ?? 0) +
    (summary?.open_warning ?? 0) +
    (summary?.open_info ?? 0) +
    acked
  // "all clear" only once /api/alerts/summary has actually answered.
  const sub = summaryError
    ? 'counts unavailable'
    : !summary
      ? '…'
      : unresolved === 0
        ? 'all clear'
        : `${unresolved} unresolved`
  return (
    <PanelShell
      title="Open alerts"
      sub={sub}
      testId="overview-alerts-panel"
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
              {acked > 0 && <span className="text-dim">{acked} acknowledged</span>}
              {unresolved === 0 && <span className="text-ok">no open alerts</span>}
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
        <Empty>no open or acknowledged alerts</Empty>
      ) : (
        <ul>
          {top.map((a) => {
            const age = alertAge(a)
            return (
              <li
                key={a.id}
                data-testid="overview-alert-row"
                className="px-4 py-2 border-b border-line-soft last:border-b-0 hover:bg-surface"
              >
                <div className="flex items-baseline gap-2.5">
                  <SeverityBadge sev={a.severity} />
                  <span className="font-mono text-[12.5px] text-text truncate flex-1">
                    {a.title}
                  </span>
                  {a.state === 'acknowledged' && (
                    <span
                      data-testid="overview-alert-acknowledged"
                      className="font-mono text-[10px] uppercase tracking-[0.08em] text-dim shrink-0"
                    >
                      acknowledged
                    </span>
                  )}
                  <span
                    data-testid="overview-alert-age"
                    title={age.title}
                    className="font-mono text-[10.5px] text-faint shrink-0 tabular"
                  >
                    {age.text}
                  </span>
                </div>
                <div className="font-mono text-[11px] text-dim truncate ml-[58px]">
                  {a.scope_display || a.scope}
                </div>
              </li>
            )
          })}
          {more > 0 && (
            <li
              data-testid="overview-alerts-more"
              className="px-4 py-2 font-mono text-[11px] text-dim"
            >
              +{more} more on the Alerts tab
            </li>
          )}
        </ul>
      )}
    </PanelShell>
  )
}

// alertAge is how long an alert has been open: since it first opened
// when the api says (first_opened_at), else since its newest open,
// labelled as a re-open because an earlier one cannot be ruled out.
function alertAge(a: Alert): { text: string; title: string } {
  const first = a.first_opened_at && !isEpoch(a.first_opened_at) ? a.first_opened_at : undefined
  const since = formatSince(secondsSince(first ?? a.opened_at, Date.now()))
  if (!first) return { text: `re-opened ${since}`, title: `last opened ${fmt.time(a.opened_at)}` }
  const reopened = new Date(a.opened_at).getTime() > new Date(first).getTime()
  return {
    text: `opened ${since}`,
    title: reopened
      ? `first opened ${fmt.time(first)} · last re-opened ${fmt.time(a.opened_at)}`
      : `opened ${fmt.time(first)}`,
  }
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
// ingest service via /api/health/ingest. Eleven tiles in pipeline
// order (listen → receive → parse → write) + three row stacks
// (parse records by source, parse errors by reason, write drops by
// table), then the device syslog listener's own block (SyslogBlock).
// The tiles count flow datagrams only; syslog is kept apart so a junk
// syslog stream cannot colour the flow figures. Two things are shared:
// "listeners" and "kernel drops" include the syslog socket, and "rows
// dropped" / "Write drops" include the device_logs table. The 503 case
// (api not configured to reach ingest) renders a tight empty state
// with the env-var hint.
//
// The counters are totals since the ingest process started, so they
// cannot say what is happening now. Each drop and error tile leads
// with the change over the last minute of polls (`recent`, see
// lib/ingestRecent) and takes its colour from that; the total is the
// smaller line under it. The badge is the same recent view of parse
// errors.
//
// listener_up, udp_socket_drops_total, batch_rows_dropped_total and
// dropped_unauthorized_total are newer than the endpoint: an older
// ingest omits them, and those tiles say "n/a" rather than a zero
// that would read as "no drops".
function IngestPanel({
  health,
  recent,
  loading,
  error,
}: {
  health?: IngestHealth
  recent: IngestRecent | null
  loading: boolean
  error: Error | null
}) {
  const notConfigured = ingestNotConfigured(error)
  const listeners = Object.entries(health?.listener_up ?? {})
  const listenersDown = listeners.filter(([, up]) => up === 0).map(([name]) => name)
  const totals = health ? ingestTotals(health) : undefined
  const writeDrops = health?.batch_rows_dropped_total
  const totalRecords = health
    ? health.parse_records_total.reduce((a, p) => a + p.value, 0)
    : 0
  const errRate = recent ? recentParseErrorPct(recent) : undefined
  const errTone =
    errRate === undefined
      ? 'text-faint'
      : errRate >= 5
        ? 'text-crit'
        : errRate >= 0.5
          ? 'text-warn'
          : 'text-ok'
  const errLabel =
    errRate === undefined
      ? 'PARSE …'
      : errRate < 0.5
        ? 'PARSE OK'
        : errRate < 5
          ? 'SOME PARSE ERRORS'
          : 'PARSE ERRORS'
  const tcLookups = health ? health.template_cache.hits + health.template_cache.misses : 0
  const tcRecentLookups = recent ? recent.templateHits + recent.templateMisses : 0
  const tcRecentRate =
    recent && tcRecentLookups > 0 ? (recent.templateMisses / tcRecentLookups) * 100 : undefined
  const tcTone =
    tcRecentRate === undefined
      ? 'text-faint'
      : tcRecentRate >= 5
        ? 'text-crit'
        : tcRecentRate >= 0.5
          ? 'text-warn'
          : 'text-ok'
  const windowLabel = recent ? `the last ${Math.round(recent.seconds)}s` : 'the last minute'
  const sub = health
    ? `+n = change over ${windowLabel} · totals since ingest started ${formatSince(health.uptime_seconds)}`
    : 'listeners, UDP receive, parse, ClickHouse writes'
  return (
    <PanelShell
      title="Ingest pipeline"
      sub={sub}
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
          <span
            data-testid="overview-parse-badge"
            className={`font-mono text-[10px] tracking-[0.06em] ${errTone}`}
          >
            {errLabel}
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
      ) : health && totals ? (
        <>
          <div className="grid grid-cols-2 md:grid-cols-3 xl:grid-cols-11 border-l border-t border-line-soft">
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
              k="not allowed"
              testId="overview-ingest-unauthorized"
              {...recentCell(
                totals.unauthorized,
                recent,
                recent?.unauthorized,
                undefined,
                'not reported by this ingest version',
                'datagrams refused by the exporter allowlist',
              )}
            />
            <Cell
              k="kernel drops"
              testId="overview-ingest-kernel-drops"
              {...recentCell(
                totals.kernelDrops,
                recent,
                recent?.kernelDrops,
                'text-warn',
                'kernel UDP socket drop counters are not available on this platform',
              )}
            />
            <Cell k="records" v={fmt.num(totalRecords)} />
            <Cell
              k="parse errors"
              testId="overview-ingest-parse-errors"
              {...recentCell(totals.parseErrors, recent, recent?.parseErrors, errTone, '')}
            />
            <Cell
              k="template miss"
              v={
                !recent ? '…' : tcRecentRate === undefined ? '—' : `${tcRecentRate.toFixed(2)}%`
              }
              tone={tcTone}
              sub={
                tcLookups > 0
                  ? `${((health.template_cache.misses / tcLookups) * 100).toFixed(2)}% since start`
                  : undefined
              }
            />
            <Cell
              k="emit errors"
              testId="overview-ingest-emit-errors"
              {...recentCell(totals.emitErrors, recent, recent?.emitErrors, 'text-crit', '')}
            />
            <Cell
              k="rows dropped"
              testId="overview-ingest-rows-dropped"
              {...recentCell(
                totals.rowsDropped,
                recent,
                recent?.rowsDropped,
                'text-crit',
                'not reported by this ingest version',
              )}
            />
            <Cell k="ring size" v={fmt.num(Math.round(health.ring_size))} />
          </div>
          <div className="grid grid-cols-1 lg:grid-cols-3 border-t border-line-soft">
            <PairList
              title="Records by source · since start"
              rows={health.parse_records_total}
              empty="no records"
              borderRight
            />
            <PairList
              title="Parse errors · since start"
              rows={health.parse_errors_total}
              empty="no errors"
              borderRight
            />
            <PairList
              title="Write drops · since start"
              rows={writeDrops ?? []}
              empty={writeDrops === undefined ? 'not reported by this ingest version' : 'no drops'}
            />
          </div>
          <SyslogBlock health={health} totals={totals} recent={recent} />
        </>
      ) : null}
    </PanelShell>
  )
}

// SyslogBlock is the device syslog listener's part of the ingest
// panel: datagrams received, those that were not syslog, and those
// refused before parsing, each as the change over the recent window
// with the total underneath, then every reason since ingest started.
// These are the listener's own counters; none of them is in the tiles
// above, except that a datagram the allowlist or an ignore refused is
// also in "not allowed" or the ignored count. Rows the writer could
// not store are under "rows dropped" and "Write drops" (device_logs).
//
// An ingest older than the listener reports no syslog block: "n/a",
// not zero. One that has the listener switched off has the block but
// no "syslog" listener, and the block says so in place of the tiles.
const SYSLOG_NA = 'not reported by this ingest version'

function SyslogBlock({
  health,
  totals,
  recent,
}: {
  health: IngestHealth
  totals: IngestTotals
  recent: IngestRecent | null
}) {
  const syslog = health.syslog
  const off = syslog !== undefined && health.listener_up?.['syslog'] === undefined
  const rows = syslog
    ? [
        ...reasonRows('malformed', syslog.malformed_total),
        ...reasonRows('dropped', syslog.dropped_total),
        { protocol: 'cut', label: 'stored, cut at the length cap', value: syslog.truncated_total ?? 0 },
      ]
    : []
  return (
    <div data-testid="overview-syslog" className="border-t border-line-soft">
      <div className="px-4 py-2 text-[10.5px] uppercase tracking-[0.1em] text-faint font-semibold border-b border-line-soft">
        Device syslog
      </div>
      {off ? (
        <div data-testid="overview-syslog-off" className="px-4 py-3 text-[12px] font-mono text-dim">
          syslog listener is off (FLOWSCOPE_SYSLOG_ADDR=off)
        </div>
      ) : (
        <div className="grid grid-cols-1 lg:grid-cols-3">
          <div className="lg:col-span-2 grid grid-cols-3 content-start border-l border-line-soft">
            <Cell
              k="syslog received"
              testId="overview-syslog-received"
              {...recentCell(
                totals.syslogReceived,
                recent,
                recent?.syslogReceived,
                undefined,
                SYSLOG_NA,
                'datagrams read from the syslog port',
              )}
            />
            <Cell
              k="syslog malformed"
              testId="overview-syslog-malformed"
              {...recentCell(
                totals.syslogMalformed,
                recent,
                recent?.syslogMalformed,
                'text-warn',
                SYSLOG_NA,
                'datagrams on the syslog port that are not syslog (no priority field); not stored',
              )}
            />
            <Cell
              k="syslog dropped"
              testId="overview-syslog-dropped"
              {...recentCell(
                totals.syslogDropped,
                recent,
                recent?.syslogDropped,
                'text-warn',
                SYSLOG_NA,
                "refused before parsing: ignored sender, not on the allowlist, over the per-sender rate limit, or too many senders. Ignored and not-allowed datagrams are also in the 'not allowed' tile / ignored count.",
              )}
            />
          </div>
          <div className="lg:border-l lg:border-line-soft" data-testid="overview-syslog-reasons">
            <PairList
              title="Syslog malformed, dropped and cut · since start"
              rows={rows}
              empty={syslog === undefined ? SYSLOG_NA : 'none'}
            />
          </div>
        </div>
      )}
    </div>
  )
}

// reasonRows turns a by-reason counter map into PairList rows, in
// reason order so the list does not reshuffle between polls. A map
// with no entries may arrive as null.
function reasonRows(
  kind: string,
  byReason: Record<string, number> | null | undefined,
): { protocol: string; label: string; value: number }[] {
  return Object.entries(byReason ?? {})
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([label, value]) => ({ protocol: kind, label, value }))
}

// recentCell fills a drop / error tile: the value is the counter's
// change over the recent window, coloured `tone` when above zero, and
// the total since ingest started goes underneath. total undefined =
// this ingest does not report the counter ("n/a", explained by
// naTitle); recent null = fewer than two polls yet ("…").
function recentCell(
  total: number | undefined,
  recent: IngestRecent | null,
  delta: number | undefined,
  tone: string | undefined,
  naTitle: string,
  title?: string,
): { v: string; tone?: string; sub?: string; title?: string } {
  if (total === undefined) return { v: 'n/a', tone: 'text-faint', title: naTitle }
  const sub = `${fmt.num(total)} since start`
  if (!recent || delta === undefined) return { v: '…', tone: 'text-faint', sub, title }
  return { v: `+${fmt.num(delta)}`, tone: delta > 0 ? tone : undefined, sub, title }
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
  storage,
  status,
}: {
  storage?: StorageHealth
  status: StorageStatus
}) {
  // These cells are what ClickHouse holds, whatever range is selected.
  const history = flowHistory(storage)
  const newest =
    storage && !isEpoch(storage.newest_observed) ? fmt.time(storage.newest_observed) : '—'
  const oldest =
    storage && history ? `about ${fmt.time(storage.oldest_observed)}` : '—'
  const kept = history
    ? `about ${fmtSpan(history.seconds)}${history.ttlDays ? ` of ${history.ttlDays}d TTL` : ''}`
    : '—'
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
      sub="flow history kept"
      testId="overview-storage-panel"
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
        <Cell k="newest flow" v={newest} />
        <Cell k="oldest flow" v={oldest} testId="overview-storage-oldest" />
        <Cell k="history kept" v={kept} testId="overview-storage-history" />
      </div>
      <div className="grid grid-cols-3 border-l border-line-soft">
        <Cell
          k="flow rows"
          v={storage ? fmt.num(storage.flows_rows_estimate) : '—'}
        />
        <Cell
          k="counter sample rows"
          v={storage ? fmt.num(storage.iface_counter_samples_rows_estimate) : '—'}
        />
        <Cell
          k="inventory rows"
          testId="overview-storage-inventory-rows"
          v={storage ? fmt.num(storage.device_inventory_rows_estimate) : '—'}
          title="rows in device_inventory: one per SNMP poll of a device, not a count of devices"
        />
      </div>
      <div className="px-4 py-3 text-[11.5px] text-faint border-t border-line-soft leading-[1.5]">
        Insert lag is the gap between now and the most recent flow row's observed timestamp.
        Rows/sec is computed over the trailing 60s. History kept is the age of the oldest flow
        row, read from part metadata, which can be up to a day early. Row counts come from{' '}
        <code className="bg-raise px-1 font-mono text-text">system.tables.total_rows</code> and
        are estimates on replicated clusters. Receive, parse and write drops are on the Ingest
        pipeline panel above.
      </div>
    </PanelShell>
  )
}

function Cell({
  k,
  v,
  tone,
  title,
  sub,
  testId,
}: {
  k: string
  v: string
  tone?: string
  // title overrides the default tooltip (the value itself).
  title?: string
  // sub is a smaller second line under the value.
  sub?: string
  testId?: string
}) {
  return (
    <div
      data-testid={testId}
      className="px-3 py-2.5 border-r border-b border-line-soft min-w-0 overflow-hidden"
    >
      <div className="text-[10px] uppercase tracking-[0.1em] text-faint font-semibold mb-0.5">
        {k}
      </div>
      <div
        title={title ?? v}
        className={`font-mono text-[13px] truncate tabular ${tone ?? 'text-text'}`}
      >
        {v}
      </div>
      {sub && (
        <div title={sub} className="font-mono text-[10px] text-faint truncate tabular">
          {sub}
        </div>
      )}
    </div>
  )
}

/* ----------------------------- Panel chrome ----------------------------- */

function PanelShell({
  title,
  sub,
  right,
  borderRight,
  testId,
  children,
}: {
  title: string
  sub?: string
  right?: ReactNode
  borderRight?: boolean
  testId?: string
  children: ReactNode
}) {
  return (
    <section data-testid={testId} className={borderRight ? 'lg:border-r lg:border-line' : ''}>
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

// secondsSince is the seconds from iso to refMs, never negative.
function secondsSince(iso: string, refMs: number): number {
  const t = new Date(iso).getTime()
  if (Number.isNaN(t)) return Infinity
  return Math.max(0, (refMs - t) / 1000)
}

function formatSince(seconds: number): string {
  if (!Number.isFinite(seconds)) return '—'
  if (seconds < 60) return `${Math.floor(seconds)}s ago`
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ago`
  if (seconds < 86400) return `${Math.floor(seconds / 3600)}h ago`
  return `${Math.floor(seconds / 86400)}d ago`
}

// flowHistory is how much flow history ClickHouse holds: the age of
// the oldest flow row on the server's clock, and the flows table's TTL
// when it could be read. The oldest time comes from part metadata and
// can be up to a day early, so every caller says "about". Null when
// the table is empty or the figure is unavailable.
function flowHistory(
  storage: StorageHealth | undefined,
): { seconds: number; ttlDays?: number } | null {
  if (!storage || isEpoch(storage.oldest_observed)) return null
  const now = storage.server_time ? new Date(storage.server_time).getTime() : Date.now()
  const seconds = (now - new Date(storage.oldest_observed).getTime()) / 1000
  if (!(seconds > 0)) return null
  return { seconds, ttlDays: storage.flows_ttl_days }
}

function fmtSpan(sec: number): string {
  if (sec < 60) return `${Math.round(sec)}s`
  if (sec < 3600) return `${Math.round(sec / 60)}m`
  if (sec < 86400) return `${(sec / 3600).toFixed(1)}h`
  return `${(sec / 86400).toFixed(1)}d`
}
