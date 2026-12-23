package store

import (
	"context"
	"fmt"
	"net/netip"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// The per-minute counter rollup (migration 000035). Rate reads over
// long ranges read iface_counter_rollup_1m, one row per interface per
// minute, instead of every counter sample.
//
// A row holds the first and the last sample of its UTC minute (time and
// counter values). counterSpansSQL turns consecutive rows into spans:
//
//   - a span ends at a minute's last sample and starts at the last
//     sample of the previous minute present for the interface in the
//     range (minutes with no sample are skipped, as the per-sample diff
//     skipped the gap), or, for the first minute in the range, at the
//     minute's own first sample;
//   - its bytes are the step from the previous minute's last sample to
//     this minute's first (one sample-to-sample step, exact) plus the
//     step from this minute's first sample to its last (the sum of the
//     sample steps inside the minute), each read as 0 when the counter
//     went back (a reset or a wrap), as the per-sample diffs did;
//   - its rate is bytes * 8 / the span's length.
//
// So with no reset the spans' bytes add up to exactly what the
// per-sample diffs add up to. A reset inside a minute loses that
// minute's traffic up to the reset (the per-sample diffs lose only the
// step across it); one between two minutes loses nothing more. A rate
// is an average over a span of about a minute (shorter at the start of
// the range, or for the minute still filling at its end), not over one
// sample step: a "peak" read from spans is the highest ~1-minute
// average.

// counterRollupTable is the rollup table's name.
const counterRollupTable = "iface_counter_rollup_1m"

// counterRollupStep is the rollup's bucket width.
const counterRollupStep = 60 * time.Second

// counterRollupSelect is the select list and source of the rollup:
// migration 000035's view, and BackfillCounterRollup. Keep the two the
// same.
const counterRollupSelect = `
    exporter,
    ifindex,
    toStartOfMinute(toDateTime(ts, 'UTC')) AS bucket,
    min(ts) AS first_ts,
    max(ts) AS last_ts,
    argMinState(in_octets, ts)    AS first_in_octets,
    argMaxState(in_octets, ts)    AS last_in_octets,
    argMinState(out_octets, ts)   AS first_out_octets,
    argMaxState(out_octets, ts)   AS last_out_octets,
    argMinState(in_packets, ts)   AS first_in_packets,
    argMaxState(in_packets, ts)   AS last_in_packets,
    argMinState(out_packets, ts)  AS first_out_packets,
    argMaxState(out_packets, ts)  AS last_out_packets,
    argMinState(in_errors, ts)    AS first_in_errors,
    argMaxState(in_errors, ts)    AS last_in_errors,
    argMinState(out_errors, ts)   AS first_out_errors,
    argMaxState(out_errors, ts)   AS last_out_errors,
    argMinState(in_discards, ts)  AS first_in_discards,
    argMaxState(in_discards, ts)  AS last_in_discards,
    argMinState(out_discards, ts) AS first_out_discards,
    argMaxState(out_discards, ts) AS last_out_discards
FROM iface_counter_samples`

// rollupBucketPredicate is the predicate on the rollup's bucket column
// for tr: every minute that overlaps the range, whole. The range is so
// widened to whole minutes, at most 59 s before its start (and, for an
// absolute range, at most 59 s past its end).
func rollupBucketPredicate(tr TimeRange) (string, []any) {
	if tr.IsAbsolute() {
		return "bucket >= ? AND bucket < ?", []any{tr.From.UTC().Truncate(time.Minute), tr.To}
	}
	w := tr.Window
	if w <= 0 {
		w = 5 * time.Minute
	}
	return "bucket >= toStartOfMinute(now() - INTERVAL ? SECOND)", []any{uint64(w.Seconds())}
}

// counterSpansSQL is a query over the rollup with one row per
// (exporter, ifindex, bucket) in the range: the span ending at that
// minute's last sample (see the comment at the top of this file).
// Columns: exporter, ifindex, bucket, l_ts (the span's end), dt_ms (its
// length, 0 when the minute is the first in the range and has one
// sample: no span), in_bps, out_bps (0 when dt_ms is 0).
//
// where is the predicate on the rollup (bucket range, exporter,
// ifindex, hidden senders), placeholders and all.
func counterSpansSQL(where string) string {
	return `
SELECT
    exporter, ifindex, bucket, l_ts,
    date_diff('millisecond', if(rn > 1, p_ts, f_ts), l_ts) AS dt_ms,
    if(rn > 1 AND f_in  >= p_in,  f_in  - p_in,  0) + if(l_in  >= f_in,  l_in  - f_in,  0) AS d_in,
    if(rn > 1 AND f_out >= p_out, f_out - p_out, 0) + if(l_out >= f_out, l_out - f_out, 0) AS d_out,
    if(dt_ms > 0, toFloat64(d_in)  * 8000 / dt_ms, 0) AS in_bps,
    if(dt_ms > 0, toFloat64(d_out) * 8000 / dt_ms, 0) AS out_bps
FROM (
    SELECT
        exporter, ifindex, bucket, f_ts, l_ts, f_in, l_in, f_out, l_out,
        row_number() OVER w AS rn,
        lagInFrame(l_ts)  OVER w AS p_ts,
        lagInFrame(l_in)  OVER w AS p_in,
        lagInFrame(l_out) OVER w AS p_out
    FROM (
        SELECT
            exporter, ifindex, bucket,
            min(first_ts) AS f_ts,
            max(last_ts)  AS l_ts,
            argMinMerge(first_in_octets)  AS f_in,
            argMaxMerge(last_in_octets)   AS l_in,
            argMinMerge(first_out_octets) AS f_out,
            argMaxMerge(last_out_octets)  AS l_out
        FROM ` + counterRollupTable + `
        WHERE ` + where + `
        GROUP BY exporter, ifindex, bucket
    )
    WINDOW w AS (PARTITION BY exporter, ifindex ORDER BY bucket ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)
)`
}

// counterRollupBackfillName is the prefix of the backfill's rows in
// _flowscope_migrations:
//
//   - the name alone: every sample that predates migration 000035's view
//     is in the rollup. Readers then always read the rollup;
//   - name + "." + YYYYMMDD: that UTC day is copied;
//   - name + "." + YYYYMMDD + "." + exporter: that exporter's samples of
//     that day are copied, so a day longer than one init run's budget
//     still gets done over several runs.
const counterRollupBackfillName = "000035_iface_counter_rollup.backfill"

// counterRollupMigration is the migration that creates the rollup's
// view. Its applied_at says when the view started rolling up inserts:
// samples of later days are all the view's, and the backfill starts at
// that day.
const counterRollupMigration = "000035_iface_counter_rollup.sql"

func backfillDayMark(day time.Time) string {
	return counterRollupBackfillName + "." + day.Format("20060102")
}

// BackfillCounterRollup copies the counter samples stored before
// migration 000035 into iface_counter_rollup_1m, one statement per day
// and exporter, newest day first (recent history is what is looked at
// most), from the day the migration ran back to the oldest sample. It
// records each exporter-day and each day as it finishes it, and the
// whole once done; once that is recorded it returns at once. Run by
// cmd/init after the migrations.
//
// budget bounds one run (0: no bound): once it is spent the run stops
// after the statement in flight and returns how many days are left, and
// the next run carries on from there. Readers fall back to the samples
// for a range that starts before the oldest day copied so far
// (counterRollupCovers), so a partial backfill shows nothing wrong,
// only slower.
//
// A day and an exporter is one day partition and a prefix of the
// samples' sort key (exporter, ifindex, ts): each statement reads just
// those rows and holds one exporter-day of groups in memory, whatever
// the size of the table. The rollup's merge functions give the same
// answer for a sample seen twice, so the minutes the view has already
// rolled up, a day copied twice by two init containers at once, or an
// exporter-day copied again after a stop, change nothing. A sample that
// was being inserted while the view was created and is missed even so
// would only make the rollup's spans around it longer, not wrong.
//
// progress, if not nil, is called after each whole day with the day
// and how many days are left.
func BackfillCounterRollup(ctx context.Context, conn driver.Conn, budget time.Duration, progress func(day time.Time, left int)) (daysLeft int, err error) {
	start := time.Now()
	spent := func() bool { return budget > 0 && time.Since(start) >= budget }

	done, err := backfillMarks(ctx, conn)
	if err != nil {
		return 0, err
	}
	if done[counterRollupBackfillName] {
		return 0, nil
	}
	var (
		n      uint64
		oldest time.Time
	)
	if err := conn.QueryRow(ctx, `SELECT count(), min(ts) FROM iface_counter_samples SETTINGS max_execution_time = 0`).Scan(&n, &oldest); err != nil {
		return 0, fmt.Errorf("store: rollup backfill: sample range: %w", err)
	}
	if n > 0 {
		var viewSince time.Time
		if err := conn.QueryRow(ctx, `SELECT min(applied_at) FROM _flowscope_migrations WHERE name = ?`, counterRollupMigration).Scan(&viewSince); err != nil {
			return 0, fmt.Errorf("store: rollup backfill: when the view was created: %w", err)
		}
		if viewSince.Unix() <= 0 {
			// Not recorded (min over no rows): start at today.
			viewSince = time.Now()
		}
		first := oldest.UTC().Truncate(24 * time.Hour)
		last := viewSince.UTC().Truncate(24 * time.Hour)
		for day := last; !day.Before(first); day = day.Add(-24 * time.Hour) {
			left := int(day.Sub(first) / (24 * time.Hour)) // days older than this one
			if done[backfillDayMark(day)] {
				continue
			}
			finished, err := backfillCounterRollupDay(ctx, conn, day, done, spent)
			if err != nil {
				return 0, err
			}
			if !finished {
				return left + 1, nil
			}
			if err := markBackfill(ctx, conn, backfillDayMark(day)); err != nil {
				return 0, err
			}
			if progress != nil {
				progress(day, left)
			}
			if left > 0 && spent() {
				return left, nil
			}
		}
	}
	if err := markBackfill(ctx, conn, counterRollupBackfillName); err != nil {
		return 0, err
	}
	return 0, nil
}

// backfillCounterRollupDay copies one UTC day of samples into the
// rollup, one statement per exporter, skipping exporters already
// recorded for the day. It stops before an exporter once spent says so,
// with finished false; it always copies at least one, so a run makes
// progress whatever its budget.
func backfillCounterRollupDay(ctx context.Context, conn driver.Conn, day time.Time, done map[string]bool, spent func() bool) (finished bool, err error) {
	end := day.Add(24 * time.Hour)
	label := day.Format("2006-01-02")
	rows, err := conn.Query(ctx, `
SELECT DISTINCT exporter FROM iface_counter_samples
WHERE ts >= ? AND ts < ?
SETTINGS max_execution_time = 0`, day, end)
	if err != nil {
		return false, fmt.Errorf("store: rollup backfill %s: exporters: %w", label, err)
	}
	var exporters []netip.Addr
	for rows.Next() {
		var e netip.Addr
		if err := rows.Scan(&e); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("store: rollup backfill %s: exporters: %w", label, err)
		}
		exporters = append(exporters, e)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return false, fmt.Errorf("store: rollup backfill %s: exporters: %w", label, err)
	}
	q := `INSERT INTO ` + counterRollupTable + `
SELECT` + counterRollupSelect + `
WHERE exporter = ? AND ts >= ? AND ts < ?
GROUP BY exporter, ifindex, bucket
SETTINGS max_execution_time = 0`
	copied := 0
	for _, e := range exporters {
		mark := backfillDayMark(day) + "." + e.Unmap().String()
		if done[mark] {
			continue
		}
		if copied > 0 && spent() {
			return false, nil
		}
		if err := conn.Exec(ctx, q, toIPv6(e), day, end); err != nil {
			return false, fmt.Errorf("store: rollup backfill %s %s: %w", label, e.Unmap(), err)
		}
		if err := markBackfill(ctx, conn, mark); err != nil {
			return false, err
		}
		copied++
	}
	return true, nil
}

