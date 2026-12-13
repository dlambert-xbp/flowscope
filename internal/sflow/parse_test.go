package sflow

import (
	"encoding/binary"
	"net/netip"
	"runtime"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/record"
)

// builder assembles synthetic sFlow v5 datagrams for parser tests.
// All offsets and lengths mirror the real wire layout.
type builder struct {
	hdr     []byte
	samples []byte
	count   uint32
}

func newBuilder(agent netip.Addr) *builder {
	b := &builder{}
	hdr := make([]byte, 0, 28)
	hdr = appendU32(hdr, sflowVersion)
	if agent.Is4() {
		hdr = appendU32(hdr, 1) // ip type IPv4
		a := agent.As4()
		hdr = append(hdr, a[:]...)
	} else {
		hdr = appendU32(hdr, 2) // ip type IPv6
		a := agent.As16()
		hdr = append(hdr, a[:]...)
	}
	hdr = appendU32(hdr, 0)    // sub agent
	hdr = appendU32(hdr, 1)    // sequence
	hdr = appendU32(hdr, 1000) // sysUpTime ms
	b.hdr = hdr
	return b
}

func (b *builder) addSample(format uint32, body []byte) *builder {
	b.samples = appendU32(b.samples, format)
	b.samples = appendU32(b.samples, uint32(len(body)))
	b.samples = append(b.samples, body...)
	b.count++
	return b
}

func (b *builder) build() []byte {
	out := append([]byte{}, b.hdr...)
	out = appendU32(out, b.count)
	out = append(out, b.samples...)
	return out
}

func appendU32(b []byte, v uint32) []byte {
	var x [4]byte
	binary.BigEndian.PutUint32(x[:], v)
	return append(b, x[:]...)
}
func appendU64(b []byte, v uint64) []byte {
	var x [8]byte
	binary.BigEndian.PutUint64(x[:], v)
	return append(b, x[:]...)
}

// makeIPv4TCPHeader builds a synthetic Ethernet + IPv4 + TCP header
// (60 bytes total: 14 eth + 20 ip + 20 tcp + 6 unused) matching the
// real on-wire layout. Used as the raw_packet_header payload.
func makeIPv4TCPHeader(srcIP, dstIP netip.Addr, srcPort, dstPort uint16, tcpFlags byte) []byte {
	hdr := make([]byte, 0, 60)
	// dst MAC (6) + src MAC (6) + ethertype (2)
	hdr = append(hdr,
		0xaa, 0xbb, 0xcc, 0x00, 0x00, 0x01,
		0xaa, 0xbb, 0xcc, 0x00, 0x00, 0x02,
	)
	hdr = append(hdr, 0x08, 0x00) // IPv4
	// IPv4: version+IHL=0x45, tos=0, total length=40, id=0, flags+frag=0,
	// ttl=64, proto=6 (TCP), checksum=0, src, dst
	ip := []byte{
		0x45, 0x00, 0, 40, 0, 0, 0, 0, 64, 6, 0, 0,
	}
	srcB := srcIP.As4()
	dstB := dstIP.As4()
	ip = append(ip, srcB[:]...)
	ip = append(ip, dstB[:]...)
	hdr = append(hdr, ip...)
	// TCP: srcPort, dstPort, seq, ack, dataOff+flags, window, csum, urg
	tcp := make([]byte, 20)
	binary.BigEndian.PutUint16(tcp[0:2], srcPort)
	binary.BigEndian.PutUint16(tcp[2:4], dstPort)
	tcp[12] = 0x50 // dataOffset = 5 (20 bytes)
	tcp[13] = tcpFlags
	hdr = append(hdr, tcp...)
	return hdr
}

func makeIPv4UDPHeader(srcIP, dstIP netip.Addr, srcPort, dstPort uint16) []byte {
	hdr := make([]byte, 0, 42)
	hdr = append(hdr,
		0xaa, 0xbb, 0xcc, 0x00, 0x00, 0x01,
		0xaa, 0xbb, 0xcc, 0x00, 0x00, 0x02,
	)
	hdr = append(hdr, 0x08, 0x00)
	ip := []byte{
		0x45, 0x00, 0, 28, 0, 0, 0, 0, 64, 17, 0, 0,
	}
	srcB := srcIP.As4()
	dstB := dstIP.As4()
	ip = append(ip, srcB[:]...)
	ip = append(ip, dstB[:]...)
	hdr = append(hdr, ip...)
	udp := make([]byte, 8)
	binary.BigEndian.PutUint16(udp[0:2], srcPort)
	binary.BigEndian.PutUint16(udp[2:4], dstPort)
	hdr = append(hdr, udp...)
	return hdr
}

