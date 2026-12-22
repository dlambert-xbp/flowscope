package store

import (
	"context"
	"fmt"
	"net/netip"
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

// counterRollupBackfillName marks, in _flowscope_migrations, that
// BackfillCounterRollup has copied every sample that predates migration
// 000035's view. Per-day progress rows carry this name plus "." and the
// day (YYYYMMDD), so a run that is stopped part way resumes after the
// last whole day it copied.
const counterRollupBackfillName = "000035_iface_counter_rollup.backfill"

// BackfillCounterRollup copies the counter samples stored before
// migration 000035 into iface_counter_rollup_1m, one statement per day
// and exporter, oldest day first, and records that it is done; once
// recorded it returns at once. Run by cmd/init after the migrations.
//
// A day and an exporter is one day partition and a prefix of the
// samples' sort key (exporter, ifindex, ts): each statement reads just
// those rows, every sample is read once over the whole backfill, and
// one statement stays short (the client's read timeout) and small (one
// exporter-day of groups in memory) whatever the size of the table.
// The rollup's merge functions give the same answer for a sample seen
// twice, so the minutes the view has already rolled up, a day copied
// twice by two init containers at once, or a run stopped part way and
// started again, change nothing. Oldest first, so the newest day, the
// one inserts may still have been landing in while the view was
// created, is read last. A sample missed even so would only make the
// rollup's spans around it longer, not wrong.
//
// progress, if not nil, is called after each whole day with the day
// and how many days are left.
func BackfillCounterRollup(ctx context.Context, conn driver.Conn, progress func(day time.Time, left int)) error {
	done, err := backfillMarks(ctx, conn)
	if err != nil {
		return err
	}
	if done[counterRollupBackfillName] {
		return nil
	}
	var (
		n      uint64
		oldest time.Time
		newest time.Time
	)
	if err := conn.QueryRow(ctx, `SELECT count(), min(ts), max(ts) FROM iface_counter_samples SETTINGS max_execution_time = 0`).Scan(&n, &oldest, &newest); err != nil {
		return fmt.Errorf("store: rollup backfill: sample range: %w", err)
	}
	if n > 0 {
		first := oldest.UTC().Truncate(24 * time.Hour)
		last := newest.UTC().Truncate(24 * time.Hour)
		for day := first; !day.After(last); day = day.Add(24 * time.Hour) {
			mark := counterRollupBackfillName + "." + day.Format("20060102")
			if done[mark] {
				continue
			}
			if err := backfillCounterRollupDay(ctx, conn, day); err != nil {
				return err
			}
			if err := markBackfill(ctx, conn, mark); err != nil {
				return err
			}
			if progress != nil {
				progress(day, int(last.Sub(day)/(24*time.Hour)))
			}
		}
	}
	return markBackfill(ctx, conn, counterRollupBackfillName)
}

// backfillCounterRollupDay copies one UTC day of samples into the
// rollup, one statement per exporter.
func backfillCounterRollupDay(ctx context.Context, conn driver.Conn, day time.Time) error {
	end := day.Add(24 * time.Hour)
	rows, err := conn.Query(ctx, `
SELECT DISTINCT exporter FROM iface_counter_samples
WHERE ts >= ? AND ts < ?
SETTINGS max_execution_time = 0`, day, end)
	if err != nil {
		return fmt.Errorf("store: rollup backfill %s: exporters: %w", day.Format("2006-01-02"), err)
	}
	var exporters []netip.Addr
	for rows.Next() {
		var e netip.Addr
		if err := rows.Scan(&e); err != nil {
			_ = rows.Close()
			return fmt.Errorf("store: rollup backfill %s: exporters: %w", day.Format("2006-01-02"), err)
		}
		exporters = append(exporters, e)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return fmt.Errorf("store: rollup backfill %s: exporters: %w", day.Format("2006-01-02"), err)
	}
	q := `INSERT INTO ` + counterRollupTable + `
SELECT` + counterRollupSelect + `
WHERE exporter = ? AND ts >= ? AND ts < ?
GROUP BY exporter, ifindex, bucket
SETTINGS max_execution_time = 0`
	for _, e := range exporters {
		if err := conn.Exec(ctx, q, toIPv6(e), day, end); err != nil {
			return fmt.Errorf("store: rollup backfill %s %s: %w", day.Format("2006-01-02"), e.Unmap(), err)
		}
	}
	return nil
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

// counterSeriesRawMaxSeconds is the longest range, in seconds, an
// interface chart is drawn from the samples themselves, one point per
// sample step. Longer ranges are drawn from the rollup, one point per
// minute.
const counterSeriesRawMaxSeconds = 3600