// backfillMarks reads the backfill's rows of _flowscope_migrations.
func backfillMarks(ctx context.Context, conn driver.Conn) (map[string]bool, error) {
	rows, err := conn.Query(ctx, `SELECT name FROM _flowscope_migrations WHERE startsWith(name, ?)`, counterRollupBackfillName)
	if err != nil {
		return nil, fmt.Errorf("store: rollup backfill: read progress: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("store: rollup backfill: read progress: %w", err)
		}
		out[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: rollup backfill: read progress: %w", err)
	}
	return out, nil
}

func markBackfill(ctx context.Context, conn driver.Conn, name string) error {
	if err := conn.Exec(ctx,
		"INSERT INTO _flowscope_migrations (name, applied_at) VALUES (?, now64(3))", name,
	); err != nil {
		return fmt.Errorf("store: rollup backfill: record %s: %w", name, err)
	}
	return nil
}

// Which ranges the rollup can answer.
//
// While the backfill is not done, the rollup holds every minute from
// the oldest day it has recorded onwards: the backfill goes newest day
// first from the day the view was created, recording a day only once it
// is whole, and the view has every insert since. A range that starts
// before that day is read from the samples, as before the rollup;
// without that, the days not copied yet would read as no traffic. Once
// the backfill is recorded as done, everything is read from the rollup.

// rollupCoverageTTL is how long a reader trusts what it last read of
// the backfill's progress. Done is trusted for good.
const rollupCoverageTTL = 30 * time.Second

type rollupCoverage struct {
	done    bool      // the backfill is done: the rollup answers any range
	partial bool      // some days are copied: the rollup answers from since
	since   time.Time // the oldest day copied, when partial
	readAt  time.Time
}

// rollupCoverageCache holds the last read of the backfill's progress per
// connection (one per ClickHouse database). mu guards entries.
type rollupCoverageCache struct {
	mu      sync.Mutex
	entries map[driver.Conn]rollupCoverage
}

var coverageCache = &rollupCoverageCache{entries: map[driver.Conn]rollupCoverage{}}

func readRollupCoverage(ctx context.Context, conn driver.Conn) (rollupCoverage, error) {
	coverageCache.mu.Lock()
	c, ok := coverageCache.entries[conn]
	coverageCache.mu.Unlock()
	if ok && (c.done || time.Since(c.readAt) < rollupCoverageTTL) {
		return c, nil
	}
	// Only the done row and the day rows: the exporter-day rows are
	// longer than either.
	rows, err := conn.Query(ctx, `
SELECT name FROM _flowscope_migrations
WHERE startsWith(name, ?) AND length(name) IN (?, ?)`,
		counterRollupBackfillName, uint64(len(counterRollupBackfillName)), uint64(len(counterRollupBackfillName)+9))
	if err != nil {
		return rollupCoverage{}, fmt.Errorf("store: read rollup backfill progress: %w", err)
	}
	defer func() { _ = rows.Close() }()
	c = rollupCoverage{readAt: time.Now()}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return rollupCoverage{}, fmt.Errorf("store: read rollup backfill progress: %w", err)
		}
		if name == counterRollupBackfillName {
			c.done = true
			continue
		}
		day, err := time.Parse("20060102", name[len(counterRollupBackfillName)+1:])
		if err != nil {
			continue
		}
		if !c.partial || day.Before(c.since) {
			c.partial, c.since = true, day
		}
	}
	if err := rows.Err(); err != nil {
		return rollupCoverage{}, fmt.Errorf("store: read rollup backfill progress: %w", err)
	}
	coverageCache.mu.Lock()
	coverageCache.entries[conn] = c
	coverageCache.mu.Unlock()
	return c, nil
}

