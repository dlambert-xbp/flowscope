package store

import (
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestAnomalyWhere_TrailingHours(t *testing.T) {
	cases := map[int]string{
		0:    "INTERVAL 24 HOUR", // left out: the default
		1:    "INTERVAL 1 HOUR",
		168:  "INTERVAL 168 HOUR",
		-5:   "INTERVAL 1 HOUR",
		9999: "INTERVAL 2160 HOUR",
	}
	for hours, want := range cases {
		cond, args := anomalyWhere(AnomalyQuery{Hours: hours})
		if !strings.Contains(cond, "last_active_at >= now() - "+want) {
			t.Errorf("hours %d: %q does not read %s", hours, cond, want)
		}
		if len(args) != 0 {
			t.Errorf("hours %d: binds %v, want nothing", hours, args)
		}
		if strings.Contains(cond, "labels[") {
			t.Errorf("hours %d: filters on a label nobody asked for: %q", hours, cond)
		}
	}
}

// An explicit window is an overlap test: opened before it ends, still
// active after it starts. Its end is in the episodes it reads, which
// hold only what had opened by then; its start is bound here, in
// milliseconds.
func TestAnomalyWhere_ExplicitWindow(t *testing.T) {
	from := time.Date(2026, 12, 1, 10, 0, 0, 250_000_000, time.UTC)
	to := from.Add(2 * time.Hour)
	cond, args := anomalyWhere(AnomalyQuery{Hours: 24, From: from, To: to})
	if strings.Contains(cond, "now()") {
		t.Errorf("an explicit window still reads the trailing hours: %q", cond)
	}
	if !strings.Contains(cond, "last_active_at >=") {
		t.Fatalf("not the comparison with the window's start: %q", cond)
	}
	if want := []any{from.UnixMilli()}; !reflect.DeepEqual(args, want) {
		t.Errorf("binds %v, want %v (from)", args, want)
	}
	cte := anomalyEpisodesCTE(to)
	if !strings.HasPrefix(cte, "anomaly_episodes AS (") {
		t.Errorf("the episodes are not defined as anomaly_episodes: %.40q", cte)
	}
	// The end is written as a number, to the millisecond, and nothing
	// in the text is left for the driver to bind.
	if !strings.Contains(cte, fmt.Sprintf("toInt64(%d)", to.UnixMilli())) || strings.Contains(cte, "?") {
		t.Errorf("the window's end is not in the episodes as %d, or a placeholder is: %s", to.UnixMilli(), cte)
	}
	// Episodes are read from anomalies' rows only, and give every
	// column the alert reader scans.
	if !strings.Contains(cte, SQLAnomalyOwner(AlertOwnerExpr, "rule_id")) {
		t.Error("the episodes are not limited to anomalies by SQLAnomalyOwner")
	}
	for _, col := range strings.Split(alertColumns, ",") {
		col = strings.TrimSpace(col)
		if !strings.Contains(cte, " AS "+col+",") && !strings.Contains(cte, " AS "+col+"\n") &&
			!strings.Contains(cte, "\n        "+col+",\n") {
			t.Errorf("the episodes have no column %q", col)
		}
	}
	// One end alone is not a window.
	cond, args = anomalyWhere(AnomalyQuery{Hours: 6, From: from})
	if !strings.Contains(cond, "INTERVAL 6 HOUR") || len(args) != 0 {
		t.Errorf("from without to: %q with %v; want the trailing 6 hours", cond, args)
	}
}

func TestAnomalyWhere_AddressFilters(t *testing.T) {
	exporter := netip.MustParseAddr("::ffff:192.0.2.10")
	addr := netip.MustParseAddr("198.51.100.7")

	cond, args := anomalyWhere(AnomalyQuery{Exporter: exporter})
	if !strings.Contains(cond, "labels['exporter'] != ''") || strings.Contains(cond, "src_addr") {
		t.Errorf("exporter filter: %q", cond)
	}
	// Bound as plain IPv4, whichever form the caller held.
	if want := []any{"192.0.2.10"}; !reflect.DeepEqual(args, want) {
		t.Errorf("exporter filter binds %v, want %v", args, want)
	}

	cond, args = anomalyWhere(AnomalyQuery{Addr: addr})
	if !strings.Contains(cond, "labels['src_addr']") || !strings.Contains(cond, "labels['dst_addr']") || strings.Contains(cond, "labels['exporter']") {
		t.Errorf("addr filter: %q", cond)
	}
	if want := []any{"198.51.100.7", "198.51.100.7"}; !reflect.DeepEqual(args, want) {
		t.Errorf("addr filter binds %v, want %v", args, want)
	}

	// Everything at once: the arguments come in the order of the text.
	from := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	cond, args = anomalyWhere(AnomalyQuery{From: from, To: from.Add(time.Hour), Exporter: exporter, Addr: addr})
	want := []any{from.UnixMilli(), "192.0.2.10", "198.51.100.7", "198.51.100.7"}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("binds %v, want %v", args, want)
	}
	if got := strings.Count(cond, "?"); got != len(want) {
		t.Errorf("%d placeholders for %d arguments: %q", got, len(want), cond)
	}
}

// '::' is what a label that is absent, or not an address, parses to.
// Asking for it must find nothing rather than every such anomaly.
func TestAnomalyWhere_UnspecifiedMatchesNothing(t *testing.T) {
	for _, q := range []AnomalyQuery{
		{Exporter: netip.IPv6Unspecified()},
		{Addr: netip.IPv6Unspecified()},
		{Exporter: netip.MustParseAddr("192.0.2.10"), Addr: netip.IPv6Unspecified()},
	} {
		cond, args := anomalyWhere(q)
		if !strings.HasSuffix(cond, "AND 0") {
			t.Errorf("%+v: %q does not end in a plain false", q, cond)
		}
		if got := strings.Count(cond, "?"); got != len(args) {
			t.Errorf("%+v: %d placeholders for %d arguments", q, got, len(args))
		}
	}
	// 0.0.0.0 is an address a label can hold; it is compared as usual.
	cond, args := anomalyWhere(AnomalyQuery{Addr: netip.MustParseAddr("0.0.0.0")})
	if strings.Contains(cond, "AND 0") || len(args) != 2 {
		t.Errorf("0.0.0.0: %q with %v", cond, args)
	}
}

// The names of a page's devices are read in one query: every label
// once, grouped by the address it names in the form the column holds.
func TestSysNameLookup(t *testing.T) {
	got := sysNameLookup([]string{
		"192.0.2.1", "::ffff:192.0.2.1", "192.0.2.1", // one device, two spellings, one repeated
		"2001:db8::10",
		"edge-01", "", // not addresses
	})
	want := map[netip.Addr][]string{
		netip.MustParseAddr("::ffff:192.0.2.1"): {"192.0.2.1", "::ffff:192.0.2.1"},
		netip.MustParseAddr("2001:db8::10"):     {"2001:db8::10"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("lookup = %v, want %v", got, want)
	}
	if got := sysNameLookup(nil); len(got) != 0 {
		t.Errorf("no labels: %v, want nothing", got)
	}
}
