package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

var traceQ = TraceQuery{
	Src: netip.MustParseAddr("198.51.100.10"),
	Dst: netip.MustParseAddr("203.0.113.20"),
}

// saw is one forward observation: exporter reported bytes on (in, out).
func saw(exporter string, in, out uint32, bytes uint64) TraceObservation {
	return TraceObservation{
		Exporter: exporter, InIf: in, OutIf: out,
		Bytes: bytes, Packets: bytes / 100, Flows: 1,
		First: topoNow.Add(-10 * time.Minute), Last: topoNow.Add(-time.Minute),
	}
}

func sawBack(exporter string, in, out uint32, bytes uint64) TraceObservation {
	o := saw(exporter, in, out, bytes)
	o.Reverse = true
	return o
}

// hopLine renders hops as "id@segment.rank kind" for compact asserts.
func hopLines(d TraceDirection) []string {
	out := []string{}
	for _, h := range d.Hops {
		out = append(out, fmt.Sprintf("%s@%d.%d %s", h.ID, h.Segment, h.Rank, h.Kind))
	}
	return out
}

// linkLines renders links as "from>to state" plus " back" when set.
func linkLines(d TraceDirection) []string {
	out := []string{}
	for _, l := range d.Links {
		s := fmt.Sprintf("%s>%s %s", l.From, l.To, l.State)
		if l.Back {
			s += " back"
		}
		out = append(out, s)
	}
	return out
}

func wantLines(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s =\n  %q\nwant\n  %q", what, got, want)
	}
}

// chainFixture is A:2 - 1:B:2 - 1:C:2 - 1:D.
func chainFixture() *topoFixture {
	f := newTopoFixture(topoA, topoB, topoC, topoD)
	f.link(topoA, 2, topoB, 1)
	f.link(topoB, 2, topoC, 1)
	f.link(topoC, 2, topoD, 1)
	return f
}

func TestBuildTrace_StraightChainConfirmed(t *testing.T) {
	snap := chainFixture().build()
	dirs := BuildTrace(snap, traceQ, []TraceObservation{
		saw(topoB, 1, 2, 900),
		saw(topoA, 3, 2, 1000),
		saw(topoC, 1, 4, 800),
	})
	if len(dirs) != 2 || dirs[0].Direction != "forward" || dirs[1].Direction != "reverse" {
		t.Fatalf("directions = %+v", dirs)
	}
	fwd := dirs[0]
	if fwd.SrcAddr != "198.51.100.10" || fwd.DstAddr != "203.0.113.20" {
		t.Errorf("forward addresses = %s > %s", fwd.SrcAddr, fwd.DstAddr)
	}
	wantLines(t, "hops", hopLines(fwd), []string{
		"192.0.2.1@0.0 reported", "192.0.2.2@0.1 reported", "192.0.2.3@0.2 reported",
	})
	wantLines(t, "links", linkLines(fwd), []string{
		"192.0.2.1>192.0.2.2 confirmed", "192.0.2.2>192.0.2.3 confirmed",
	})
	if fwd.Ordering != "full" || fwd.OrderingReason != "" || fwd.Loop {
		t.Errorf("ordering = %q/%q loop=%v, want full", fwd.Ordering, fwd.OrderingReason, fwd.Loop)
	}
	l := fwd.Links[0]
	if !reflect.DeepEqual(l.EdgeIDs, []string{"192.0.2.1|2|192.0.2.2|1"}) || l.FromPort != "Ethernet2" || l.ToPort != "Ethernet1" {
		t.Errorf("first link = %+v", l)
	}

	// Each device's figures are its own: nothing is added across them.
	for i, want := range []uint64{1000, 900, 800} {
		h := fwd.Hops[i]
		if h.Bytes != want || h.Packets != want/100 || h.Flows != 1 {
			t.Errorf("hop %s bytes/packets/flows = %d/%d/%d, want %d/%d/1", h.ID, h.Bytes, h.Packets, h.Flows, want, want/100)
		}
		if h.Label != "sw"+h.ID[len("192.0.2."):] || h.Exporter != h.ID {
			t.Errorf("hop %s label = %q exporter = %q", h.ID, h.Label, h.Exporter)
		}
		if h.FirstSeen != "2026-01-02T02:54:05Z" || h.LastSeen != "2026-01-02T03:03:05Z" {
			t.Errorf("hop %s seen %s..%s", h.ID, h.FirstSeen, h.LastSeen)
		}
	}
	a := fwd.Hops[0].Interfaces
	if len(a) != 1 || a[0].InIfIndex != 3 || a[0].InName != "Ethernet3" || a[0].OutIfIndex != 2 || a[0].OutName != "Ethernet2" || a[0].Bytes != 1000 {
		t.Errorf("A interfaces = %+v", a)
	}

	// Nothing came back, and the empty direction is still well formed.
	rev := dirs[1]
	if rev.SrcAddr != "203.0.113.20" || rev.DstAddr != "198.51.100.10" || rev.Ordering != "none" || rev.OrderingReason != "" {
		t.Errorf("reverse = %+v", rev)
	}
	raw, _ := json.Marshal(rev)
	if want := `"hops":[],"links":[]`; !strings.Contains(string(raw), want) {
		t.Errorf("empty direction json = %s, want it to hold %s", raw, want)
	}
}

