//go:build integration

// Integration tests for the per-minute counter rollup (migration 000035,
// counter_rollup.go): what the view and the backfill store, and the
// rates the interface list and the interface chart read from it,
// compared with a reference computed here from the samples and with
// the per-sample query the list ran before.
//
// Run with:
//
//	go test -tags=integration -run 'CounterRollup' ./internal/store/
package store_test

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// rollupSample is one counter sample with all eight counters. The
// counters other than octets are derived from k so each column carries
// different values and a column mix-up in the view shows.
type rollupSample struct {
	at      time.Time
	ifindex uint32
	in, out uint64
	k       uint64
}

func (s rollupSample) counters() [8]uint64 {
	return [8]uint64{s.in, s.out, s.k, 2 * s.k, 3 * s.k, 4 * s.k, 5 * s.k, 6 * s.k}
}

// insertRollupSamples writes the samples in insert blocks of at most
// per rows each, in the order given: several blocks per minute, so the
// view sees each minute in pieces.
func insertRollupSamples(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, per int, samples []rollupSample) {
	t.Helper()
	for i := 0; i < len(samples); i += per {
		end := min(i+per, len(samples))
		batch, err := conn.PrepareBatch(ctx, `INSERT INTO iface_counter_samples
			(ts, exporter, ifindex, in_octets, out_octets, in_packets, out_packets, in_errors, out_errors, in_discards, out_discards)`)
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		for _, s := range samples[i:end] {
			c := s.counters()
			if err := batch.Append(s.at, toIPv6BytesT(exporter), s.ifindex, c[0], c[1], c[2], c[3], c[4], c[5], c[6], c[7]); err != nil {
				t.Fatalf("append: %v", err)
			}
		}
		if err := batch.Send(); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
}

type rollupKey struct {
	ifindex uint32
	bucket  time.Time
}

// rollupRow is one minute of one interface: its first and last sample.
type rollupRow struct {
	firstTS, lastTS time.Time
	first, last     [8]uint64
}

// expectedRollup is the rollup the samples should give: per interface
// and UTC minute, the earliest and the latest sample.
func expectedRollup(samples []rollupSample) map[rollupKey]rollupRow {
	out := map[rollupKey]rollupRow{}
	for _, s := range samples {
		k := rollupKey{s.ifindex, s.at.UTC().Truncate(time.Minute)}
		r, ok := out[k]
		if !ok || s.at.Before(r.firstTS) {
			r.firstTS, r.first = s.at, s.counters()
		}
		if !ok || s.at.After(r.lastTS) {
			r.lastTS, r.last = s.at, s.counters()
		}
		out[k] = r
	}
	return out
}

// readRollup reads the rollup the way readers do: grouped and merged,
// whatever the parts.
func readRollup(ctx context.Context, t *testing.T, conn driver.Conn) map[rollupKey]rollupRow {
	t.Helper()
	rows, err := conn.Query(ctx, `
SELECT ifindex, bucket, min(first_ts), max(last_ts),
       argMinMerge(first_in_octets),   argMaxMerge(last_in_octets),
       argMinMerge(first_out_octets),  argMaxMerge(last_out_octets),
       argMinMerge(first_in_packets),  argMaxMerge(last_in_packets),
       argMinMerge(first_out_packets), argMaxMerge(last_out_packets),
       argMinMerge(first_in_errors),   argMaxMerge(last_in_errors),
       argMinMerge(first_out_errors),  argMaxMerge(last_out_errors),
       argMinMerge(first_in_discards), argMaxMerge(last_in_discards),
       argMinMerge(first_out_discards), argMaxMerge(last_out_discards)
FROM iface_counter_rollup_1m
GROUP BY exporter, ifindex, bucket`)
	if err != nil {
		t.Fatalf("read rollup: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[rollupKey]rollupRow{}
	for rows.Next() {
		var (
			ifindex uint32
			bucket  time.Time
			r       rollupRow
		)
		dest := []any{&ifindex, &bucket, &r.firstTS, &r.lastTS}
		for i := 0; i < 8; i++ {
			dest = append(dest, &r.first[i], &r.last[i])
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatalf("scan rollup: %v", err)
		}
		out[rollupKey{ifindex, bucket.UTC()}] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rollup rows: %v", err)
	}
	return out
}

func sameRollup(t *testing.T, step string, got, want map[rollupKey]rollupRow) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: rollup has %d rows, want %d", step, len(got), len(want))
	}
	for k, w := range want {
		g, ok := got[k]
		if !ok {
			t.Errorf("%s: no rollup row for interface %d minute %s", step, k.ifindex, k.bucket.Format(time.RFC3339))
			continue
		}
		if !g.firstTS.Equal(w.firstTS) || !g.lastTS.Equal(w.lastTS) || g.first != w.first || g.last != w.last {
			t.Errorf("%s: interface %d minute %s =\n  %+v, want\n  %+v", step, k.ifindex, k.bucket.Format(time.RFC3339), g, w)
		}
	}
}

// span is one rate the rollup gives: the span ending at a minute's last
// sample.
type span struct {
	end           time.Time
	inBps, outBps uint64
	valid         bool
}

// referenceSpans computes, from the samples, the spans the rollup
// readers should return for one interface over [from, to): every minute
// overlapping the range, the span from the previous minute's last
// sample (or the minute's own first sample, for the first minute) to
// the minute's last sample, each sample-to-sample step of the two
// halves read as 0 when the counter went back. Same arithmetic as the
// SQL (bytes * 8000 / ms, in float64, truncated).
func referenceSpans(samples []rollupSample, ifindex uint32, from, to time.Time) []span {
	rollup := expectedRollup(samples)
	var buckets []time.Time
	for k := range rollup {
		if k.ifindex == ifindex && !k.bucket.Before(from.UTC().Truncate(time.Minute)) && k.bucket.Before(to) {
			buckets = append(buckets, k.bucket)
		}
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].Before(buckets[j]) })
	pos := func(a, b uint64) uint64 {
		if a >= b {
			return a - b
		}
		return 0
	}
	var out []span
	for i, b := range buckets {
		r := rollup[rollupKey{ifindex, b}]
		start := r.firstTS
		var dIn, dOut uint64
		if i > 0 {
			p := rollup[rollupKey{ifindex, buckets[i-1]}]
			start = p.lastTS
			dIn += pos(r.first[0], p.last[0])
			dOut += pos(r.first[1], p.last[1])
		}
		dIn += pos(r.last[0], r.first[0])
		dOut += pos(r.last[1], r.first[1])
		dt := r.lastTS.Sub(start).Milliseconds()
		s := span{end: r.lastTS, valid: dt > 0}
		if dt > 0 {
			s.inBps = uint64(float64(dIn) * 8000 / float64(dt))
			s.outBps = uint64(float64(dOut) * 8000 / float64(dt))
		}
		out = append(out, s)
	}
	return out
}

