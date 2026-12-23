package store

import (
	"strings"
	"testing"
	"time"
)

// The backfill must roll up exactly as migration 000035's view does:
// the view's select list is counterRollupSelect.
func TestCounterRollupSelect_MatchesMigrationView(t *testing.T) {
	body, err := migrationsFS.ReadFile("migrations/000035_iface_counter_rollup.sql")
	if err != nil {
		t.Fatal(err)
	}
	var view string
	for _, stmt := range splitStatements(string(body)) {
		if strings.HasPrefix(stmt, "CREATE MATERIALIZED VIEW IF NOT EXISTS iface_counter_rollup_1m_mv") {
			view = stmt
		}
	}
	if view == "" {
		t.Fatal("no iface_counter_rollup_1m_mv in the migration")
	}
	i := strings.Index(view, "AS SELECT")
	j := strings.LastIndex(view, "GROUP BY")
	if i < 0 || j < i {
		t.Fatalf("view has no AS SELECT ... GROUP BY: %s", view)
	}
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	if got, want := norm(view[i+len("AS SELECT"):j]), norm(counterRollupSelect); got != want {
		t.Errorf("view selects\n  %s\nbackfill selects\n  %s", got, want)
	}
	if !strings.HasSuffix(norm(view), "GROUP BY exporter, ifindex, bucket") {
		t.Errorf("view does not group by exporter, ifindex, bucket: %s", view)
	}
}

func TestRollupBucketPredicate(t *testing.T) {
	from := time.Date(2026, 12, 1, 10, 4, 37, 500e6, time.UTC)
	to := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	pred, args := rollupBucketPredicate(TimeRange{From: from, To: to})
	if pred != "bucket >= ? AND bucket < ?" || len(args) != 2 {
		t.Fatalf("absolute: %q %v", pred, args)
	}
	if got := args[0].(time.Time); !got.Equal(time.Date(2026, 12, 1, 10, 4, 0, 0, time.UTC)) {
		t.Errorf("absolute start = %s, want the start of its minute", got)
	}
	if got := args[1].(time.Time); !got.Equal(to) {
		t.Errorf("absolute end = %s, want %s", got, to)
	}
	pred, args = rollupBucketPredicate(TrailingWindow(time.Hour))
	if pred != "bucket >= toStartOfMinute(now() - INTERVAL ? SECOND)" || len(args) != 1 || args[0] != uint64(3600) {
		t.Errorf("trailing: %q %v", pred, args)
	}
}

// The rollup is kept as long as the samples it is made from.
func TestRetentionTargets_RollupFollowsCounters(t *testing.T) {
	var samples, rollup RetentionTarget
	for _, rt := range RetentionTargets {
		switch rt.Table {
		case "iface_counter_samples":
			samples = rt
		case "iface_counter_rollup_1m":
			rollup = rt
		}
	}
	if rollup.SettingKey != samples.SettingKey || rollup.DefaultDays != samples.DefaultDays || rollup.TSColumn != "bucket" {
		t.Fatalf("rollup retention %+v, samples %+v", rollup, samples)
	}
	// The migration's TTL line parses to the default.
	if days, ok := ttlDays("AggregatingMergeTree PARTITION BY toYYYYMMDD(bucket) ORDER BY (toStartOfHour(bucket), exporter, ifindex, bucket) TTL toDateTime(bucket) + toIntervalDay(30) SETTINGS index_granularity = 8192"); !ok || days != 30 {
		t.Errorf("ttlDays = %d, %v; want 30, true", days, ok)
	}
}

// A trailing window shorter than CounterRollupMinWindow reads the samples
// from its exact start without asking the backfill's progress (the nil
// connection would fail if it did); the SQL reads the table chosen.
func TestTrailingCounterWindow_ShortWindowReadsSamples(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 17, 42, 0, time.UTC)
	w, err := TrailingCounterWindow(t.Context(), nil, now, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if w.Rollup || !w.Start.Equal(now.Add(-2*time.Minute)) {
		t.Errorf("window = %+v; want the samples from %s", w, now.Add(-2*time.Minute))
	}
	if q := CounterWindowSQL(w, ""); !strings.Contains(q, "FROM iface_counter_samples") || strings.Contains(q, counterRollupTable) {
		t.Errorf("samples query reads the wrong table:\n%s", q)
	}
	q := CounterWindowSQL(CounterWindow{Start: now, Rollup: true}, " AND ifindex = ?")
	if !strings.Contains(q, "FROM "+counterRollupTable) || !strings.Contains(q, "argMaxMerge(last_out_discards) AS l_out_discards") ||
		!strings.Contains(q, "WHERE bucket >= ? AND ifindex = ?") {
		t.Errorf("rollup query:\n%s", q)
	}
}