// counterRollupCovers says whether a read of counter rates over tr may
// use the rollup, or must read the samples because the backfill has not
// reached the start of tr yet.
func counterRollupCovers(ctx context.Context, conn driver.Conn, tr TimeRange) (bool, error) {
	c, err := readRollupCoverage(ctx, conn)
	if err != nil {
		return false, err
	}
	if c.done {
		return true, nil
	}
	if !c.partial {
		return false, nil
	}
	start := tr.From
	if !tr.IsAbsolute() {
		w := tr.Window
		if w <= 0 {
			w = 5 * time.Minute
		}
		// A minute's slack for the rounding down to the minute and for
		// ClickHouse's clock, which trailing ranges are measured on.
		start = time.Now().Add(-w - time.Minute)
	}
	return !start.Before(c.since), nil
}

// counterSeriesRawMaxSeconds is the longest range, in seconds, an
// interface chart is drawn from the samples themselves, one point per
// sample step. Longer ranges are drawn from the rollup, one point per
// minute.
const counterSeriesRawMaxSeconds = 3600

// counterRangeSource is where the counter data of tr is read from: the
// rollup's minutes overlapping tr when rollup (counterRollupCovers),
// else the samples in tr. Both tables have exporter and ifindex.
func counterRangeSource(tr TimeRange, rollup bool) (table, pred string, args []any) {
	if rollup {
		pred, args = rollupBucketPredicate(tr)
		return counterRollupTable, pred, args
	}
	pred, args = tr.Predicate("ts")
	return "iface_counter_samples", pred, args
}