// referenceRow is what the interface list should say of an interface
// from its spans: latest from the newest span with a length, peak the
// highest.
func referenceRow(spans []span) (inLatest, outLatest, inPeak, outPeak uint64, lastSeen time.Time) {
	for _, s := range spans {
		if s.end.After(lastSeen) {
			lastSeen = s.end
		}
		if !s.valid {
			continue
		}
		inLatest, outLatest = s.inBps, s.outBps
		inPeak, outPeak = max(inPeak, s.inBps), max(outPeak, s.outBps)
	}
	return
}

// oldCounterInterfaces is the counter half of the interface list as it
// was before the rollup: successive-sample diffs over every sample in
// the range (without the names and the cap).
func oldCounterInterfaces(ctx context.Context, t *testing.T, conn driver.Conn, from, to time.Time) map[uint32][4]uint64 {
	t.Helper()
	rows, err := conn.Query(ctx, `
WITH
diffed AS (
    SELECT
        ts, exporter, ifindex,
        toFloat64(in_octets - lagInFrame(in_octets) OVER w) AS d_in,
        toFloat64(out_octets - lagInFrame(out_octets) OVER w) AS d_out,
        date_diff('millisecond', lagInFrame(ts) OVER w, ts) AS dt_ms
    FROM iface_counter_samples
    WHERE ts >= ? AND ts < ?
    WINDOW w AS (PARTITION BY exporter, ifindex ORDER BY ts)
)
SELECT
    ifindex,
    toUInt64(argMax(if(d_in >= 0 AND dt_ms > 0, d_in * 8000 / dt_ms, 0), ts)),
    toUInt64(argMax(if(d_out >= 0 AND dt_ms > 0, d_out * 8000 / dt_ms, 0), ts)),
    toUInt64(max(if(d_in >= 0 AND dt_ms > 0, d_in * 8000 / dt_ms, 0))),
    toUInt64(max(if(d_out >= 0 AND dt_ms > 0, d_out * 8000 / dt_ms, 0)))
FROM diffed
WHERE dt_ms > 0
GROUP BY exporter, ifindex`, from, to)
	if err != nil {
		t.Fatalf("old interface query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[uint32][4]uint64{}
	for rows.Next() {
		var (
			ifindex uint32
			v       [4]uint64
		)
		if err := rows.Scan(&ifindex, &v[0], &v[1], &v[2], &v[3]); err != nil {
			t.Fatalf("scan old: %v", err)
		}
		out[ifindex] = v
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("old rows: %v", err)
	}
	return out
}

// forgetBackfill deletes the backfill's progress and done rows, so the
// next BackfillCounterRollup runs again.
func forgetBackfill(ctx context.Context, t *testing.T, conn driver.Conn) {
	t.Helper()
	syncCtx := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"mutations_sync": 2}))
	if err := conn.Exec(syncCtx, `ALTER TABLE _flowscope_migrations DELETE WHERE startsWith(name, '000035_iface_counter_rollup.backfill')`); err != nil {
		t.Fatalf("forget backfill: %v", err)
	}
}

