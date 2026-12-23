//go:build integration

// The counter rules (interface_utilization_high, interface_errors_rate)
// read the per-minute rollup for windows of 5 minutes or more and the
// samples otherwise, or while the rollup backfill has not reached the
// window. These tests prove both sources give the same violations on
// the same data, counter resets and single samples included, and that
// a partial backfill falls back to the samples.
package alerteng

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

const cwExporter = "10.9.0.1"

// counterWindowFixture seeds a mix of interfaces around the evaluation
// instant now (30 s past a minute, so the 300 s window's start rounds
// down to the minute aligned = now - 5m30s):
//
//   - 1: 950 Mbps in, 50 Mbps out, a sample every 20 s from aligned+5s
//     to now-5s (320 s, longer than the window), and one 10 s before
//     aligned that both sources must leave out: in at 95%, critical.
//   - 2: 60% each way: the sum would be 120%, each direction is 60%.
//   - 3: busy, then its counters reset (a reboot) mid-window: skipped.
//   - 4: one sample with huge counters: no step, no rate.
//   - 5: 900 Mbps in on an interface never walked: unknown speed.
//   - 6: errors and discards rising 1600 over the 320 s: 300/min.
//   - 7: errors rising, discards reset: skipped by the errors rule.
func counterWindowFixture(ctx context.Context, t *testing.T, conn driver.Conn, now time.Time) {
	t.Helper()
	const gig = 1_000_000_000
	aligned := now.Add(-300 * time.Second).Truncate(time.Minute)
	var ifaces []fixtureIface
	for _, ix := range []uint32{1, 2, 3, 4, 6, 7} {
		ifaces = append(ifaces, fixtureIface{PolledAt: now.Add(-time.Minute), Exporter: cwExporter, IfIndex: ix,
			IfDescr: fmt.Sprintf("Et%d", ix), IfSpeedBps: gig, IfOperStatus: "up"})
	}
	insertIfaces(ctx, t, conn, ifaces)

	var rows []fixtureCounterSample
	// rate adds samples every 20 s from aligned+5s to now-5s for an
	// interface at inBps / outBps, starting from base.
	rate := func(ix uint32, inBps, outBps uint64, base uint64) {
		first := aligned.Add(5 * time.Second)
		for ts := first; !ts.After(now.Add(-5 * time.Second)); ts = ts.Add(20 * time.Second) {
			s := uint64(ts.Sub(first) / time.Second)
			rows = append(rows, fixtureCounterSample{TS: ts, Exporter: cwExporter, IfIndex: ix,
				InOctets: base + inBps/8*s, OutOctets: base + outBps/8*s})
		}
	}
	rate(1, 950_000_000, 50_000_000, 1_000_000)
	// Before the window's minute: must not be the first sample.
	rows = append(rows, fixtureCounterSample{TS: aligned.Add(-10 * time.Second), Exporter: cwExporter, IfIndex: 1})
	rate(2, 600_000_000, 600_000_000, 0)
	// 3: up to the middle at 990 Mbps, then a reboot to near zero.
	rate(3, 990_000_000, 990_000_000, 5_000_000_000)
	mid := aligned.Add(185 * time.Second)
	for i := range rows {
		if rows[i].IfIndex == 3 && !rows[i].TS.Before(mid) {
			rows[i].InOctets = uint64(rows[i].TS.Sub(mid)/time.Second) * 1000
			rows[i].OutOctets = rows[i].InOctets
		}
	}
	rows = append(rows, fixtureCounterSample{TS: now.Add(-30 * time.Second), Exporter: cwExporter, IfIndex: 4,
		InOctets: 1 << 60, OutOctets: 1 << 60, InErrors: 1 << 40})
	rate(5, 900_000_000, 0, 0)
	first := aligned.Add(5 * time.Second)
	last := now.Add(-5 * time.Second)
	rows = append(rows,
		fixtureCounterSample{TS: first, Exporter: cwExporter, IfIndex: 6, InErrors: 100, OutErrors: 100, InDiscards: 100, OutDiscards: 100},
		fixtureCounterSample{TS: last, Exporter: cwExporter, IfIndex: 6, InErrors: 500, OutErrors: 500, InDiscards: 500, OutDiscards: 500},
		fixtureCounterSample{TS: first, Exporter: cwExporter, IfIndex: 7, InErrors: 0, InDiscards: 9000},
		fixtureCounterSample{TS: last, Exporter: cwExporter, IfIndex: 7, InErrors: 5000, InDiscards: 10},
	)
	insertCounterSamples(ctx, t, conn, rows)
}

