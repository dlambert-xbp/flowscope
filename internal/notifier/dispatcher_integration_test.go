//go:build integration

package notifier

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// webhookSink is a webhook endpoint that counts the events posted to
// it, by signature.
type webhookSink struct {
	mu    sync.Mutex
	posts map[string]int
}

func (s *webhookSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var ev Event
	if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.posts[ev.Signature]++
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// check fails the test unless every signature in want has been posted
// exactly once and nothing else has.
func (s *webhookSink) check(t *testing.T, when string, want map[string]bool) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	missing := 0
	for sig := range want {
		if s.posts[sig] == 0 {
			missing++
		}
	}
	if missing > 0 {
		t.Errorf("%s: %d of %d events not posted", when, missing, len(want))
	}
	for sig, n := range s.posts {
		switch {
		case !want[sig]:
			t.Errorf("%s: posted an event that should not have gone out (%d times)", when, n)
		case n != 1:
			t.Errorf("%s: posted one event %d times, want once", when, n)
		}
	}
}

// seededEvent is one alert_events row a test writes.
type seededEvent struct {
	ts    time.Time
	state string
	scope string
}

func (e seededEvent) signature() string {
	return SignatureFor(e.ts, "it_rule", e.scope, "", e.state)
}

// sendable returns the signatures of the opened and closed events
// older than before: what the dispatcher should have posted once it
// has read up to there.
func sendable(evs []seededEvent, before time.Time) map[string]bool {
	out := map[string]bool{}
	for _, e := range evs {
		if (e.state == "opened" || e.state == "closed") && e.ts.Before(before) {
			out[e.signature()] = true
		}
	}
	return out
}

// seedEvents writes evs with a batch insert, which keeps milliseconds.
func seedEvents(ctx context.Context, t *testing.T, conn driver.Conn, evs []seededEvent) {
	t.Helper()
	b, err := conn.PrepareBatch(ctx,
		`INSERT INTO alert_events (ts, rule_id, severity, state, scope, group_key, title, body, labels)`)
	if err != nil {
		t.Fatalf("prepare alert_events: %v", err)
	}
	for _, e := range evs {
		if err := b.Append(e.ts, "it_rule", "warning", e.state, e.scope, "", "title "+e.scope, "body", map[string]string{}); err != nil {
			t.Fatalf("append alert_events: %v", err)
		}
	}
	if err := b.Send(); err != nil {
		t.Fatalf("insert alert_events: %v", err)
	}
}

// addEndpoint registers url as the one enabled http endpoint, accepting
// every severity.
func addEndpoint(ctx context.Context, t *testing.T, conn driver.Conn, url string) {
	t.Helper()
	const ins = `
INSERT INTO webhook_endpoints (id, name, kind, url, enabled, severity_filter, updated_at)
VALUES (?, 'it', 'http', ?, 1, '', ?)`
	if err := conn.Exec(ctx, ins, uuid.NewString(), url, time.Now().UTC()); err != nil {
		t.Fatalf("insert webhook_endpoints: %v", err)
	}
}

// startSink serves a webhookSink and registers it as the endpoint.
func startSink(ctx context.Context, t *testing.T, conn driver.Conn) (*webhookSink, *httptest.Server) {
	t.Helper()
	sink := &webhookSink{posts: map[string]int{}}
	srv := httptest.NewServer(sink)
	t.Cleanup(srv.Close)
	addEndpoint(ctx, t, conn, srv.URL)
	return sink, srv
}

func cursorCount(ctx context.Context, t *testing.T, conn driver.Conn) uint64 {
	t.Helper()
	var n uint64
	if err := conn.QueryRow(ctx, `SELECT count() FROM webhook_dispatcher_state`).Scan(&n); err != nil {
		t.Fatalf("count cursor rows: %v", err)
	}
	return n
}

func cursorAt(ctx context.Context, t *testing.T, conn driver.Conn) time.Time {
	t.Helper()
	var ts time.Time
	const q = `SELECT last_ts FROM webhook_dispatcher_state FINAL WHERE id = 'singleton'`
	if err := conn.QueryRow(ctx, q).Scan(&ts); err != nil {
		t.Fatalf("read cursor: %v", err)
	}
	return ts.UTC()
}

