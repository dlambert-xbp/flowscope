package main

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/seqtrack"
)

// refusingConn fails every batch it is asked to prepare. Only
// PrepareBatch is implemented; anything else panics on the nil Conn.
type refusingConn struct{ driver.Conn }

func (refusingConn) PrepareBatch(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
	return nil, errors.New("clickhouse unavailable")
}

// A failed exporter_health write loses the drained rows, so they must
// be counted where Overview shows dropped writes, not only logged.
func TestWriteExporterHealth_CountsLostRows(t *testing.T) {
	dropped := obs.BatchRowsDropped.WithLabelValues("exporter_health", "flush_error")
	before := testutil.ToFloat64(dropped)

	snapshots := []seqtrack.Snapshot{
		{Exporter: netip.MustParseAddr("192.0.2.1"), Datagrams: 4},
		{Exporter: netip.MustParseAddr("192.0.2.2"), Datagrams: 9},
	}
	writeExporterHealth(context.Background(), refusingConn{}, snapshots)

	if got := testutil.ToFloat64(dropped) - before; got != 2 {
		t.Fatalf("flowscope_batch_rows_dropped_total{table=exporter_health,reason=flush_error} rose by %v, want 2", got)
	}
}
