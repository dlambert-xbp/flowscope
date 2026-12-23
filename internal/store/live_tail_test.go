package store

import (
	"net/url"
	"testing"
)

func TestParseFlowFilter_RoundTrip(t *testing.T) {
	f := FlowFilter{
		Exporter: "10.0.0.1", SrcAddr: "192.0.2.1", DstAddr: "2001:db8::1",
		SrcPort: 1, DstPort: 443, Proto: 6,
		InputIfIndex: 7, OutputIfIndex: 8, SrcAS: 65001, DstAS: 4200000000,
	}
	if got := ParseFlowFilter(f.Values()); got != f {
		t.Fatalf("round trip: %+v, want %+v", got, f)
	}
	if got := (FlowFilter{}).Values(); len(got) != 0 {
		t.Fatalf("zero filter: %v", got)
	}
	// Numbers that do not parse are left unset; addresses are kept for
	// the caller to validate.
	got := ParseFlowFilter(url.Values{"dst_port": {"70000"}, "proto": {"x"}, "src_as": {"-1"}, "exporter": {"bad"}})
	if got != (FlowFilter{Exporter: "bad"}) {
		t.Fatalf("bad numbers: %+v", got)
	}
}
