//go:build integration

// Integration tests for the exporter_silent rule, which reads
// exporter_last_seen (migration 000022). Materialized views stamp that
// table with the insert time of every flow, counter-sample and
// NetFlow/IPFIX health row, so these tests make an exporter live by
// inserting through the real views, and make it silent since a given
// time by writing its exporter_last_seen row directly.
package alerteng

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/test/integration"
)

// insertOne writes a single row through a batch, which keeps the
// milliseconds of a time value where a bound Exec drops them.
func insertOne(ctx context.Context, t *testing.T, conn driver.Conn, insert string, values ...any) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, insert)
	if err != nil {
		t.Fatalf("prepare %q: %v", insert, err)
	}
	if err := batch.Append(values...); err != nil {
		t.Fatalf("append to %q: %v", insert, err)
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send %q: %v", insert, err)
	}
}

// insertLastSeen writes one exporter_last_seen row: the exporter was
// last heard from through source at the given time.
func insertLastSeen(ctx context.Context, t *testing.T, conn driver.Conn, exporter, source string, at time.Time) {
	t.Helper()
	insertOne(ctx, t, conn, `INSERT INTO exporter_last_seen (exporter, source, last_seen)`,
		toIPv6Bytes(exporter), source, at)
}

// insertHealth writes one exporter_health row, as ingest's flusher does
// every 10 s for each exporter it received datagrams from.
func insertHealth(ctx context.Context, t *testing.T, conn driver.Conn, exporter, source string, at time.Time) {
	t.Helper()
	insertOne(ctx, t, conn, `INSERT INTO exporter_health (ts, exporter, source, datagrams, seq_gaps, last_seq)`,
		at, toIPv6Bytes(exporter), source, uint64(10), uint64(0), uint32(0))
}

// silentScopes returns the violations' scopes, sorted.
func silentScopes(vs []Violation) []string {
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.Scope)
	}
	sort.Strings(out)
	return out
}

func wantSilent(t *testing.T, vs []Violation, want ...string) {
	t.Helper()
	sort.Strings(want)
	if got := silentScopes(vs); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("silent exporters = %v, want %v", got, want)
	}
}

func startSilentCH(t *testing.T) (context.Context, *integration.ClickHouseHandle) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	return ctx, h
}

// TestEvaluator_ExporterSilent_FiresWhenSilent: one exporter last heard
// from 5 minutes ago, one sending flows now. Only the first is silent,
// and the alert says when it was last heard from.
func TestEvaluator_ExporterSilent_FiresWhenSilent(t *testing.T) {
	ctx, h := startSilentCH(t)
	now := time.Now().UTC()
	// Whole seconds, so the body's RFC 3339 time can be compared exactly.
	lastHeard := now.Add(-5 * time.Minute).Truncate(time.Second)
	insertLastSeen(ctx, t, h.Conn, "10.0.0.1", "flows", lastHeard)
	insertFlows(ctx, t, h.Conn, []fixtureFlow{
		{Observed: now.Add(-5 * time.Second), Exporter: "10.0.0.2", SrcAddr: "10.1.0.2", DstAddr: "10.2.0.2", Bytes: 1024, Packets: 1},
	})

	rule := ExporterSilent{SilentSeconds: 60, ActiveSeconds: 600}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	wantSilent(t, violations, "10.0.0.1")
	v := violations[0]
	if v.GroupKey != "silent_10.0.0.1" {
		t.Errorf("group key = %q; want %q", v.GroupKey, "silent_10.0.0.1")
	}
	if v.Labels["exporter"] != "10.0.0.1" {
		t.Errorf("exporter label = %q; want %q", v.Labels["exporter"], "10.0.0.1")
	}
	if v.Severity != SeverityCritical {
		t.Errorf("severity = %q; want %q", v.Severity, SeverityCritical)
	}
	if want := lastHeard.Format(time.RFC3339); !strings.Contains(v.Body, want) {
		t.Errorf("body = %q; want it to name the last-heard time %s", v.Body, want)
	}
}

// TestEvaluator_ExporterSilent_CounterSamplesKeepExporterAlive: an sFlow
// agent on a quiet link whose last flow record is minutes old, while its
// counter samples keep arriving, is not silent. Judging by flow records
// alone opened and closed an alert for such an exporter every few
// minutes.
func TestEvaluator_ExporterSilent_CounterSamplesKeepExporterAlive(t *testing.T) {
	ctx, h := startSilentCH(t)
	now := time.Now().UTC()
	insertLastSeen(ctx, t, h.Conn, "10.0.0.1", "flows", now.Add(-5*time.Minute))
	insertCounterSamples(ctx, t, h.Conn, []fixtureCounterSample{
		{TS: now, Exporter: "10.0.0.1", IfIndex: 1},
	})

	violations, err := ExporterSilent{SilentSeconds: 60, ActiveSeconds: 600}.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	wantSilent(t, violations)
}

