package ringtail

import (
	"fmt"
	"math"
	"net/netip"

	"github.com/dlambert-xbp/flowscope/internal/record"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// Matcher is a store.FlowFilter compiled for ring flows. It keeps the
// rules of the SQL the same filter becomes (store's filterTerms): a
// zero field is no condition, a protocol above 255 is ignored, and an
// address matches its IPv4-mapped spelling (the flows table holds
// every address as IPv6).
type Matcher struct {
	exporter, src, dst netip.Addr // invalid = no condition
	srcPort, dstPort   uint16
	proto              uint8
	hasProto           bool
	inIf, outIf        uint32
	srcAS, dstAS       uint32
}

// Compile validates f and returns its Matcher. An address that does
// not parse is an error worded as QueryRecentFlows words it
// ("filter.<key>: ..."), so either source answers the same 400.
func Compile(f store.FlowFilter) (*Matcher, error) {
	m := &Matcher{
		srcPort: f.SrcPort, dstPort: f.DstPort,
		inIf: f.InputIfIndex, outIf: f.OutputIfIndex,
		srcAS: f.SrcAS, dstAS: f.DstAS,
	}
	parse := func(key, raw string, into *netip.Addr) error {
		if raw == "" {
			return nil
		}
		a, err := netip.ParseAddr(raw)
		if err != nil {
			return fmt.Errorf("filter.%s: %w", key, err)
		}
		*into = canon(a)
		return nil
	}
	if err := parse("exporter", f.Exporter, &m.exporter); err != nil {
		return nil, err
	}
	if err := parse("src_addr", f.SrcAddr, &m.src); err != nil {
		return nil, err
	}
	if err := parse("dst_addr", f.DstAddr, &m.dst); err != nil {
		return nil, err
	}
	if f.Proto != 0 && f.Proto <= math.MaxUint8 {
		m.proto, m.hasProto = uint8(f.Proto), true
	}
	return m, nil
}

// Match reports whether a ring flow passes the filter. It is cheap and
// allocation-free: record.Ring.Since runs it under the ring's lock.
func (m *Matcher) Match(f *record.Flow) bool {
	if m.exporter.IsValid() && canon(f.Exporter) != m.exporter {
		return false
	}
	if m.src.IsValid() && canon(f.SrcAddr) != m.src {
		return false
	}
	if m.dst.IsValid() && canon(f.DstAddr) != m.dst {
		return false
	}
	if m.srcPort != 0 && f.SrcPort != m.srcPort {
		return false
	}
	if m.dstPort != 0 && f.DstPort != m.dstPort {
		return false
	}
	if m.hasProto && f.Proto != m.proto {
		return false
	}
	if m.inIf != 0 && f.InputIfIndex != m.inIf {
		return false
	}
	if m.outIf != 0 && f.OutputIfIndex != m.outIf {
		return false
	}
	if m.srcAS != 0 && f.SrcAS != m.srcAS {
		return false
	}
	if m.dstAS != 0 && f.DstAS != m.dstAS {
		return false
	}
	return true
}
