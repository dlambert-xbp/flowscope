package netflow

import (
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/record"
)

// Packet-building tests for the running-total conversion, using the
// template a Check Point firewall was measured sending (template 256,
// IPFIX, IE 346 privateEnterpriseNumber = 2620).

const cpTemplateID = 256

// cpTemplateFields is the measured Check Point template, in wire order.
var cpTemplateFields = []v9Field{
	{8, 4}, {12, 4}, {10, 2}, {14, 2},
	{2, 8}, {1, 8}, {24, 8}, {23, 8},
	{150, 4}, {151, 4},
	{7, 2}, {11, 2},
	{225, 4}, {226, 4}, {227, 2}, {228, 2},
	{346, 4},
	{4, 1}, {6, 1},
	{501, 4}, {502, 4},
}

// cpConn is one connection update as the firewall sends it: bytes and
// packets are the running totals since the connection opened.
type cpConn struct {
	src, dst       [4]byte
	sport, dport   uint16
	proto          uint8
	start, end     uint32
	bytes, packets uint64
	pen            uint32
}

func cpRecord(c cpConn) []byte {
	pen := c.pen
	if pen == 0 {
		pen = checkPointPEN
	}
	r := []byte{}
	r = append(r, c.src[:]...)
	r = append(r, c.dst[:]...)
	r = u16(r, 3) // ingressInterface
	r = u16(r, 4) // egressInterface
	r = appendU64BE(r, c.packets)
	r = appendU64BE(r, c.bytes)
	r = appendU64BE(r, c.packets) // postPacketDeltaCount
	r = appendU64BE(r, c.bytes)   // postOctetDeltaCount
	r = u32(r, c.start)
	r = u32(r, c.end)
	r = u16(r, c.sport)
	r = u16(r, c.dport)
	r = append(r, 192, 0, 2, 1) // postNAT src
	r = append(r, c.dst[:]...)  // postNAT dst
	r = u16(r, 40000)
	r = u16(r, c.dport)
	r = u32(r, pen)
	r = append(r, c.proto)
	r = append(r, 0x18) // tcpControlBits
	r = u32(r, 0)       // 501
	r = u32(r, 0)       // 502
	return r
}

// cpPacket builds one IPFIX datagram with the template and a data set
// holding the given updates.
func cpPacket(domain uint32, exportTime uint32, conns ...cpConn) []byte {
	tpl := makeIPFIXTemplateSet(v9Tpl{id: cpTemplateID, fields: cpTemplateFields})
	recs := []byte{}
	for _, c := range conns {
		recs = append(recs, cpRecord(c)...)
	}
	sets := append([]byte{}, tpl...)
	sets = append(sets, makeDataFlowSet(cpTemplateID, recs)...)
	pkt := makeIPFIXHeader(len(sets), exportTime, 1, domain)
	return append(pkt, sets...)
}

var (
	cpExporter = netip.MustParseAddr("10.120.4.1")
	cpBase     = cpConn{
		src: [4]byte{10, 1, 1, 10}, dst: [4]byte{10, 2, 2, 20},
		sport: 51000, dport: 443, proto: 6,
		start: 1_700_000_000,
	}
)

func (c cpConn) at(end uint32, bytes, packets uint64) cpConn {
	c.end, c.bytes, c.packets = end, bytes, packets
	return c
}

// fakeClock is a settable clock for the tracker.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestTracker(maxEntries int, idle time.Duration) (*CumulativeTracker, *fakeClock) {
	tr := NewCumulativeTracker(maxEntries, idle)
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	tr.now = clk.now
	return tr, clk
}

type parsed struct {
	flows   []record.Flow
	decoded int
}

func parseCP(t *testing.T, cache *TemplateCache, tr *CumulativeTracker, pkt []byte) parsed {
	t.Helper()
	flows, decoded, err := ParseV9OrIPFIX(cache, tr, pkt, cpExporter, nil)
	if err != nil {
		t.Fatalf("ParseV9OrIPFIX: %v", err)
	}
	return parsed{flows, decoded}
}

func outcome(name string) float64 {
	return testutil.ToFloat64(obs.NetflowCumulativeRecords.WithLabelValues(name))
}