func TestBuildTrace_InEvidenceOnlyIsInferred(t *testing.T) {
	// Ingress-only reporting: output_ifindex is 0 on every device.
	snap := chainFixture().build()
	fwd := BuildTrace(snap, traceQ, []TraceObservation{
		saw(topoA, 3, 0, 1000), saw(topoB, 1, 0, 900), saw(topoC, 1, 0, 800),
	})[0]
	wantLines(t, "hops", hopLines(fwd), []string{
		"192.0.2.1@0.0 reported", "192.0.2.2@0.1 reported", "192.0.2.3@0.2 reported",
	})
	wantLines(t, "links", linkLines(fwd), []string{
		"192.0.2.1>192.0.2.2 inferred", "192.0.2.2>192.0.2.3 inferred",
	})
	if fwd.Ordering != "full" {
		t.Errorf("ordering = %q, want full", fwd.Ordering)
	}
}

func TestBuildTrace_NotMonitoredHopIsBridged(t *testing.T) {
	// A and C both see a firewall nobody monitors; it reports no LLDP
	// of its own, so each link is known from one end only.
	f := newTopoFixture(topoA, topoC)
	for _, r := range []struct {
		local   string
		localIf uint32
	}{{topoA, 2}, {topoC, 1}} {
		f.rows = append(f.rows, lldpRow{
			localExporter: r.local, localIfIndex: r.localIf, localPortName: fmt.Sprintf("Ethernet%d", r.localIf),
			proto: "lldp", chassisID: "00:00:5e:00:53:aa", remoteSysName: "fw.example.com",
			remotePortID: "port9", lastSeen: topoNow,
		})
	}
	fwd := BuildTrace(f.build(), traceQ, []TraceObservation{
		saw(topoA, 1, 2, 1000), saw(topoC, 1, 2, 800),
	})[0]
	wantLines(t, "hops", hopLines(fwd), []string{
		"192.0.2.1@0.0 reported", "chassis:00:00:5e:00:53:aa@0.1 not_monitored", "192.0.2.3@0.2 reported",
	})
	wantLines(t, "links", linkLines(fwd), []string{
		"192.0.2.1>chassis:00:00:5e:00:53:aa inferred", "chassis:00:00:5e:00:53:aa>192.0.2.3 inferred",
	})
	gap := fwd.Hops[1]
	if gap.Exporter != "" || gap.Label != "fw.example.com" || gap.Bytes != 0 || gap.FirstSeen != "" || gap.LastSeen != "" || len(gap.Interfaces) != 0 || gap.Interfaces == nil {
		t.Errorf("gap hop = %+v", gap)
	}
	if fwd.Ordering != "full" {
		t.Errorf("ordering = %q, want full: the gap is bridged", fwd.Ordering)
	}
}

func TestBuildTrace_MonitoredDeviceWithNoRowsIsAGap(t *testing.T) {
	// B is on the path but sampling saw none of this small stream.
	snap := chainFixture().build()
	fwd := BuildTrace(snap, traceQ, []TraceObservation{
		saw(topoA, 3, 2, 1000), saw(topoC, 1, 4, 800),
	})[0]
	wantLines(t, "hops", hopLines(fwd), []string{
		"192.0.2.1@0.0 reported", "192.0.2.2@0.1 no_flows_seen", "192.0.2.3@0.2 reported",
	})
	wantLines(t, "links", linkLines(fwd), []string{
		"192.0.2.1>192.0.2.2 inferred", "192.0.2.2>192.0.2.3 inferred",
	})
	if b := fwd.Hops[1]; b.Exporter != topoB || b.Label != "sw2" || b.Bytes != 0 {
		t.Errorf("gap hop = %+v", b)
	}
	if fwd.Ordering != "full" {
		t.Errorf("ordering = %q, want full", fwd.Ordering)
	}
}

