//go:build integration

// Integration tests for the flow-record fallback of the interface list
// and the per-interface timeseries (interfaces_flows.go): an exporter
// with no counter samples in the range is listed and charted from its
// flow records, labelled "flows"; one with counters is not touched.
package store_test

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

type ifFlow struct {
	at      time.Time
	in, out uint32
	bytes   uint64
}

func insertIfFlows(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, flows ...ifFlow) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO flows
		(observed, exporter, src_addr, dst_addr, bytes, packets, input_ifindex, output_ifindex, source)`)
	if err != nil {
		t.Fatalf("prepare flows batch: %v", err)
	}
	for _, f := range flows {
		if err := batch.Append(f.at, toIPv6BytesT(exporter), toIPv6BytesT("198.51.100.1"), toIPv6BytesT("203.0.113.1"),
			f.bytes, uint64(1), f.in, f.out, "ipfix"); err != nil {
			t.Fatalf("append flow: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send flows: %v", err)
	}
}

func TestInterfaces_FlowFallback(t *testing.T) {
	ctx := context.Background()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	// A fixed range that ends half a minute into a bucket, so the last
	// bucket is partial.
	t0 := time.Now().UTC().Add(-20 * time.Minute).Truncate(time.Minute)
	tr := store.TimeRange{From: t0, To: t0.Add(4*time.Minute + 30*time.Second)}
	const flowOnly, withCounters, justStarted = "192.0.2.20", "192.0.2.21", "192.0.2.22"

	// The flow-only device: 60 kB through 7 → 9 in minute 1 (8 kbit/s
	// over the minute), 120 kB in minute 3 (16 kbit/s), and a burst in
	// the partial last bucket that must not count. One flow goes in and
	// out of the same interface.
	insertIfFlows(ctx, t, conn, flowOnly,
		ifFlow{t0.Add(1*time.Minute + 10*time.Second), 7, 9, 20_000},
		ifFlow{t0.Add(1*time.Minute + 50*time.Second), 7, 9, 40_000},
		ifFlow{t0.Add(3*time.Minute + 5*time.Second), 7, 9, 120_000},
		ifFlow{t0.Add(4*time.Minute + 10*time.Second), 7, 9, 9_000_000},
		ifFlow{t0.Add(2*time.Minute + 5*time.Second), 5, 5, 30_000},
		// No interface reported: listed under none.
		ifFlow{t0.Add(2*time.Minute + 6*time.Second), 0, 0, 77_000},
	)
	// A device that sends counters is listed from them only, although
	// its flows name another interface.
	insertIfaceCounters(ctx, t, conn, withCounters, 2, t0.Add(2*time.Minute))
	insertIfFlows(ctx, t, conn, withCounters, ifFlow{t0.Add(2 * time.Minute), 99, 98, 50_000})
	// A device whose only flows are in the partial bucket still shows a
	// rate, from that bucket.
	insertIfFlows(ctx, t, conn, justStarted, ifFlow{t0.Add(4*time.Minute + 5*time.Second), 3, 0, 15_000})

	type key struct {
		exporter string
		ifindex  uint32
	}
	index := func(rows []store.InterfaceRow) map[key]store.InterfaceRow {
		m := map[key]store.InterfaceRow{}
		for _, r := range rows {
			m[key{r.Exporter, r.IfIndex}] = r
		}
		return m
	}

	rows, total, err := store.QueryInterfaces(ctx, conn, tr, "")
	if err != nil {
		t.Fatalf("QueryInterfaces: %v", err)
	}
	got := index(rows)
	// 7, 9 and 5 on the flow-only device, 2 counter interfaces, 1 on
	// the device that just started.
	if total != 6 || len(rows) != 6 {
		t.Fatalf("rows=%d total=%d, want 6 and 6: %+v", len(rows), total, rows)
	}
	want := map[key][5]any{
		{flowOnly, 7}:    {"flows", uint64(16000), uint64(0), uint64(16000), uint64(0)},
		{flowOnly, 9}:    {"flows", uint64(0), uint64(16000), uint64(0), uint64(16000)},
		{flowOnly, 5}:    {"flows", uint64(4000), uint64(4000), uint64(4000), uint64(4000)},
		{justStarted, 3}: {"flows", uint64(2000), uint64(0), uint64(2000), uint64(0)},
	}
	for k, w := range want {
		r, ok := got[k]
		if !ok {
			t.Errorf("%v not listed", k)
			continue
		}
		if g := [5]any{r.Source, r.InBpsLatest, r.OutBpsLatest, r.InBpsPeak, r.OutBpsPeak}; g != w {
			t.Errorf("%v = %v, want %v (source, in latest, out latest, in peak, out peak)", k, g, w)
		}
	}
	for _, ifindex := range []uint32{1, 2} {
		if r, ok := got[key{withCounters, ifindex}]; !ok || r.Source != "counters" {
			t.Errorf("counter interface %d: listed=%v source=%q, want listed from counters", ifindex, ok, r.Source)
		}
	}
	for _, ifindex := range []uint32{98, 99} {
		if _, ok := got[key{withCounters, ifindex}]; ok {
			t.Errorf("interface %d of a device with counters was listed from flows", ifindex)
		}
	}

	// One exporter at a time.
	rows, total, err = store.QueryInterfaces(ctx, conn, tr, flowOnly)
	if err != nil || len(rows) != 3 || total != 3 {
		t.Fatalf("flow-only device: rows=%d total=%d err=%v, want 3/3/nil", len(rows), total, err)
	}
	if rows[0].IfIndex != 7 && rows[0].IfIndex != 9 {
		t.Errorf("busiest row is interface %d, want 7 or 9", rows[0].IfIndex)
	}
	rows, _, err = store.QueryInterfaces(ctx, conn, tr, withCounters)
	if err != nil || len(rows) != 2 {
		t.Fatalf("device with counters: rows=%d err=%v, want its 2 counter interfaces", len(rows), err)
	}

	// The chart of a flow-only interface: one point per whole bucket
	// that had traffic, and none for the partial one.
	ts, err := store.QueryInterfaceTimeseries(ctx, conn, netip.MustParseAddr(flowOnly), 7, tr)
	if err != nil {
		t.Fatalf("QueryInterfaceTimeseries: %v", err)
	}
	if ts.Source != "flows" || len(ts.Points) != 2 {
		t.Fatalf("source=%q points=%d, want flows and 2: %+v", ts.Source, len(ts.Points), ts.Points)
	}
	if p := ts.Points[0]; !p.Ts.Equal(t0.Add(time.Minute)) || p.InBps != 8000 || p.OutBps != 0 {
		t.Errorf("first point = %+v, want minute 1 at 8000 in / 0 out", p)
	}
	if p := ts.Points[1]; !p.Ts.Equal(t0.Add(3*time.Minute)) || p.InBps != 16000 || p.OutBps != 0 {
		t.Errorf("second point = %+v, want minute 3 at 16000 in / 0 out", p)
	}
	// The same interface seen from the other side.
	ts, err = store.QueryInterfaceTimeseries(ctx, conn, netip.MustParseAddr(flowOnly), 9, tr)
	if err != nil || ts.Source != "flows" || len(ts.Points) != 2 || ts.Points[1].OutBps != 16000 || ts.Points[1].InBps != 0 {
		t.Fatalf("interface 9: err=%v source=%q points=%+v, want flows with 16000 out in minute 3", err, ts.Source, ts.Points)
	}

	// An interface with counters stays on counters; one with neither
	// has no points and keeps the "counters" label, as before.
	ts, err = store.QueryInterfaceTimeseries(ctx, conn, netip.MustParseAddr(withCounters), 1, tr)
	if err != nil || ts.Source != "counters" || len(ts.Points) == 0 {
		t.Fatalf("counter interface: err=%v source=%q points=%d, want counters with points", err, ts.Source, len(ts.Points))
	}
	ts, err = store.QueryInterfaceTimeseries(ctx, conn, netip.MustParseAddr(flowOnly), 4242, tr)
	if err != nil || ts.Source != "counters" || len(ts.Points) != 0 {
		t.Fatalf("unknown interface: err=%v source=%q points=%d, want counters and none", err, ts.Source, len(ts.Points))
	}
}
