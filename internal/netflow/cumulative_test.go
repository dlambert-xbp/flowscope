package netflow

import (
	"net/netip"
	"runtime"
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
	flags          uint8 // tcpControlBits; 0 = 0x18 (PSH ACK)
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
	flags := c.flags
	if flags == 0 {
		flags = 0x18
	}
	r = append(r, flags) // tcpControlBits
	r = u32(r, 0)        // 501
	r = u32(r, 0)        // 502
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

// newTestTracker remembers every connection (MinBytes 0) unless a test
// says otherwise.
func newTestTracker(maxEntries int, period time.Duration) (*CumulativeTracker, *fakeClock) {
	tr := NewCumulativeTracker(CumulativeOptions{MaxEntries: maxEntries, Period: period})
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

func evictions(reason string) float64 {
	return testutil.ToFloat64(obs.NetflowCumulativeEvictions.WithLabelValues(reason))
}

func TestCumulative_SmallUntracked(t *testing.T) {
	tr := NewCumulativeTracker(CumulativeOptions{MinBytes: DefaultCumulativeMinBytes})
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	tr.now = clk.now
	cache := NewTemplateCache()
	small0 := outcome("small_untracked")

	// Under 16 KiB and not remembered: emitted whole, not stored, also
	// when re-reported (the bounded overcount the design accepts).
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_030, 4_000, 8))), 4_000, 8)
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_060, 6_000, 12))), 6_000, 12)
	if tr.Len() != 0 {
		t.Errorf("entries = %d, want 0 for small connections", tr.Len())
	}
	if d := outcome("small_untracked") - small0; d != 2 {
		t.Errorf("small_untracked += %v, want 2", d)
	}
	// Grows past the threshold: remembered from here on and differenced
	// even if a later total were small again.
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_090, 20_000, 40))), 20_000, 40)
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_100, 20_100, 41))), 100, 1)
	if tr.Len() != 1 {
		t.Errorf("entries = %d, want 1", tr.Len())
	}
}

func TestCumulative_ClosedTCPForgotten(t *testing.T) {
	for _, flag := range []uint8{tcpFlagFIN | 0x10, tcpFlagRST} {
		tr, _ := newTestTracker(0, 0)
		cache := NewTemplateCache()
		closed0 := evictions("closed")

		parseCP(t, cache, tr, cpPacket(0, 0, cpBase.at(1_700_000_060, 1_000, 10)))
		fin := cpBase.at(1_700_000_120, 1_500, 15)
		fin.flags = flag
		wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, fin)), 500, 5)
		if tr.Len() != 0 {
			t.Errorf("flags %#x: entries = %d, want 0 after the last report", flag, tr.Len())
		}
		if d := evictions("closed") - closed0; d != 1 {
			t.Errorf("flags %#x: closed evictions += %v, want 1", flag, d)
		}
		// A closed connection seen for the first time is not stored.
		other := cpBase
		other.sport++
		other = other.at(1_700_000_060, 900, 9)
		other.flags = flag
		wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, other)), 900, 9)
		if tr.Len() != 0 {
			t.Errorf("flags %#x: entries = %d, want 0", flag, tr.Len())
		}
	}
	// UDP has no flags to end it: kept.
	tr, _ := newTestTracker(0, 0)
	udp := cpBase
	udp.proto = 17
	udp.flags = tcpFlagFIN
	parseCP(t, NewTemplateCache(), tr, cpPacket(0, 0, udp.at(1_700_000_060, 1_000, 10)))
	if tr.Len() != 1 {
		t.Errorf("udp entries = %d, want 1", tr.Len())
	}
}

// A long-lived connection re-reported every 10 minutes is always found:
// an entry lives one to two rotation periods after its last update.
func TestCumulative_RotationKeepsTenMinuteReReport(t *testing.T) {
	tr, clk := newTestTracker(0, 12*time.Minute)
	cache := NewTemplateCache()
	idle0 := evictions("idle")

	long := cpBase
	short := cpBase
	short.sport++
	end := cpBase.start + 60
	parseCP(t, cache, tr, cpPacket(0, 0, long.at(end, 1_000_000, 1_000)))
	parseCP(t, cache, tr, cpPacket(0, 0, short.at(end, 50_000, 50)))
	total := uint64(1_000_000)
	for i := 1; i <= 6; i++ { // an hour of re-reports
		clk.advance(10 * time.Minute)
		end += 600
		total += 600_000
		wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, long.at(end, total, uint64(1_000+i*600)))), 600_000, 600)
	}
	if tr.Len() != 1 {
		t.Errorf("entries = %d, want 1 (the one-off connection rotated out)", tr.Len())
	}
	if d := evictions("idle") - idle0; d != 1 {
		t.Errorf("idle evictions += %v, want 1", d)
	}
}