// TestEvaluator_ExporterSilent_NetflowDatagramsKeepExporterAlive: NetFlow
// v9 and IPFIX datagrams counted in exporter_health (templates, with no
// flow records) keep an exporter alive. sFlow rows there do not count:
// they are keyed by UDP source, not by the agent address flows use.
func TestEvaluator_ExporterSilent_NetflowDatagramsKeepExporterAlive(t *testing.T) {
	ctx, h := startSilentCH(t)
	now := time.Now().UTC()
	for _, ip := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
		insertLastSeen(ctx, t, h.Conn, ip, "flows", now.Add(-5*time.Minute))
	}
	insertHealth(ctx, t, h.Conn, "10.0.0.1", "netflow_v9", now)
	insertHealth(ctx, t, h.Conn, "10.0.0.2", "ipfix", now)
	insertHealth(ctx, t, h.Conn, "10.0.0.3", "sflow", now)

	violations, err := ExporterSilent{SilentSeconds: 60, ActiveSeconds: 600}.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	wantSilent(t, violations, "10.0.0.3")
}

// TestEvaluator_ExporterSilent_DeadExporterStaysSilentUntilForgotten:
// with the default window an exporter dead for hours keeps violating, so
// its alert stays open instead of closing as "condition cleared" ten
// minutes after it died, until it has been silent longer than
// active_seconds.
func TestEvaluator_ExporterSilent_DeadExporterStaysSilentUntilForgotten(t *testing.T) {
	ctx, h := startSilentCH(t)
	now := time.Now().UTC()
	day := 24 * time.Hour
	insertLastSeen(ctx, t, h.Conn, "10.0.0.1", "flows", now.Add(-2*time.Hour))
	insertLastSeen(ctx, t, h.Conn, "10.0.0.2", "counters", now.Add(-6*day))
	insertLastSeen(ctx, t, h.Conn, "10.0.0.3", "flows", now.Add(-8*day))

	var rule ExporterSilent
	for _, r := range DefaultRules() {
		if es, ok := r.(ExporterSilent); ok {
			rule = es
		}
	}
	if rule.ActiveSeconds != 7*24*60*60 {
		t.Fatalf("default active_seconds = %d; want 7 days", rule.ActiveSeconds)
	}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	wantSilent(t, violations, "10.0.0.1", "10.0.0.2")

	// An instance's own window wins over the default.
	violations, err = rule.EvaluateScoped(ctx, h.Conn, ScopeSelector{},
		map[string]any{"silent_seconds": float64(60), "active_seconds": float64(3 * 3600)})
	if err != nil {
		t.Fatalf("EvaluateScoped: %v", err)
	}
	wantSilent(t, violations, "10.0.0.1")
}

// TestEvaluator_ExporterSilent_NewestSourceWins: an exporter is judged
// by whichever source it was heard from last. The stale sources of .1
// and .2 sit inside the active window, so a rule that read one source
// only, or took the oldest time, would call them silent.
func TestEvaluator_ExporterSilent_NewestSourceWins(t *testing.T) {
	ctx, h := startSilentCH(t)
	now := time.Now().UTC()
	insertLastSeen(ctx, t, h.Conn, "10.0.0.1", "flows", now.Add(-5*time.Minute))
	insertLastSeen(ctx, t, h.Conn, "10.0.0.1", "counters", now.Add(-10*time.Second))
	insertLastSeen(ctx, t, h.Conn, "10.0.0.2", "counters", now.Add(-5*time.Minute))
	insertLastSeen(ctx, t, h.Conn, "10.0.0.2", "flows", now.Add(-10*time.Second))
	insertLastSeen(ctx, t, h.Conn, "10.0.0.3", "flows", now.Add(-5*time.Minute))
	insertLastSeen(ctx, t, h.Conn, "10.0.0.3", "counters", now.Add(-4*time.Minute))

	violations, err := ExporterSilent{SilentSeconds: 60, ActiveSeconds: 600}.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	wantSilent(t, violations, "10.0.0.3")
}

// allowRow is one version of an exporter_allowlist row. changed is its
// enabled_changed_at: when the row was added or enabled last flipped.
type allowRow struct {
	exporter string
	enabled  uint8
	at       time.Time
	changed  time.Time
}

// insertAllowlist writes allowlist rows in one batch with
// optimize_on_insert off, so every version of a row survives the insert
// and FINAL has to pick the newest.
func insertAllowlist(ctx context.Context, t *testing.T, conn driver.Conn, rows ...allowRow) {
	t.Helper()
	ctx = clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"optimize_on_insert": 0}))
	batch, err := conn.PrepareBatch(ctx,
		`INSERT INTO exporter_allowlist (exporter, label, enabled, notes, updated_at, updated_by, enabled_changed_at)`)
	if err != nil {
		t.Fatalf("prepare allowlist batch: %v", err)
	}
	for _, r := range rows {
		if err := batch.Append(toIPv6Bytes(r.exporter), "", r.enabled, "", r.at, "test", r.changed); err != nil {
			t.Fatalf("append allowlist row: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send allowlist batch: %v", err)
	}
}