func backfillMarks(ctx context.Context, t *testing.T, conn driver.Conn) map[string]bool {
	t.Helper()
	rows, err := conn.Query(ctx, `SELECT name FROM _flowscope_migrations WHERE startsWith(name, '000035_iface_counter_rollup.backfill')`)
	if err != nil {
		t.Fatalf("read marks: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatalf("scan mark: %v", err)
		}
		out[n] = true
	}
	return out
}

// rollupFixture is the sample set the tests share. t0 is a whole minute
// three hours ago.
//
//   - Interface 1: a constant 100 kbit/s in and 20 kbit/s out, a
//     sample every 2 s for ten minutes, and one sample sent twice.
//   - Interface 2: a reset inside a minute, a four-minute silence, and a
//     reset between two minutes.
//   - Interface 3: one sample.
//   - Interface 5: two samples two days ago, outside the range the
//     reads use, so the backfill covers more than one day.
func rollupFixture(t0 time.Time) (map[uint32][]rollupSample, []rollupSample) {
	by := map[uint32][]rollupSample{}
	for k := uint64(0); k <= 300; k++ {
		by[1] = append(by[1], rollupSample{at: t0.Add(time.Duration(2*k) * time.Second), ifindex: 1,
			in: 1_000 + 12_500*2*k, out: 2_000 + 2_500*2*k, k: k})
	}
	by[1] = append(by[1], by[1][40]) // the same sample again, in its own block
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	by[2] = []rollupSample{
		{at: at(5), ifindex: 2, in: 1_000_000, k: 1},
		{at: at(35), ifindex: 2, in: 1_600_000, k: 2},
		{at: at(65), ifindex: 2, in: 2_200_000, k: 3},
		{at: at(80), ifindex: 2, in: 500, k: 4}, // reset inside minute 1
		{at: at(110), ifindex: 2, in: 300_500, k: 5},
		{at: at(310), ifindex: 2, in: 1_300_500, k: 6}, // after four silent minutes
		{at: at(350), ifindex: 2, in: 1_700_500, k: 7},
		{at: at(425), ifindex: 2, in: 100, k: 8}, // reset between minutes 5 and 7
		{at: at(445), ifindex: 2, in: 200_100, k: 9},
	}
	by[3] = []rollupSample{{at: at(200), ifindex: 3, in: 5_000, out: 5_000, k: 1}}
	by[5] = []rollupSample{
		{at: t0.Add(-48 * time.Hour), ifindex: 5, in: 1, out: 1, k: 1},
		{at: t0.Add(-48*time.Hour + 2*time.Second), ifindex: 5, in: 2_501, out: 1, k: 2},
	}
	var all []rollupSample
	for _, ifindex := range []uint32{1, 2, 3, 5} {
		all = append(all, by[ifindex]...)
	}
	return by, all
}

func insertRollupFixture(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, by map[uint32][]rollupSample) {
	t.Helper()
	// Interface 1 in blocks of 7 samples (14 s): four or five blocks
	// per minute, and its duplicate in a block of its own.
	insertRollupSamples(ctx, t, conn, exporter, 7, by[1][:len(by[1])-1])
	insertRollupSamples(ctx, t, conn, exporter, 1, by[1][len(by[1])-1:])
	// Interface 2 one sample per block, newest first.
	rev := append([]rollupSample(nil), by[2]...)
	sort.Slice(rev, func(i, j int) bool { return rev[i].at.After(rev[j].at) })
	insertRollupSamples(ctx, t, conn, exporter, 1, rev)
	insertRollupSamples(ctx, t, conn, exporter, 10, by[3])
	insertRollupSamples(ctx, t, conn, exporter, 10, by[5])
}