// makeFlowSampleBody composes one non-expanded flow_sample body with a
// single raw_packet_header record holding the supplied L2/L3/L4 bytes,
// from an exporter that does not sample (sampling_rate 1).
func makeFlowSampleBody(inIf, outIf, frameLen uint32, header []byte) []byte {
	return makeSampledFlowBody(false, 1, inIf, outIf, frameLen, header)
}

// makeSampledFlowBody composes one flow_sample body (expanded or not)
// with the given sampling rate and a single raw_packet_header record.
func makeSampledFlowBody(expanded bool, rate, inIf, outIf, frameLen uint32, header []byte) []byte {
	body := make([]byte, 0, 64+len(header))
	body = appendU32(body, 1) // sequence
	if expanded {
		body = appendU32(body, 0) // ds_class
		body = appendU32(body, 7) // ds_index
	} else {
		body = appendU32(body, 0) // source_id
	}
	body = appendU32(body, rate) // sampling_rate
	body = appendU32(body, 0)    // sample_pool
	body = appendU32(body, 0)    // drops
	if expanded {
		body = appendU32(body, 0)     // input format
		body = appendU32(body, inIf)  // input value
		body = appendU32(body, 0)     // output format
		body = appendU32(body, outIf) // output value
	} else {
		body = appendU32(body, inIf)  // input
		body = appendU32(body, outIf) // output
	}
	body = appendU32(body, 1) // num_records

	// one raw_packet_header record
	rec := make([]byte, 0, 16+len(header))
	rec = appendU32(rec, 1)               // protocol = ETHERNET
	rec = appendU32(rec, frameLen)        // frame_length
	rec = appendU32(rec, 0)               // stripped
	rec = appendU32(rec, uint32(len(header))) // header_length
	rec = append(rec, header...)
	body = appendU32(body, flowRecordRawPacketHeader) // record type
	body = appendU32(body, uint32(len(rec)))          // record length
	body = append(body, rec...)
	return body
}

// makeIfCountersBody composes one non-expanded counters_sample body
// with a single if_counters record.
func makeIfCountersBody(ifIndex uint32, inO, outO uint64, inP, outP, inE, outE, inD, outD uint32) []byte {
	body := make([]byte, 0, 24+88)
	body = appendU32(body, 1) // sequence
	body = appendU32(body, 0) // source_id
	body = appendU32(body, 1) // num_records

	rec := make([]byte, 0, 88)
	rec = appendU32(rec, ifIndex)
	rec = appendU32(rec, 6)        // ifType
	rec = appendU64(rec, 10_000_000_000) // 10G
	rec = appendU32(rec, 1)        // ifDirection
	rec = appendU32(rec, 3)        // ifStatus = up
	rec = appendU64(rec, inO)
	rec = appendU32(rec, inP) // ifInUcast
	rec = appendU32(rec, 0)   // ifInMulticast
	rec = appendU32(rec, 0)   // ifInBroadcast
	rec = appendU32(rec, inD) // ifInDiscards
	rec = appendU32(rec, inE) // ifInErrors
	rec = appendU32(rec, 0)   // ifInUnknownProtos
	rec = appendU64(rec, outO)
	rec = appendU32(rec, outP) // ifOutUcast
	rec = appendU32(rec, 0)
	rec = appendU32(rec, 0)
	rec = appendU32(rec, outD)
	rec = appendU32(rec, outE)
	rec = appendU32(rec, 0) // ifPromiscuousMode

	body = appendU32(body, counterRecordIfCounters)
	body = appendU32(body, uint32(len(rec)))
	body = append(body, rec...)
	return body
}

