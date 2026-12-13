package snmpx

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

// countingConn is a driver.Conn stub that answers the two discovery
// reads: one from exporter_last_seen and the fallback scan of flows.
// Each returns a fixed list of exporter strings or an error, and each is
// counted. Any other method panics via the nil embedded interface.
type countingConn struct {
	driver.Conn
	lastSeen, flows       []string
	lastSeenErr, flowsErr error
	lastSeenQ, flowsQ     int
}

func (c *countingConn) Query(_ context.Context, q string, _ ...any) (driver.Rows, error) {
	switch {
	case strings.Contains(q, "FROM exporter_last_seen"):
		c.lastSeenQ++
		if c.lastSeenErr != nil {
			return nil, c.lastSeenErr
		}
		return &listRows{vals: c.lastSeen, i: -1}, nil
	case strings.Contains(q, "FROM flows"):
		c.flowsQ++
		if c.flowsErr != nil {
			return nil, c.flowsErr
		}
		return &listRows{vals: c.flows, i: -1}, nil
	}
	panic("unexpected query: " + q)
}

type listRows struct {
	driver.Rows
	vals []string
	i    int
}

func (r *listRows) Next() bool { r.i++; return r.i < len(r.vals) }
func (r *listRows) Scan(dest ...any) error {
	*(dest[0].(*string)) = r.vals[r.i]
	return nil
}
func (r *listRows) Err() error   { return nil }
func (r *listRows) Close() error { return nil }

func expire(s *Scheduler) {
	s.mu.Lock()
	s.flowExportersExpires = time.Now().Add(-time.Second)
	s.mu.Unlock()
}

func failures(source string) float64 {
	return testutil.ToFloat64(obs.SNMPDiscoveryReadFailuresTotal.WithLabelValues(source))
}

// Discovery reads exporter_last_seen, not flows, and keeps the list for
// flowExportersTTL; operator walk-requests are merged in on every call.
func TestDiscoverExporters_ReadsLastSeenAndCaches(t *testing.T) {
	conn := &countingConn{lastSeen: []string{"::ffff:10.0.0.1", "10.0.0.2"}}
	s := NewScheduler(conn, nil, nil, time.Minute, 1)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		got, err := s.discoverExporters(ctx, nil)
		if err != nil {
			t.Fatalf("discover: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("discover returned %v, want 2 exporters", got)
		}
	}
	if conn.lastSeenQ != 1 || conn.flowsQ != 0 {
		t.Fatalf("reads within TTL: last_seen=%d flows=%d, want 1 and 0", conn.lastSeenQ, conn.flowsQ)
	}
	s.mu.Lock()
	left := time.Until(s.flowExportersExpires)
	s.mu.Unlock()
	if left <= 0 || left > flowExportersTTL {
		t.Fatalf("cache expires in %v, want within (0, %v]", left, flowExportersTTL)
	}

	// A forced walk-request for a new address is not delayed by the cache.
	got, err := s.discoverExporters(ctx, map[string]time.Time{"10.9.9.9": time.Now()})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	found := map[string]bool{}
	for _, e := range got {
		found[e] = true
	}
	if !found["10.9.9.9"] || !found["10.0.0.1"] {
		t.Fatalf("discover with forced = %v, want forced + cached (4-in-6 unmapped)", got)
	}

	// The TTL elapses: the read runs again and picks up a new exporter.
	conn.lastSeen = append(conn.lastSeen, "10.0.0.3")
	expire(s)
	got, err = s.discoverExporters(ctx, nil)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if conn.lastSeenQ != 2 || len(got) != 3 {
		t.Fatalf("after TTL: reads=%d exporters=%v, want 2 reads / 3 exporters", conn.lastSeenQ, got)
	}
}

// A failed exporter_last_seen read falls back to the flows scan, counts
// the failure, and keeps the scan's result for the longer fallback TTL.
func TestDiscoverExporters_FallsBackToFlows(t *testing.T) {
	conn := &countingConn{lastSeenErr: errors.New("table missing"), flows: []string{"::ffff:10.0.0.7"}}
	s := NewScheduler(conn, nil, nil, time.Minute, 1)
	ctx := context.Background()
	before := failures("last_seen")

	got, err := s.discoverExporters(ctx, nil)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(got) != 1 || got[0] != "10.0.0.7" {
		t.Fatalf("fallback discover = %v, want [10.0.0.7]", got)
	}
	if conn.lastSeenQ != 1 || conn.flowsQ != 1 {
		t.Fatalf("reads: last_seen=%d flows=%d, want 1 and 1", conn.lastSeenQ, conn.flowsQ)
	}
	if d := failures("last_seen") - before; d != 1 {
		t.Fatalf("last_seen failures rose by %v, want 1", d)
	}
	s.mu.Lock()
	left := time.Until(s.flowExportersExpires)
	s.mu.Unlock()
	if left <= flowExportersTTL || left > flowExportersFallbackTTL {
		t.Fatalf("fallback cache expires in %v, want within (%v, %v]", left, flowExportersTTL, flowExportersFallbackTTL)
	}

	// Within the fallback TTL nothing is read again.
	if _, err := s.discoverExporters(ctx, nil); err != nil {
		t.Fatalf("discover: %v", err)
	}
	if conn.lastSeenQ != 1 || conn.flowsQ != 1 {
		t.Fatalf("reads after cached fallback: last_seen=%d flows=%d, want 1 and 1", conn.lastSeenQ, conn.flowsQ)
	}

	// Once it expires, a recovered exporter_last_seen is used again.
	conn.lastSeenErr, conn.lastSeen = nil, []string{"10.0.0.8"}
	expire(s)
	got, err = s.discoverExporters(ctx, nil)
	if err != nil || len(got) != 1 || got[0] != "10.0.0.8" {
		t.Fatalf("after recovery: got %v err %v, want [10.0.0.8]", got, err)
	}
	if conn.flowsQ != 1 {
		t.Fatalf("flows scanned %d times, want 1 (recovered read must not scan)", conn.flowsQ)
	}
}

// When both reads fail the error is surfaced, both failures are
// counted, and nothing is cached, so the next tick retries.
func TestDiscoverExporters_ErrorNotCached(t *testing.T) {
	conn := &countingConn{lastSeenErr: errors.New("clickhouse down"), flowsErr: errors.New("clickhouse down")}
	s := NewScheduler(conn, nil, nil, time.Minute, 1)
	ctx := context.Background()
	beforeLS, beforeF := failures("last_seen"), failures("flows")

	if _, err := s.discoverExporters(ctx, nil); err == nil {
		t.Fatal("expected error when both reads fail")
	}
	if failures("last_seen")-beforeLS != 1 || failures("flows")-beforeF != 1 {
		t.Fatalf("failure counters rose by last_seen=%v flows=%v, want 1 and 1",
			failures("last_seen")-beforeLS, failures("flows")-beforeF)
	}
	conn.lastSeenErr, conn.flowsErr, conn.lastSeen = nil, nil, []string{"10.0.0.1"}
	got, err := s.discoverExporters(ctx, nil)
	if err != nil || len(got) != 1 {
		t.Fatalf("retry after failure: got %v err %v, want 1 exporter", got, err)
	}
	if conn.lastSeenQ != 2 {
		t.Fatalf("last_seen reads = %d, want 2 (failure must not be cached)", conn.lastSeenQ)
	}
}