// TestCounterRollup_ViewAndBackfill: the view's rows are the first and
// last sample of each minute, however the inserts split a minute; the
// backfill gives the same rows from the stored samples, on an empty
// rollup and over the view's own rows, run twice; and once done it is
// recorded, day by day and as a whole.
func TestCounterRollup_ViewAndBackfill(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	t0 := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)
	by, all := rollupFixture(t0)
	insertRollupFixture(ctx, t, conn, "192.0.2.80", by)
	// A second exporter the same day: the backfill copies a day one
	// exporter at a time. (Its own ifindex, as the rows are compared by
	// ifindex and minute.)
	other := []rollupSample{
		{at: t0.Add(30 * time.Second), ifindex: 7, in: 10, out: 20, k: 1},
		{at: t0.Add(90 * time.Second), ifindex: 7, in: 1_010, out: 20, k: 2},
	}
	insertRollupSamples(ctx, t, conn, "192.0.2.90", 10, other)
	want := expectedRollup(append(append([]rollupSample(nil), all...), other...))

	sameRollup(t, "view", readRollup(ctx, t, conn), want)

	// Over the view's rows: nothing changes.
	if err := store.BackfillCounterRollup(ctx, conn, nil); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	sameRollup(t, "backfill over the view", readRollup(ctx, t, conn), want)
	marks := backfillMarks(ctx, t, conn)
	if !marks["000035_iface_counter_rollup.backfill"] {
		t.Fatalf("backfill not recorded as done: %v", marks)
	}
	for _, day := range []time.Time{t0.Add(-48 * time.Hour), t0} {
		if m := "000035_iface_counter_rollup.backfill." + day.Format("20060102"); !marks[m] {
			t.Errorf("day %s not recorded: %v", m, marks)
		}
	}

	// Recorded: a second call copies nothing, even into an empty rollup.
	integration.MustExec(ctx, t, conn, "TRUNCATE TABLE iface_counter_rollup_1m")
	if err := store.BackfillCounterRollup(ctx, conn, nil); err != nil {
		t.Fatalf("second backfill: %v", err)
	}
	if got := readRollup(ctx, t, conn); len(got) != 0 {
		t.Fatalf("a recorded backfill ran again: %d rows", len(got))
	}

	// From an empty rollup, as an upgrade finds it.
	forgetBackfill(ctx, t, conn)
	days := 0
	if err := store.BackfillCounterRollup(ctx, conn, func(time.Time, int) { days++ }); err != nil {
		t.Fatalf("backfill from empty: %v", err)
	}
	sameRollup(t, "backfill from empty", readRollup(ctx, t, conn), want)
	if days < 2 {
		t.Errorf("progress reported %d days, want at least 2", days)
	}

	// Twice, and after the parts merge: still the same.
	forgetBackfill(ctx, t, conn)
	if err := store.BackfillCounterRollup(ctx, conn, nil); err != nil {
		t.Fatalf("backfill again: %v", err)
	}
	sameRollup(t, "backfill twice", readRollup(ctx, t, conn), want)
	integration.MustExec(ctx, t, conn, "OPTIMIZE TABLE iface_counter_rollup_1m FINAL")
	sameRollup(t, "after merge", readRollup(ctx, t, conn), want)

	// A run stopped part way resumes: with only the oldest day recorded,
	// the rest is copied and the whole is recorded.
	forgetBackfill(ctx, t, conn)
	integration.MustExec(ctx, t, conn, "TRUNCATE TABLE iface_counter_rollup_1m")
	integration.MustExec(ctx, t, conn, `INSERT INTO _flowscope_migrations (name, applied_at) VALUES (?, now64(3))`,
		"000035_iface_counter_rollup.backfill."+t0.Add(-48*time.Hour).Format("20060102"))
	if err := store.BackfillCounterRollup(ctx, conn, nil); err != nil {
		t.Fatalf("resumed backfill: %v", err)
	}
	got := readRollup(ctx, t, conn)
	for k := range want {
		_, ok := got[k]
		if old := k.bucket.Before(t0.Add(-24 * time.Hour)); ok == old {
			t.Errorf("resumed backfill: interface %d minute %s present=%v, want %v", k.ifindex, k.bucket.Format(time.RFC3339), ok, !old)
		}
	}
	if !backfillMarks(ctx, t, conn)["000035_iface_counter_rollup.backfill"] {
		t.Errorf("resumed backfill not recorded as done")
	}
}

