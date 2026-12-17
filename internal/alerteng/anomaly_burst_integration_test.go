//go:build integration

// Integration tests for what ties anomalies to devices: the exporter
// the baseline rule names for each pair, and the anomaly_burst rule
// that counts anomalies per device.
//
// Run with:
//
//	go test -tags=integration ./internal/alerteng/...
package alerteng

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// The baseline rule judges a pair across every exporter and then names
// the one that reported most of it in the current hour.
func TestEvaluator_TopTalkerBaselineAnomaly_NamesTopReporter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	now, thisHour := baselineAnchorPair()
	const (
		gb       uint64 = 1_000_000_000
		edge            = "192.0.2.1"
		core            = "192.0.2.2"
		v6Device        = "2001:db8::10"
		ignored         = "192.0.2.3" // a sender an operator ignored within the hour
	)
	rows := []fixtureFlow{
		// Both devices saw the pair this hour; the core saw four times
		// as much. Several rows each, so the sum decides and not the
		// largest single row.
		{Observed: now, Exporter: edge, SrcAddr: "198.51.100.7", DstAddr: "203.0.113.9", Bytes: 1 * gb, Packets: 100},
		{Observed: now, Exporter: core, SrcAddr: "198.51.100.7", DstAddr: "203.0.113.9", Bytes: 2 * gb, Packets: 100},
		{Observed: now, Exporter: core, SrcAddr: "198.51.100.7", DstAddr: "203.0.113.9", Bytes: 2 * gb, Packets: 100},
		// The reverse direction is another pair, seen mostly on the
		// edge; it must not decide the forward one.
		{Observed: now, Exporter: edge, SrcAddr: "203.0.113.9", DstAddr: "198.51.100.7", Bytes: 9 * gb, Packets: 100},
		// A sender that was ignored during the hour reported more of the
		// pair than either device before it was. It is not a device, so
		// it is not the one named.
		{Observed: now, Exporter: ignored, SrcAddr: "198.51.100.7", DstAddr: "203.0.113.9", Bytes: 9 * gb, Packets: 100},
		// And a pair only that sender reported.
		{Observed: now, Exporter: ignored, SrcAddr: "198.51.100.30", DstAddr: "203.0.113.30", Bytes: 9 * gb, Packets: 100},
		// An IPv6 pair on an IPv6 exporter.
		{Observed: now, Exporter: v6Device, SrcAddr: "2001:db8::1", DstAddr: "2001:db8::2", Bytes: 6 * gb, Packets: 100},
	}
	for d := 1; d <= 6; d++ {
		at := thisHour.Add(-time.Duration(d) * 24 * time.Hour).Add(time.Minute)
		rows = append(rows,
			// The baseline came from the edge alone: where the pair used
			// to be seen says nothing about where it is seen now.
			fixtureFlow{Observed: at, Exporter: edge, SrcAddr: "198.51.100.7", DstAddr: "203.0.113.9", Bytes: gb, Packets: 100},
			fixtureFlow{Observed: at, Exporter: v6Device, SrcAddr: "2001:db8::1", DstAddr: "2001:db8::2", Bytes: gb, Packets: 100},
		)
	}
	insertFlows(ctx, t, h.Conn, rows)
	insertOne(ctx, t, h.Conn, `INSERT INTO device_decisions (exporter, decision, decided_at, decided_by)`,
		toIPv6Bytes(ignored), "ignored", now.Add(-time.Second), "tester")

	rule := TopTalkerBaselineAnomaly{Multiplier: 3.0, MinBaselineBytes: gb}
	violations, err := rule.Evaluate(ctx, h.Conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	got := map[string]string{}
	for _, v := range violations {
		got[v.GroupKey] = v.Labels["exporter"]
	}
	want := map[string]string{
		"baseline_198.51.100.7_203.0.113.9": core,
		"baseline_2001:db8::1_2001:db8::2":  v6Device,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("exporter per anomaly = %v, want %v", got, want)
	}
	for _, v := range violations {
		if v.Scope != v.Labels["src_addr"]+" → "+v.Labels["dst_addr"] {
			t.Errorf("scope %q no longer the pair alone", v.Scope)
		}
	}

	// The lookup by itself: a pair with no rows this hour is simply not
	// in the answer, next to one that is. Neither is a pair that only
	// a hidden sender reported.
	top, err := baselineTopExporters(ctx, h.Conn, []flowPair{
		{src: "::ffff:198.51.100.7", dst: "::ffff:203.0.113.9"},
		{src: "::ffff:198.51.100.99", dst: "::ffff:203.0.113.99"},
		{src: "::ffff:198.51.100.30", dst: "::ffff:203.0.113.30"},
	})
	if err != nil {
		t.Fatalf("baselineTopExporters: %v", err)
	}
	wantTop := map[flowPair]string{{src: "198.51.100.7", dst: "203.0.113.9"}: core}
	if !reflect.DeepEqual(top, wantTop) {
		t.Errorf("lookup = %v, want %v", top, wantTop)
	}
	// And a rule whose pairs the lookup finds nothing for still returns
	// them: labelling from an empty answer leaves the violations whole.
	orphan := []Violation{buildBaselineAnomalyViolation("198.51.100.99", "203.0.113.99", 5*gb, gb, 3)}
	none, err := baselineTopExporters(ctx, h.Conn, []flowPair{{src: "::ffff:198.51.100.99", dst: "::ffff:203.0.113.99"}})
	if err != nil {
		t.Fatalf("baselineTopExporters for an unseen pair: %v", err)
	}
	labelTopExporters(orphan, none)
	if _, has := orphan[0].Labels["exporter"]; has || len(none) != 0 || orphan[0].GroupKey != "baseline_198.51.100.99_203.0.113.99" {
		t.Errorf("an unseen pair: lookup %v, violation %+v; want no device and the violation kept", none, orphan[0])
	}
}

