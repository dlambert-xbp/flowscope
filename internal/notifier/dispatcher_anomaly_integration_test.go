//go:build integration

package notifier

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/test/integration"
)

// classedEvent is one alert_events row with the rule and instance that
// fired it, which is what decides whether it is an anomaly.
type classedEvent struct {
	ts               time.Time
	rule, instanceID string
	state, scope     string
}

func (e classedEvent) signature() string {
	return SignatureFor(e.ts, e.rule, e.scope, "", e.state)
}

func seedClassedEvents(ctx context.Context, t *testing.T, conn driver.Conn, evs []classedEvent) {
	t.Helper()
	b, err := conn.PrepareBatch(ctx,
		`INSERT INTO alert_events (ts, rule_id, instance_id, severity, state, scope, group_key, title, body, labels)`)
	if err != nil {
		t.Fatalf("prepare alert_events: %v", err)
	}
	for _, e := range evs {
		if err := b.Append(e.ts, e.rule, e.instanceID, "warning", e.state, e.scope, "", "title "+e.scope, "body", map[string]string{}); err != nil {
			t.Fatalf("append alert_events: %v", err)
		}
	}
	if err := b.Send(); err != nil {
		t.Fatalf("insert alert_events: %v", err)
	}
}

// seedInstance writes one alert_rule_instances row. class is the
// operator's choice; "" leaves it to the template.
func seedInstance(ctx context.Context, t *testing.T, conn driver.Conn, id, template, class string) {
	t.Helper()
	const ins = `
INSERT INTO alert_rule_instances
   (instance_id, template_id, name, enabled, severity, is_seed, created_at, updated_at, updated_by, class)
VALUES (?, ?, ?, 1, 'warning', 0, ?, ?, 'it', ?)`
	at := time.Now().UTC().Add(-time.Hour)
	if err := conn.Exec(ctx, ins, id, template, id, at, at, class); err != nil {
		t.Fatalf("insert alert_rule_instances: %v", err)
	}
}

const (
	itBaseline = "top_talker_baseline_anomaly"
	itHeavy    = "heavy_talker"
)

// Anomalies do not notify, and the dispatcher must still get past
// them: it reads over their transitions and moves its cursor on.
func TestDispatcherLeavesAnomaliesOut(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)

	newBase := func() time.Time { return time.Now().UTC().Truncate(time.Second).Add(-time.Minute) }
	reset := func(t *testing.T) {
		t.Helper()
		h.Truncate(ctx, t)
		integration.MustExec(ctx, t, h.Conn, "TRUNCATE TABLE alert_rule_instances")
		seedInstance(ctx, t, h.Conn, "seed_"+itBaseline, itBaseline, "")
		seedInstance(ctx, t, h.Conn, "inst_demoted", itHeavy, "anomaly")
		seedInstance(ctx, t, h.Conn, "inst_promoted", itBaseline, "alert")
	}

	t.Run("only alerts are posted", func(t *testing.T) {
		reset(t)
		sink, srv := startSink(ctx, t, h.Conn, 0)
		base := newBase()

		alerts := []classedEvent{
			// No instance row: the rule's template decides, and
			// heavy_talker is an alert.
			{base, itHeavy, "seed_" + itHeavy, "opened", "alert-a"},
			{base.Add(time.Second), itHeavy, "seed_" + itHeavy, "closed", "alert-a"},
			// An anomaly-by-default rule an operator made an alert.
			{base, itBaseline, "inst_promoted", "opened", "alert-b"},
		}
		anomalies := []classedEvent{
			{base, itBaseline, "seed_" + itBaseline, "opened", "anom-a"},
			{base.Add(time.Second), itBaseline, "seed_" + itBaseline, "closed", "anom-a"},
			// An alert-by-default rule an operator made an anomaly.
			{base, itHeavy, "inst_demoted", "opened", "anom-b"},
			// Written before instances existed: it belongs to the seed.
			{base, itBaseline, "", "opened", "anom-legacy"},
			// Its instance has no row: the rule's template decides.
			{base, itBaseline, "inst_gone", "opened", "anom-gone"},
		}
		seedClassedEvents(ctx, t, h.Conn, append(append([]classedEvent{}, alerts...), anomalies...))

		New(h.Conn, nil, nil).WithHTTPClient(srv.Client()).dispatchOnce(ctx)

		want := map[string]bool{}
		for _, e := range alerts {
			want[e.signature()] = true
		}
		sink.check(t, "after one tick", want)
		if got := cursorAt(ctx, t, h.Conn); !got.Equal(base.Add(time.Second)) {
			t.Errorf("cursor at %s, want %s", got, base.Add(time.Second))
		}
		if n := sentRows(ctx, t, h.Conn); n != uint64(len(alerts)) {
			t.Errorf("ledger holds %d sent deliveries, want %d", n, len(alerts))
		}
	})

	// More anomaly transitions in a row than one batch holds, and an
	// alert after them. A tick that finds nothing to send must still
	// move the cursor, or every tick would read the same anomalies and
	// the alert would never go out.
	t.Run("a run of anomalies longer than a batch", func(t *testing.T) {
		reset(t)
		sink, srv := startSink(ctx, t, h.Conn, 0)
		base := newBase()

		var evs []classedEvent
		for s := range 12 {
			evs = append(evs, classedEvent{base.Add(time.Duration(s) * time.Second), itBaseline, "seed_" + itBaseline, "opened", fmt.Sprintf("anom-%02d", s)})
		}
		alert := classedEvent{base.Add(20 * time.Second), itHeavy, "seed_" + itHeavy, "opened", "alert-after"}
		seedClassedEvents(ctx, t, h.Conn, append(evs, alert))

		d := New(h.Conn, nil, nil).WithHTTPClient(srv.Client())
		d.limit = 5

		for _, step := range []struct {
			name    string
			through time.Time
			posted  bool
		}{
			{"first tick, five anomalies", base.Add(4 * time.Second), false},
			{"second tick, five more", base.Add(9 * time.Second), false},
			{"third tick, the last two and the alert", base.Add(20 * time.Second), true},
		} {
			d.dispatchOnce(ctx)
			want := map[string]bool{}
			if step.posted {
				want[alert.signature()] = true
			}
			sink.check(t, step.name, want)
			if got := cursorAt(ctx, t, h.Conn); !got.Equal(step.through) {
				t.Errorf("%s: cursor at %s, want %s", step.name, got, step.through)
			}
		}
	})
}
