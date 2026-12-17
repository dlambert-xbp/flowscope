import { describe, expect, it } from 'vitest'
import type { IngestHealth } from '../api'
import { ingestRecent, ingestTotals, pushSample, recentParseErrorPct, type IngestSample } from './ingestRecent'

type Syslog = NonNullable<IngestHealth['syslog']>

// health is one /api/health/ingest answer: a flow pipeline with
// `datagrams` received and `parseErrors` failed, and whatever else the
// case sets.
function health(over: Partial<IngestHealth> & { datagrams?: number; parseErrors?: number } = {}): IngestHealth {
  const { datagrams = 0, parseErrors = 0, ...rest } = over
  return {
    started_at: '2026-12-17T08:00:00Z',
    uptime_seconds: 3600,
    udp_received_total: { sflow: datagrams },
    parse_records_total: [],
    parse_errors_total: parseErrors ? [{ protocol: 'sflow.v5', label: 'short', value: parseErrors }] : [],
    emit_errors_total: {},
    template_cache: { hits: 0, misses: 0, size: 0 },
    ring_size: 0,
    ...rest,
  }
}

function syslog(over: Partial<Syslog> = {}): Syslog {
  return { received_total: 0, parsed_total: 0, malformed_total: {}, dropped_total: {}, truncated_total: 0, ...over }
}

// recentOf is the change between two answers taken ten seconds apart.
function recentOf(first: IngestHealth, last: IngestHealth) {
  let samples: IngestSample[] = []
  samples = pushSample(samples, { at: 1_000, health: first })
  samples = pushSample(samples, { at: 11_000, health: { ...last, uptime_seconds: first.uptime_seconds + 10 } })
  const r = ingestRecent(samples)
  if (!r) throw new Error('two samples of one process must give a recent view')
  return r
}

describe('ingestTotals: syslog', () => {
  it('leaves the syslog figures undefined for an ingest that does not report them', () => {
    const t = ingestTotals(health({ datagrams: 10 }))
    expect(t.syslogReceived).toBeUndefined()
    expect(t.syslogMalformed).toBeUndefined()
    expect(t.syslogDropped).toBeUndefined()
    expect(t.syslogGateDropped).toBeUndefined()
  })

  it('sums malformed and dropped over their reasons', () => {
    const t = ingestTotals(
      health({
        syslog: syslog({
          received_total: 1000,
          parsed_total: 900,
          malformed_total: { empty: 3, no_pri: 20, bad_pri: 7 },
          dropped_total: { ignored: 10, unauthorized: 5, rate_limited: 50, sender_table_full: 5 },
        }),
      }),
    )
    expect(t.syslogReceived).toBe(1000)
    expect(t.syslogMalformed).toBe(30)
    expect(t.syslogDropped).toBe(70)
    // Only what the allowlist or an ignore refused.
    expect(t.syslogGateDropped).toBe(15)
  })

  it('reads a listener that has counted nothing as zero, not as unreported', () => {
    const t = ingestTotals(health({ syslog: syslog() }))
    expect(t.syslogReceived).toBe(0)
    expect(t.syslogMalformed).toBe(0)
    expect(t.syslogDropped).toBe(0)
    expect(t.syslogGateDropped).toBe(0)
  })

  it('takes a reason map that arrived as null for an empty one', () => {
    const empty = syslog({ received_total: 4 })
    const t = ingestTotals(
      health({
        syslog: { ...empty, malformed_total: null, dropped_total: null } as unknown as Syslog,
      }),
    )
    expect(t.syslogReceived).toBe(4)
    expect(t.syslogMalformed).toBe(0)
    expect(t.syslogDropped).toBe(0)
    expect(t.syslogGateDropped).toBe(0)
  })

  it('keeps syslog out of the flow figures', () => {
    const t = ingestTotals(
      health({
        datagrams: 500,
        parseErrors: 2,
        syslog: syslog({ received_total: 9000, malformed_total: { no_pri: 8000 } }),
      }),
    )
    expect(t.datagrams).toBe(500)
    expect(t.parseErrors).toBe(2)
  })
})