func wantFlow(t *testing.T, got parsed, bytes, packets uint64) {
	t.Helper()
	if len(got.flows) != 1 {
		t.Fatalf("flows = %d, want 1", len(got.flows))
	}
	if f := got.flows[0]; f.Bytes != bytes || f.Packets != packets {
		t.Fatalf("bytes/packets = %d/%d, want %d/%d", f.Bytes, f.Packets, bytes, packets)
	}
}

func TestCumulative_CheckPointTemplateDecodes(t *testing.T) {
	tr, _ := newTestTracker(0, 0)
	got := parseCP(t, NewTemplateCache(), tr, cpPacket(0, 1_700_000_030, cpBase.at(1_700_000_030, 5000, 10)))
	wantFlow(t, got, 5000, 10)
	f := got.flows[0]
	if f.SrcAddr.String() != "10.1.1.10" || f.DstAddr.String() != "10.2.2.20" ||
		f.SrcPort != 51000 || f.DstPort != 443 || f.Proto != 6 || f.TCPFlags != 0x18 ||
		f.InputIfIndex != 3 || f.OutputIfIndex != 4 || f.Source != record.SourceIPFIX {
		t.Errorf("decoded %+v", f)
	}
	if tr.Len() != 1 {
		t.Errorf("tracker entries = %d, want 1", tr.Len())
	}
}

// The measured case: every update repeats the running total.
func TestCumulative_SequenceEmitsDeltas(t *testing.T) {
	tr, clk := newTestTracker(0, 0)
	cache := NewTemplateCache()
	deltas0, first0 := outcome("delta"), outcome("first")

	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_060, 1_000, 10))), 1_000, 10)
	clk.advance(60 * time.Second)
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_120, 3_500, 25))), 2_500, 15)
	clk.advance(60 * time.Second)
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_180, 663_465_884_756, 400_000_000))),
		663_465_884_756-3_500, 400_000_000-25)

	if d := outcome("delta") - deltas0; d != 2 {
		t.Errorf("delta outcome += %v, want 2", d)
	}
	if d := outcome("first") - first0; d != 1 {
		t.Errorf("first outcome += %v, want 1", d)
	}
}

func TestCumulative_ZeroDeltaDroppedButCountedForSequence(t *testing.T) {
	tr, _ := newTestTracker(0, 0)
	cache := NewTemplateCache()
	parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_060, 1_000, 10)))
	zero0 := outcome("zero_dropped")

	got := parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_120, 1_000, 10)))
	if len(got.flows) != 0 {
		t.Fatalf("flows = %d, want 0 for an update with nothing new", len(got.flows))
	}
	if got.decoded != 1 {
		t.Errorf("decoded = %d, want 1 (IPFIX sequence counts records sent)", got.decoded)
	}
	if d := outcome("zero_dropped") - zero0; d != 1 {
		t.Errorf("zero_dropped += %v, want 1", d)
	}
}

func TestCumulative_ResetEmitsCurrent(t *testing.T) {
	tr, _ := newTestTracker(0, 0)
	cache := NewTemplateCache()
	parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_060, 9_000, 90)))
	reset0 := outcome("reset")

	// Later end time, smaller totals: the counter restarted.
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_120, 400, 4))), 400, 4)
	if d := outcome("reset") - reset0; d != 1 {
		t.Errorf("reset += %v, want 1", d)
	}
	// And differencing continues from the restarted value.
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_180, 1_000, 10))), 600, 6)
}

func TestCumulative_ReorderedUpdateDropped(t *testing.T) {
	tr, _ := newTestTracker(0, 0)
	cache := NewTemplateCache()
	parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_060, 1_000, 10)))
	parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_180, 5_000, 50)))
	stale0 := outcome("stale_dropped")

	// The update ending at +120 arrives late: its traffic is already
	// inside the +180 delta.
	got := parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_120, 3_000, 30)))
	if len(got.flows) != 0 {
		t.Fatalf("flows = %d, want 0 for a late update", len(got.flows))
	}
	if d := outcome("stale_dropped") - stale0; d != 1 {
		t.Errorf("stale_dropped += %v, want 1", d)
	}
	// State kept the newer totals.
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_240, 6_000, 60))), 1_000, 10)
}

