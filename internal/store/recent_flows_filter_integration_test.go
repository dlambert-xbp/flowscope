//go:build integration

// Integration test for the live tail's query: QueryRecentFlows narrows
// by the same filter keys as the top-N queries, stays inside its
// trailing window, and without a filter returns what it always did.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

func TestQueryRecentFlows_Filters(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	// Ages are seconds before t0, itself a minute ago: A–E sit inside
	// the 10-minute window, Z (15 minutes older) outside it.
	t0 := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	rows := []sortFixture{
		{"A", 1, "192.0.2.10", "198.51.100.1", 50001, "198.51.100.200", 443, 6, 100, 1},
		{"B", 2, "192.0.2.11", "198.51.100.2", 50002, "198.51.100.200", 53, 17, 200, 2},
		{"C", 3, "192.0.2.10", "198.51.100.1", 50003, "198.51.100.201", 53, 17, 300, 3},
		{"D", 4, "192.0.2.12", "198.51.100.3", 50004, "198.51.100.201", 443, 6, 400, 4},
		{"E", 5, "192.0.2.10", "198.51.100.2", 50005, "198.51.100.202", 22, 6, 500, 5},
		{"Z", 900, "192.0.2.10", "198.51.100.1", 50006, "198.51.100.200", 443, 6, 600, 6},
	}
	insertSortFixtures(ctx, t, h.Conn, t0, rows)
	// Inventory carries an exporter column too: a filter on exporter
	// has to name the flows side of the join. 192.0.2.12 has no name.
	insertInventoryT(ctx, t, h.Conn, "192.0.2.10", "edge-01", "")
	insertInventoryT(ctx, t, h.Conn, "192.0.2.11", "edge-02", "")
	idAt := map[int64]string{}
	for _, r := range rows {
		idAt[t0.Add(-time.Duration(r.age)*time.Second).UnixMilli()] = r.id
	}

	query := func(limit int, f store.FlowFilter) []store.RecentFlow {
		t.Helper()
		got, err := store.QueryRecentFlows(ctx, h.Conn, limit, f)
		if err != nil {
			t.Fatalf("QueryRecentFlows(%d, %+v): %v", limit, f, err)
		}
		return got
	}
	ids := func(got []store.RecentFlow) string {
		t.Helper()
		var b strings.Builder
		for _, rf := range got {
			id, ok := idAt[rf.Observed.UnixMilli()]
			if !ok {
				t.Fatalf("unexpected row at %s", rf.Observed)
			}
			b.WriteString(id)
		}
		return b.String()
	}

	// No filter: every flow in the window, newest first, and nothing
	// older than the window.
	all := query(100, store.FlowFilter{})
	if got := ids(all); got != "ABCDE" {
		t.Fatalf("unfiltered = %s, want ABCDE", got)
	}
	a := all[0]
	if a.Exporter != "192.0.2.10" || a.ExporterName != "edge-01" ||
		a.SrcAddr != "198.51.100.1" || a.DstAddr != "198.51.100.200" ||
		a.SrcPort != 50001 || a.DstPort != 443 || a.Proto != 6 ||
		a.Bytes != 100 || a.Packets != 1 || a.Source != "sflow.v5" {
		t.Errorf("unfiltered first row = %+v", a)
	}
	if d := all[3]; d.Exporter != "192.0.2.12" || d.ExporterName != "" {
		t.Errorf("row D exporter = %q name = %q, want 192.0.2.12 with no name", d.Exporter, d.ExporterName)
	}
	if got := ids(query(2, store.FlowFilter{})); got != "AB" {
		t.Errorf("unfiltered limit 2 = %s, want AB", got)
	}

	for _, c := range []struct {
		name   string
		filter store.FlowFilter
		want   string
	}{
		{"exporter", store.FlowFilter{Exporter: "192.0.2.10"}, "ACE"},
		{"src_addr", store.FlowFilter{SrcAddr: "198.51.100.2"}, "BE"},
		{"dst_addr", store.FlowFilter{DstAddr: "198.51.100.201"}, "CD"},
		{"src_port", store.FlowFilter{SrcPort: 50004}, "D"},
		{"dst_port", store.FlowFilter{DstPort: 443}, "AD"},
		{"proto", store.FlowFilter{Proto: 17}, "BC"},
		{"exporter and proto", store.FlowFilter{Exporter: "192.0.2.10", Proto: 6}, "AE"},
		{"exporter, src_addr and dst_port", store.FlowFilter{
			Exporter: "192.0.2.10", SrcAddr: "198.51.100.1", DstPort: 53}, "C"},
		// Z would match, but lies outside the window: a narrow filter
		// is not filled from older flows.
		{"src_port outside the window", store.FlowFilter{SrcPort: 50006}, ""},
		{"no match", store.FlowFilter{Exporter: "192.0.2.99"}, ""},
	} {
		if got := ids(query(100, c.filter)); got != c.want {
			t.Errorf("filter %s = %q, want %q", c.name, got, c.want)
		}
	}

	// The exporter filter keeps the name the join resolves.
	for _, rf := range query(100, store.FlowFilter{Exporter: "192.0.2.10"}) {
		if rf.Exporter != "192.0.2.10" || rf.ExporterName != "edge-01" {
			t.Errorf("exporter-filtered row = %q (%q), want 192.0.2.10 (edge-01)", rf.Exporter, rf.ExporterName)
		}
	}
	if got := ids(query(1, store.FlowFilter{Exporter: "192.0.2.10"})); got != "A" {
		t.Errorf("exporter limit 1 = %s, want A", got)
	}

	// An address that does not parse is an error, not a query.
	for _, f := range []store.FlowFilter{
		{Exporter: "192.0.2."}, {SrcAddr: "nope"}, {DstAddr: "198.51.100.999"},
	} {
		if _, err := store.QueryRecentFlows(ctx, h.Conn, 10, f); err == nil {
			t.Errorf("filter %+v: no error for an invalid address", f)
		}
	}
}