// counterInterfacesRollupSQL is the interface list's counter rates from
// the rollup: CTEs ending in agg (exporter, ifindex, last_seen,
// in_latest, out_latest, in_peak, out_peak). latest is the newest span,
// peak the highest. where is the predicate on the rollup.
func counterInterfacesRollupSQL(where string) string {
	return `spans AS (` + counterSpansSQL(where) + `),
agg AS (
    SELECT
        exporter,
        ifindex,
        max(l_ts) AS last_seen,
        toUInt64(argMaxIf(in_bps, bucket, dt_ms > 0))  AS in_latest,
        toUInt64(argMaxIf(out_bps, bucket, dt_ms > 0)) AS out_latest,
        toUInt64(maxIf(in_bps, dt_ms > 0))  AS in_peak,
        toUInt64(maxIf(out_bps, dt_ms > 0)) AS out_peak
    FROM spans
    GROUP BY exporter, ifindex
)`
}

// counterInterfacesSamplesSQL is the same agg from the samples
// themselves, one rate per sample step, as the list read it before the
// rollup: for a range the backfill has not reached yet. latest is the
// newest step, peak the highest. The first sample of an interface in
// the range has no step before it and gives no rate (lagInFrame would
// give it the epoch and 0, a small false rate), but still lists the
// interface. where is the predicate on iface_counter_samples.
func counterInterfacesSamplesSQL(where string) string {
	return `diffed AS (
    SELECT
        ts,
        exporter,
        ifindex,
        row_number() OVER w AS rn,
        toFloat64(in_octets - lagInFrame(in_octets) OVER w) AS d_in,
        toFloat64(out_octets - lagInFrame(out_octets) OVER w) AS d_out,
        date_diff('millisecond', lagInFrame(ts) OVER w, ts) AS dt_ms
    FROM iface_counter_samples
    WHERE ` + where + `
    WINDOW w AS (PARTITION BY exporter, ifindex ORDER BY ts ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)
),
agg AS (
    SELECT
        exporter,
        ifindex,
        max(ts) AS last_seen,
        toUInt64(argMaxIf(if(d_in >= 0, d_in * 8000 / dt_ms, 0), ts, rn > 1 AND dt_ms > 0))  AS in_latest,
        toUInt64(argMaxIf(if(d_out >= 0, d_out * 8000 / dt_ms, 0), ts, rn > 1 AND dt_ms > 0)) AS out_latest,
        toUInt64(maxIf(if(d_in >= 0, d_in * 8000 / dt_ms, 0), rn > 1 AND dt_ms > 0))  AS in_peak,
        toUInt64(maxIf(if(d_out >= 0, d_out * 8000 / dt_ms, 0), rn > 1 AND dt_ms > 0)) AS out_peak
    FROM diffed
    GROUP BY exporter, ifindex
)`
}