// burstInstance writes one version of a rule instance. class is the
// operator's choice; "" leaves it to the template.
func burstInstance(ctx context.Context, t *testing.T, conn driver.Conn, id, template, class string, updatedAt time.Time) {
	t.Helper()
	insertOne(ctx, t, conn, `INSERT INTO alert_rule_instances
        (instance_id, template_id, name, enabled, severity,
         scope_json, params_json, runbook, channels,
         is_seed, created_at, updated_at, updated_by, class)`,
		id, template, id, uint8(1), "warning",
		`{}`, `{}`, "", `[]`,
		uint8(0), updatedAt, updatedAt, "tester", class)
}

// burstOpen is one 'opened' row of the ledger: the alert named key,
// fired by instance (of template rule), about exporter ("" writes no
// exporter label).
type burstOpen struct {
	minutesAgo          int
	rule, instance, key string
	exporter            string
}

func insertBurstOpens(ctx context.Context, t *testing.T, conn driver.Conn, now time.Time, opens ...burstOpen) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, insertAlertEvents)
	if err != nil {
		t.Fatalf("prepare alert_events: %v", err)
	}
	for _, o := range opens {
		labels := map[string]string{"src_addr": "198.51.100.7", "dst_addr": "203.0.113.9"}
		if o.exporter != "" {
			labels["exporter"] = o.exporter
		}
		if err := batch.Append(
			now.Add(-time.Duration(o.minutesAgo)*time.Minute), o.rule, o.instance, SeverityWarning, StateOpened,
			o.key, o.key, o.key, "", "", "engine", labels,
		); err != nil {
			t.Fatalf("append alert_events: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send alert_events: %v", err)
	}
}

// burstCounts evaluates the rule and returns device → count.
func burstCounts(ctx context.Context, t *testing.T, conn driver.Conn, rule AnomalyBurst, scope ScopeSelector) map[string]string {
	t.Helper()
	violations, err := rule.EvaluateScoped(ctx, conn, scope, rule.DefaultParams())
	if err != nil {
		t.Fatalf("EvaluateScoped: %v", err)
	}
	out := map[string]string{}
	for _, v := range violations {
		if _, twice := out[v.Scope]; twice {
			t.Fatalf("two violations for %s: %+v", v.Scope, violations)
		}
		if v.Scope != v.Labels["exporter"] || v.GroupKey != "anomaly_burst_"+v.Scope {
			t.Errorf("violation identity: scope %q, group key %q, exporter label %q", v.Scope, v.GroupKey, v.Labels["exporter"])
		}
		out[v.Scope] = v.Labels["count"]
	}
	return out
}