// sortedViolations orders violations by group key, for comparing.
func sortedViolations(v []Violation) []Violation {
	out := append([]Violation(nil), v...)
	sort.Slice(out, func(i, j int) bool { return out[i].GroupKey < out[j].GroupKey })
	return out
}

// checkCounterWindowViolations checks the violations the fixture must
// give, whichever source they were read from.
func checkCounterWindowViolations(t *testing.T, step string, util, errs []Violation) {
	t.Helper()
	if len(util) != 1 {
		t.Fatalf("%s: utilization: %d violations, want 1 (interface 1): %+v", step, len(util), util)
	}
	want := map[string]string{
		"ifindex": "1", "direction": "in", "in_pct": "95", "out_pct": "5",
		"in_bps": "950000000", "out_bps": "50000000", "pct": "95",
	}
	for k, w := range want {
		if util[0].Labels[k] != w {
			t.Errorf("%s: utilization label %s = %q, want %q", step, k, util[0].Labels[k], w)
		}
	}
	if util[0].Severity != SeverityCritical {
		t.Errorf("%s: utilization severity %q, want critical", step, util[0].Severity)
	}
	if len(errs) != 1 {
		t.Fatalf("%s: errors: %d violations, want 1 (interface 6): %+v", step, len(errs), errs)
	}
	// 1600 over 320 s (the samples span more than the 300 s window).
	if errs[0].Labels["ifindex"] != "6" || errs[0].Labels["errors"] != "1600" || errs[0].Labels["per_min"] != "300" {
		t.Errorf("%s: errors labels %v; want ifindex 6, 1600 errors, 300/min", step, errs[0].Labels)
	}
}

// TestCounterRules_RollupAndSamplesAgree evaluates both counter rules
// over the same data from the rollup and from the samples, and checks
// both against the values worked out by hand.
func TestCounterRules_RollupAndSamplesAgree(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Minute).Add(30 * time.Second)
	counterWindowFixture(ctx, t, h.Conn, now)
	aligned := now.Add(-300 * time.Second).Truncate(time.Minute)

	util := InterfaceUtilizationHigh{ThresholdPct: 80, CriticalBumpPct: 15, WindowSeconds: 300}
	errsRule := InterfaceErrorsRate{WindowSeconds: 300, ErrorsPerMin: 10}
	var got [2][2][]Violation
	for i, rollup := range []bool{true, false} {
		cw := store.CounterWindow{Start: aligned, Rollup: rollup}
		u, err := util.evaluateWindow(ctx, h.Conn, ScopeSelector{}, util.DefaultParams(), cw)
		if err != nil {
			t.Fatalf("utilization (rollup %v): %v", rollup, err)
		}
		e, err := errsRule.evaluateWindow(ctx, h.Conn, ScopeSelector{}, errsRule.DefaultParams(), cw)
		if err != nil {
			t.Fatalf("errors (rollup %v): %v", rollup, err)
		}
		checkCounterWindowViolations(t, fmt.Sprintf("rollup %v", rollup), u, e)
		got[i] = [2][]Violation{sortedViolations(u), sortedViolations(e)}
	}
	if !reflect.DeepEqual(got[0], got[1]) {
		t.Errorf("rollup and samples disagree:\nrollup  %+v\nsamples %+v", got[0], got[1])
	}

	// The backfill is done (StartClickHouse), so the rule picks the
	// rollup for its 300 s window, with the same result.
	cw, err := store.TrailingCounterWindow(ctx, h.Conn, now, 300*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !cw.Rollup || !cw.Start.Equal(aligned) {
		t.Errorf("trailing window = %+v; want the rollup from %s", cw, aligned)
	}
	u, err := util.evaluateAt(ctx, h.Conn, ScopeSelector{}, util.DefaultParams(), now)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sortedViolations(u), got[0][0]) {
		t.Errorf("evaluateAt %+v; want %+v", u, got[0][0])
	}
}