// Trailing-window counter reads (the alert rules').
//
// interface_utilization_high and interface_errors_rate judge each
// interface on the step from its first to its last counter sample in a
// trailing window: one value per counter at each end, nothing between.
// The rollup holds exactly that per minute (the first and the last
// sample, by time), so over whole minutes the first sample of the first
// minute and the last sample of the last minute are the first and the
// last sample of the range: the rollup and the samples give the same
// two samples, values and times alike, for a range that starts on a
// minute.
//
// A window of CounterRollupMinWindow or more therefore starts at the
// minute its trailing start falls in (TrailingCounterWindow), at most
// 59 s earlier, and is read from the rollup once the backfill covers
// that minute, from the samples before, with the same start: the two
// agree exactly. A shorter window keeps its exact start and reads the
// samples: rounding it to the minute would stretch a 60 s window by up
// to 59 s, and its few samples are a cheap read anyway.

// CounterRollupMinWindow is the shortest trailing window read from the
// rollup. At 5 minutes the start's rounding down to the minute adds at
// most a fifth to the window.
const CounterRollupMinWindow = 5 * time.Minute

// CounterWindow says where a trailing-window counter read reads from.
type CounterWindow struct {
	// Start is the range's inclusive start. It is on a UTC minute
	// whenever the window is CounterRollupMinWindow or more, whichever
	// table is read, so both read the same samples.
	Start time.Time
	// Rollup is true when the range is read from the rollup.
	Rollup bool
}