func TestBuildTrace_TwoSilentHopsInARowGiveTwoSegments(t *testing.T) {
	snap := chainFixture().build()
	fwd := BuildTrace(snap, traceQ, []TraceObservation{
		saw(topoA, 3, 2, 1000), saw(topoD, 1, 4, 700),
	})[0]
	wantLines(t, "hops", hopLines(fwd), []string{
		"192.0.2.1@0.0 reported", "192.0.2.2@0.1 no_flows_seen",
		"192.0.2.3@1.0 no_flows_seen", "192.0.2.4@1.1 reported",
	})
	wantLines(t, "links", linkLines(fwd), []string{
		"192.0.2.1>192.0.2.2 inferred", "192.0.2.3>192.0.2.4 inferred",
	})
	if fwd.Ordering != "partial" {
		t.Errorf("ordering = %q, want partial", fwd.Ordering)
	}
}

func TestBuildTrace_DirectionsOnDifferentRoutesStayApart(t *testing.T) {
	// Forward goes A > B > C; the reply comes back C > D > A.
	f := newTopoFixture(topoA, topoB, topoC, topoD)
	f.link(topoA, 2, topoB, 1)
	f.link(topoB, 2, topoC, 1)
	f.link(topoC, 4, topoD, 1)
	f.link(topoD, 2, topoA, 3)
	dirs := BuildTrace(f.build(), traceQ, []TraceObservation{
		saw(topoA, 1, 2, 1000), saw(topoB, 1, 2, 900), saw(topoC, 1, 3, 800),
		sawBack(topoC, 3, 4, 50), sawBack(topoD, 1, 2, 40), sawBack(topoA, 3, 1, 30),
	})
	wantLines(t, "forward hops", hopLines(dirs[0]), []string{
		"192.0.2.1@0.0 reported", "192.0.2.2@0.1 reported", "192.0.2.3@0.2 reported",
	})
	wantLines(t, "reverse hops", hopLines(dirs[1]), []string{
		"192.0.2.3@0.0 reported", "192.0.2.4@0.1 reported", "192.0.2.1@0.2 reported",
	})
	wantLines(t, "reverse links", linkLines(dirs[1]), []string{
		"192.0.2.3>192.0.2.4 confirmed", "192.0.2.4>192.0.2.1 confirmed",
	})
	if dirs[0].Hops[0].Bytes != 1000 || dirs[1].Hops[2].Bytes != 30 {
		t.Errorf("A reported %d forward and %d back, want 1000 and 30", dirs[0].Hops[0].Bytes, dirs[1].Hops[2].Bytes)
	}
	if dirs[0].Ordering != "full" || dirs[1].Ordering != "full" {
		t.Errorf("ordering = %q, %q", dirs[0].Ordering, dirs[1].Ordering)
	}
}

func TestBuildTrace_ECMPBranchesShareARank(t *testing.T) {
	f := newTopoFixture(topoA, topoB, topoC, topoD)
	f.link(topoA, 2, topoB, 1)
	f.link(topoA, 3, topoC, 1)
	f.link(topoB, 2, topoD, 1)
	f.link(topoC, 2, topoD, 2)
	fwd := BuildTrace(f.build(), traceQ, []TraceObservation{
		saw(topoA, 1, 2, 500), saw(topoA, 1, 3, 400),
		saw(topoB, 1, 2, 500), saw(topoC, 1, 2, 400),
		saw(topoD, 1, 4, 450), saw(topoD, 2, 4, 350),
	})[0]
	wantLines(t, "hops", hopLines(fwd), []string{
		"192.0.2.1@0.0 reported", "192.0.2.2@0.1 reported", "192.0.2.3@0.1 reported", "192.0.2.4@0.2 reported",
	})
	wantLines(t, "links", linkLines(fwd), []string{
		"192.0.2.1>192.0.2.2 confirmed", "192.0.2.1>192.0.2.3 confirmed",
		"192.0.2.2>192.0.2.4 confirmed", "192.0.2.3>192.0.2.4 confirmed",
	})
	if fwd.Loop || fwd.Ordering != "full" {
		t.Errorf("loop=%v ordering=%q, want no loop and full", fwd.Loop, fwd.Ordering)
	}
	a := fwd.Hops[0]
	if a.Bytes != 900 || len(a.Interfaces) != 2 || a.Interfaces[0].OutIfIndex != 2 || a.Interfaces[1].OutIfIndex != 3 {
		t.Errorf("A = %+v, want 900 bytes over two interface pairs, larger first", a)
	}
}

