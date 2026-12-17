//go:build integration

// Integration tests for QueryTraceObservations: the one query behind
// /api/topology/trace, against a real ClickHouse.
package store_test

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

const (
	traceClient = "198.51.100.10"
	traceServer = "203.0.113.20"
)

// traceFlow is one stored flow row of the fixture.
type traceFlow struct {
	exporter string
	age      time.Duration // how long before now it was observed
	src, dst string
	sport    uint16
	dport    uint16
	proto    uint8
	bytes    uint64
	in, out  uint32
	rate     uint32
}

func insertTraceFlows(ctx context.Context, t *testing.T, conn driver.Conn, now time.Time, flows ...traceFlow) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO flows
		(observed, exporter, src_addr, dst_addr, src_port, dst_port, proto, bytes, packets,
		 input_ifindex, output_ifindex, sampling_rate, source)`)
	if err != nil {
		t.Fatalf("prepare flows batch: %v", err)
	}
	for _, f := range flows {
		if err := batch.Append(now.Add(-f.age), toIPv6BytesT(f.exporter),
			toIPv6BytesT(f.src), toIPv6BytesT(f.dst), f.sport, f.dport, f.proto,
			f.bytes, f.bytes/100, f.in, f.out, f.rate, "sflow.v5"); err != nil {
			t.Fatalf("append flow row: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send flows: %v", err)
	}
}

// traceLines renders observations as sorted
// "exporter fwd|rev in>out bytes flows rate min-max" lines.
func traceLines(obs []store.TraceObservation) []string {
	out := make([]string, 0, len(obs))
	for _, o := range obs {
		dir := "fwd"
		if o.Reverse {
			dir = "rev"
		}
		out = append(out, fmt.Sprintf("%s %s %d>%d bytes=%d flows=%d rate=%d-%d",
			o.Exporter, dir, o.InIf, o.OutIf, o.Bytes, o.Flows, o.RateMin, o.RateMax))
	}
	sort.Strings(out)
	return out
}

func wantTraceLines(t *testing.T, what string, obs []store.TraceObservation, want ...string) {
	t.Helper()
	got := traceLines(obs)
	sort.Strings(want)
	if len(got) != len(want) {
		t.Errorf("%s:\n got  %q\n want %q", what, got, want)
		return
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("%s:\n got  %q\n want %q", what, got, want)
			return
		}
	}
}

func TestQueryTraceObservations(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	conn := h.Conn

	now := time.Now().UTC().Truncate(time.Millisecond)
	const minute = time.Minute
	fwd := func(exporter string, age time.Duration, sport, dport uint16, proto uint8, bytes uint64, in, out, rate uint32) traceFlow {
		return traceFlow{exporter, age, traceClient, traceServer, sport, dport, proto, bytes, in, out, rate}
	}
	rev := func(exporter string, age time.Duration, sport, dport uint16, proto uint8, bytes uint64, in, out, rate uint32) traceFlow {
		return traceFlow{exporter, age, traceServer, traceClient, sport, dport, proto, bytes, in, out, rate}
	}
	insertTraceFlows(ctx, t, conn, now,
		// The HTTPS conversation, seen by two devices. 192.0.2.1 has
		// two rows on one interface pair at different sampling rates
		// and one row on another pair.
		fwd("192.0.2.1", 5*minute, 51000, 443, 6, 1000, 1, 2, 1024),
		fwd("192.0.2.1", 6*minute, 51000, 443, 6, 2000, 1, 2, 2048),
		fwd("192.0.2.1", 7*minute, 51000, 443, 6, 300, 1, 3, 1024),
		fwd("192.0.2.2", 5*minute, 51000, 443, 6, 2900, 4, 5, 0),
		// Its replies, by one device.
		rev("192.0.2.2", 5*minute, 443, 51000, 6, 700, 5, 4, 0),
		// Same pair, other conversations: HTTP both ways, and UDP on
		// the HTTPS port numbers.
		fwd("192.0.2.1", 5*minute, 51001, 80, 6, 40, 1, 2, 1024),
		rev("192.0.2.2", 5*minute, 80, 51001, 6, 50, 5, 4, 0),
		fwd("192.0.2.1", 5*minute, 51000, 443, 17, 60, 1, 2, 1024),
		// A reply-direction row whose ports are those of the forward
		// filter unswapped: it must not match a port-filtered trace.
		rev("192.0.2.2", 5*minute, 51000, 443, 6, 9, 5, 4, 0),
		// The HTTPS conversation three hours ago.
		fwd("192.0.2.1", 180*minute, 51000, 443, 6, 5000, 1, 2, 1024),
		// A hidden sender reporting the same conversation.
		fwd("192.0.2.9", 5*minute, 51000, 443, 6, 7777, 8, 9, 1024),
		// Other addresses altogether.
		traceFlow{"192.0.2.1", 5 * minute, traceClient, "203.0.113.99", 51000, 443, 6, 123, 1, 2, 1024},
		traceFlow{"192.0.2.1", 5 * minute, "198.51.100.99", traceServer, 51000, 443, 6, 456, 1, 2, 1024},
	)
	decide(ctx, t, conn, store.DecisionIgnored, now, "192.0.2.9")

	q := store.TraceQuery{Src: netip.MustParseAddr(traceClient), Dst: netip.MustParseAddr(traceServer)}
	hour := store.TrailingWindow(time.Hour)

	// The address pair alone: every conversation between the two, both
	// directions, grouped per device and interface pair. The hidden
	// sender and the three-hour-old row are absent.
	obs, truncated, err := store.QueryTraceObservations(ctx, conn, hour, q)
	if err != nil {
		t.Fatalf("pair only: %v", err)
	}
	if truncated {
		t.Error("pair only: truncated = true")
	}
	wantTraceLines(t, "pair only", obs,
		"192.0.2.1 fwd 1>2 bytes=3100 flows=4 rate=1024-2048",
		"192.0.2.1 fwd 1>3 bytes=300 flows=1 rate=1024-1024",
		"192.0.2.2 fwd 4>5 bytes=2900 flows=1 rate=0-0",
		"192.0.2.2 rev 5>4 bytes=759 flows=3 rate=0-0",
	)
	// Largest first, and the times are the rows' own.
	if len(obs) > 0 {
		o := obs[0]
		if o.Exporter != "192.0.2.1" || o.Bytes != 3100 {
			t.Errorf("first row = %+v, want the largest group", o)
		}
		if !o.First.Equal(now.Add(-6*minute)) || !o.Last.Equal(now.Add(-5*minute)) {
			t.Errorf("first row seen %s..%s, want %s..%s", o.First, o.Last, now.Add(-6*minute), now.Add(-5*minute))
		}
	}

	// Ports and protocol: the forward direction matches them as given,
	// the reverse direction swapped.
	q.Proto, q.SrcPort, q.DstPort = 6, 51000, 443
	obs, _, err = store.QueryTraceObservations(ctx, conn, hour, q)
	if err != nil {
		t.Fatalf("five-tuple: %v", err)
	}
	wantTraceLines(t, "five-tuple", obs,
		"192.0.2.1 fwd 1>2 bytes=3000 flows=2 rate=1024-2048",
		"192.0.2.1 fwd 1>3 bytes=300 flows=1 rate=1024-1024",
		"192.0.2.2 fwd 4>5 bytes=2900 flows=1 rate=0-0",
		"192.0.2.2 rev 5>4 bytes=700 flows=1 rate=0-0",
	)

	// One port only.
	q = store.TraceQuery{Src: q.Src, Dst: q.Dst, DstPort: 80}
	obs, _, err = store.QueryTraceObservations(ctx, conn, hour, q)
	if err != nil {
		t.Fatalf("dst port only: %v", err)
	}
	wantTraceLines(t, "dst port only", obs,
		"192.0.2.1 fwd 1>2 bytes=40 flows=1 rate=1024-1024",
		"192.0.2.2 rev 5>4 bytes=50 flows=1 rate=0-0",
	)

	// Protocol only.
	q = store.TraceQuery{Src: q.Src, Dst: q.Dst, Proto: 17}
	obs, _, err = store.QueryTraceObservations(ctx, conn, hour, q)
	if err != nil {
		t.Fatalf("proto only: %v", err)
	}
	wantTraceLines(t, "proto only", obs, "192.0.2.1 fwd 1>2 bytes=60 flows=1 rate=1024-1024")

	// Asked the other way round, forward and reverse swap.
	q = store.TraceQuery{Src: netip.MustParseAddr(traceServer), Dst: netip.MustParseAddr(traceClient), Proto: 6, SrcPort: 443, DstPort: 51000}
	obs, _, err = store.QueryTraceObservations(ctx, conn, hour, q)
	if err != nil {
		t.Fatalf("swapped: %v", err)
	}
	wantTraceLines(t, "swapped", obs,
		"192.0.2.1 rev 1>2 bytes=3000 flows=2 rate=1024-2048",
		"192.0.2.1 rev 1>3 bytes=300 flows=1 rate=1024-1024",
		"192.0.2.2 rev 4>5 bytes=2900 flows=1 rate=0-0",
		"192.0.2.2 fwd 5>4 bytes=700 flows=1 rate=0-0",
	)

	// An absolute range around the old row reads only it.
	q = store.TraceQuery{Src: netip.MustParseAddr(traceClient), Dst: netip.MustParseAddr(traceServer)}
	old := store.TimeRange{From: now.Add(-200 * minute), To: now.Add(-170 * minute)}
	obs, _, err = store.QueryTraceObservations(ctx, conn, old, q)
	if err != nil {
		t.Fatalf("absolute range: %v", err)
	}
	wantTraceLines(t, "absolute range", obs, "192.0.2.1 fwd 1>2 bytes=5000 flows=1 rate=1024-1024")

	// A pair nobody reported is an empty, non-nil result.
	q.Dst = netip.MustParseAddr("203.0.113.250")
	obs, truncated, err = store.QueryTraceObservations(ctx, conn, hour, q)
	if err != nil || truncated || obs == nil || len(obs) != 0 {
		t.Errorf("unknown pair: obs = %#v truncated = %v err = %v, want empty", obs, truncated, err)
	}

	// The hidden sender is a hop again once it stops being hidden.
	decide(ctx, t, conn, store.DecisionCleared, now.Add(time.Second), "192.0.2.9")
	q = store.TraceQuery{Src: netip.MustParseAddr(traceClient), Dst: netip.MustParseAddr(traceServer), DstPort: 443, Proto: 6}
	obs, _, err = store.QueryTraceObservations(ctx, conn, hour, q)
	if err != nil {
		t.Fatalf("after clearing: %v", err)
	}
	found := false
	for _, o := range obs {
		found = found || (o.Exporter == "192.0.2.9" && o.Bytes == 7777 && o.InIf == 8 && o.OutIf == 9)
	}
	if !found {
		t.Errorf("after clearing the decision: %q, want 192.0.2.9's row", traceLines(obs))
	}
}

// TestTopologyTrace_EndToEnd runs the two halves together: the graph
// from the tables and the observations from flows give an ordered path.
func TestTopologyTrace_EndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	conn := h.Conn

	now := time.Now().UTC().Truncate(time.Millisecond)
	names := map[uint32]string{1: "Ethernet1", 2: "Ethernet2"}
	for _, ip := range []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"} {
		insertInventoryT(ctx, t, conn, ip, "sw-"+ip[len("192.0.2."):], "switch")
		insertTopoIfaces(ctx, t, conn, ip, names, nil)
	}
	nb := func(local string, ifindex uint32, remote, remotePort string) neighborFixture {
		return neighborFixture{
			LastSeen: now, LocalExporter: local, LocalIfIndex: ifindex,
			LocalPortName: names[ifindex], Proto: "lldp",
			RemoteChassisID: "chassis-of-" + remote, RemotePortID: remotePort, RemoteManagement: remote,
		}
	}
	// 192.0.2.1 Ethernet2 - Ethernet1 192.0.2.2 Ethernet2 - Ethernet1 192.0.2.3
	insertNeighbors(ctx, t, conn, []neighborFixture{
		nb("192.0.2.1", 2, "192.0.2.2", "Ethernet1"), nb("192.0.2.2", 1, "192.0.2.1", "Ethernet2"),
		nb("192.0.2.2", 2, "192.0.2.3", "Ethernet1"), nb("192.0.2.3", 1, "192.0.2.2", "Ethernet2"),
	})
	// The middle device reports nothing: sampling missed the stream.
	insertTraceFlows(ctx, t, conn, now,
		traceFlow{"192.0.2.1", 5 * time.Minute, traceClient, traceServer, 51000, 443, 6, 1000, 1, 2, 1024},
		traceFlow{"192.0.2.3", 5 * time.Minute, traceClient, traceServer, 51000, 443, 6, 900, 1, 2, 1024},
	)

	snap, err := store.LoadTopology(ctx, conn)
	if err != nil {
		t.Fatalf("LoadTopology: %v", err)
	}
	q := store.TraceQuery{Src: netip.MustParseAddr(traceClient), Dst: netip.MustParseAddr(traceServer)}
	obs, _, err := store.QueryTraceObservations(ctx, conn, store.TrailingWindow(time.Hour), q)
	if err != nil {
		t.Fatalf("QueryTraceObservations: %v", err)
	}
	fwd := store.BuildTrace(snap, q, obs)[0]
	if fwd.Ordering != "full" || len(fwd.Hops) != 3 || len(fwd.Links) != 2 {
		t.Fatalf("forward = %+v, want three hops in one chain", fwd)
	}
	for i, want := range []struct{ id, kind string }{
		{"192.0.2.1", "reported"}, {"192.0.2.2", "no_flows_seen"}, {"192.0.2.3", "reported"},
	} {
		if hop := fwd.Hops[i]; hop.ID != want.id || hop.Kind != want.kind || hop.Rank != i {
			t.Errorf("hop %d = %s %s rank %d, want %s %s", i, hop.ID, hop.Kind, hop.Rank, want.id, want.kind)
		}
	}
	if hop := fwd.Hops[0]; hop.Label != "sw-1" || hop.Bytes != 1000 || hop.Interfaces[0].OutName != "Ethernet2" || hop.SamplingRateMax != 1024 {
		t.Errorf("first hop = %+v", hop)
	}
}
