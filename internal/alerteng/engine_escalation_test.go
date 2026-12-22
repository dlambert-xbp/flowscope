package alerteng

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
)

// sevRow is one alert_events row sevConn received, with the columns the
// escalation tests check.
type sevRow struct {
	severity, state string
	labels          map[string]string
}

// bootAlert is an alert sevConn serves to the bootstrap read
// (store.AlertStateCTE), with the episode severities it serves to the
// raw-ledger read that follows it.
type bootAlert struct {
	owner, scope, groupKey, ruleID, state, severity string
	openedAt, lastActiveAt                          time.Time
	openSev, escalated                              string
	seen                                            []string
}

// sevConn is a driver.Conn stub that records the rows the engine writes,
// severity and labels included, and serves the two bootstrap reads from
// boot. The operator-close read gets no rows.
type sevConn struct {
	driver.Conn
	mu          sync.Mutex
	rows        []sevRow
	boot        []bootAlert
	failSends   int  // the next failSends batches fail on Send
	failEpisode bool // the episode-severities read fails
}

func (c *sevConn) PrepareBatch(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
	return &sevBatch{conn: c}, nil
}

func (c *sevConn) Query(_ context.Context, q string, _ ...any) (driver.Rows, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case strings.Contains(q, "alert_state"):
		return &bootRows{rows: c.boot}, nil
	case strings.Contains(q, "b_open_sev"):
		if c.failEpisode {
			return nil, errors.New("clickhouse: timeout")
		}
		return &bootRows{rows: c.boot, episode: true}, nil
	}
	return &closeRows{}, nil
}

// states returns the states of the rows written so far, in order.
func (c *sevConn) states() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.rows))
	for i, r := range c.rows {
		out[i] = r.state + ":" + r.severity
	}
	return out
}

func (c *sevConn) last() sevRow {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rows[len(c.rows)-1]
}

type sevBatch struct {
	driver.Batch
	conn *sevConn
	rows []sevRow
}

func (b *sevBatch) Append(v ...any) error {
	// Order matches insertAlertEvents: ts, rule_id, instance_id,
	// severity, state, scope, group_key, title, body, runbook, actor,
	// labels.
	b.rows = append(b.rows, sevRow{severity: v[3].(string), state: v[4].(string), labels: v[11].(map[string]string)})
	return nil
}

func (b *sevBatch) Abort() error { return nil }

func (b *sevBatch) Send() error {
	b.conn.mu.Lock()
	defer b.conn.mu.Unlock()
	if b.conn.failSends > 0 {
		b.conn.failSends--
		return errors.New("clickhouse: connection reset")
	}
	b.conn.rows = append(b.conn.rows, b.rows...)
	return nil
}

// bootRows serves bootAlert rows as the bootstrap read's columns, or,
// with episode set, as the episode-severities read's.
type bootRows struct {
	driver.Rows
	rows    []bootAlert
	episode bool
	next    int
}

func (r *bootRows) Next() bool {
	r.next++
	return r.next <= len(r.rows)
}

func (r *bootRows) Scan(dest ...any) error {
	a := r.rows[r.next-1]
	*dest[0].(*string) = a.owner
	*dest[1].(*string) = a.scope
	*dest[2].(*string) = a.groupKey
	if r.episode {
		*dest[3].(*string) = a.openSev
		*dest[4].(*string) = a.escalated
		*dest[5].(*[]string) = a.seen
		return nil
	}
	*dest[3].(*string) = a.ruleID
	*dest[4].(*string) = a.state
	*dest[5].(*string) = a.severity
	*dest[6].(*time.Time) = a.openedAt
	*dest[7].(*time.Time) = a.lastActiveAt
	return nil
}

func (r *bootRows) Err() error   { return nil }
func (r *bootRows) Close() error { return nil }

// sevRule reports one violation at a severity the test sets; clear
// makes it report none.
type sevRule struct {
	severity string
	clear    bool
}

func (r *sevRule) ID() string       { return "device_cpu_high" }
func (r *sevRule) Severity() string { return SeverityWarning }
func (r *sevRule) Runbook() string  { return "" }
func (r *sevRule) Evaluate(context.Context, driver.Conn) ([]Violation, error) {
	if r.clear {
		return nil, nil
	}
	return []Violation{{Scope: "10.0.0.1", GroupKey: "cpu", Title: "cpu", Severity: r.severity}}, nil
}

func wantStates(t *testing.T, conn *sevConn, want ...string) {
	t.Helper()
	got := conn.states()
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("rows written = %v, want %v", got, want)
	}
}

func wantClose(t *testing.T, conn *sevConn, severity, notified string) {
	t.Helper()
	r := conn.last()
	if r.state != StateClosed || r.severity != severity || r.labels[store.LabelNotifiedSeverities] != notified {
		t.Fatalf("close row = %s:%s labels %v, want closed:%s with %s=%q",
			r.state, r.severity, r.labels, severity, store.LabelNotifiedSeverities, notified)
	}
}