// TestCounterRollup_InterfaceList: the interface list's counter rates
// are the rollup's spans, as the reference computes them from the
// samples; at a constant rate they equal what the per-sample query
// answered; with resets they differ only as documented.
func TestCounterRollup_InterfaceList(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	const exporter = "192.0.2.81"
	t0 := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)
	by, all := rollupFixture(t0)
	insertRollupFixture(ctx, t, conn, exporter, by)
	from, to := t0, t0.Add(2*time.Hour)
	tr := store.TimeRange{From: from, To: to}

	check := func(step string) {
		t.Helper()
		rows, total, err := store.QueryInterfaces(ctx, conn, tr, exporter)
		if err != nil {
			t.Fatalf("%s: QueryInterfaces: %v", step, err)
		}
		if total != 3 || len(rows) != 3 {
			t.Fatalf("%s: rows=%d total=%d, want interfaces 1, 2 and 3: %+v", step, len(rows), total, rows)
		}
		for _, r := range rows {
			inL, outL, inP, outP, last := referenceRow(referenceSpans(all, r.IfIndex, from, to))
			if r.Source != "counters" || r.InBpsLatest != inL || r.OutBpsLatest != outL ||
				r.InBpsPeak != inP || r.OutBpsPeak != outP || !r.LastSeen.Equal(last) {
				t.Errorf("%s: interface %d = latest %d/%d peak %d/%d last %s source %s; reference latest %d/%d peak %d/%d last %s",
					step, r.IfIndex, r.InBpsLatest, r.OutBpsLatest, r.InBpsPeak, r.OutBpsPeak, r.LastSeen, r.Source,
					inL, outL, inP, outP, last)
			}
		}

		old := oldCounterInterfaces(ctx, t, conn, from, to)
		got := map[uint32]store.InterfaceRow{}
		for _, r := range rows {
			got[r.IfIndex] = r
		}
		// A constant rate: the same as the per-sample query.
		if g, o := got[1], old[1]; [4]uint64{g.InBpsLatest, g.OutBpsLatest, g.InBpsPeak, g.OutBpsPeak} != o || o != [4]uint64{100_000, 20_000, 100_000, 20_000} {
			t.Errorf("%s: interface 1 = %d/%d/%d/%d, per-sample query %v, want both 100000/20000/100000/20000",
				step, g.InBpsLatest, g.OutBpsLatest, g.InBpsPeak, g.OutBpsPeak, o)
		}
		// The resets: the peak (minute 0's 600 kB over 30 s) is the same;
		// the newest rate is the 95 s span from minute 5's last sample to
		// minute 7's last, across the reset (200 kB: 16 842 bit/s), where
		// the per-sample query gave the last 20 s step (80 000).
		if g := got[2]; g.InBpsPeak != 160_000 || g.InBpsLatest != 16_842 || g.OutBpsPeak != 0 {
			t.Errorf("%s: interface 2 = latest %d peak %d out peak %d, want 16842, 160000, 0", step, g.InBpsLatest, g.InBpsPeak, g.OutBpsPeak)
		}
		if o := old[2]; o[2] != 160_000 || o[0] != 80_000 {
			t.Errorf("%s: per-sample query for interface 2 = %v, want peak 160000 and latest 80000", step, o)
		}
		// One sample: listed, with no rate.
		if g := got[3]; g.InBpsLatest != 0 || g.InBpsPeak != 0 || !g.LastSeen.Equal(t0.Add(200*time.Second)) {
			t.Errorf("%s: interface 3 = %+v, want no rate, last seen at its sample", step, g)
		}
	}
	check("before merge")
	integration.MustExec(ctx, t, conn, "OPTIMIZE TABLE iface_counter_rollup_1m FINAL")
	check("after merge")

	// A range starting mid-minute takes that minute whole.
	rows, _, err := store.QueryInterfaces(ctx, conn, store.TimeRange{From: t0.Add(90 * time.Second), To: to}, exporter)
	if err != nil {
		t.Fatalf("mid-minute range: %v", err)
	}
	for _, r := range rows {
		if r.IfIndex == 2 {
			_, _, inP, _, _ := referenceRow(referenceSpans(all, 2, t0.Add(90*time.Second), to))
			// Minute 1 is the first: its own span, 2.2 MB to 300.5 kB,
			// reads as 0 (the reset); the peak is minute 5's span.
			if r.InBpsPeak != inP || inP != 46_666 {
				t.Errorf("mid-minute range: interface 2 peak = %d, reference %d, want 46666", r.InBpsPeak, inP)
			}
		}
	}
}