// A first sighting is prorated only when the connection is older than
// the tracker's memory; a connection that began after the memory did is
// new (or its earlier reports were small) and is emitted whole, however
// long it has run.
func TestCumulative_FirstSightingByAgeNotWarmUp(t *testing.T) {
	tr, clk := newTestTracker(0, 30*time.Minute)
	cache := NewTemplateCache()
	t0 := uint32(clk.now().Unix())

	// Something starts the tracker's memory at t0.
	starter := cpBase
	starter.sport = 1
	parseCP(t, cache, tr, cpPacket(0, t0, starter.at(t0, 100, 1)))

	// 12 minutes later (just past any fixed warm-up): a 30-day-old
	// connection's first report since the restart. Measured live: its
	// 663 GB lifetime total must not land in one row.
	clk.advance(12 * time.Minute)
	now := t0 + 720
	old := cpBase
	old.start = now - 30*86_400
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, now, old.at(now, 663_462_433_204, 360_000_000))),
		prorate(663_462_433_204, 30*86_400), prorate(360_000_000, 30*86_400))

	// 30 minutes in: a connection that started 10 minutes after the
	// tracker did and ran 20 minutes is new — whole, though long.
	clk.advance(18 * time.Minute)
	now = t0 + 1_800
	fresh := cpBase
	fresh.sport++
	fresh.start = t0 + 600
	first0 := outcome("first")
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, now, fresh.at(now, 3_600_000, 3_600))), 3_600_000, 3_600)
	if d := outcome("first") - first0; d != 1 {
		t.Errorf("first += %v, want 1", d)
	}
}

// The comparison uses each clock for its own side, so an exporter whose
// clock is an hour ahead of ours is judged the same way.
func TestCumulative_FirstSightingExporterClockSkew(t *testing.T) {
	tr, clk := newTestTracker(0, 30*time.Minute)
	cache := NewTemplateCache()
	e0 := uint32(clk.now().Unix()) + 3_600 // exporter clock, an hour ahead

	starter := cpBase
	starter.sport = 1
	parseCP(t, cache, tr, cpPacket(0, e0, starter.at(e0, 100, 1)))

	clk.advance(20 * time.Minute)
	e := e0 + 1_200
	young := cpBase
	young.start = e - 600 // began after our memory did
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, e, young.at(e, 600_000, 600))), 600_000, 600)

	old := cpBase
	old.sport++
	old.start = e - 3_600 // began 40 minutes before our memory did
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, e, old.at(e, 3_600_000, 3_600))), 120_000, 120)
}

// Reaching MaxEntries rotates early, counts prev as capacity
// evictions and restarts the tracker's memory.
func TestCumulative_CapacityRotationRestartsMemory(t *testing.T) {
	tr, clk := newTestTracker(4, 12*time.Minute)
	cache := NewTemplateCache()
	cap0 := evictions("capacity")

	conn := func(i uint16) cpConn {
		c := cpBase
		c.sport = 50000 + i
		return c
	}
	// Two in the first generation, then a normal rotation puts them in
	// prev.
	parseCP(t, cache, tr, cpPacket(0, 0, conn(0).at(cpBase.start+60, 1_000, 10)))
	parseCP(t, cache, tr, cpPacket(0, 0, conn(1).at(cpBase.start+60, 1_000, 10)))
	clk.advance(13 * time.Minute)
	parseCP(t, cache, tr, cpPacket(0, 0, conn(2).at(cpBase.start+60, 1_000, 10)))
	parseCP(t, cache, tr, cpPacket(0, 0, conn(3).at(cpBase.start+60, 1_000, 10)))
	if tr.Len() != 4 {
		t.Fatalf("entries = %d, want 4", tr.Len())
	}
	// A connection that began after the memory did is whole, though
	// longer than the window.
	c4 := conn(4)
	c4.start = cpBase.start + 600
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, c4.at(cpBase.start+780, 3_600_000, 3_600))), 3_600_000, 3_600)
	// That insert hit the cap: prev (conn 0, 1) dropped.
	if d := evictions("capacity") - cap0; d != 2 {
		t.Errorf("capacity evictions += %v, want 2", d)
	}
	if tr.Len() != 3 {
		t.Errorf("entries = %d, want 3 (conn 2, 3 in prev, conn 4 in cur)", tr.Len())
	}
	// Memory restarted at the rotation: conn 0 comes back with its
	// lifetime total and is prorated instead of being emitted whole.
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, conn(0).at(cpBase.start+3_600, 3_600_000, 3_600))), 120_000, 120)
	// conn 2 survived in prev and is still differenced.
	wantFlow(t, parseCP(t, cache, tr, cpPacket(0, 0, conn(2).at(cpBase.start+120, 1_500, 15))), 500, 5)
}

// TestCumulative_MemoryPerEntry measures the heap one remembered
// connection costs; the figure is quoted on DefaultCumulativeMaxEntries.
func TestCumulative_MemoryPerEntry(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates ~100 MB")
	}
	const n = 1_000_000
	tr := NewCumulativeTracker(CumulativeOptions{MaxEntries: 2 * n})
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	now := time.Unix(1_700_000_000, 0)
	tr.mu.Lock()
	for i := uint64(0); i < n; i++ {
		tr.insertLocked(i*0x9E3779B97F4A7C15, cumVal{bytes: i, packets: i, endSec: uint32(i)}, now)
	}
	tr.mu.Unlock()
	runtime.GC()
	runtime.ReadMemStats(&after)
	per := float64(after.HeapAlloc-before.HeapAlloc) / n
	t.Logf("%.1f bytes per entry at %d entries", per, n)
	if per > 120 {
		t.Errorf("%.1f bytes per entry, want ≤ 120 (update the comment on DefaultCumulativeMaxEntries)", per)
	}
	runtime.KeepAlive(tr)
}