func TestBuildTrace_LoopIsBrokenTheSameWayEveryTime(t *testing.T) {
	f := newTopoFixture(topoA, topoB, topoC)
	f.link(topoA, 2, topoB, 1)
	f.link(topoB, 2, topoC, 1)
	f.link(topoC, 2, topoA, 1)
	obs := []TraceObservation{saw(topoC, 1, 2, 800), saw(topoA, 1, 2, 1000), saw(topoB, 1, 2, 900)}
	for i := 0; i < 20; i++ {
		fwd := BuildTrace(f.build(), traceQ, obs)[0]
		if !fwd.Loop {
			t.Fatal("loop = false, want true")
		}
		wantLines(t, "hops", hopLines(fwd), []string{
			"192.0.2.1@0.0 reported", "192.0.2.2@0.1 reported", "192.0.2.3@0.2 reported",
		})
		wantLines(t, "links", linkLines(fwd), []string{
			"192.0.2.1>192.0.2.2 confirmed", "192.0.2.2>192.0.2.3 confirmed", "192.0.2.3>192.0.2.1 confirmed back",
		})
		if t.Failed() {
			return
		}
	}
}

func TestBuildTrace_NoNeighbourDataListsDevicesByBytes(t *testing.T) {
	snap := newTopoFixture(topoA, topoB, topoC).build()
	fwd := BuildTrace(snap, traceQ, []TraceObservation{
		saw(topoA, 1, 2, 100), saw(topoC, 1, 2, 300), saw(topoB, 1, 2, 200),
	})[0]
	wantLines(t, "hops", hopLines(fwd), []string{
		"192.0.2.3@-1.-1 reported", "192.0.2.2@-1.-1 reported", "192.0.2.1@-1.-1 reported",
	})
	if fwd.Ordering != "none" || fwd.OrderingReason != "no_neighbour_data" || len(fwd.Links) != 0 || fwd.Links == nil {
		t.Errorf("ordering = %q/%q links = %v", fwd.Ordering, fwd.OrderingReason, fwd.Links)
	}
}

func TestBuildTrace_LinksExistButNoInterfaceIsOnOne(t *testing.T) {
	f := newTopoFixture(topoA, topoB)
	f.link(topoA, 2, topoB, 1)
	fwd := BuildTrace(f.build(), traceQ, []TraceObservation{
		saw(topoA, 3, 4, 100), saw(topoB, 3, 4, 90),
	})[0]
	if fwd.Ordering != "none" || fwd.OrderingReason != "no_interface_match" {
		t.Errorf("ordering = %q/%q, want none/no_interface_match", fwd.Ordering, fwd.OrderingReason)
	}
}

func TestBuildTrace_UnplacedDeviceMakesOrderingPartial(t *testing.T) {
	// 192.0.2.50 reported the flow but is not in the graph at all (its
	// sFlow agent address is not the address SNMP walks, say).
	snap := chainFixture().build()
	fwd := BuildTrace(snap, traceQ, []TraceObservation{
		saw(topoA, 3, 2, 1000), saw(topoB, 1, 2, 900), saw("192.0.2.50", 7, 8, 5000),
	})[0]
	wantLines(t, "hops", hopLines(fwd), []string{
		"192.0.2.1@0.0 reported", "192.0.2.2@0.1 reported", "192.0.2.3@0.2 no_flows_seen", "192.0.2.50@-1.-1 reported",
	})
	if fwd.Ordering != "partial" {
		t.Errorf("ordering = %q, want partial", fwd.Ordering)
	}
	if h := fwd.Hops[3]; h.Label != "192.0.2.50" || h.Interfaces[0].InIfIndex != 7 || h.Interfaces[0].InName != "" {
		t.Errorf("unplaced hop = %+v, want its raw ifindex kept: it has no walked interfaces", h)
	}
}