// TestCounterRollup_InterfaceChart: up to an hour of range the chart is
// one point per sample step, with no point for the range's first
// sample; beyond, one point per minute from the rollup, as the
// reference computes it.
func TestCounterRollup_InterfaceChart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	const exporter = "192.0.2.82"
	t0 := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Minute)
	by, all := rollupFixture(t0)
	insertRollupFixture(ctx, t, conn, exporter, by)
	exp := netip.MustParseAddr(exporter)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }

	type pt struct {
		at      time.Time
		in, out uint64
	}
	points := func(ts *store.InterfaceTimeseries) []pt {
		var out []pt
		for _, p := range ts.Points {
			out = append(out, pt{p.Ts.UTC(), p.InBps, p.OutBps})
		}
		return out
	}
	same := func(step string, got, want []pt) {
		t.Helper()
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s:\n  got  %v\n  want %v", step, got, want)
		}
	}

	// An hour: per sample step.
	ts, err := store.QueryInterfaceTimeseries(ctx, conn, exp, 2, store.TimeRange{From: t0, To: t0.Add(time.Hour)})
	if err != nil {
		t.Fatalf("hour: %v", err)
	}
	if ts.Source != "counters" || ts.StepSeconds != 0 {
		t.Errorf("hour: source %q step %d, want counters and 0", ts.Source, ts.StepSeconds)
	}
	same("hour, interface 2", points(ts), []pt{
		{at(35), 160_000, 0}, {at(65), 160_000, 0}, {at(80), 0, 0}, {at(110), 80_000, 0},
		{at(310), 40_000, 0}, {at(350), 80_000, 0}, {at(425), 0, 0}, {at(445), 80_000, 0},
	})

	// Two hours: per minute, from the rollup.
	from, to := t0, t0.Add(2*time.Hour)
	for _, step := range []string{"before merge", "after merge"} {
		if step == "after merge" {
			integration.MustExec(ctx, t, conn, "OPTIMIZE TABLE iface_counter_rollup_1m FINAL")
		}
		ts, err = store.QueryInterfaceTimeseries(ctx, conn, exp, 2, store.TimeRange{From: from, To: to})
		if err != nil {
			t.Fatalf("two hours: %v", err)
		}
		if ts.Source != "counters" || ts.StepSeconds != 60 {
			t.Errorf("%s: source %q step %d, want counters and 60", step, ts.Source, ts.StepSeconds)
		}
		same(step+", interface 2", points(ts), []pt{
			{at(35), 160_000, 0}, {at(110), 64_000, 0}, {at(350), 46_666, 0}, {at(445), 16_842, 0},
		})
		for _, ifindex := range []uint32{1, 2} {
			var want []pt
			for _, s := range referenceSpans(all, ifindex, from, to) {
				if s.valid {
					want = append(want, pt{s.end, s.inBps, s.outBps})
				}
			}
			ts, err := store.QueryInterfaceTimeseries(ctx, conn, exp, ifindex, store.TimeRange{From: from, To: to})
			if err != nil {
				t.Fatalf("two hours, interface %d: %v", ifindex, err)
			}
			same(fmt.Sprintf("%s, interface %d against the reference", step, ifindex), points(ts), want)
		}
		// Constant rate: every minute reads the rate.
		ts, err = store.QueryInterfaceTimeseries(ctx, conn, exp, 1, store.TimeRange{From: from, To: to})
		if err != nil {
			t.Fatalf("two hours, interface 1: %v", err)
		}
		if len(ts.Points) != 11 {
			t.Errorf("%s: interface 1 has %d points, want 11 (minutes 0 to 10)", step, len(ts.Points))
		}
		for _, p := range ts.Points {
			if p.InBps != 100_000 || p.OutBps != 20_000 {
				t.Errorf("%s: interface 1 point %+v, want 100000 / 20000", step, p)
			}
		}
	}

	// One sample: counters, with no point, and no fallback to flows.
	ts, err = store.QueryInterfaceTimeseries(ctx, conn, exp, 3, store.TimeRange{From: from, To: to})
	if err != nil || ts.Source != "counters" || len(ts.Points) != 0 {
		t.Fatalf("one sample: err=%v source=%q points=%d, want counters and none", err, ts.Source, len(ts.Points))
	}
}