// TestEvaluator_ExporterSilent_SkipsMutedExporters: an exporter muted on
// the Exporters page is not judged, nor is one added to the allowlist or
// turned back on in the last silent_seconds plus ingest's 30 s
// allowlist refresh. A label or notes edit changes neither. Every other
// silent exporter is judged, with an allowlist row or without one.
func TestEvaluator_ExporterSilent_SkipsMutedExporters(t *testing.T) {
	ctx, h := startSilentCH(t)
	now := time.Now().UTC()
	for _, ip := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4", "10.0.0.5", "10.0.0.6", "10.0.0.7", "10.0.0.8", "10.0.0.9"} {
		insertLastSeen(ctx, t, h.Conn, ip, "counters", now.Add(-5*time.Minute))
	}
	hoursAgo := now.Add(-2 * time.Hour)
	insertAllowlist(ctx, t, h.Conn,
		// .1 muted an hour ago.
		allowRow{"10.0.0.1", 0, now.Add(-time.Hour), now.Add(-time.Hour)},
		// .2 muted, then unmuted 10 minutes ago: judged again.
		allowRow{"10.0.0.2", 0, hoursAgo, hoursAgo},
		allowRow{"10.0.0.2", 1, now.Add(-10 * time.Minute), now.Add(-10 * time.Minute)},
		// .3 unmuted just now: ingest may not be accepting it yet.
		allowRow{"10.0.0.3", 0, hoursAgo, hoursAgo},
		allowRow{"10.0.0.3", 1, now, now},
		// .5 enabled for hours, muted a minute ago.
		allowRow{"10.0.0.5", 1, hoursAgo, hoursAgo},
		allowRow{"10.0.0.5", 0, now.Add(-time.Minute), now.Add(-time.Minute)},
		// .6 enabled for hours: judged like any other exporter.
		allowRow{"10.0.0.6", 1, hoursAgo, hoursAgo},
		// .7 added 75 s ago: past silent_seconds (60 s) but not past
		// silent_seconds plus the 30 s refresh.
		allowRow{"10.0.0.7", 1, now.Add(-75 * time.Second), now.Add(-75 * time.Second)},
		// .8 enabled for hours, its note edited 10 s ago: ingest's
		// decision did not change, so the edit must not hide it.
		allowRow{"10.0.0.8", 1, hoursAgo, hoursAgo},
		allowRow{"10.0.0.8", 1, now.Add(-10 * time.Second), hoursAgo},
		// .9 muted for hours, its note edited 10 s ago: still muted.
		allowRow{"10.0.0.9", 0, hoursAgo, hoursAgo},
		allowRow{"10.0.0.9", 0, now.Add(-10 * time.Second), hoursAgo},
	)
	// .4 has no allowlist row.

	violations, err := ExporterSilent{SilentSeconds: 60, ActiveSeconds: 600}.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	wantSilent(t, violations, "10.0.0.2", "10.0.0.4", "10.0.0.6", "10.0.0.8")
}

// TestEvaluator_ExporterSilent_SkipsForgottenDevices: a device an
// operator has forgotten does not alert for being silent; one that was
// forgotten, came back and went silent again does.
func TestEvaluator_ExporterSilent_SkipsForgottenDevices(t *testing.T) {
	ctx, h := startSilentCH(t)
	now := time.Now().UTC()
	// All three were last heard from 5 minutes ago.
	for _, ip := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
		insertLastSeen(ctx, t, h.Conn, ip, "counters", now.Add(-5*time.Minute))
	}
	// .1 forgotten a minute ago, after it went silent: skipped.
	insertOne(ctx, t, h.Conn, `INSERT INTO device_forgotten (exporter, forgotten_at, forgotten_by)`,
		toIPv6Bytes("10.0.0.1"), now.Add(-time.Minute), "tester")
	// .2 forgotten an hour ago, heard from since (5 minutes ago), silent
	// again: it is back, so it alerts.
	insertOne(ctx, t, h.Conn, `INSERT INTO device_forgotten (exporter, forgotten_at, forgotten_by)`,
		toIPv6Bytes("10.0.0.2"), now.Add(-time.Hour), "tester")
	// .3 never forgotten.

	violations, err := ExporterSilent{SilentSeconds: 60, ActiveSeconds: 600}.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	wantSilent(t, violations, "10.0.0.2", "10.0.0.3")
}