func TestBuildTrace_PortChannelMatchesMemberLinks(t *testing.T) {
	// Neighbour discovery runs on the member ports; both devices report
	// the flow under their port-channel.
	f := newTopoFixture(topoA, topoB)
	f.ifaces = append(f.ifaces,
		ifaceRow{exporter: topoA, ifIndex: 10, descr: "Port-Channel10"},
		ifaceRow{exporter: topoB, ifIndex: 20, descr: "Port-Channel20"},
	)
	for i := range f.ifaces {
		r := &f.ifaces[i]
		switch {
		case r.exporter == topoA && (r.ifIndex == 2 || r.ifIndex == 3):
			r.lag = 10
		case r.exporter == topoB && (r.ifIndex == 1 || r.ifIndex == 2):
			r.lag = 20
		}
	}
	f.link(topoA, 2, topoB, 1)
	f.link(topoA, 3, topoB, 2)
	snap := f.build()
	fwd := BuildTrace(snap, traceQ, []TraceObservation{
		saw(topoA, 1, 10, 1000), saw(topoB, 20, 4, 900),
	})[0]
	wantLines(t, "links", linkLines(fwd), []string{"192.0.2.1>192.0.2.2 confirmed"})
	l := fwd.Links[0]
	if !reflect.DeepEqual(l.EdgeIDs, []string{"192.0.2.1|2|192.0.2.2|1", "192.0.2.1|3|192.0.2.2|2"}) {
		t.Errorf("edge_ids = %v, want both member links", l.EdgeIDs)
	}
	if l.FromPort != "Ethernet2, Ethernet3" || l.ToPort != "Ethernet1, Ethernet2" {
		t.Errorf("ports = %q > %q", l.FromPort, l.ToPort)
	}
	if got := fwd.Hops[0].Interfaces[0].OutName; got != "Port-Channel10" {
		t.Errorf("A out name = %q, want Port-Channel10", got)
	}

	// One device reports the member and the other the port-channel:
	// still the same link, still confirmed.
	fwd = BuildTrace(snap, traceQ, []TraceObservation{
		saw(topoA, 1, 3, 1000), saw(topoB, 20, 4, 900),
	})[0]
	wantLines(t, "member and port-channel", linkLines(fwd), []string{"192.0.2.1>192.0.2.2 confirmed"})
}

func TestPortLinks_MemberFindsLinkOnItsPortChannel(t *testing.T) {
	// The unusual way round: the link is recorded on the port-channel
	// and the flow names a member.
	f := newTopoFixture(topoA, topoB)
	f.ifaces = append(f.ifaces, ifaceRow{exporter: topoA, ifIndex: 10, descr: "Port-Channel10"})
	f.ifaces[1].lag = 10 // A Ethernet2
	f.rows = append(f.rows, lldpRow{
		localExporter: topoA, localIfIndex: 10, localPortName: "Port-Channel10", proto: "lldp",
		chassisID: "mac-b", remotePortID: "Ethernet1", remoteMgmt: topoB, lastSeen: topoNow,
	})
	snap := f.build()
	if got := snap.portLinks(topoA, 2); len(got) != 1 || snap.Response.Edges[got[0]].ID != "192.0.2.1|10|192.0.2.2|1" {
		t.Errorf("portLinks(A, 2) = %v over %v", got, edgeIDs(snap))
	}
	if got := snap.portLinks(topoA, 3); len(got) != 0 {
		t.Errorf("portLinks(A, 3) = %v, want none: Ethernet3 is not a member", got)
	}
	if got := snap.portLinks(topoA, 0); got != nil {
		t.Errorf("portLinks(A, 0) = %v, want nil", got)
	}
}

func TestBuildTrace_UnknownIfIndexes(t *testing.T) {
	snap := chainFixture().build()
	for _, c := range []struct {
		exporter string
		in       uint32
		want     uint32
	}{
		{topoA, 0, 0},
		{topoA, 0x3FFFFFFF, 0},
		{topoA, 99, 0},         // A's interfaces are walked and 99 is not one
		{topoA, 2, 2},          // a walked interface
		{"192.0.2.50", 99, 99}, // nothing walked: the number is all there is
		{"192.0.2.50", 0x3FFFFFFF, 0},
	} {
		if got := snap.flowIfIndex(c.exporter, c.in); got != c.want {
			t.Errorf("flowIfIndex(%s, %d) = %d, want %d", c.exporter, c.in, got, c.want)
		}
	}

	// B reports the flow with out interfaces it cannot name. The rows
	// fold into one (1, unknown) pair and B is still placed, by its in
	// interface and by C's.
	fwd := BuildTrace(snap, traceQ, []TraceObservation{
		saw(topoA, 3, 2, 1000),
		saw(topoB, 1, 0x3FFFFFFF, 500), saw(topoB, 1, 0, 300), saw(topoB, 1, 77, 100),
		saw(topoC, 1, 4, 800),
	})[0]
	wantLines(t, "links", linkLines(fwd), []string{
		"192.0.2.1>192.0.2.2 confirmed", "192.0.2.2>192.0.2.3 inferred",
	})
	b := fwd.Hops[1]
	if len(b.Interfaces) != 1 {
		t.Fatalf("B interfaces = %+v, want one folded row", b.Interfaces)
	}
	if got := b.Interfaces[0]; got.InIfIndex != 1 || got.OutIfIndex != 0 || got.OutName != "" || got.Bytes != 900 || got.Flows != 3 {
		t.Errorf("B interface = %+v", got)
	}
}