func TestEvaluator_AnomalyBurst(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	integration.MustExec(ctx, t, h.Conn, "TRUNCATE TABLE alert_rule_instances")

	const (
		baseline = "top_talker_baseline_anomaly"
		heavy    = "heavy_talker"
		burst    = "anomaly_burst"

		busy     = "192.0.2.1" // four anomalies in the hour, a fifth before it
		calm     = "192.0.2.2" // two
		ignored  = "192.0.2.3" // five, on a sender an operator ignored
		newcomer = "192.0.2.4" // five, on a sender nobody has decided about
	)
	now := time.Now().UTC().Truncate(time.Millisecond)
	longAgo := now.Add(-30 * 24 * time.Hour)
	burstInstance(ctx, t, h.Conn, "seed_"+baseline, baseline, "", longAgo)
	burstInstance(ctx, t, h.Conn, "seed_"+heavy, heavy, "", longAgo)
	burstInstance(ctx, t, h.Conn, "seed_"+burst, burst, "", longAgo)
	// An alert rule an operator made an anomaly, and the reverse.
	burstInstance(ctx, t, h.Conn, "inst_demoted", heavy, "anomaly", longAgo)
	burstInstance(ctx, t, h.Conn, "inst_promoted", baseline, "alert", longAgo)

	opens := []burstOpen{
		// The busy device. One label is in the form ClickHouse prints;
		// it is the same device.
		{minutesAgo: 50, rule: baseline, instance: "seed_" + baseline, key: "busy-1", exporter: busy},
		{minutesAgo: 40, rule: baseline, instance: "seed_" + baseline, key: "busy-2", exporter: "::ffff:" + busy},
		{minutesAgo: 30, rule: baseline, instance: "seed_" + baseline, key: "busy-3", exporter: busy},
		// busy-3 closed and opened again: still one anomaly.
		{minutesAgo: 10, rule: baseline, instance: "seed_" + baseline, key: "busy-3", exporter: busy},
		{minutesAgo: 20, rule: heavy, instance: "inst_demoted", key: "busy-demoted", exporter: busy},
		// Outside the hour, inside three.
		{minutesAgo: 120, rule: baseline, instance: "seed_" + baseline, key: "busy-earlier", exporter: busy},
		// Alerts on the busy device are not anomalies.
		{minutesAgo: 15, rule: baseline, instance: "inst_promoted", key: "busy-promoted-1", exporter: busy},
		{minutesAgo: 14, rule: baseline, instance: "inst_promoted", key: "busy-promoted-2", exporter: busy},
		{minutesAgo: 13, rule: heavy, instance: "seed_" + heavy, key: "busy-heavy-1", exporter: busy},
		{minutesAgo: 12, rule: heavy, instance: "seed_" + heavy, key: "busy-heavy-2", exporter: busy},
		{minutesAgo: 11, rule: "exporter_silent", instance: "seed_exporter_silent", key: "busy-silent", exporter: busy},

		{minutesAgo: 25, rule: baseline, instance: "seed_" + baseline, key: "calm-1", exporter: calm},
		{minutesAgo: 24, rule: baseline, instance: "seed_" + baseline, key: "calm-2", exporter: calm},
	}
	for i := 1; i <= 5; i++ {
		opens = append(opens,
			burstOpen{minutesAgo: 5 + i, rule: baseline, instance: "seed_" + baseline, key: fmt.Sprintf("ignored-%d", i), exporter: ignored},
			burstOpen{minutesAgo: 5 + i, rule: baseline, instance: "seed_" + baseline, key: fmt.Sprintf("newcomer-%d", i), exporter: newcomer},
			// Anomalies that name no device, or name something that is
			// not an address, count for nobody and break nothing.
			burstOpen{minutesAgo: 5 + i, rule: baseline, instance: "seed_" + baseline, key: fmt.Sprintf("nodevice-%d", i)},
			burstOpen{minutesAgo: 5 + i, rule: baseline, instance: "seed_" + baseline, key: fmt.Sprintf("named-%d", i), exporter: "edge-01"},
		)
	}
	insertBurstOpens(ctx, t, h.Conn, now, opens...)
	// A heartbeat and a close are not opens.
	insertLedger(ctx, t, h.Conn,
		ledgerRow{ts: now.Add(-9 * time.Minute), ruleID: baseline, instanceID: "seed_" + baseline, state: StateHeartbeat, actor: "engine", scope: calm, groupKey: "calm-beat", title: "beat"},
		ledgerRow{ts: now.Add(-8 * time.Minute), ruleID: baseline, instanceID: "seed_" + baseline, state: StateClosed, actor: "engine", scope: calm, groupKey: "calm-closed", title: "closed"},
	)
	for _, ip := range []string{busy, calm, ignored, newcomer} {
		insertLastSeen(ctx, t, h.Conn, ip, "flows", now.Add(-time.Minute))
	}
	insertOne(ctx, t, h.Conn, `INSERT INTO device_decisions (exporter, decision, decided_at, decided_by)`,
		toIPv6Bytes(ignored), "ignored", now.Add(-2*time.Hour), "tester")
	for _, ip := range []string{busy, calm} {
		insertOne(ctx, t, h.Conn, `INSERT INTO device_decisions (exporter, decision, decided_at, decided_by)`,
			toIPv6Bytes(ip), "added", now.Add(-2*time.Hour), "tester")
	}

	check := func(what string, rule AnomalyBurst, scope ScopeSelector, want map[string]string) {
		t.Helper()
		if got := burstCounts(ctx, t, h.Conn, rule, scope); !reflect.DeepEqual(got, want) {
			keys := make([]string, 0, len(got))
			for k := range got {
				keys = append(keys, k+"="+got[k])
			}
			sort.Strings(keys)
			t.Fatalf("%s: %v, want %v", what, keys, want)
		}
	}
	everyone := ScopeSelector{}
	hour := func(min int) AnomalyBurst { return AnomalyBurst{MinAnomalies: min, WindowSeconds: 3600} }

	// Distinct anomalies per device, in the window, at or above the
	// threshold; the ignored sender is left out.
	check("three in the hour", hour(3), everyone, map[string]string{busy: "4", newcomer: "5"})
	check("at the threshold", hour(4), everyone, map[string]string{busy: "4", newcomer: "5"})
	check("above the busy device's count", hour(5), everyone, map[string]string{newcomer: "5"})
	check("nobody has six", hour(6), everyone, map[string]string{})
	check("two is enough for the calm one", hour(2), everyone, map[string]string{busy: "4", calm: "2", newcomer: "5"})
	check("a wider window reaches the earlier one", AnomalyBurst{MinAnomalies: 3, WindowSeconds: 3 * 3600}, everyone,
		map[string]string{busy: "5", newcomer: "5"})
	check("a narrow window", AnomalyBurst{MinAnomalies: 2, WindowSeconds: 1500}, everyone,
		// 25 minutes: the busy device has busy-3 (opened again) and
		// busy-demoted; the calm one has at most calm-2 inside.
		map[string]string{busy: "2", newcomer: "5"})
	check("scoped to one device", hour(3), ScopeSelector{Exporters: []string{newcomer}}, map[string]string{newcomer: "5"})
	check("scoped to a device below the threshold", hour(3), ScopeSelector{Exporters: []string{calm}}, map[string]string{})

	// The violation reads as one alert about the device.
	violations, err := hour(3).EvaluateScoped(ctx, h.Conn, ScopeSelector{Exporters: []string{busy}}, hour(3).DefaultParams())
	if err != nil || len(violations) != 1 {
		t.Fatalf("busy device: %d violations, err %v", len(violations), err)
	}
	if want := "Unusual traffic on 192.0.2.1: 4 anomalies in the last hour"; violations[0].Title != want {
		t.Errorf("title = %q, want %q", violations[0].Title, want)
	}
	if violations[0].Labels["window_seconds"] != "3600" || violations[0].Severity != SeverityWarning {
		t.Errorf("labels %v, severity %q", violations[0].Labels, violations[0].Severity)
	}

	// It never feeds itself. Its own opens on the calm device would
	// make that device's two into three.
	insertBurstOpens(ctx, t, h.Conn, now,
		burstOpen{minutesAgo: 3, rule: burst, instance: "seed_" + burst, key: calm, exporter: calm},
	)
	check("its own alert is not an anomaly", hour(3), everyone, map[string]string{busy: "4", newcomer: "5"})
	// Not even when an operator sets its class to anomaly, on the seed
	// or on an instance of their own.
	burstInstance(ctx, t, h.Conn, "seed_"+burst, burst, "anomaly", now.Add(-2*time.Minute))
	burstInstance(ctx, t, h.Conn, "inst_burst_too", burst, "anomaly", now.Add(-2*time.Minute))
	insertBurstOpens(ctx, t, h.Conn, now,
		burstOpen{minutesAgo: 2, rule: burst, instance: "inst_burst_too", key: calm, exporter: calm},
	)
	check("its own alert made an anomaly still does not count", hour(3), everyone, map[string]string{busy: "4", newcomer: "5"})

	// The class is read when the rule runs. The demoted rule made an
	// alert again takes its open off the count...
	burstInstance(ctx, t, h.Conn, "inst_demoted", heavy, "alert", now.Add(-time.Minute))
	check("a rule moved back to alert", hour(3), everyone, map[string]string{busy: "3", newcomer: "5"})
	// ...and the promoted rule back at its template's default adds its
	// two.
	burstInstance(ctx, t, h.Conn, "inst_promoted", baseline, "", now.Add(-time.Minute))
	check("a rule moved back to anomaly", hour(3), everyone, map[string]string{busy: "5", newcomer: "5"})

	// Approval mode: the sender nobody decided about is pending, so it
	// is not a device and has no burst. The added ones keep theirs.
	insertOne(ctx, t, h.Conn, `INSERT INTO app_settings (name, value_json, updated_at, updated_by)`,
		"new_devices", `"approval"`, time.Now().UTC(), "tester")
	check("approval mode hides the pending sender", hour(3), everyone, map[string]string{busy: "5"})
}