// TestEvaluator_ExporterSilent_EmptyDataPlane — no exporter has ever
// been heard from, so nothing is silent. The production engine sees this
// on a fresh install.
func TestEvaluator_ExporterSilent_EmptyDataPlane(t *testing.T) {
	ctx, h := startSilentCH(t)
	violations, err := ExporterSilent{SilentSeconds: 60, ActiveSeconds: 600}.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	wantSilent(t, violations)
}

// TestEvaluator_ExporterSilent_ScopeMatchesIPv4Exporters: exporters are
// stored as IPv6, an IPv4 one as ::ffff:a.b.c.d, and a scope naming the
// plain IPv4 address must still select it. Comparing the column's text
// form with the typed address matched nothing, so a scoped instance
// never fired for an IPv4 exporter.
func TestEvaluator_ExporterSilent_ScopeMatchesIPv4Exporters(t *testing.T) {
	ctx, h := startSilentCH(t)
	silentSince := time.Now().UTC().Add(-5 * time.Minute)
	for _, ip := range []string{"10.0.0.1", "10.0.0.2", "2001:db8::7"} {
		insertLastSeen(ctx, t, h.Conn, ip, "flows", silentSince)
	}

	rule := ExporterSilent{SilentSeconds: 60, ActiveSeconds: 600}
	cases := []struct {
		name      string
		exporters []string
		want      []string
	}{
		{"plain IPv4", []string{"10.0.0.1"}, []string{"10.0.0.1"}},
		{"IPv4-mapped form", []string{"::ffff:10.0.0.2"}, []string{"10.0.0.2"}},
		{"padded IPv4 and IPv6", []string{" 10.0.0.1 ", "2001:db8::7"}, []string{"10.0.0.1", "2001:db8::7"}},
		{"not an address matches nothing", []string{"10.0.0.0/24"}, nil},
		{"address among non-addresses", []string{"edge-1", "10.0.0.2"}, []string{"10.0.0.2"}},
		{"blank entries are no filter", []string{""}, []string{"10.0.0.1", "10.0.0.2", "2001:db8::7"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			violations, err := rule.EvaluateScoped(ctx, h.Conn,
				ScopeSelector{Exporters: tc.exporters}, rule.DefaultParams())
			if err != nil {
				t.Fatalf("EvaluateScoped: %v", err)
			}
			wantSilent(t, violations, tc.want...)
		})
	}
}

// TestEvaluator_ExporterSilent_SkipsIgnoredAndPendingSenders: an
// ignored sender never alerts for being silent, in either mode: ingest
// drops what it sends. In approval mode a sender that is still pending
// is not a device yet and does not alert either; once added it does.
// A sender that stopped being ignored a moment ago is given the usual
// grace, because its last_seen is as old as the ignore.
func TestEvaluator_ExporterSilent_SkipsIgnoredAndPendingSenders(t *testing.T) {
	ctx, h := startSilentCH(t)
	now := time.Now().UTC()
	decide := func(ip, decision string, at time.Time) {
		t.Helper()
		insertOne(ctx, t, h.Conn, `INSERT INTO device_decisions (exporter, decision, decided_at, decided_by)`,
			toIPv6Bytes(ip), decision, at, "tester")
	}
	// All five were last heard from 5 minutes ago.
	for _, ip := range []string{"192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.4", "192.0.2.5"} {
		insertLastSeen(ctx, t, h.Conn, ip, "counters", now.Add(-5*time.Minute))
	}
	// .1 has no decision. .2 was added. .3 is ignored. .4 was ignored
	// and stopped being ignored an hour ago. .5 stopped being ignored
	// 10 seconds ago.
	decide("192.0.2.2", "added", now.Add(-time.Hour))
	decide("192.0.2.3", "ignored", now.Add(-time.Hour))
	decide("192.0.2.4", "ignored", now.Add(-2*time.Hour))
	decide("192.0.2.4", "cleared", now.Add(-time.Hour))
	decide("192.0.2.5", "ignored", now.Add(-2*time.Hour))
	decide("192.0.2.5", "cleared", now.Add(-10*time.Second))

	rule := ExporterSilent{SilentSeconds: 60, ActiveSeconds: 600}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate in auto mode: %v", err)
	}
	wantSilent(t, violations, "192.0.2.1", "192.0.2.2", "192.0.2.4")

	insertOne(ctx, t, h.Conn, `INSERT INTO app_settings (name, value_json, updated_at, updated_by)`,
		"new_devices", `"approval"`, time.Now().UTC(), "tester")
	violations, err = rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate in approval mode: %v", err)
	}
	// .1 and .4 are pending now; only the added .2 is a device.
	wantSilent(t, violations, "192.0.2.2")

	decide("192.0.2.1", "added", time.Now().UTC())
	violations, err = rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate after adding .1: %v", err)
	}
	wantSilent(t, violations, "192.0.2.1", "192.0.2.2")
}
