import type { IngestHealth } from '../api'

// The ingest counters in /api/health/ingest are totals since the ingest
// process started. What is happening now is the change between polls:
// the Overview keeps the polls of the last RECENT_WINDOW_MS and reports
// the newest minus the oldest from the same ingest process.

export const RECENT_WINDOW_MS = 60_000

export type IngestSample = { at: number; health: IngestHealth }

// IngestTotals is each counter summed over its labels. undefined = the
// ingest does not report it (older version, or kernel counters not
// available on its platform), which is not zero.
export type IngestTotals = {
  datagrams: number
  parseErrors: number
  templateHits: number
  templateMisses: number
  emitErrors: number
  kernelDrops: number | undefined
  rowsDropped: number | undefined
  unauthorized: number | undefined
  ignored: number | undefined
  // The device syslog listener's counters, apart from the flow ones
  // above: datagrams read from the syslog socket, those that were not
  // syslog, and those refused before parsing (every reason summed).
  // syslogGateDropped is the part of syslogDropped that the allowlist
  // or an ignore refused, which `unauthorized` and `ignored` above
  // count too.
  syslogReceived: number | undefined
  syslogMalformed: number | undefined
  syslogDropped: number | undefined
  syslogGateDropped: number | undefined
}

const sum = (xs: number[]) => xs.reduce((a, v) => a + v, 0)

export function ingestTotals(h: IngestHealth): IngestTotals {
  const kernel = Object.values(h.udp_socket_drops_total ?? {})
  const sl = h.syslog
  // A map with no entries may arrive as null.
  const dropped: Record<string, number> = sl?.dropped_total ?? {}
  return {
    datagrams: sum(Object.values(h.udp_received_total ?? {})),
    parseErrors: sum(h.parse_errors_total.map((p) => p.value)),
    templateHits: h.template_cache.hits,
    templateMisses: h.template_cache.misses,
    emitErrors: sum(Object.values(h.emit_errors_total ?? {})),
    kernelDrops: kernel.length === 0 ? undefined : sum(kernel),
    rowsDropped:
      h.batch_rows_dropped_total === undefined
        ? undefined
        : sum(h.batch_rows_dropped_total.map((p) => p.value)),
    unauthorized: h.dropped_unauthorized_total,
    ignored: h.dropped_ignored_total,
    syslogReceived: sl?.received_total,
    syslogMalformed: sl ? sum(Object.values(sl.malformed_total ?? {})) : undefined,
    syslogDropped: sl ? sum(Object.values(dropped)) : undefined,
    syslogGateDropped: sl ? (dropped.ignored ?? 0) + (dropped.unauthorized ?? 0) : undefined,
  }
}

// restarted reports whether cur, from the process that also answered
// prev (the same started_at), shows that process's counters beginning
// again: a shorter uptime, or a counter that went down. cur minus prev
// would then be meaningless.
function restarted(prev: IngestHealth, cur: IngestHealth): boolean {
  if (cur.uptime_seconds < prev.uptime_seconds) return true
  const a = ingestTotals(prev)
  const b = ingestTotals(cur)
  return (Object.keys(a) as (keyof IngestTotals)[]).some((k) => {
    const x = a[k]
    const y = b[k]
    return x !== undefined && y !== undefined && y < x
  })
}

// pushSample appends s and drops the samples older than the window.
// Samples are kept per ingest process (started_at): with several
// ingest replicas behind one address, successive polls can be answered
// by different processes, and a poll from one says nothing about the
// counters of another. When s shows its own process's counters began
// again, that process's earlier samples are dropped.
export function pushSample(samples: IngestSample[], s: IngestSample): IngestSample[] {
  let kept = samples.filter((x) => s.at - x.at <= RECENT_WINDOW_MS)
  const same = kept.filter((x) => x.health.started_at === s.health.started_at)
  const prev = same[same.length - 1]
  if (prev && restarted(prev.health, s.health)) {
    kept = kept.filter((x) => x.health.started_at !== s.health.started_at)
  }
  return [...kept, s]
}

// IngestRecent is the change in each counter over the last `seconds`.
export type IngestRecent = { seconds: number } & IngestTotals

// ingestRecent is the newest sample minus the oldest one held from the
// same ingest process; null until two polls of that process are held.
export function ingestRecent(samples: IngestSample[]): IngestRecent | null {
  const last = samples[samples.length - 1]
  if (!last) return null
  const first = samples.find((x) => x.health.started_at === last.health.started_at)
  if (!first || first === last) return null
  const a = ingestTotals(first.health)
  const b = ingestTotals(last.health)
  const d = (x: number, y: number) => Math.max(0, y - x)
  const opt = (x: number | undefined, y: number | undefined) =>
    x === undefined || y === undefined ? undefined : d(x, y)
  return {
    seconds: (last.at - first.at) / 1000,
    datagrams: d(a.datagrams, b.datagrams),
    parseErrors: d(a.parseErrors, b.parseErrors),
    templateHits: d(a.templateHits, b.templateHits),
    templateMisses: d(a.templateMisses, b.templateMisses),
    emitErrors: d(a.emitErrors, b.emitErrors),
    kernelDrops: opt(a.kernelDrops, b.kernelDrops),
    rowsDropped: opt(a.rowsDropped, b.rowsDropped),
    unauthorized: opt(a.unauthorized, b.unauthorized),
    ignored: opt(a.ignored, b.ignored),
    syslogReceived: opt(a.syslogReceived, b.syslogReceived),
    syslogMalformed: opt(a.syslogMalformed, b.syslogMalformed),
    syslogDropped: opt(a.syslogDropped, b.syslogDropped),
    syslogGateDropped: opt(a.syslogGateDropped, b.syslogGateDropped),
  }
}

// recentParseErrorPct is failed datagrams as a % of the datagrams
// ingest tried to parse in the window. Both counters count datagrams;
// those the allowlist refused, and those from ignored senders, were
// never parsed. (An ignored sFlow agent behind another UDP source is
// dropped after parsing; counting it as unparsed only makes the
// percentage err on the high side.)
//
// The two refusal counters also count the syslog datagrams the same
// gate refused, and those were never in `datagrams` (syslog has its
// own received counter), so they are taken back out before the
// subtraction. A syslog datagram that is not syslog is counted in
// syslogMalformed, never in parseErrors, so a junk syslog stream
// cannot move this figure.
export function recentParseErrorPct(r: IngestRecent): number {
  if (r.parseErrors === 0) return 0
  const flowRefused = Math.max(0, (r.unauthorized ?? 0) + (r.ignored ?? 0) - (r.syslogGateDropped ?? 0))
  const attempts = Math.max(r.parseErrors, r.datagrams - flowRefused)
  return (r.parseErrors / attempts) * 100
}