// TrailingCounterWindow is where a read of counters over the trailing
// window ending at now reads from: the samples from now - window for a
// window shorter than CounterRollupMinWindow; else from the start of
// the minute now - window falls in, the rollup when the backfill covers
// that minute (counterRollupCovers), the samples otherwise.
func TrailingCounterWindow(ctx context.Context, conn driver.Conn, now time.Time, window time.Duration) (CounterWindow, error) {
	start := now.Add(-window).UTC()
	if window < CounterRollupMinWindow {
		return CounterWindow{Start: start}, nil
	}
	start = start.Truncate(time.Minute)
	rollup, err := counterRollupCovers(ctx, conn, TimeRange{From: start, To: now})
	if err != nil {
		return CounterWindow{}, err
	}
	return CounterWindow{Start: start, Rollup: rollup}, nil
}

// counterWindowCounters are the counters CounterWindowSQL returns, as
// named in both tables (the rollup's first_<c> and last_<c>).
var counterWindowCounters = []string{
	"in_octets", "out_octets", "in_packets", "out_packets",
	"in_errors", "out_errors", "in_discards", "out_discards",
}

// CounterWindowSQL is a query with one row per (exporter, ifindex) that
// has a sample in the range starting at w.Start: the interface's first
// and last sample in the range. Columns: exporter, ifindex, f_ts and
// l_ts (the two samples' times; equal when the range holds one sample)
// and, for each counter c of in_octets, out_octets, in_packets,
// out_packets, in_errors, out_errors, in_discards and out_discards,
// f_<c> and l_<c> (its value at each).
//
// It reads the rollup when w.Rollup, else the samples; the two give the
// same rows for a range that starts on a minute (see above). where is
// more predicate on exporter and ifindex, columns both tables have,
// starting with " AND " (or empty). The query binds w.Start, then
// where's arguments: append those after CounterWindowArgs(w).
//
// The range has no end: it runs to the newest sample, as a trailing
// window does.
func CounterWindowSQL(w CounterWindow, where string) string {
	var b []byte
	if w.Rollup {
		b = append(b, `
SELECT
    exporter,
    ifindex,
    min(first_ts) AS f_ts,
    max(last_ts)  AS l_ts`...)
		for _, c := range counterWindowCounters {
			b = append(b, ",\n    argMinMerge(first_"+c+") AS f_"+c+
				",\n    argMaxMerge(last_"+c+") AS l_"+c...)
		}
		b = append(b, "\nFROM "+counterRollupTable+"\nWHERE bucket >= ?"+where+"\nGROUP BY exporter, ifindex"...)
		return string(b)
	}
	b = append(b, `
SELECT
    exporter,
    ifindex,
    min(ts) AS f_ts,
    max(ts) AS l_ts`...)
	for _, c := range counterWindowCounters {
		b = append(b, ",\n    argMin("+c+", ts) AS f_"+c+
			",\n    argMax("+c+", ts) AS l_"+c...)
	}
	b = append(b, "\nFROM iface_counter_samples\nWHERE ts >= ?"+where+"\nGROUP BY exporter, ifindex"...)
	return string(b)
}

// CounterWindowArgs is CounterWindowSQL's own argument: the start, in
// whole seconds (a positional bind carries no more; a window of
// CounterRollupMinWindow or more starts on a minute anyway).
func CounterWindowArgs(w CounterWindow) []any {
	return []any{w.Start.UTC().Truncate(time.Second)}
}