// The same 5-tuple with a new flowStartSeconds is a new connection,
// not a reset of the old one.
func TestCumulative_ReusedTupleNewStartIsNewConnection(t *testing.T) {
	tr, _ := newTestTracker(0, 0)
	cache := NewTemplateCache()
	parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_060, 9_000, 90)))

	next := cpBase
	next.start = 1_700_000_100
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, next.at(1_700_000_130, 700, 7))), 700, 7)
	if tr.Len() != 2 {
		t.Errorf("tracker entries = %d, want 2", tr.Len())
	}
}

func TestCumulative_DomainsAreSeparate(t *testing.T) {
	tr, _ := newTestTracker(0, 0)
	cache := NewTemplateCache()
	wantFlow(t, parseCP(t, cache, tr, cpPacket(1, 0, cpBase.at(1_700_000_060, 1_000, 10))), 1_000, 10)
	wantFlow(t, parseCP(t, cache, tr, cpPacket(2, 0, cpBase.at(1_700_000_060, 1_000, 10))), 1_000, 10)
}

// A long-lived connection first seen after a restart: its lifetime
// total is prorated to firstSightingWindow, not emitted whole.
func TestCumulative_FirstSightingLongLivedProrated(t *testing.T) {
	tr, _ := newTestTracker(0, 0)
	cache := NewTemplateCache()
	prorated0 := outcome("first_prorated")

	c := cpBase.at(cpBase.start+3_600, 663_462_433_204, 360_000_000) // open an hour
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, c)),
		663_462_433_204*firstSightingWindow/3_600, 360_000_000*firstSightingWindow/3_600)
	if d := outcome("first_prorated") - prorated0; d != 1 {
		t.Errorf("first_prorated += %v, want 1", d)
	}
	// The next update is differenced against the full total, not the
	// prorated one.
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(cpBase.start+3_660, 663_465_884_756, 360_001_000))),
		663_465_884_756-663_462_433_204, 1_000)
}

func TestCumulative_FirstSightingWithinWindowWhole(t *testing.T) {
	tr, _ := newTestTracker(0, 0)
	c := cpBase.at(cpBase.start+firstSightingWindow, 120_000, 100)
	wantFlow(t, parseCP(t, NewTemplateCache(), tr, cpPacket(0, 0, c)), 120_000, 100)
}

func TestProrate_NoOverflow(t *testing.T) {
	const maxU = ^uint64(0)
	if got, want := prorate(maxU, 2*firstSightingWindow), maxU/2; got != want {
		t.Errorf("prorate(max, 2w) = %d, want %d", got, want)
	}
	if got := prorate(1_000, 1_000); got != firstSightingWindow {
		t.Errorf("prorate(1000, 1000) = %d, want %d", got, firstSightingWindow)
	}
}

// An IPFIX exporter that does not name Check Point keeps its rows as
// sent, repeated key or not.
func TestCumulative_OtherExporterUntouched(t *testing.T) {
	tr, _ := newTestTracker(0, 0)
	cache := NewTemplateCache()
	other := cpBase
	other.pen = 9 // Cisco
	for _, upd := range []cpConn{
		other.at(1_700_000_060, 1_000, 10),
		other.at(1_700_000_120, 1_000, 10),
		other.at(1_700_000_180, 3_000, 30),
		other.at(cpBase.start+3_600, 50_000, 500),
	} {
		wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, upd)), upd.bytes, upd.packets)
	}
	if tr.Len() != 0 {
		t.Errorf("tracker entries = %d, want 0 for a non-Check-Point exporter", tr.Len())
	}

	// And a template with no IE 346 at all.
	plain := makeIPFIXTemplateSet(v9Tpl{id: 300, fields: []v9Field{
		{fieldInBytes, 8}, {fieldInPackets, 8}, {fieldProtocol, 1},
		{fieldIPv4SrcAddr, 4}, {fieldIPv4DstAddr, 4}, {fieldFlowStartSeconds, 4},
	}})
	rec := appendU64BE(nil, 777)
	rec = appendU64BE(rec, 7)
	rec = append(rec, 17, 10, 0, 0, 1, 10, 0, 0, 2)
	rec = u32(rec, 1_700_000_000)
	sets := append(plain, makeDataFlowSet(300, rec)...)
	pkt := append(makeIPFIXHeader(len(sets), 1_700_000_100, 1, 0), sets...)
	for i := 0; i < 3; i++ {
		wantFlow(t, parseCP(t, cache, tr, pkt), 777, 7)
	}
	if tr.Len() != 0 {
		t.Errorf("tracker entries = %d, want 0", tr.Len())
	}
}