// TestCounterRules_FallBackUntilBackfilled: samples stored before the
// rollup existed (the rollup emptied, the backfill's marks forgotten)
// are read from the samples, and give the same violations as the
// rollup does once the backfill has copied them.
func TestCounterRules_FallBackUntilBackfilled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Minute).Add(30 * time.Second)
	counterWindowFixture(ctx, t, h.Conn, now)
	syncCtx := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"mutations_sync": 2}))
	integration.MustExec(ctx, t, h.Conn, `TRUNCATE TABLE iface_counter_rollup_1m`)
	if err := h.Conn.Exec(syncCtx, `ALTER TABLE _flowscope_migrations DELETE WHERE startsWith(name, '000035_iface_counter_rollup.backfill')`); err != nil {
		t.Fatalf("forget backfill: %v", err)
	}

	util := InterfaceUtilizationHigh{ThresholdPct: 80, CriticalBumpPct: 15, WindowSeconds: 300}
	errsRule := InterfaceErrorsRate{WindowSeconds: 300, ErrorsPerMin: 10}
	aligned := now.Add(-300 * time.Second).Truncate(time.Minute)

	// The rollup holds nothing: read from it, nothing would fire.
	empty, err := util.evaluateWindow(ctx, h.Conn, ScopeSelector{}, util.DefaultParams(), store.CounterWindow{Start: aligned, Rollup: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(empty) != 0 {
		t.Fatalf("emptied rollup gave %+v", empty)
	}
	// Nothing copied: h.Conn has not read the progress yet, so it reads
	// it now and falls back to the samples.
	u1, err := util.evaluateAt(ctx, h.Conn, ScopeSelector{}, util.DefaultParams(), now)
	if err != nil {
		t.Fatal(err)
	}
	e1, err := errsRule.evaluateAt(ctx, h.Conn, ScopeSelector{}, errsRule.DefaultParams(), now)
	if err != nil {
		t.Fatal(err)
	}
	checkCounterWindowViolations(t, "backfill not done", u1, e1)

	// Copy, then drop the samples: only the rollup can answer now. A new
	// connection, because h.Conn holds "not done" for 30 s.
	if _, err := store.BackfillCounterRollup(ctx, h.Conn, 0, nil); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	integration.MustExec(ctx, t, h.Conn, `TRUNCATE TABLE iface_counter_samples`)
	conn2, err := store.Open(ctx, h.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn2.Close() })
	u2, err := util.evaluateAt(ctx, conn2, ScopeSelector{}, util.DefaultParams(), now)
	if err != nil {
		t.Fatal(err)
	}
	e2, err := errsRule.evaluateAt(ctx, conn2, ScopeSelector{}, errsRule.DefaultParams(), now)
	if err != nil {
		t.Fatal(err)
	}
	checkCounterWindowViolations(t, "backfill done", u2, e2)
	if !reflect.DeepEqual(sortedViolations(u1), sortedViolations(u2)) || !reflect.DeepEqual(sortedViolations(e1), sortedViolations(e2)) {
		t.Errorf("samples and backfilled rollup disagree:\n%+v %+v\n%+v %+v", u1, e1, u2, e2)
	}
}

// TestCounterRules_ShortWindowReadsSamples: a window under 5 minutes
// reads the samples from its exact start, even with the backfill done.
func TestCounterRules_ShortWindowReadsSamples(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Minute).Add(30 * time.Second)
	counterWindowFixture(ctx, t, h.Conn, now)
	// The rollup emptied: a 120 s window must not read it.
	integration.MustExec(ctx, t, h.Conn, `TRUNCATE TABLE iface_counter_rollup_1m`)
	util := InterfaceUtilizationHigh{ThresholdPct: 70, CriticalBumpPct: 15, WindowSeconds: 120}
	u, err := util.evaluateAt(ctx, h.Conn, ScopeSelector{}, util.DefaultParams(), now)
	if err != nil {
		t.Fatal(err)
	}
	// Interface 1: its samples in the last 120 s span 100 s of 950 Mbps
	// inbound, over the 120 s window: 791 Mbps, 79%. Interface 2 is at
	// 50% each way, interface 3 counts up slowly after its reset.
	if len(u) != 1 || u[0].Labels["ifindex"] != "1" || u[0].Labels["direction"] != "in" {
		t.Fatalf("short window: %+v; want interface 1 inbound", u)
	}
}
