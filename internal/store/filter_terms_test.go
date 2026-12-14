package store

import (
	"net"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"
)

func ip16(s string) net.IP { return toIPv6(netip.MustParseAddr(s)) }

// Each filter key yields its own "column = ?" term and bound arg, and
// the column carries the qualifier it was asked for.
func TestFilterTerms_EachKey(t *testing.T) {
	cases := []struct {
		name   string
		filter FlowFilter
		column string
		arg    any
	}{
		{"exporter", FlowFilter{Exporter: "192.0.2.10"}, "exporter", ip16("192.0.2.10")},
		{"src_addr", FlowFilter{SrcAddr: "198.51.100.7"}, "src_addr", ip16("198.51.100.7")},
		{"dst_addr v6", FlowFilter{DstAddr: "2001:db8::1"}, "dst_addr", ip16("2001:db8::1")},
		{"src_port", FlowFilter{SrcPort: 51000}, "src_port", uint16(51000)},
		{"dst_port", FlowFilter{DstPort: 443}, "dst_port", uint16(443)},
		{"proto", FlowFilter{Proto: 6}, "proto", uint8(6)},
		{"input_ifindex", FlowFilter{InputIfIndex: 1001000}, "input_ifindex", uint32(1001000)},
		{"output_ifindex", FlowFilter{OutputIfIndex: 7}, "output_ifindex", uint32(7)},
		{"src_as", FlowFilter{SrcAS: 64500}, "src_as", uint32(64500)},
		{"dst_as", FlowFilter{DstAS: 64501}, "dst_as", uint32(64501)},
	}
	for _, c := range cases {
		for _, qualifier := range []string{"", "f."} {
			terms, args, err := filterTerms(qualifier, c.filter)
			if err != nil {
				t.Fatalf("%s (qualifier %q): %v", c.name, qualifier, err)
			}
			if want := []string{qualifier + c.column + " = ?"}; !reflect.DeepEqual(terms, want) {
				t.Errorf("%s (qualifier %q): terms = %q, want %q", c.name, qualifier, terms, want)
			}
			if want := []any{c.arg}; !reflect.DeepEqual(args, want) {
				t.Errorf("%s (qualifier %q): args = %#v, want %#v", c.name, qualifier, args, want)
			}
		}
	}
}

func TestFilterTerms_EmptyFilterHasNoTerms(t *testing.T) {
	terms, args, err := filterTerms("f.", FlowFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(terms) != 0 || len(args) != 0 {
		t.Errorf("terms = %q, args = %#v; want none", terms, args)
	}
}

// With every key set, terms and args come out in one fixed order and
// stay paired.
func TestFilterTerms_AllKeysInOrder(t *testing.T) {
	f := FlowFilter{
		Exporter: "192.0.2.10", SrcAddr: "198.51.100.7", DstAddr: "198.51.100.8",
		SrcPort: 51000, DstPort: 443, Proto: 17,
		InputIfIndex: 3, OutputIfIndex: 4, SrcAS: 64500, DstAS: 64501,
	}
	terms, args, err := filterTerms("f.", f)
	if err != nil {
		t.Fatal(err)
	}
	wantTerms := []string{
		"f.exporter = ?", "f.src_addr = ?", "f.dst_addr = ?",
		"f.src_port = ?", "f.dst_port = ?", "f.proto = ?",
		"f.input_ifindex = ?", "f.output_ifindex = ?", "f.src_as = ?", "f.dst_as = ?",
	}
	wantArgs := []any{
		ip16("192.0.2.10"), ip16("198.51.100.7"), ip16("198.51.100.8"),
		uint16(51000), uint16(443), uint8(17),
		uint32(3), uint32(4), uint32(64500), uint32(64501),
	}
	if !reflect.DeepEqual(terms, wantTerms) {
		t.Errorf("terms = %q\n want %q", terms, wantTerms)
	}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Errorf("args = %#v\n want %#v", args, wantArgs)
	}
}

func TestFilterTerms_InvalidAddressNamesTheKey(t *testing.T) {
	for key, f := range map[string]FlowFilter{
		"exporter": {Exporter: "192.0.2."},
		"src_addr": {SrcAddr: "not-an-address"},
		"dst_addr": {DstAddr: "198.51.100.999"},
	} {
		_, _, err := filterTerms("f.", f)
		if err == nil {
			t.Errorf("%s: no error for an invalid address", key)
			continue
		}
		if !strings.Contains(err.Error(), "filter."+key) {
			t.Errorf("%s: error %q does not name the key", key, err)
		}
	}
}

// buildWhere is the time-range predicate followed by the unqualified
// filter terms, args in the same order: what it produced before the
// terms were split out.
func TestBuildWhere_TimeRangeThenUnqualifiedTerms(t *testing.T) {
	from := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	tr := AbsoluteRange(from, from.Add(time.Hour))
	pred, predArgs := tr.Predicate("observed")

	where, args, err := buildWhere(tr, FlowFilter{Exporter: "192.0.2.10", DstPort: 443, Proto: 6})
	if err != nil {
		t.Fatal(err)
	}
	if want := pred + " AND exporter = ? AND dst_port = ? AND proto = ?"; where != want {
		t.Errorf("where = %q\n want %q", where, want)
	}
	wantArgs := append(append([]any{}, predArgs...), ip16("192.0.2.10"), uint16(443), uint8(6))
	if !reflect.DeepEqual(args, wantArgs) {
		t.Errorf("args = %#v\n want %#v", args, wantArgs)
	}

	where, args, err = buildWhere(tr, FlowFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if where != pred || !reflect.DeepEqual(args, append([]any{}, predArgs...)) {
		t.Errorf("empty filter: where = %q, args = %#v; want the time range alone", where, args)
	}

	if _, _, err := buildWhere(tr, FlowFilter{SrcAddr: "nope"}); err == nil ||
		!strings.Contains(err.Error(), "filter.src_addr") {
		t.Errorf("invalid src_addr: err = %v, want one naming filter.src_addr", err)
	}
}

// An IP protocol number is 8 bits. A wider value must not be narrowed
// into a different protocol (262 -> 6) or into "proto = 0" (256): it
// yields no term, like an unset one.
func TestFilterTerms_ProtoOutOfRangeIsIgnored(t *testing.T) {
	for _, proto := range []uint16{256, 262, 65535} {
		terms, args, err := filterTerms("f.", FlowFilter{Proto: proto})
		if err != nil {
			t.Fatalf("proto %d: %v", proto, err)
		}
		if len(terms) != 0 || len(args) != 0 {
			t.Errorf("proto %d: terms = %q, args = %#v; want none", proto, terms, args)
		}
	}
	terms, args, err := filterTerms("", FlowFilter{Proto: 255})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"proto = ?"}; !reflect.DeepEqual(terms, want) {
		t.Errorf("proto 255: terms = %q, want %q", terms, want)
	}
	if want := []any{uint8(255)}; !reflect.DeepEqual(args, want) {
		t.Errorf("proto 255: args = %#v, want %#v", args, want)
	}
}
