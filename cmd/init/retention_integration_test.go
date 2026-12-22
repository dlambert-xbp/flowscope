//go:build integration

package main

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// TestApplyRetention_ChangesTTLAndQueuesTheRewrite: a changed
// retention setting moves the table's TTL and queues one MATERIALIZE
// TTL mutation without waiting for it; a second run with nothing
// changed queues none.
func TestApplyRetention_ChangesTTLAndQueuesTheRewrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	conn := h.Conn

	materializeCount := func() uint64 {
		t.Helper()
		var n uint64
		if err := conn.QueryRow(ctx,
			`SELECT count() FROM system.mutations WHERE database = currentDatabase() AND table = 'flows' AND command LIKE '%MATERIALIZE TTL%'`,
		).Scan(&n); err != nil {
			t.Fatalf("count mutations: %v", err)
		}
		return n
	}

	before, known, err := store.CurrentTTLDays(ctx, conn, "flows")
	if err != nil || !known {
		t.Fatalf("current flows TTL = %d, %v, %v", before, known, err)
	}
	want := before + 2
	integration.MustExec(ctx, t, conn,
		`INSERT INTO app_settings (name, value_json, updated_at, updated_by) VALUES ('flow_retention_days', ?, now64(3), 'test')`,
		strconv.Itoa(want))
	startMutations := materializeCount()

	if err := applyRetention(ctx, conn); err != nil {
		t.Fatalf("applyRetention: %v", err)
	}
	got, known, err := store.CurrentTTLDays(ctx, conn, "flows")
	if err != nil || !known || got != want {
		t.Fatalf("flows TTL after apply = %d, %v, %v; want %d", got, known, err, want)
	}
	if n := materializeCount(); n != startMutations+1 {
		t.Fatalf("MATERIALIZE TTL mutations on flows = %d; want %d", n, startMutations+1)
	}

	if err := applyRetention(ctx, conn); err != nil {
		t.Fatalf("second applyRetention: %v", err)
	}
	if n := materializeCount(); n != startMutations+1 {
		t.Fatalf("an unchanged retention queued another rewrite: %d mutations, want %d", n, startMutations+1)
	}
}