describe('ingestRecent: syslog', () => {
  it('stays undefined when the ingest does not report syslog', () => {
    const r = recentOf(health({ datagrams: 100 }), health({ datagrams: 200 }))
    expect(r.datagrams).toBe(100)
    expect(r.syslogReceived).toBeUndefined()
    expect(r.syslogMalformed).toBeUndefined()
    expect(r.syslogDropped).toBeUndefined()
    expect(r.syslogGateDropped).toBeUndefined()
  })

  it('is the change between the two polls', () => {
    const r = recentOf(
      health({
        syslog: syslog({
          received_total: 100,
          malformed_total: { no_pri: 4 },
          dropped_total: { rate_limited: 10, ignored: 1 },
        }),
      }),
      health({
        syslog: syslog({
          received_total: 160,
          malformed_total: { no_pri: 4, empty: 3 },
          dropped_total: { rate_limited: 30, ignored: 2, unauthorized: 6 },
        }),
      }),
    )
    expect(r.seconds).toBe(10)
    expect(r.syslogReceived).toBe(60)
    expect(r.syslogMalformed).toBe(3)
    expect(r.syslogDropped).toBe(27)
    expect(r.syslogGateDropped).toBe(7)
  })

  it('starts again when a syslog counter goes down under the same start time', () => {
    const before = health({ syslog: syslog({ received_total: 500 }) })
    const after = health({ syslog: syslog({ received_total: 5 }), uptime_seconds: 3700 })
    let samples: IngestSample[] = []
    samples = pushSample(samples, { at: 1_000, health: before })
    samples = pushSample(samples, { at: 6_000, health: after })
    expect(samples).toHaveLength(1)
    expect(ingestRecent(samples)).toBeNull()
  })
})

describe('recentParseErrorPct', () => {
  it('is failed datagrams over those ingest tried to parse', () => {
    const r = recentOf(health(), health({ datagrams: 1000, parseErrors: 50 }))
    expect(recentParseErrorPct(r)).toBeCloseTo(5)
  })

  it('leaves out flow datagrams the allowlist or an ignore refused', () => {
    const r = recentOf(
      health({ dropped_unauthorized_total: 0, dropped_ignored_total: 0 }),
      health({ datagrams: 1000, parseErrors: 50, dropped_unauthorized_total: 400, dropped_ignored_total: 100 }),
    )
    expect(recentParseErrorPct(r)).toBeCloseTo(10)
  })

  it('is not moved by a burst of refused syslog datagrams', () => {
    // 5000 syslog datagrams from a sender not on the allowlist: they
    // are in dropped_unauthorized_total, and were never among the 1000
    // flow datagrams.
    const quiet = recentOf(
      health({ dropped_unauthorized_total: 0, dropped_ignored_total: 0, syslog: syslog() }),
      health({ datagrams: 1000, parseErrors: 50, dropped_unauthorized_total: 0, dropped_ignored_total: 0, syslog: syslog() }),
    )
    const burst = recentOf(
      health({ dropped_unauthorized_total: 0, dropped_ignored_total: 0, syslog: syslog() }),
      health({
        datagrams: 1000,
        parseErrors: 50,
        dropped_unauthorized_total: 5000,
        dropped_ignored_total: 0,
        syslog: syslog({ received_total: 5000, dropped_total: { unauthorized: 5000 } }),
      }),
    )
    expect(recentParseErrorPct(quiet)).toBeCloseTo(5)
    expect(recentParseErrorPct(burst)).toBeCloseTo(5)
  })

  it('still leaves out refused flow datagrams when syslog was refused too', () => {
    const r = recentOf(
      health({ dropped_unauthorized_total: 0, dropped_ignored_total: 0, syslog: syslog() }),
      health({
        datagrams: 1000,
        parseErrors: 50,
        dropped_unauthorized_total: 700,
        dropped_ignored_total: 100,
        syslog: syslog({ received_total: 300, dropped_total: { unauthorized: 200, ignored: 100, rate_limited: 40 } }),
      }),
    )
    // 800 refused, 300 of them syslog: 500 flow datagrams never parsed.
    expect(recentParseErrorPct(r)).toBeCloseTo(10)
  })

  it('never counts malformed syslog as a parse error', () => {
    const r = recentOf(
      health({ syslog: syslog() }),
      health({
        datagrams: 1000,
        syslog: syslog({ received_total: 9000, malformed_total: { no_pri: 9000 } }),
      }),
    )
    expect(r.parseErrors).toBe(0)
    expect(r.syslogMalformed).toBe(9000)
    expect(recentParseErrorPct(r)).toBe(0)
  })

  it('is never above 100, whatever the counters say', () => {
    const r = recentOf(
      health({ dropped_unauthorized_total: 0 }),
      health({ datagrams: 10, parseErrors: 10, dropped_unauthorized_total: 500 }),
    )
    expect(recentParseErrorPct(r)).toBe(100)
  })
})
