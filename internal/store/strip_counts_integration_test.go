//go:build integration

// Integration tests for the top strip's counts: /api/interfaces' total
// is every interface with counter samples, not the capped list, a
// single exporter's list is not capped, and QueryExportersHeard counts
// exporters heard from by any means.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// insertIfaceCounters writes two counter samples a second apart for
// each ifindex 1..n of exporter, so every interface has one rate.
func insertIfaceCounters(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, n int, at time.Time) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO iface_counter_samples (ts, exporter, ifindex, in_octets, out_octets)`)
	if err != nil {
		t.Fatalf("prepare iface_counter_samples batch: %v", err)
	}
	for i := 1; i <= n; i++ {
		for k, ts := range []time.Time{at.Add(-time.Second), at} {
			if err := batch.Append(ts, toIPv6BytesT(exporter), uint32(i),
				uint64(1000+k*i*100), uint64(2000+k*i*100)); err != nil {
				t.Fatalf("append counter sample: %v", err)
			}
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send counter samples: %v", err)
	}
}

func TestQueryInterfaces_TotalAndPerExporterUncapped(t *testing.T) {
	ctx := context.Background()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC()

	// 70 interfaces on one exporter and 30 on another: 100 in all, more
	// than the 50-row cap across exporters.
	insertIfaceCounters(ctx, t, conn, "192.0.2.10", 70, now.Add(-5*time.Second))
	insertIfaceCounters(ctx, t, conn, "192.0.2.11", 30, now.Add(-5*time.Second))
	tr := store.TimeRange{Window: time.Minute}

	rows, total, err := store.QueryInterfaces(ctx, conn, tr, "")
	if err != nil {
		t.Fatalf("query interfaces: %v", err)
	}
	if len(rows) != 50 || total != 100 {
		t.Fatalf("all exporters: rows=%d total=%d, want 50 rows / total 100", len(rows), total)
	}
	// The cap keeps the busiest: ifindex 70 on .10 has the highest rate.
	if rows[0].Exporter != "192.0.2.10" || rows[0].IfIndex != 70 {
		t.Fatalf("busiest row = %s/%d, want 192.0.2.10/70", rows[0].Exporter, rows[0].IfIndex)
	}

	rows, total, err = store.QueryInterfaces(ctx, conn, tr, "192.0.2.10")
	if err != nil {
		t.Fatalf("query interfaces for one exporter: %v", err)
	}
	if len(rows) != 70 || total != 70 {
		t.Fatalf("one exporter: rows=%d total=%d, want all 70", len(rows), total)
	}
	seen := map[uint32]bool{}
	for _, r := range rows {
		if r.Exporter != "192.0.2.10" {
			t.Fatalf("row for %s in a 192.0.2.10 query", r.Exporter)
		}
		seen[r.IfIndex] = true
	}
	if len(seen) != 70 {
		t.Fatalf("distinct ifindexes = %d, want 70", len(seen))
	}

	// Nothing in the window: no rows, total 0.
	h.Truncate(ctx, t)
	rows, total, err = store.QueryInterfaces(ctx, conn, tr, "")
	if err != nil || len(rows) != 0 || total != 0 {
		t.Fatalf("empty: rows=%d total=%d err=%v, want 0/0/nil", len(rows), total, err)
	}
}

func TestQueryExportersHeard(t *testing.T) {
	ctx := context.Background()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC()

	put := func(exporter, source string, at time.Time) {
		t.Helper()
		batch, err := conn.PrepareBatch(ctx, `INSERT INTO exporter_last_seen (exporter, source, last_seen)`)
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		if err := batch.Append(toIPv6BytesT(exporter), source, at); err != nil {
			t.Fatalf("append: %v", err)
		}
		if err := batch.Send(); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	// .1 sends flows; .2 only counter samples now (its last flow was
	// 10 min ago); .3 only NetFlow v9 templates; .4 went quiet 10 min
	// ago; .1 also has counter rows, which must not count it twice.
	put("192.0.2.1", "flows", now.Add(-5*time.Second))
	put("192.0.2.1", "counters", now.Add(-2*time.Second))
	put("192.0.2.2", "flows", now.Add(-10*time.Minute))
	put("192.0.2.2", "counters", now.Add(-3*time.Second))
	put("192.0.2.3", "netflow_v9", now.Add(-20*time.Second))
	put("192.0.2.4", "flows", now.Add(-10*time.Minute))

	for _, c := range []struct {
		within time.Duration
		want   uint64
	}{
		{time.Minute, 3},
		{15 * time.Second, 2},
		{time.Hour, 4},
	} {
		got, err := store.QueryExportersHeard(ctx, conn, c.within)
		if err != nil {
			t.Fatalf("exporters heard within %v: %v", c.within, err)
		}
		if got != c.want {
			t.Fatalf("exporters heard within %v = %d, want %d", c.within, got, c.want)
		}
	}
}