func TestParse_FlowSample_TCP(t *testing.T) {
	agent := netip.MustParseAddr("10.2.0.11")
	src := netip.MustParseAddr("10.4.7.21")
	dst := netip.MustParseAddr("10.8.4.130")

	hdr := makeIPv4TCPHeader(src, dst, 51422, 443, 0x18)
	pkt := newBuilder(agent).
		addSample(formatFlowSample, makeFlowSampleBody(2, 4, 1500, hdr)).
		build()

	flows, counters, err := Parse(pkt, netip.MustParseAddr("1.2.3.4"), nil, nil)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(flows) != 1 {
		t.Fatalf("len(flows) = %d, want 1", len(flows))
	}
	if len(counters) != 0 {
		t.Errorf("len(counters) = %d, want 0", len(counters))
	}
	f := flows[0]
	if f.Exporter != agent {
		t.Errorf("Exporter = %v, want agent %v", f.Exporter, agent)
	}
	if f.SrcAddr.String() != "10.4.7.21" {
		t.Errorf("SrcAddr = %v", f.SrcAddr)
	}
	if f.DstAddr.String() != "10.8.4.130" {
		t.Errorf("DstAddr = %v", f.DstAddr)
	}
	if f.SrcPort != 51422 || f.DstPort != 443 {
		t.Errorf("ports = (%d,%d)", f.SrcPort, f.DstPort)
	}
	if f.Proto != 6 {
		t.Errorf("Proto = %d, want 6", f.Proto)
	}
	if f.TCPFlags != 0x18 {
		t.Errorf("TCPFlags = %#x", f.TCPFlags)
	}
	if f.Bytes != 1500 {
		t.Errorf("Bytes = %d", f.Bytes)
	}
	if f.Packets != 1 {
		t.Errorf("Packets = %d", f.Packets)
	}
	if f.SamplingRate != 1 {
		t.Errorf("SamplingRate = %d, want 1", f.SamplingRate)
	}
	if f.InputIfIndex != 2 || f.OutputIfIndex != 4 {
		t.Errorf("ifIndex = (%d,%d)", f.InputIfIndex, f.OutputIfIndex)
	}
	if f.Source != record.SourceSFlowV5 {
		t.Errorf("Source = %v", f.Source)
	}
}

func TestParse_FlowSample_UDP(t *testing.T) {
	agent := netip.MustParseAddr("10.2.0.11")
	src := netip.MustParseAddr("10.4.7.21")
	dst := netip.MustParseAddr("8.8.8.8")

	hdr := makeIPv4UDPHeader(src, dst, 35211, 53)
	pkt := newBuilder(agent).
		addSample(formatFlowSample, makeFlowSampleBody(2, 4, 412, hdr)).
		build()

	flows, _, err := Parse(pkt, netip.MustParseAddr("1.2.3.4"), nil, nil)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(flows) != 1 {
		t.Fatalf("len = %d", len(flows))
	}
	if flows[0].Proto != 17 || flows[0].DstPort != 53 {
		t.Errorf("UDP/53 not decoded: %+v", flows[0])
	}
}

