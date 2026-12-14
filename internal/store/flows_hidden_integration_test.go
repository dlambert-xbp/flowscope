//go:build integration

// Integration test for hidden senders on the flow screens: every API
// query over flows (and the interface list over counter samples)
// leaves out the rows of a sender that SQLHiddenExporters hides,
// whether forgotten, ignored or pending approval, and shows them again,
// history included, once the sender is no longer hidden.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// hiddenFixtureBytes gives each fixture exporter its own decimal digit:
// every flow of 192.0.2.10 carries 1 byte, of .11 10, of .12 100 and of
// .13 1000. Each sends two flows, so a query's byte total names exactly
// the exporters it read: 2 + 200 can only be .10 and .12.
var hiddenFixtureBytes = map[string]uint64{
	"192.0.2.10": 1,
	"192.0.2.11": 10,
	"192.0.2.12": 100,
	"192.0.2.13": 1000,
}

// insertHiddenFixtureFlows writes exporter's two flows, 30 and 40
// seconds before now: inside the live tail's window. Each has its own
// source address and destination port per exporter and an input
// interface, so the top-N lists have a row per exporter.
func insertHiddenFixtureFlows(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, now time.Time) {
	t.Helper()
	weight, ok := hiddenFixtureBytes[exporter]
	if !ok {
		t.Fatalf("no fixture weight for %s", exporter)
	}
	last := exporter[len("192.0.2."):]
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO flows
		(observed, exporter, src_addr, dst_addr, src_port, dst_port, proto, bytes, packets,
		 input_ifindex, src_as, dst_as, tcp_flags, source)`)
	if err != nil {
		t.Fatalf("prepare flows batch: %v", err)
	}
	for _, age := range []time.Duration{30 * time.Second, 40 * time.Second} {
		if err := batch.Append(now.Add(-age), toIPv6BytesT(exporter),
			toIPv6BytesT("198.51.100."+last), toIPv6BytesT("198.51.100.200"),
			uint16(50000), uint16(weight), uint8(6), weight, uint64(1),
			uint32(7), uint32(weight), uint32(64500), uint8(2), "sflow.v5"); err != nil {
			t.Fatalf("append flow row for %s: %v", exporter, err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send flows batch: %v", err)
	}
}

func TestFlowQueries_LeaveOutHiddenSenders(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC()
	tr := store.TimeRange{Window: time.Hour}

	// check runs every flow query and asserts each one read exactly the
	// flows of want (sorted exporter addresses).
	check := func(step string, want ...string) {
		t.Helper()
		var wantBytes uint64
		for _, e := range want {
			wantBytes += 2 * hiddenFixtureBytes[e]
		}
		wantFlows := uint64(2 * len(want))
		wantN := uint64(len(want))
		bytesIs := func(query string, got uint64) {
			t.Helper()
			if got != wantBytes {
				t.Errorf("%s: %s read %d bytes, want %d (exporters %v)", step, query, got, wantBytes, want)
			}
		}
		exportersAre := func(query string, got []string) {
			t.Helper()
			slices.Sort(got)
			got = slices.Compact(got)
			if !slices.Equal(got, want) {
				t.Errorf("%s: %s shows exporters %v, want %v", step, query, got, want)
			}
		}

		sum, err := store.QuerySummary(ctx, conn, tr)
		if err != nil {
			t.Fatalf("%s: QuerySummary: %v", step, err)
		}
		bytesIs("QuerySummary", sum.Bytes)
		if sum.Flows != wantFlows || sum.Exporters != wantN {
			t.Errorf("%s: QuerySummary flows = %d, exporters = %d; want %d and %d", step, sum.Flows, sum.Exporters, wantFlows, wantN)
		}

		srcs, err := store.QuerySourceBreakdown(ctx, conn, tr)
		if err != nil {
			t.Fatalf("%s: QuerySourceBreakdown: %v", step, err)
		}
		var b, n uint64
		for _, s := range srcs {
			b += s.Bytes
			n += s.Exporters
		}
		bytesIs("QuerySourceBreakdown", b)
		if n != wantN {
			t.Errorf("%s: QuerySourceBreakdown counts %d exporters, want %d", step, n, wantN)
		}
		if len(want) == 0 && len(srcs) != 0 {
			t.Errorf("%s: QuerySourceBreakdown = %+v, want no sources", step, srcs)
		}

		talkers, err := store.QueryTopTalkers(ctx, conn, tr, 50, store.TopNSortBytes, store.FlowFilter{})
		if err != nil {
			t.Fatalf("%s: QueryTopTalkers: %v", step, err)
		}
		b = 0
		var talkerSrcs, wantSrcs []string
		for _, r := range talkers {
			b += r.Bytes
			talkerSrcs = append(talkerSrcs, r.SrcAddr)
		}
		for _, e := range want {
			wantSrcs = append(wantSrcs, "198.51.100."+e[len("192.0.2."):])
		}
		bytesIs("QueryTopTalkers", b)
		slices.Sort(talkerSrcs)
		if !slices.Equal(talkerSrcs, wantSrcs) {
			t.Errorf("%s: QueryTopTalkers sources = %v, want %v", step, talkerSrcs, wantSrcs)
		}

		services, err := store.QueryTopServices(ctx, conn, tr, 50, store.TopNSortBytes, store.FlowFilter{})
		if err != nil {
			t.Fatalf("%s: QueryTopServices: %v", step, err)
		}
		b = 0
		for _, r := range services {
			b += r.Bytes
		}
		bytesIs("QueryTopServices", b)

		protos, err := store.QueryTopProtocols(ctx, conn, tr, store.TopNSortBytes, store.FlowFilter{})
		if err != nil {
			t.Fatalf("%s: QueryTopProtocols: %v", step, err)
		}
		b = 0
		for _, r := range protos {
			b += r.Bytes
		}
		bytesIs("QueryTopProtocols", b)

		asns, err := store.QueryTopASN(ctx, conn, tr, 50, store.TopNSortBytes, store.FlowFilter{})
		if err != nil {
			t.Fatalf("%s: QueryTopASN: %v", step, err)
		}
		b = 0
		for _, r := range asns {
			b += r.Bytes
		}
		bytesIs("QueryTopASN", b)

		// Carries a last-seen column next to the hidden-senders term.
		convs, err := store.QueryTopConversations(ctx, conn, tr, 50, store.TopNSortBytes, store.FlowFilter{})
		if err != nil {
			t.Fatalf("%s: QueryTopConversations: %v", step, err)
		}
		b = 0
		for _, r := range convs {
			b += r.Bytes
			if age := now.Sub(r.LastSeen); age < 29*time.Second || age > 31*time.Second {
				t.Errorf("%s: QueryTopConversations last_seen = %s, want the newer flow's time %s",
					step, r.LastSeen, now.Add(-30*time.Second))
			}
		}
		bytesIs("QueryTopConversations", b)

		ifaces, err := store.QueryTopInterfaces(ctx, conn, tr, 50, store.TopNSortBytes, store.FlowFilter{})
		if err != nil {
			t.Fatalf("%s: QueryTopInterfaces: %v", step, err)
		}
		b = 0
		var got []string
		for _, r := range ifaces {
			b += r.Bytes
			got = append(got, r.Exporter)
		}
		bytesIs("QueryTopInterfaces", b)
		exportersAre("QueryTopInterfaces", got)

		list, err := store.QueryFlowsList(ctx, conn, tr, 500, 0, store.FlowsListSortObserved, store.FlowsListDirDesc, store.FlowFilter{})
		if err != nil {
			t.Fatalf("%s: QueryFlowsList: %v", step, err)
		}
		b, got = 0, nil
		for _, r := range list {
			b += r.Bytes
			got = append(got, r.Exporter)
		}
		bytesIs("QueryFlowsList", b)
		exportersAre("QueryFlowsList", got)

		b, got = 0, nil
		err = store.ExportFlows(ctx, conn, tr, store.FlowsListSortExporter, store.FlowsListDirAsc, store.FlowFilter{}, 0,
			func(r store.RecentFlow) error {
				b += r.Bytes
				got = append(got, r.Exporter)
				return nil
			})
		if err != nil {
			t.Fatalf("%s: ExportFlows: %v", step, err)
		}
		bytesIs("ExportFlows", b)
		exportersAre("ExportFlows", got)

		counted, err := store.CountFlowsExport(ctx, conn, tr, store.FlowFilter{})
		if err != nil {
			t.Fatalf("%s: CountFlowsExport: %v", step, err)
		}
		if counted != wantFlows {
			t.Errorf("%s: CountFlowsExport = %d, want %d", step, counted, wantFlows)
		}

		recent, err := store.QueryRecentFlows(ctx, conn, 1000, store.FlowFilter{})
		if err != nil {
			t.Fatalf("%s: QueryRecentFlows: %v", step, err)
		}
		b, got = 0, nil
		for _, r := range recent {
			b += r.Bytes
			got = append(got, r.Exporter)
		}
		bytesIs("QueryRecentFlows", b)
		exportersAre("QueryRecentFlows", got)

		series, err := store.QueryFlowsTimeseries(ctx, conn, tr, 60, store.FlowFilter{})
		if err != nil {
			t.Fatalf("%s: QueryFlowsTimeseries: %v", step, err)
		}
		b = 0
		for _, p := range series {
			b += p.Bytes
		}
		bytesIs("QueryFlowsTimeseries", b)

		flags, err := store.QueryFlagsTimeseries(ctx, conn, tr, 60, store.FlowFilter{})
		if err != nil {
			t.Fatalf("%s: QueryFlagsTimeseries: %v", step, err)
		}
		var total, syn uint64
		for _, p := range flags {
			total += p.Total
			syn += p.SYN
		}
		if total != wantFlows || syn != wantFlows {
			t.Errorf("%s: QueryFlagsTimeseries total = %d, syn = %d; want %d each", step, total, syn, wantFlows)
		}

		rows, ifTotal, err := store.QueryInterfaces(ctx, conn, tr, "")
		if err != nil {
			t.Fatalf("%s: QueryInterfaces: %v", step, err)
		}
		got = nil
		for _, r := range rows {
			got = append(got, r.Exporter)
		}
		exportersAre("QueryInterfaces", got)
		if ifTotal != wantFlows { // two interfaces per exporter, as two flows
			t.Errorf("%s: QueryInterfaces total = %d, want %d", step, ifTotal, wantFlows)
		}
	}

	// filtered runs the queries a filter chip on exporter reaches and
	// reports how many flows each returns.
	filtered := func(step, exporter string, want int) {
		t.Helper()
		f := store.FlowFilter{Exporter: exporter}
		list, err := store.QueryFlowsList(ctx, conn, tr, 500, 0, store.FlowsListSortBytes, store.FlowsListDirDesc, f)
		if err != nil {
			t.Fatalf("%s: QueryFlowsList(exporter=%s): %v", step, exporter, err)
		}
		recent, err := store.QueryRecentFlows(ctx, conn, 1000, f)
		if err != nil {
			t.Fatalf("%s: QueryRecentFlows(exporter=%s): %v", step, exporter, err)
		}
		talkers, err := store.QueryTopTalkers(ctx, conn, tr, 50, store.TopNSortBytes, f)
		if err != nil {
			t.Fatalf("%s: QueryTopTalkers(exporter=%s): %v", step, exporter, err)
		}
		var talkerFlows uint64
		for _, r := range talkers {
			talkerFlows += r.Flows
		}
		ifaces, _, err := store.QueryInterfaces(ctx, conn, tr, exporter)
		if err != nil {
			t.Fatalf("%s: QueryInterfaces(%s): %v", step, exporter, err)
		}
		got := fmt.Sprintf("list=%d recent=%d talkers=%d interfaces=%d", len(list), len(recent), talkerFlows, len(ifaces))
		if wantS := fmt.Sprintf("list=%d recent=%d talkers=%d interfaces=%d", want, want, want, want); got != wantS {
			t.Errorf("%s: filtered on exporter %s: %s, want %s", step, exporter, got, wantS)
		}
	}

	for _, e := range []string{"192.0.2.10", "192.0.2.11", "192.0.2.12"} {
		insertHiddenFixtureFlows(ctx, t, conn, e, now)
		insertIfaceCounters(ctx, t, conn, e, 2, now.Add(-5*time.Second))
	}
	// Inventory carries an exporter column too: the hidden-senders term
	// has to name the flows side of the Investigate and live-tail joins.
	insertInventoryT(ctx, t, conn, "192.0.2.10", "edge-01", "")
	insertInventoryT(ctx, t, conn, "192.0.2.11", "edge-02", "")
	check("nothing hidden", "192.0.2.10", "192.0.2.11", "192.0.2.12")
	filtered("nothing hidden", "192.0.2.11", 2)

	// Forget .11. Its flows, its counter samples and its walk are all
	// still inside every window; the inserts above stamped
	// exporter_last_seen, so the forget is dated just after them.
	forgotAt := time.Now().UTC().Add(time.Second)
	forget(ctx, t, conn, "192.0.2.11", forgotAt)
	check(".11 forgotten", "192.0.2.10", "192.0.2.12")
	// A filter that names the hidden sender shows nothing either.
	filtered(".11 forgotten", "192.0.2.11", 0)
	filtered(".11 forgotten", "192.0.2.10", 2)

	// Ignore .12 as well.
	decide(ctx, t, conn, store.DecisionIgnored, time.Now().UTC(), "192.0.2.12")
	check(".11 forgotten, .12 ignored", "192.0.2.10")
	filtered(".11 forgotten, .12 ignored", "192.0.2.12", 0)

	// The same rule as the Devices list (SQLForgottenExporters): .11 is
	// heard from again, later than its forget, so it is a device again
	// and its flows are back, the ones from before the forget included.
	heardAt(ctx, t, conn, "192.0.2.11", "counters", time.Now().UTC().Add(5*time.Second))
	if got, want := deviceIPs(ctx, t, conn), []string{"192.0.2.10", "192.0.2.11"}; !slices.Equal(got, want) {
		t.Fatalf(".11 heard again: devices = %v, want %v", got, want)
	}
	check(".11 heard again, .12 ignored", "192.0.2.10", "192.0.2.11")
	filtered(".11 heard again", "192.0.2.11", 2)

	// An ignore outlives being heard from; only clearing it ends it.
	heardAt(ctx, t, conn, "192.0.2.12", "flows", time.Now().UTC().Add(5*time.Second))
	check(".12 ignored and heard again", "192.0.2.10", "192.0.2.11")
	decide(ctx, t, conn, store.DecisionCleared, time.Now().UTC(), "192.0.2.12")
	check(".12 ignore cleared", "192.0.2.10", "192.0.2.11", "192.0.2.12")

	// Approval mode: the three listed devices are added by the switch;
	// a sender first heard from afterwards is pending, and its flows
	// stay off the flow screens until it is added. An "added" lists a
	// sender only if it is at least as new as its newest forget, and
	// .11's forget is dated a second ahead: wait until that has passed.
	time.Sleep(time.Until(forgotAt) + 100*time.Millisecond)
	if n := setMode(ctx, t, conn, store.NewDevicesApproval); n != 3 {
		t.Fatalf("switch to approval grandfathered %d senders, want 3", n)
	}
	check("approval mode", "192.0.2.10", "192.0.2.11", "192.0.2.12")
	insertHiddenFixtureFlows(ctx, t, conn, "192.0.2.13", now)
	insertIfaceCounters(ctx, t, conn, "192.0.2.13", 2, now.Add(-5*time.Second))
	check(".13 pending", "192.0.2.10", "192.0.2.11", "192.0.2.12")
	filtered(".13 pending", "192.0.2.13", 0)
	// The Discovered inbox still sees the pending sender and its flows.
	page, err := store.QueryDiscovered(ctx, conn, store.DiscoveredPending, 10, 0)
	if err != nil {
		t.Fatalf("QueryDiscovered: %v", err)
	}
	if len(page.Rows) != 1 || page.Rows[0].Exporter != "192.0.2.13" || page.Rows[0].Flows5m != 2 {
		t.Fatalf("pending inbox = %+v, want 192.0.2.13 with its 2 flows", page.Rows)
	}
	// The alert rules read every sender, so an alert can be about a
	// pending one. Its detail still shows the flows that opened it,
	// which Investigate with the same filter leaves out.
	insertAlertRows(ctx, t, conn, alertRow{
		ts: now.Add(-35 * time.Second), ruleID: "heavy_talker", instanceID: "seed_heavy_talker", state: "opened",
		scope: "198.51.100.13->198.51.100.200", groupKey: "198.51.100.13->198.51.100.200", title: "heavy talker",
		labels: map[string]string{"src_addr": "198.51.100.13", "dst_addr": "198.51.100.200"},
	})
	open := listAlerts(ctx, t, conn, "open")
	if len(open) != 1 {
		t.Fatalf("open alerts = %d, want the 1 inserted", len(open))
	}
	detail, err := store.QueryAlertDetail(ctx, conn, open[0].ID)
	if err != nil {
		t.Fatalf("QueryAlertDetail: %v", err)
	}
	if detail.FlowsSource != "labels" || len(detail.Flows) != 2 {
		t.Fatalf("alert about pending .13: flows_source = %q with %d flows, want labels with its 2 flows", detail.FlowsSource, len(detail.Flows))
	}
	for _, f := range detail.Flows {
		if f.Exporter != "192.0.2.13" {
			t.Errorf("alert about pending .13 links a flow from %s", f.Exporter)
		}
	}
	screen, err := store.QueryFlowsList(ctx, conn, tr, 500, 0, store.FlowsListSortBytes, store.FlowsListDirDesc,
		store.FlowFilter{SrcAddr: "198.51.100.13", DstAddr: "198.51.100.200"})
	if err != nil {
		t.Fatalf("QueryFlowsList(src .13): %v", err)
	}
	if len(screen) != 0 {
		t.Errorf("Investigate shows %d flows of pending .13, want 0", len(screen))
	}
	decide(ctx, t, conn, store.DecisionAdded, time.Now().UTC().Add(time.Second), "192.0.2.13")
	check(".13 added", "192.0.2.10", "192.0.2.11", "192.0.2.12", "192.0.2.13")
}
