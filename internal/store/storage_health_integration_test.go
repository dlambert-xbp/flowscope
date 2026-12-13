//go:build integration

// Integration tests for QueryStorageHealth against a real ClickHouse:
// the rate and newest timestamp come from the trailing minute when it
// holds rows, and from part metadata when it doesn't.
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

// insertObserved writes one flow row per timestamp; only observed
// matters to QueryStorageHealth, the other columns take defaults.
func insertObserved(ctx context.Context, t *testing.T, conn driver.Conn, stamps ...time.Time) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO flows (observed, exporter, src_addr, dst_addr, source)`)
	if err != nil {
		t.Fatalf("prepare flows batch: %v", err)
	}
	for _, ts := range stamps {
		if err := batch.Append(ts,
			toIPv6BytesT("192.0.2.1"), toIPv6BytesT("198.51.100.1"), toIPv6BytesT("203.0.113.1"),
			"netflow"); err != nil {
			t.Fatalf("append flow row: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send flows batch: %v", err)
	}
}

func TestQueryStorageHealth(t *testing.T) {
	ctx := context.Background()
	h := integration.StartClickHouse(t, ctx)
	defer h.Cleanup()

	t.Run("empty table reads as the epoch", func(t *testing.T) {
		h.Truncate(ctx, t)
		got, err := store.QueryStorageHealth(ctx, h.Conn)
		if err != nil {
			t.Fatalf("QueryStorageHealth: %v", err)
		}
		if got.RowsLast60s != 0 || got.RowsPerSecRecent != 0 {
			t.Errorf("rows_last_60s=%d rate=%v, want 0", got.RowsLast60s, got.RowsPerSecRecent)
		}
		if got.NewestObserved.Unix() != 0 {
			t.Errorf("newest_observed=%v, want the epoch (the panel's 'no flows')", got.NewestObserved)
		}
		if got.OldestObserved.Unix() > 0 {
			t.Errorf("oldest_observed=%v, want the epoch or zero", got.OldestObserved)
		}
	})

	t.Run("recent rows give the rate and a millisecond newest", func(t *testing.T) {
		h.Truncate(ctx, t)
		now := time.Now().UTC().Truncate(time.Millisecond)
		newest := now.Add(-2*time.Second - 123*time.Millisecond)
		old := now.Add(-2 * time.Hour)
		insertObserved(ctx, t, h.Conn, newest, now.Add(-30*time.Second), old)

		got, err := store.QueryStorageHealth(ctx, h.Conn)
		if err != nil {
			t.Fatalf("QueryStorageHealth: %v", err)
		}
		if got.RowsLast60s != 2 {
			t.Errorf("rows_last_60s=%d, want 2 (the 2h-old row is outside the minute)", got.RowsLast60s)
		}
		if want := 2.0 / 60; got.RowsPerSecRecent != want {
			t.Errorf("rows_per_sec_recent=%v, want %v", got.RowsPerSecRecent, want)
		}
		if !got.NewestObserved.Equal(newest) {
			t.Errorf("newest_observed=%v, want %v", got.NewestObserved, newest)
		}
		if !got.OldestObserved.Equal(old.Truncate(time.Second)) {
			t.Errorf("oldest_observed=%v, want %v (part metadata, whole seconds)", got.OldestObserved, old.Truncate(time.Second))
		}
		if got.InsertLagSeconds < 2 || got.InsertLagSeconds > 30 {
			t.Errorf("insert_lag_seconds=%v, want ~2.1", got.InsertLagSeconds)
		}
		if d := got.ServerTime.Sub(now); d < -time.Minute || d > time.Minute {
			t.Errorf("server_time=%v, want about %v", got.ServerTime, now)
		}
		if got.FlowsTTLDays != 7 {
			t.Errorf("flows_ttl_days=%d, want 7 (the migration's TTL)", got.FlowsTTLDays)
		}
	})

	t.Run("a feed that stopped days ago reads as lag from part metadata", func(t *testing.T) {
		h.Truncate(ctx, t)
		now := time.Now().UTC().Truncate(time.Millisecond)
		last := now.Add(-72*time.Hour + 456*time.Millisecond)
		first := now.Add(-96 * time.Hour)
		insertObserved(ctx, t, h.Conn, first, last)

		got, err := store.QueryStorageHealth(ctx, h.Conn)
		if err != nil {
			t.Fatalf("QueryStorageHealth: %v", err)
		}
		if got.RowsLast60s != 0 || got.RowsPerSecRecent != 0 {
			t.Errorf("rows_last_60s=%d rate=%v, want 0", got.RowsLast60s, got.RowsPerSecRecent)
		}
		if !got.NewestObserved.Equal(last.Truncate(time.Second)) {
			t.Errorf("newest_observed=%v, want %v (part metadata, whole seconds)", got.NewestObserved, last.Truncate(time.Second))
		}
		if !got.OldestObserved.Equal(first.Truncate(time.Second)) {
			t.Errorf("oldest_observed=%v, want %v", got.OldestObserved, first.Truncate(time.Second))
		}
		wantLag := (72 * time.Hour).Seconds()
		if got.InsertLagSeconds < wantLag-5 || got.InsertLagSeconds > wantLag+60 {
			t.Errorf("insert_lag_seconds=%v, want ~%v", got.InsertLagSeconds, wantLag)
		}
	})
}