// A rise above the open severity is one escalated row, written on the
// tick it is seen. A fall and a rise back in the same episode are
// heartbeats carrying the new severity, never a second escalated row.
// The close carries the peak and the severities that were notified.
func TestEvaluate_EscalatesOncePerEpisode(t *testing.T) {
	conn := &sevConn{}
	clock := newFakeClock()
	rule := &sevRule{severity: SeverityWarning}
	e := withClock(New(conn, []Rule{rule}, 10*time.Second), clock).WithStabilityWindow(0)
	ctx := context.Background()
	tick := func() {
		clock.advance(10 * time.Second)
		e.evaluate(ctx)
	}

	e.evaluate(ctx) // opens at warning
	rule.severity = SeverityCritical
	tick() // escalates
	tick() // unchanged: nothing (no heartbeat due)
	wantStates(t, conn, "opened:warning", "escalated:critical")

	rule.severity = SeverityWarning
	tick() // de-escalates: a heartbeat, not notified
	rule.severity = SeverityCritical
	tick() // flaps back up: a heartbeat again
	wantStates(t, conn, "opened:warning", "escalated:critical", "heartbeat:warning", "heartbeat:critical")

	rule.severity = SeverityWarning
	tick()
	rule.clear = true
	tick() // closes, at the peak, routed to warning and critical endpoints
	wantClose(t, conn, SeverityCritical, "warning,critical")
}

// An alert that opened at its highest severity never escalates: a fall
// and a rise back to it are heartbeats.
func TestEvaluate_RiseBackToOpenSeverityIsSilent(t *testing.T) {
	conn := &sevConn{}
	clock := newFakeClock()
	rule := &sevRule{severity: SeverityCritical}
	e := withClock(New(conn, []Rule{rule}, 10*time.Second), clock).WithStabilityWindow(0)
	ctx := context.Background()
	tick := func() {
		clock.advance(10 * time.Second)
		e.evaluate(ctx)
	}

	e.evaluate(ctx)
	rule.severity = SeverityWarning
	tick()
	rule.severity = SeverityCritical
	tick()
	rule.clear = true
	tick()
	wantStates(t, conn, "opened:critical", "heartbeat:warning", "heartbeat:critical", "closed:critical")
	wantClose(t, conn, SeverityCritical, "critical")
}

// Only the first rise is notified: info, then warning (escalated), then
// critical (a heartbeat). The close carries the peak, critical, and is
// routed to the endpoints that got the OPEN or the ESCALATED.
func TestEvaluate_SecondRiseIsAHeartbeat(t *testing.T) {
	conn := &sevConn{}
	clock := newFakeClock()
	rule := &sevRule{severity: SeverityInfo}
	e := withClock(New(conn, []Rule{rule}, 10*time.Second), clock).WithStabilityWindow(0)
	ctx := context.Background()
	tick := func() {
		clock.advance(10 * time.Second)
		e.evaluate(ctx)
	}

	e.evaluate(ctx)
	rule.severity = SeverityWarning
	tick()
	rule.severity = SeverityCritical
	tick()
	rule.clear = true
	tick()
	wantStates(t, conn, "opened:info", "escalated:warning", "heartbeat:critical", "closed:critical")
	wantClose(t, conn, SeverityCritical, "info,warning")
}

// A new episode can escalate again: the escalation is per episode.
func TestEvaluate_NewEpisodeEscalatesAgain(t *testing.T) {
	conn := &sevConn{}
	clock := newFakeClock()
	rule := &sevRule{severity: SeverityWarning}
	e := withClock(New(conn, []Rule{rule}, 10*time.Second), clock).WithStabilityWindow(0)
	ctx := context.Background()
	tick := func() {
		clock.advance(10 * time.Second)
		e.evaluate(ctx)
	}

	e.evaluate(ctx)
	rule.severity = SeverityCritical
	tick()
	rule.clear = true
	tick()
	rule.clear, rule.severity = false, SeverityWarning
	tick()
	rule.severity = SeverityCritical
	tick()
	wantStates(t, conn,
		"opened:warning", "escalated:critical", "closed:critical",
		"opened:warning", "escalated:critical")
}

// A failed write of the escalated row changes nothing in memory, so the
// next tick writes it again, once.
func TestEvaluate_EscalationRetriedAfterFailedWrite(t *testing.T) {
	conn := &sevConn{}
	clock := newFakeClock()
	rule := &sevRule{severity: SeverityWarning}
	e := withClock(New(conn, []Rule{rule}, 10*time.Second), clock).WithStabilityWindow(0)
	ctx := context.Background()
	tick := func() {
		clock.advance(10 * time.Second)
		e.evaluate(ctx)
	}

	e.evaluate(ctx)
	rule.severity = SeverityCritical
	conn.failSends = 1
	tick() // lost
	tick() // written
	tick()
	wantStates(t, conn, "opened:warning", "escalated:critical")
}