func TestCumulative_NilTrackerLeavesRecords(t *testing.T) {
	cache := NewTemplateCache()
	for i := 0; i < 2; i++ {
		wantFlow(t, parseCP(t, cache, nil, cpPacket(0, 0, cpBase.at(1_700_000_060, 1_000, 10))), 1_000, 10)
	}
}

func TestCumulative_CapacityEvictsLeastRecentlyUpdated(t *testing.T) {
	tr, clk := newTestTracker(3, time.Hour)
	cache := NewTemplateCache()
	ev0 := testutil.ToFloat64(obs.NetflowCumulativeEvictions.WithLabelValues("capacity"))

	conn := func(i uint16) cpConn {
		c := cpBase
		c.sport = 50000 + i
		return c
	}
	for i := uint16(0); i < 3; i++ {
		parseCP(t, cache, tr, cpPacket(0, 0, conn(i).at(1_700_000_060, 1_000, 10)))
		clk.advance(time.Second)
	}
	// Touch connection 0 so connection 1 is the least recently updated.
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, conn(0).at(1_700_000_070, 1_500, 15))), 500, 5)
	parseCP(t, cache, tr, cpPacket(0, 0, conn(3).at(1_700_000_060, 1_000, 10)))

	if tr.Len() != 3 {
		t.Errorf("tracker entries = %d, want the cap 3", tr.Len())
	}
	if d := testutil.ToFloat64(obs.NetflowCumulativeEvictions.WithLabelValues("capacity")) - ev0; d != 1 {
		t.Errorf("capacity evictions += %v, want 1", d)
	}
	// Connection 1 was forgotten: its next update is a first sighting
	// (young connection, emitted whole).
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, conn(1).at(1_700_000_080, 2_000, 20))), 2_000, 20)
	// Connection 0 is still remembered.
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, conn(0).at(1_700_000_090, 1_600, 16))), 100, 1)
}

func TestCumulative_IdleEviction(t *testing.T) {
	tr, clk := newTestTracker(0, time.Minute)
	cache := NewTemplateCache()
	ev0 := testutil.ToFloat64(obs.NetflowCumulativeEvictions.WithLabelValues("idle"))

	a := cpBase
	b := cpBase
	b.sport++
	parseCP(t, cache, tr, cpPacket(0, 0, a.at(1_700_000_060, 1_000, 10)))
	clk.advance(50 * time.Second)
	parseCP(t, cache, tr, cpPacket(0, 0, b.at(1_700_000_060, 1_000, 10)))
	clk.advance(20 * time.Second) // a idle 70 s, b 20 s
	// Any conversion runs the sweep.
	parseCP(t, cache, tr, cpPacket(0, 0, b.at(1_700_000_080, 1_100, 11)))

	if tr.Len() != 1 {
		t.Errorf("tracker entries = %d, want 1 after the idle sweep", tr.Len())
	}
	if d := testutil.ToFloat64(obs.NetflowCumulativeEvictions.WithLabelValues("idle")) - ev0; d != 1 {
		t.Errorf("idle evictions += %v, want 1", d)
	}
}

// The netflow and ipfix listeners share one tracker. Run under -race.
func TestCumulative_ConcurrentListeners(t *testing.T) {
	tr, _ := newTestTracker(64, time.Hour)
	cache := NewTemplateCache()
	var wg sync.WaitGroup
	totals := make([]uint64, 4)
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			c := cpBase
			c.sport = uint16(40000 + g)
			for i := uint64(1); i <= 200; i++ {
				flows, _, err := ParseV9OrIPFIX(cache, tr,
					cpPacket(0, 0, c.at(c.start+uint32(i), i*100, i)), cpExporter, nil)
				if err != nil {
					t.Error(err)
					return
				}
				for _, f := range flows {
					totals[g] += f.Bytes
				}
			}
		}(g)
	}
	wg.Wait()
	for g, sum := range totals {
		// The deltas of one connection add up to its final total.
		if sum != 200*100 {
			t.Errorf("goroutine %d: summed deltas = %d, want %d", g, sum, 200*100)
		}
	}
}
