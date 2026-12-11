package snmpx

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// countingConn is a driver.Conn stub whose Query returns a fixed list of
// exporter strings (or an error) and counts calls. Any other method
// panics via the nil embedded interface.
type countingConn struct {
	driver.Conn
	exporters []string
	err       error
	queries   int
}

func (c *countingConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	c.queries++
	if c.err != nil {
		return nil, c.err
	}
	return &listRows{vals: c.exporters, i: -1}, nil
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

// The 24 h flows scan runs once per flowExportersTTL; operator
// walk-requests are still merged in on every call.
func TestDiscoverExporters_CachesFlowScan(t *testing.T) {
	conn := &countingConn{exporters: []string{"::ffff:10.0.0.1", "10.0.0.2"}}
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
	if conn.queries != 1 {
		t.Fatalf("flows scanned %d times within TTL, want 1", conn.queries)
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

	// TTL elapses: the scan runs again and picks up a new exporter.
	conn.exporters = append(conn.exporters, "10.0.0.3")
	s.mu.Lock()
	s.flowExportersAt = time.Now().Add(-2 * flowExportersTTL)
	s.mu.Unlock()
	got, err = s.discoverExporters(ctx, nil)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if conn.queries != 2 || len(got) != 3 {
		t.Fatalf("after TTL: queries=%d exporters=%v, want 2 queries / 3 exporters", conn.queries, got)
	}
}

// A failed scan is surfaced and not cached, so the next tick retries.
func TestDiscoverExporters_ErrorNotCached(t *testing.T) {
	conn := &countingConn{err: errors.New("clickhouse down")}
	s := NewScheduler(conn, nil, nil, time.Minute, 1)
	ctx := context.Background()

	if _, err := s.discoverExporters(ctx, nil); err == nil {
		t.Fatal("expected error from failed scan")
	}
	conn.err, conn.exporters = nil, []string{"10.0.0.1"}
	got, err := s.discoverExporters(ctx, nil)
	if err != nil || len(got) != 1 {
		t.Fatalf("retry after failure: got %v err %v, want 1 exporter", got, err)
	}
	if conn.queries != 2 {
		t.Fatalf("queries = %d, want 2 (failure must not be cached)", conn.queries)
	}
}