// TestParse_FlowSample_ScalesBySamplingRate: one sampled frame stands
// for sampling_rate frames on the wire, so Bytes and Packets are the
// frame multiplied by the rate, in both sample layouts and for both IP
// versions. A rate of 0 is not valid and is read as "does not sample".
func TestParse_FlowSample_ScalesBySamplingRate(t *testing.T) {
	agent := netip.MustParseAddr("192.0.2.11")
	v4 := makeIPv4TCPHeader(netip.MustParseAddr("198.51.100.21"), netip.MustParseAddr("203.0.113.130"), 51422, 443, 0x18)
	v6 := makeIPv6UDPHeader(netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("2001:db8::2"), 35211, 53)

	cases := []struct {
		name        string
		expanded    bool
		rate        uint32
		frameLen    uint32
		header      []byte
		wantBytes   uint64
		wantPackets uint64
		wantRate    uint32
	}{
		{"compact 1 in 1024", false, 1024, 1500, v4, 1_536_000, 1024, 1024},
		{"expanded 1 in 512", true, 512, 9000, v4, 4_608_000, 512, 512},
		{"compact IPv6 1 in 16384", false, 16384, 90, v6, 1_474_560, 16384, 16384},
		{"expanded IPv6 1 in 2000", true, 2000, 1280, v6, 2_560_000, 2000, 2000},
		{"unsampled", false, 1, 1500, v4, 1500, 1, 1},
		{"rate 0 read as unsampled", false, 0, 1500, v4, 1500, 1, 1},
		{"expanded rate 0 read as unsampled", true, 0, 64, v4, 64, 1, 1},
		// The largest frame the wire can carry at the largest rate
		// accepted must not wrap.
		{"largest frame at the rate ceiling", true, MaxSamplingRate, 0xFFFFFFFF, v4, 0xFFFFFFFF << 24, MaxSamplingRate, MaxSamplingRate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			format := uint32(formatFlowSample)
			if tc.expanded {
				format = formatFlowSampleExpanded
			}
			pkt := newBuilder(agent).
				addSample(format, makeSampledFlowBody(tc.expanded, tc.rate, 2, 4, tc.frameLen, tc.header)).
				build()
			flows, _, err := Parse(pkt, netip.MustParseAddr("192.0.2.99"), nil, nil)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if len(flows) != 1 {
				t.Fatalf("len(flows) = %d, want 1", len(flows))
			}
			f := flows[0]
			if f.Bytes != tc.wantBytes {
				t.Errorf("Bytes = %d, want %d", f.Bytes, tc.wantBytes)
			}
			if f.Packets != tc.wantPackets {
				t.Errorf("Packets = %d, want %d", f.Packets, tc.wantPackets)
			}
			if f.SamplingRate != tc.wantRate {
				t.Errorf("SamplingRate = %d, want %d", f.SamplingRate, tc.wantRate)
			}
			if f.InputIfIndex != 2 || f.OutputIfIndex != 4 {
				t.Errorf("ifIndex = (%d,%d), want (2,4)", f.InputIfIndex, f.OutputIfIndex)
			}
		})
	}
}

// TestParse_FlowSamples_EachScaledByItsOwnRate: the rate belongs to the
// sample, not the datagram — one exporter can sample its ports at
// different rates and pack both into one datagram.
func TestParse_FlowSamples_EachScaledByItsOwnRate(t *testing.T) {
	agent := netip.MustParseAddr("192.0.2.11")
	hdr := makeIPv4TCPHeader(netip.MustParseAddr("198.51.100.21"), netip.MustParseAddr("203.0.113.130"), 51422, 443, 0x10)
	pkt := newBuilder(agent).
		addSample(formatFlowSample, makeSampledFlowBody(false, 100, 1, 2, 1000, hdr)).
		addSample(formatFlowSampleExpanded, makeSampledFlowBody(true, 4000, 3, 4, 500, hdr)).
		build()
	flows, _, err := Parse(pkt, netip.MustParseAddr("192.0.2.99"), nil, nil)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(flows) != 2 {
		t.Fatalf("len(flows) = %d, want 2", len(flows))
	}
	if flows[0].Bytes != 100_000 || flows[0].Packets != 100 || flows[0].SamplingRate != 100 {
		t.Errorf("first sample = %d bytes / %d packets / rate %d, want 100000 / 100 / 100",
			flows[0].Bytes, flows[0].Packets, flows[0].SamplingRate)
	}
	if flows[1].Bytes != 2_000_000 || flows[1].Packets != 4000 || flows[1].SamplingRate != 4000 {
		t.Errorf("second sample = %d bytes / %d packets / rate %d, want 2000000 / 4000 / 4000",
			flows[1].Bytes, flows[1].Packets, flows[1].SamplingRate)
	}
}