func TestBuildTrace_SamplingRateMinAndMax(t *testing.T) {
	snap := chainFixture().build()
	a1, a2 := saw(topoA, 3, 2, 1000), saw(topoA, 4, 2, 10)
	a1.RateMin, a1.RateMax = 1024, 2048
	a2.RateMin, a2.RateMax = 0, 512
	b := saw(topoB, 1, 2, 900)
	b.RateMin, b.RateMax = 4096, 4096
	fwd := BuildTrace(snap, traceQ, []TraceObservation{a1, a2, b})[0]
	if h := fwd.Hops[0]; h.SamplingRateMin != 0 || h.SamplingRateMax != 2048 {
		t.Errorf("A rate = %d..%d, want 0..2048", h.SamplingRateMin, h.SamplingRateMax)
	}
	if r := fwd.Hops[0].Interfaces[0]; r.SamplingRateMin != 1024 || r.SamplingRateMax != 2048 {
		t.Errorf("A first interface rate = %d..%d, want 1024..2048", r.SamplingRateMin, r.SamplingRateMax)
	}
	if h := fwd.Hops[1]; h.SamplingRateMin != 4096 || h.SamplingRateMax != 4096 {
		t.Errorf("B rate = %d..%d, want 4096..4096", h.SamplingRateMin, h.SamplingRateMax)
	}
}

func TestBuildTrace_SameSourceAndDestination(t *testing.T) {
	q := TraceQuery{Src: traceQ.Src, Dst: traceQ.Src}
	dirs := BuildTrace(chainFixture().build(), q, []TraceObservation{saw(topoA, 3, 4, 10)})
	if len(dirs) != 2 || len(dirs[0].Hops) != 1 || len(dirs[1].Hops) != 0 {
		t.Errorf("directions = %+v, want every row forward", dirs)
	}
}

func TestClampTraceRange(t *testing.T) {
	to := topoNow
	for _, c := range []struct {
		name        string
		in, want    TimeRange
		wantClamped bool
	}{
		{"trailing inside", TimeRange{Window: 15 * time.Minute}, TimeRange{Window: 15 * time.Minute}, false},
		{"trailing at the cap", TimeRange{Window: 6 * time.Hour}, TimeRange{Window: 6 * time.Hour}, false},
		{"trailing over", TimeRange{Window: 24 * time.Hour}, TimeRange{Window: 6 * time.Hour}, true},
		{"trailing unset", TimeRange{}, TimeRange{Window: time.Hour}, false},
		{"absolute inside", TimeRange{From: to.Add(-2 * time.Hour), To: to}, TimeRange{From: to.Add(-2 * time.Hour), To: to}, false},
		{"absolute over keeps the end", TimeRange{From: to.Add(-48 * time.Hour), To: to}, TimeRange{From: to.Add(-6 * time.Hour), To: to}, true},
	} {
		got, clamped := ClampTraceRange(c.in)
		if got != c.want || clamped != c.wantClamped {
			t.Errorf("%s: got %+v clamped=%v, want %+v clamped=%v", c.name, got, clamped, c.want, c.wantClamped)
		}
	}
}

func TestIsQueryTimeout(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"context deadline, wrapped", fmt.Errorf("store: query trace: %w", context.DeadlineExceeded), true},
		{"socket read deadline", fmt.Errorf("read: %w", os.ErrDeadlineExceeded), true},
		{"ClickHouse TIMEOUT_EXCEEDED", fmt.Errorf("store: read trace rows: %w", &clickhouse.Exception{Code: 159, Message: "Timeout exceeded"}), true},
		{"another ClickHouse error", &clickhouse.Exception{Code: 60, Message: "Unknown table"}, false},
		{"caller went away", context.Canceled, false},
		{"anything else", errors.New("connection refused"), false},
	} {
		if got := IsQueryTimeout(c.err); got != c.want {
			t.Errorf("%s: IsQueryTimeout = %v, want %v", c.name, got, c.want)
		}
	}
}