// A new leader rebuilds "already escalated" from the ledger: an alert
// that escalated under the last leader is not notified again when its
// severity flaps, and its close is routed the same way.
func TestEvaluate_RestartDoesNotReEscalate(t *testing.T) {
	clock := newFakeClock()
	opened := clock.t.Add(-20 * time.Minute)
	conn := &sevConn{boot: []bootAlert{{
		owner: "seed_device_cpu_high", scope: "10.0.0.1", groupKey: "cpu", ruleID: "device_cpu_high",
		state: StateOpened, severity: SeverityCritical,
		openedAt: opened, lastActiveAt: clock.t.Add(-time.Minute),
		openSev: SeverityWarning, escalated: SeverityCritical,
		seen: []string{SeverityWarning, SeverityCritical},
	}}}
	rule := &sevRule{severity: SeverityCritical}
	e := withClock(New(conn, []Rule{rule}, 10*time.Second), clock).WithStabilityWindow(0)
	ctx := context.Background()
	tick := func() {
		clock.advance(10 * time.Second)
		e.evaluate(ctx)
	}

	e.evaluate(ctx) // bootstraps; still critical: nothing to write
	rule.severity = SeverityWarning
	tick()
	rule.severity = SeverityCritical
	tick()
	rule.clear = true
	tick()
	wantStates(t, conn, "heartbeat:warning", "heartbeat:critical", "closed:critical")
	wantClose(t, conn, SeverityCritical, "warning,critical")
}

// After a restart, an alert that has not escalated yet still can, and
// the peak it reached under the last leader is kept for the close.
func TestEvaluate_RestartBeforeEscalation(t *testing.T) {
	clock := newFakeClock()
	conn := &sevConn{boot: []bootAlert{{
		owner: "seed_device_cpu_high", scope: "10.0.0.1", groupKey: "cpu", ruleID: "device_cpu_high",
		state: StateAcknowledged, severity: SeverityInfo,
		openedAt: clock.t.Add(-20 * time.Minute), lastActiveAt: clock.t.Add(-time.Minute),
		openSev: SeverityInfo, seen: []string{SeverityInfo},
	}}}
	rule := &sevRule{severity: SeverityWarning}
	e := withClock(New(conn, []Rule{rule}, 10*time.Second), clock).WithStabilityWindow(0)
	ctx := context.Background()

	e.evaluate(ctx)
	wantStates(t, conn, "escalated:warning")

	// The same alert, a peak above its current severity under the last
	// leader, and a failed episode read: bootstrap waits for the read.
	conn2 := &sevConn{failEpisode: true, boot: []bootAlert{{
		owner: "seed_device_cpu_high", scope: "10.0.0.1", groupKey: "cpu", ruleID: "device_cpu_high",
		state: StateOpened, severity: SeverityInfo,
		openedAt: clock.t.Add(-20 * time.Minute), lastActiveAt: clock.t.Add(-time.Minute),
		openSev: SeverityInfo, escalated: SeverityWarning, seen: []string{SeverityInfo, SeverityWarning},
	}}}
	rule.severity = SeverityInfo
	e2 := withClock(New(conn2, []Rule{rule}, 10*time.Second), clock).WithStabilityWindow(0)
	e2.evaluate(ctx)
	if e2.bootstrapped || len(conn2.states()) != 0 {
		t.Fatalf("bootstrapped = %v with rows %v after a failed episode read; want false and none", e2.bootstrapped, conn2.states())
	}
	conn2.mu.Lock()
	conn2.failEpisode = false
	conn2.mu.Unlock()
	clock.advance(10 * time.Second)
	e2.evaluate(ctx)
	rule.clear = true
	clock.advance(10 * time.Second)
	e2.evaluate(ctx)
	wantStates(t, conn2, "closed:warning")
	wantClose(t, conn2, SeverityWarning, "info,warning")
}

// An alert bootstrap finds no episode rows for (its opened row aged out)
// closes at its own severity with no label, so the dispatcher routes the
// close by that severity.
func TestEvaluate_CloseWithoutKnownOpenSeverity(t *testing.T) {
	clock := newFakeClock()
	conn := &sevConn{boot: []bootAlert{{
		owner: "seed_device_cpu_high", scope: "10.0.0.1", groupKey: "cpu", ruleID: "device_cpu_high",
		state: StateOpened, severity: SeverityWarning,
		openedAt: clock.t.Add(-20 * time.Minute), lastActiveAt: clock.t.Add(-time.Minute),
	}}}
	rule := &sevRule{clear: true}
	e := withClock(New(conn, []Rule{rule}, 10*time.Second), clock).WithStabilityWindow(0)
	e.evaluate(context.Background())
	r := conn.last()
	if r.state != StateClosed || r.severity != SeverityWarning || len(r.labels) != 0 {
		t.Fatalf("close row = %s:%s labels %v, want closed:warning with no labels", r.state, r.severity, r.labels)
	}
}
