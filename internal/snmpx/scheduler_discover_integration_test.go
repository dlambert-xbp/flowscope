//go:build integration

// Integration test for SNMP discovery's exporter list: it is read from
// exporter_last_seen's flows rows, and a failed read falls back to
// scanning a day of raw flows.
//
// Run with:
//
//	go test -tags=integration ./internal/snmpx/...
package snmpx

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/test/integration"
)

func discoverIP(t *testing.T, s string) []byte {
	t.Helper()
	b, err := ipv6Bytes(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func insertDiscoverFlow(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, observed time.Time) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO flows (observed, exporter, src_addr, dst_addr, source)`)
	if err != nil {
		t.Fatalf("prepare flows batch: %v", err)
	}
	if err := batch.Append(observed, discoverIP(t, exporter),
		discoverIP(t, "198.51.100.1"), discoverIP(t, "203.0.113.1"), "sflow.v5"); err != nil {
		t.Fatalf("append flow: %v", err)
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send flows batch: %v", err)
	}
}

func insertLastSeen(ctx context.Context, t *testing.T, conn driver.Conn, exporter, source string, at time.Time) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO exporter_last_seen (exporter, source, last_seen)`)
	if err != nil {
		t.Fatalf("prepare exporter_last_seen batch: %v", err)
	}
	if err := batch.Append(discoverIP(t, exporter), source, at); err != nil {
		t.Fatalf("append exporter_last_seen: %v", err)
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send exporter_last_seen batch: %v", err)
	}
}

func discoverSorted(ctx context.Context, t *testing.T, s *Scheduler) []string {
	t.Helper()
	s.mu.Lock()
	s.flowExportersExpires = time.Time{}
	s.mu.Unlock()
	got, err := s.discoverExporters(ctx, nil)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	slices.Sort(got)
	return got
}

func TestDiscoverExporters_Integration(t *testing.T) {
	ctx := context.Background()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC()

	// 192.0.2.1 sends flows now: the materialized view on flows records
	// it in exporter_last_seen with the insert time, even though the
	// flow's own time is two days old (an exporter clock running behind).
	insertDiscoverFlow(ctx, t, conn, "192.0.2.1", now.Add(-48*time.Hour))
	// 2001:db8::5 is an IPv6 exporter with current flows.
	insertDiscoverFlow(ctx, t, conn, "2001:db8::5", now)
	// 192.0.2.2 last sent flows two days ago: out of the 24 h window.
	insertLastSeen(ctx, t, conn, "192.0.2.2", "flows", now.Add(-48*time.Hour))
	// 192.0.2.3 sends only counter samples, and 192.0.2.4 only NetFlow
	// v9 templates: neither was ever in flows, so neither is discovered
	// (the same set the flows scan found).
	insertLastSeen(ctx, t, conn, "192.0.2.3", "counters", now)
	insertLastSeen(ctx, t, conn, "192.0.2.4", "netflow_v9", now)
	// 192.0.2.5 has an old row and a current one (unmerged
	// ReplacingMergeTree parts): the newest counts.
	insertLastSeen(ctx, t, conn, "192.0.2.5", "flows", now.Add(-72*time.Hour))
	insertLastSeen(ctx, t, conn, "192.0.2.5", "flows", now.Add(-time.Hour))

	s := NewScheduler(conn, nil, nil, time.Minute, 1)
	got := discoverSorted(ctx, t, s)
	want := []string{"192.0.2.1", "192.0.2.5", "2001:db8::5"}
	if !slices.Equal(got, want) {
		t.Fatalf("discover from exporter_last_seen = %v, want %v", got, want)
	}

	// Make the exporter_last_seen read fail: discovery scans flows
	// instead, which uses the flows' own times, so 192.0.2.1 (a flow
	// two days old) drops out and the rows only in exporter_last_seen
	// are not seen.
	if err := conn.Exec(ctx, `RENAME TABLE exporter_last_seen TO exporter_last_seen_moved`); err != nil {
		t.Fatalf("rename exporter_last_seen: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Exec(context.Background(), `RENAME TABLE exporter_last_seen_moved TO exporter_last_seen`)
	})
	before := failures("last_seen")
	got = discoverSorted(ctx, t, s)
	if want := []string{"2001:db8::5"}; !slices.Equal(got, want) {
		t.Fatalf("discover from the flows fallback = %v, want %v", got, want)
	}
	if d := failures("last_seen") - before; d != 1 {
		t.Fatalf("last_seen failures rose by %v, want 1", d)
	}
}