// TestParse_FlowSample_ImplausibleRateDroppedAndCounted: a sample whose
// rate is above MaxSamplingRate is dropped, never scaled, and counted
// in flowscope_parse_errors_total; the other samples in the datagram
// are still decoded.
func TestParse_FlowSample_ImplausibleRateDroppedAndCounted(t *testing.T) {
	agent := netip.MustParseAddr("192.0.2.11")
	hdr := makeIPv4TCPHeader(netip.MustParseAddr("198.51.100.21"), netip.MustParseAddr("203.0.113.130"), 51422, 443, 0x10)
	counter := obs.ParseErrorsTotal.WithLabelValues("sflow.v5", "bad_sampling_rate")
	before := testutil.ToFloat64(counter)

	pkt := newBuilder(agent).
		addSample(formatFlowSample, makeSampledFlowBody(false, MaxSamplingRate+1, 1, 2, 1500, hdr)).
		addSample(formatFlowSampleExpanded, makeSampledFlowBody(true, 0xFFFFFFFF, 1, 2, 1500, hdr)).
		addSample(formatFlowSample, makeSampledFlowBody(false, 1024, 3, 4, 1000, hdr)).
		build()
	flows, _, err := Parse(pkt, netip.MustParseAddr("192.0.2.99"), nil, nil)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(flows) != 1 {
		t.Fatalf("len(flows) = %d, want 1 (only the sample with a plausible rate)", len(flows))
	}
	if flows[0].Bytes != 1_024_000 || flows[0].SamplingRate != 1024 {
		t.Errorf("kept sample = %d bytes at rate %d, want 1024000 at 1024", flows[0].Bytes, flows[0].SamplingRate)
	}
	if got := testutil.ToFloat64(counter) - before; got != 2 {
		t.Errorf("bad_sampling_rate counter moved by %v, want 2", got)
	}
}

// makeIPv6UDPHeader returns Ethernet + IPv6 + UDP header bytes.
func makeIPv6UDPHeader(srcIP, dstIP netip.Addr, srcPort, dstPort uint16) []byte {
	hdr := make([]byte, 0, 14+40+8)
	hdr = append(hdr, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11) // dst + src MAC
	hdr = append(hdr, 0x86, 0xDD)                           // etherType IPv6
	ip := make([]byte, 40)
	ip[0] = 0x60 // version 6
	ip[6] = 17   // next header = UDP
	ip[7] = 64   // hop limit
	s, d := srcIP.As16(), dstIP.As16()
	copy(ip[8:24], s[:])
	copy(ip[24:40], d[:])
	hdr = append(hdr, ip...)
	udp := make([]byte, 8)
	binary.BigEndian.PutUint16(udp[0:2], srcPort)
	binary.BigEndian.PutUint16(udp[2:4], dstPort)
	hdr = append(hdr, udp...)
	return hdr
}

