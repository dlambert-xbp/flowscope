//go:build integration

package notifier

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// An escalated row is sent like an open, to the endpoints whose filter
// passes its severity; a heartbeat carrying a new severity is not sent.
// An engine close goes to every endpoint notified in its episode (its
// notified_severities label), though it carries the peak severity; an
// operator's close, without the label, goes by its severity.
func TestDispatcherEscalationRouting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	type row struct {
		off             time.Duration
		scope, state    string
		severity, actor string
		labels          map[string]string
	}
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	notified := map[string]string{store.LabelNotifiedSeverities: "warning,critical"}
	rows := []row{
		{0, "x", "opened", "warning", "engine", nil},
		{time.Second, "x", "escalated", "critical", "engine", nil},
		{2 * time.Second, "x", "heartbeat", "warning", "engine", nil},
		{3 * time.Second, "x", "closed", "critical", "engine", notified},
		{0, "y", "opened", "warning", "engine", nil},
		{time.Second, "y", "escalated", "critical", "engine", nil},
		{3 * time.Second, "y", "closed", "critical", "alice", nil},
	}
	b, err := h.Conn.PrepareBatch(ctx,
		`INSERT INTO alert_events (ts, rule_id, severity, state, scope, group_key, title, body, actor, labels)`)
	if err != nil {
		t.Fatalf("prepare alert_events: %v", err)
	}
	for _, r := range rows {
		labels := r.labels
		if labels == nil {
			labels = map[string]string{}
		}
		if err := b.Append(base.Add(r.off), "it_rule", r.severity, r.state, r.scope, "", "title "+r.scope, "body", r.actor, labels); err != nil {
			t.Fatalf("append alert_events: %v", err)
		}
	}
	if err := b.Send(); err != nil {
		t.Fatalf("insert alert_events: %v", err)
	}

	newSink := func(filter string) (*webhookSink, *httptest.Server) {
		sink := &webhookSink{posts: map[string]int{}}
		srv := httptest.NewServer(sink)
		t.Cleanup(srv.Close)
		const ins = `
INSERT INTO webhook_endpoints (id, name, kind, url, enabled, severity_filter, updated_at)
VALUES (?, ?, 'http', ?, 1, ?, ?)`
		if err := h.Conn.Exec(ctx, ins, uuid.NewString(), filter, srv.URL, filter, time.Now().UTC()); err != nil {
			t.Fatalf("insert webhook_endpoints: %v", err)
		}
		return sink, srv
	}
	warnSink, srv := newSink("warning")
	critSink, _ := newSink("critical")

	d := New(h.Conn, nil, nil).WithHTTPClient(srv.Client())
	d.dispatchOnce(ctx)
	d.dispatchOnce(ctx) // a second tick sends nothing again

	sig := func(off time.Duration, scope, state string) string {
		return SignatureFor(base.Add(off), "it_rule", scope, "", state)
	}
	warnSink.check(t, "warning endpoint", map[string]bool{
		sig(0, "x", "opened"):             true,
		sig(3*time.Second, "x", "closed"): true, // got the OPEN, so gets the RESOLVED
		sig(0, "y", "opened"):             true, // an operator's critical close does not reach it
	})
	critSink.check(t, "critical endpoint", map[string]bool{
		sig(time.Second, "x", "escalated"): true,
		sig(3*time.Second, "x", "closed"):  true,
		sig(time.Second, "y", "escalated"): true,
		sig(3*time.Second, "y", "closed"):  true,
	})
}