func TestDispatcherAgainstClickHouse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)

	// base is a whole second a minute ago, after the point a dispatcher
	// with no saved cursor starts from (five minutes back).
	newBase := func() time.Time { return time.Now().UTC().Truncate(time.Second).Add(-time.Minute) }

	// One engine evaluation stamps every row it writes with the same
	// second. A second holding more events than one batch used to hold
	// the cursor there for good: every tick read the same first batch
	// of it, and nothing newer was ever sent.
	t.Run("a second with more events than a batch", func(t *testing.T) {
		h.Truncate(ctx, t)
		sink, srv := startSink(ctx, t, h.Conn)
		base := newBase()

		var evs []seededEvent
		for i := range 130 {
			evs = append(evs, seededEvent{base, "opened", fmt.Sprintf("burst-%03d", i)})
		}
		// Neither of these is ever posted.
		evs = append(evs,
			seededEvent{base, "heartbeat", "burst-heartbeat"},
			seededEvent{base.Add(10 * time.Second), "acknowledged", "tail-ack"},
		)
		// Then an alert that opens and closes in each of the next 30
		// seconds, at millisecond offsets as a writer that keeps them
		// would store them.
		for s := 1; s <= 30; s++ {
			sec := base.Add(time.Duration(s) * time.Second)
			scope := fmt.Sprintf("tail-%02d", s)
			evs = append(evs,
				seededEvent{sec.Add(250 * time.Millisecond), "opened", scope},
				seededEvent{sec.Add(750 * time.Millisecond), "closed", scope},
			)
		}
		seedEvents(ctx, t, h.Conn, evs)

		d := New(h.Conn, nil, nil).WithHTTPClient(srv.Client())
		d.limit = 50

		for _, step := range []struct {
			name    string
			through time.Time // the newest second sent by the end of the tick
		}{
			{"first tick, the whole busy second", base},
			{"second tick, the next 50 events (25 seconds of them)", base.Add(25 * time.Second)},
			{"third tick, the last 10", base.Add(30 * time.Second)},
			{"fourth tick, nothing new", base.Add(30 * time.Second)},
		} {
			d.dispatchOnce(ctx)
			sink.check(t, step.name, sendable(evs, step.through.Add(time.Second)))
			if got := cursorAt(ctx, t, h.Conn); !got.Equal(step.through) {
				t.Errorf("%s: cursor at %s, want %s", step.name, got, step.through)
			}
		}

		// The cursor's own second is read again on every tick, so a row
		// of it that lands after its batch was read still goes out.
		late := seededEvent{base.Add(30*time.Second + 900*time.Millisecond), "opened", "late"}
		seedEvents(ctx, t, h.Conn, []seededEvent{late})
		evs = append(evs, late)
		d.dispatchOnce(ctx)
		sink.check(t, "a late row of the cursor's second", sendable(evs, base.Add(31*time.Second)))
	})

	// The ledger is how the dispatcher knows what it has sent. Without it
	// the tick waits, rather than posting again everything it read.
	t.Run("ledger unreadable", func(t *testing.T) {
		h.Truncate(ctx, t)
		sink, srv := startSink(ctx, t, h.Conn)
		base := newBase()
		evs := []seededEvent{
			{base, "opened", "a"},
			{base, "opened", "b"},
			{base.Add(time.Second), "closed", "a"},
		}
		seedEvents(ctx, t, h.Conn, evs)
		d := New(h.Conn, nil, nil).WithHTTPClient(srv.Client())

		if err := h.Conn.Exec(ctx, `RENAME TABLE webhook_deliveries TO webhook_deliveries_away`); err != nil {
			t.Fatalf("hide the ledger: %v", err)
		}
		restored := false
		restore := func() {
			if restored {
				return
			}
			restored = true
			if err := h.Conn.Exec(ctx, `RENAME TABLE webhook_deliveries_away TO webhook_deliveries`); err != nil {
				t.Fatalf("restore the ledger: %v", err)
			}
		}
		t.Cleanup(restore)

		errs := obs.WebhookDispatcherErrorsTotal.WithLabelValues("ledger")
		before := testutil.ToFloat64(errs)
		d.dispatchOnce(ctx)
		sink.check(t, "ledger unreadable", map[string]bool{})
		if got := testutil.ToFloat64(errs) - before; got != 1 {
			t.Errorf("ledger errors counted = %v, want 1", got)
		}
		if n := cursorCount(ctx, t, h.Conn); n != 0 {
			t.Errorf("cursor saved %d times while the ledger was unreadable, want 0", n)
		}

		restore()
		d.dispatchOnce(ctx)
		sink.check(t, "ledger readable again", sendable(evs, base.Add(2*time.Second)))
	})

	// Shutdown or a lost lease cancels the tick partway through its
	// deliveries. The cursor must stay put so the next leader reads the
	// unsent events again, and that is not an error to count.
	t.Run("tick cut short", func(t *testing.T) {
		h.Truncate(ctx, t)
		base := newBase()
		seedEvents(ctx, t, h.Conn, []seededEvent{
			{base, "opened", "a"},
			{base.Add(time.Second), "opened", "b"},
		})
		tickCtx, stop := context.WithCancel(ctx)
		defer stop()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			stop()
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(srv.Close)
		addEndpoint(ctx, t, h.Conn, srv.URL)
		d := New(h.Conn, nil, nil).WithHTTPClient(srv.Client())

		saveErrs := obs.WebhookDispatcherErrorsTotal.WithLabelValues("cursor_save")
		before := testutil.ToFloat64(saveErrs)
		d.dispatchOnce(tickCtx)
		if tickCtx.Err() == nil {
			t.Fatal("the endpoint was never called, so the tick was not cut short")
		}
		if n := cursorCount(ctx, t, h.Conn); n != 0 {
			t.Errorf("cursor saved %d times by a cancelled tick, want 0", n)
		}
		if got := testutil.ToFloat64(saveErrs) - before; got != 0 {
			t.Errorf("cursor save errors counted = %v, want 0", got)
		}
	})
}
