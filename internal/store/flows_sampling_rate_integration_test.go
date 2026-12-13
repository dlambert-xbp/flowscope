//go:build integration

// Integration tests for migration 000026 (flows.sampling_rate) and the
// flow batcher that fills the column.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/record"
	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

const samplingRateMigration = "000026_flows_sampling_rate.sql"

// TestFlowsSamplingRate_Migration: the column exists as UInt32, a row
// written without it (every writer older than the migration) reads 0,
// and replaying the migration changes neither.
func TestFlowsSamplingRate_Migration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	at := time.Now().UTC().Add(-time.Minute)
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO flows
		(observed, exporter, src_addr, dst_addr, src_port, dst_port, proto, bytes, packets, source)`)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if err := batch.Append(at, toIPv6BytesT("192.0.2.1"), toIPv6BytesT("198.51.100.1"), toIPv6BytesT("203.0.113.1"),
		uint16(1234), uint16(443), uint8(6), uint64(1500), uint64(1), "sflow.v5"); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send: %v", err)
	}

	rerunMigration(ctx, t, conn, samplingRateMigration)
	rerunMigration(ctx, t, conn, samplingRateMigration)

	var colType, defaultExpr string
	if err := conn.QueryRow(ctx, `SELECT type, default_expression FROM system.columns
		WHERE database = currentDatabase() AND table = 'flows' AND name = 'sampling_rate'`).Scan(&colType, &defaultExpr); err != nil {
		t.Fatalf("read system.columns: %v", err)
	}
	if colType != "UInt32" || defaultExpr != "0" {
		t.Fatalf("sampling_rate is %s DEFAULT %q, want UInt32 DEFAULT 0", colType, defaultExpr)
	}

	var (
		n     uint64
		rate  uint32
		bytes uint64
	)
	if err := conn.QueryRow(ctx, `SELECT count(), any(sampling_rate), any(bytes) FROM flows`).Scan(&n, &rate, &bytes); err != nil {
		t.Fatalf("read flows: %v", err)
	}
	if n != 1 || rate != 0 || bytes != 1500 {
		t.Fatalf("after re-running the migration: rows=%d sampling_rate=%d bytes=%d, want 1 / 0 / 1500", n, rate, bytes)
	}
}

// TestFlowBatcher_WritesSamplingRate: the batcher stores the rate the
// parser applied next to the already-scaled bytes and packets, and
// stores 0 for a record whose parser applied none.
func TestFlowBatcher_WritesSamplingRate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	at := time.Now().UTC().Add(-time.Minute)
	flow := func(srcPort uint16, bytes, packets uint64, rate uint32, src record.SourceKind) record.Flow {
		return record.Flow{
			Observed: at,
			Exporter: netip.MustParseAddr("192.0.2.1"),
			SrcAddr:  netip.MustParseAddr("198.51.100.1"),
			DstAddr:  netip.MustParseAddr("203.0.113.1"),
			SrcPort:  srcPort, DstPort: 443, Proto: 6,
			Bytes: bytes, Packets: packets, SamplingRate: rate, Source: src,
		}
	}
	b := store.NewFlowBatcher(conn, store.FlowBatcherOptions{})
	for _, f := range []record.Flow{
		flow(1, 1_536_000, 1024, 1024, record.SourceSFlowV5),
		flow(2, 1500, 1, 1, record.SourceSFlowV5),
		flow(3, 4200, 7, 0, record.SourceNetFlowV5),
	} {
		if err := b.Consume(ctx, f); err != nil {
			t.Fatalf("consume: %v", err)
		}
	}
	if err := b.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}

	rows, err := conn.Query(ctx, `SELECT src_port, bytes, packets, sampling_rate, source FROM flows ORDER BY src_port`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	type got struct {
		port           uint16
		bytes, packets uint64
		rate           uint32
		source         string
	}
	want := []got{
		{1, 1_536_000, 1024, 1024, "sflow.v5"},
		{2, 1500, 1, 1, "sflow.v5"},
		{3, 4200, 7, 0, "netflow.v5"},
	}
	var have []got
	for rows.Next() {
		var g got
		if err := rows.Scan(&g.port, &g.bytes, &g.packets, &g.rate, &g.source); err != nil {
			t.Fatalf("scan: %v", err)
		}
		have = append(have, g)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(have) != len(want) {
		t.Fatalf("rows = %+v, want %+v", have, want)
	}
	for i := range want {
		if have[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, have[i], want[i])
		}
	}
}