// An instance's own parameters reach the query, clamped the same way.
func TestEvaluator_AnomalyBurst_InstanceParams(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	integration.MustExec(ctx, t, h.Conn, "TRUNCATE TABLE alert_rule_instances")

	now := time.Now().UTC().Truncate(time.Millisecond)
	const baseline = "top_talker_baseline_anomaly"
	burstInstance(ctx, t, h.Conn, "seed_"+baseline, baseline, "", now.Add(-24*time.Hour))
	insertBurstOpens(ctx, t, h.Conn, now,
		burstOpen{minutesAgo: 2, rule: baseline, instance: "seed_" + baseline, key: "a", exporter: "192.0.2.1"},
		burstOpen{minutesAgo: 1, rule: baseline, instance: "seed_" + baseline, key: "b", exporter: "192.0.2.1"},
	)
	tpl := AnomalyBurst{MinAnomalies: 10, WindowSeconds: 3600}
	run := func(params map[string]any) int {
		t.Helper()
		inst := NewInstanceRule(tpl, settings.AlertRuleInstance{InstanceID: "inst_x", TemplateID: tpl.ID(), Enabled: true, Params: params})
		violations, err := inst.Evaluate(ctx, h.Conn)
		if err != nil {
			t.Fatalf("Evaluate with %v: %v", params, err)
		}
		for _, v := range violations {
			if v.Labels["instance_id"] != "inst_x" || v.Labels["exporter"] != "192.0.2.1" {
				t.Errorf("labels = %v", v.Labels)
			}
		}
		return len(violations)
	}
	if got := run(nil); got != 0 {
		t.Errorf("the default of ten fired on two anomalies")
	}
	if got := run(map[string]any{"min_anomalies": float64(2)}); got != 1 {
		t.Errorf("min_anomalies 2: %d violations, want 1", got)
	}
	// Below the floor of two it is held at two, not taken as one.
	if got := run(map[string]any{"min_anomalies": float64(1), "window_seconds": float64(1)}); got != 1 {
		t.Errorf("min_anomalies 1 and a one-second window: %d violations, want 1 (clamped to 2 and 300 s)", got)
	}
	if got := run(map[string]any{"min_anomalies": float64(3)}); got != 0 {
		t.Errorf("min_anomalies 3: %d violations, want 0", got)
	}
}