func TestParse_AgentZeroFallsBackToUDPSource(t *testing.T) {
	agent := netip.MustParseAddr("0.0.0.0")
	src := netip.MustParseAddr("10.4.7.21")
	dst := netip.MustParseAddr("10.8.4.130")
	udpSource := netip.MustParseAddr("172.16.0.99")

	hdr := makeIPv4TCPHeader(src, dst, 1, 80, 0)
	pkt := newBuilder(agent).
		addSample(formatFlowSample, makeFlowSampleBody(1, 1, 64, hdr)).
		build()

	flows, _, err := Parse(pkt, udpSource, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if flows[0].Exporter != udpSource {
		t.Errorf("Exporter = %v, want UDP source %v (agent was 0.0.0.0)", flows[0].Exporter, udpSource)
	}
}

func TestParse_CountersSample_IfCounters(t *testing.T) {
	agent := netip.MustParseAddr("10.2.0.11")
	pkt := newBuilder(agent).
		addSample(formatCountersSample, makeIfCountersBody(7,
			1_000_000, 2_000_000,
			100, 200, 1, 2, 3, 4,
		)).
		build()

	_, counters, err := Parse(pkt, netip.MustParseAddr("1.2.3.4"), nil, nil)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(counters) != 1 {
		t.Fatalf("len(counters) = %d, want 1", len(counters))
	}
	c := counters[0]
	if c.Exporter != agent {
		t.Errorf("Exporter = %v", c.Exporter)
	}
	if c.IfIndex != 7 {
		t.Errorf("IfIndex = %d", c.IfIndex)
	}
	if c.InOctets != 1_000_000 || c.OutOctets != 2_000_000 {
		t.Errorf("octets = (%d,%d)", c.InOctets, c.OutOctets)
	}
	if c.InErrors != 1 || c.OutErrors != 2 || c.InDiscards != 3 || c.OutDiscards != 4 {
		t.Errorf("err/disc = (%d,%d,%d,%d)", c.InErrors, c.OutErrors, c.InDiscards, c.OutDiscards)
	}
	if c.InPackets != 100 || c.OutPackets != 200 {
		t.Errorf("packets = (%d,%d)", c.InPackets, c.OutPackets)
	}
	if c.Source != record.SourceSFlowV5 {
		t.Errorf("Source = %v", c.Source)
	}
}

func TestParse_MixedSamplesInOneDatagram(t *testing.T) {
	agent := netip.MustParseAddr("10.2.0.11")
	src := netip.MustParseAddr("10.4.7.21")
	dst := netip.MustParseAddr("10.8.4.130")
	flowHdr := makeIPv4TCPHeader(src, dst, 51422, 443, 0x18)

	pkt := newBuilder(agent).
		addSample(formatFlowSample, makeFlowSampleBody(2, 4, 1500, flowHdr)).
		addSample(formatCountersSample, makeIfCountersBody(2,
			500_000, 750_000, 50, 75, 0, 0, 0, 0,
		)).
		addSample(formatFlowSample, makeFlowSampleBody(2, 4, 1500, flowHdr)).
		build()

	flows, counters, err := Parse(pkt, netip.MustParseAddr("1.2.3.4"), nil, nil)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(flows) != 2 {
		t.Errorf("len(flows) = %d, want 2", len(flows))
	}
	if len(counters) != 1 {
		t.Errorf("len(counters) = %d, want 1", len(counters))
	}
}

func TestParse_BadVersion(t *testing.T) {
	buf := make([]byte, 28)
	binary.BigEndian.PutUint32(buf[0:4], 4) // not v5
	_, _, err := Parse(buf, netip.MustParseAddr("1.2.3.4"), nil, nil)
	if err != ErrBadVersion {
		t.Errorf("err = %v, want ErrBadVersion", err)
	}
}

func TestParse_ShortPacket(t *testing.T) {
	_, _, err := Parse(make([]byte, 10), netip.MustParseAddr("1.2.3.4"), nil, nil)
	if err != ErrShortPacket {
		t.Errorf("err = %v, want ErrShortPacket", err)
	}
}

func TestParse_AppendsToExistingSlices(t *testing.T) {
	agent := netip.MustParseAddr("10.2.0.11")
	hdr := makeIPv4TCPHeader(
		netip.MustParseAddr("10.0.0.1"),
		netip.MustParseAddr("10.0.0.2"),
		1234, 80, 0,
	)
	pkt := newBuilder(agent).
		addSample(formatFlowSample, makeFlowSampleBody(1, 1, 64, hdr)).
		build()

	flows := []record.Flow{{Bytes: 9999}}
	counters := []record.CounterSample{{IfIndex: 999}}
	flows, counters, err := Parse(pkt, netip.MustParseAddr("1.2.3.4"), flows, counters)
	if err != nil {
		t.Fatal(err)
	}
	if len(flows) != 2 {
		t.Errorf("len(flows) = %d, want 2 (existing + parsed)", len(flows))
	}
	if flows[0].Bytes != 9999 {
		t.Errorf("existing flow modified: %v", flows[0])
	}
	if len(counters) != 1 || counters[0].IfIndex != 999 {
		t.Errorf("counters slice mutated: %v", counters)
	}
}

// A counters_sample claiming 0xFFFFFFFF records in a 12-byte body must
// fail fast with ErrTruncated, not size an allocation from the wire
// count. Pre-fix this requested ~0.5 TB and aborted the process.
func TestParse_CountersSample_HugeRecordCountDoesNotAllocate(t *testing.T) {
	var body []byte
	body = appendU32(body, 1)          // sequence
	body = appendU32(body, 7)          // source_id
	body = appendU32(body, 0xFFFFFFFF) // num_records (hostile)
	pkt := newBuilder(netip.MustParseAddr("10.2.0.11")).
		addSample(formatCountersSample, body).
		build()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, counters, _ := Parse(pkt, netip.MustParseAddr("1.2.3.4"), nil, nil)
	runtime.ReadMemStats(&after)
	if len(counters) != 0 {
		t.Errorf("len(counters) = %d, want 0", len(counters))
	}
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 1<<20 {
		t.Errorf("Parse allocated %d bytes for a hostile 48-byte datagram; want < 1 MiB", grew)
	}
}
