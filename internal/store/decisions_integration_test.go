//go:build integration

// Integration tests for the Discovered inbox (migration 000028): the
// device_decisions table, the one definition of which senders are
// hidden in each mode, the switch to approval mode, and the inbox
// list.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

const decisionsMigration = "000028_device_decisions.sql"

func decide(ctx context.Context, t *testing.T, conn driver.Conn, decision string, at time.Time, exporters ...string) {
	t.Helper()
	addrs := make([]netip.Addr, 0, len(exporters))
	for _, e := range exporters {
		addrs = append(addrs, netip.MustParseAddr(e))
	}
	if err := store.RecordDeviceDecisions(ctx, conn, addrs, decision, at, "tester"); err != nil {
		t.Fatalf("record %s for %v: %v", decision, exporters, err)
	}
}

func setMode(ctx context.Context, t *testing.T, conn driver.Conn, mode string) int {
	t.Helper()
	n, err := store.SetNewDevicesMode(ctx, conn, mode, "tester")
	if err != nil {
		t.Fatalf("set new devices mode %s: %v", mode, err)
	}
	got, err := store.NewDevicesMode(ctx, conn)
	if err != nil || got != mode {
		t.Fatalf("mode after setting %s = %q, %v", mode, got, err)
	}
	return n
}

func hiddenNow(ctx context.Context, t *testing.T, conn driver.Conn) []string {
	t.Helper()
	rows, err := conn.Query(ctx, `SELECT DISTINCT IPv6NumToString(exporter) FROM (`+store.SQLHiddenExporters+`)`)
	if err != nil {
		t.Fatalf("hidden exporters: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, netip.MustParseAddr(s).Unmap().String())
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	slices.Sort(out)
	return out
}

func discoveredIPs(ctx context.Context, t *testing.T, conn driver.Conn, state string) []string {
	t.Helper()
	page, err := store.QueryDiscovered(ctx, conn, state, 1000, 0)
	if err != nil {
		t.Fatalf("query discovered %s: %v", state, err)
	}
	out := make([]string, 0, len(page.Rows))
	for _, r := range page.Rows {
		out = append(out, r.Exporter)
	}
	slices.Sort(out)
	return out
}

// The migration creates the table, can run again without error or
// change, and keeps a decision's milliseconds, actor and IPv6 address.
func TestDeviceDecisions_Migration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	at := time.Date(2026, 12, 13, 10, 0, 0, 123_000_000, time.UTC)
	decide(ctx, t, conn, store.DecisionIgnored, at, "2001:db8::7")
	rerunMigration(ctx, t, conn, decisionsMigration)
	rerunMigration(ctx, t, conn, decisionsMigration)

	var (
		n        uint64
		got      time.Time
		by, what string
		exporter netip.Addr
	)
	if err := conn.QueryRow(ctx, `SELECT count(), max(decided_at), any(decided_by), any(toString(decision)), any(exporter) FROM device_decisions`).
		Scan(&n, &got, &by, &what, &exporter); err != nil {
		t.Fatalf("read device_decisions: %v", err)
	}
	if n != 1 || !got.Equal(at) || by != "tester" || what != store.DecisionIgnored || exporter != netip.MustParseAddr("2001:db8::7") {
		t.Fatalf("after re-running the migration: rows=%d at=%v by=%q decision=%q exporter=%v", n, got, by, what, exporter)
	}
	var engine, create string
	if err := conn.QueryRow(ctx, `SELECT engine, create_table_query FROM system.tables WHERE database = currentDatabase() AND name = 'device_decisions'`).Scan(&engine, &create); err != nil {
		t.Fatalf("read system.tables: %v", err)
	}
	if engine != "MergeTree" {
		t.Fatalf("engine = %q, want MergeTree (append-only: every decision is kept)", engine)
	}
	// No TTL: a decision that aged out would hide an added device or
	// bring back an ignored one.
	if strings.Contains(create, "TTL") {
		t.Fatalf("device_decisions has a TTL: %s", create)
	}
	if err := store.RecordDeviceDecisions(ctx, conn, []netip.Addr{netip.MustParseAddr("192.0.2.1")}, "banana", at, "tester"); err == nil {
		t.Fatal("an unknown decision was recorded")
	}
}

// Which senders are hidden, state by state, in each mode.
func TestSQLHiddenExporters(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }

	// .1 heard from, no decision: pending in approval mode only.
	heardAt(ctx, t, conn, "192.0.2.1", "flows", ago(time.Minute))
	// .2 heard from and added: visible in both.
	heardAt(ctx, t, conn, "192.0.2.2", "flows", ago(time.Minute))
	decide(ctx, t, conn, store.DecisionAdded, ago(time.Hour), "192.0.2.2")
	// .3 heard from and ignored: hidden in both.
	heardAt(ctx, t, conn, "192.0.2.3", "counters", ago(time.Minute))
	decide(ctx, t, conn, store.DecisionIgnored, ago(time.Hour), "192.0.2.3")
	// .4 ignored, then the ignore cleared: no decision again.
	heardAt(ctx, t, conn, "192.0.2.4", "flows", ago(time.Minute))
	decide(ctx, t, conn, store.DecisionIgnored, ago(2*time.Hour), "192.0.2.4")
	decide(ctx, t, conn, store.DecisionCleared, ago(time.Hour), "192.0.2.4")
	// .5 forgotten and silent since: forgotten in both, as before.
	heardAt(ctx, t, conn, "192.0.2.5", "flows", ago(24*time.Hour))
	decide(ctx, t, conn, store.DecisionAdded, ago(48*time.Hour), "192.0.2.5")
	forget(ctx, t, conn, "192.0.2.5", ago(time.Hour))
	// .6 added, forgotten, then heard from again: back in auto mode,
	// pending in approval mode (the forget outlives the older "added").
	decide(ctx, t, conn, store.DecisionAdded, ago(48*time.Hour), "192.0.2.6")
	forget(ctx, t, conn, "192.0.2.6", ago(time.Hour))
	heardAt(ctx, t, conn, "192.0.2.6", "flows", ago(time.Minute))
	// .7 forgotten, heard from again, then added again: visible.
	forget(ctx, t, conn, "192.0.2.7", ago(time.Hour))
	heardAt(ctx, t, conn, "192.0.2.7", "flows", ago(30*time.Minute))
	decide(ctx, t, conn, store.DecisionAdded, ago(time.Minute), "192.0.2.7")
	// .8 SNMP-only (a credential binding, never heard from), no
	// decision: an operator put it there, so it is never pending.
	boundAt(ctx, t, conn, "192.0.2.8", ago(time.Hour))
	// .9 added, forgotten, then re-bound without sending anything: the
	// binding brings it back in both modes.
	heardAt(ctx, t, conn, "192.0.2.9", "flows", ago(24*time.Hour))
	decide(ctx, t, conn, store.DecisionAdded, ago(48*time.Hour), "192.0.2.9")
	forget(ctx, t, conn, "192.0.2.9", ago(time.Hour))
	boundAt(ctx, t, conn, "192.0.2.9", ago(time.Minute))
	// An IPv6 sender, ignored before it ever sent anything.
	decide(ctx, t, conn, store.DecisionIgnored, ago(time.Hour), "2001:db8::9")

	forgotten := []string{"192.0.2.5"}
	autoHidden := []string{"192.0.2.3", "192.0.2.5", "2001:db8::9"}
	approvalHidden := []string{"192.0.2.1", "192.0.2.3", "192.0.2.4", "192.0.2.5", "192.0.2.6", "2001:db8::9"}

	// No setting stored: auto.
	if mode, err := store.NewDevicesMode(ctx, conn); err != nil || mode != store.NewDevicesAuto {
		t.Fatalf("mode with no setting = %q, %v; want auto", mode, err)
	}
	if got := hiddenNow(ctx, t, conn); !slices.Equal(got, autoHidden) {
		t.Fatalf("auto mode: hidden = %v, want %v", got, autoHidden)
	}
	if got := discoveredIPs(ctx, t, conn, store.DiscoveredPending); len(got) != 0 {
		t.Fatalf("auto mode: pending = %v, want none", got)
	}

	// Write the setting directly: SetNewDevicesMode would add every
	// undecided sender first, which is the next test's subject.
	forgetBatch(ctx, t, conn, `INSERT INTO app_settings (name, value_json, updated_at, updated_by)`,
		store.NewDevicesSettingKey, `"approval"`, time.Now().UTC(), "tester")
	if got := hiddenNow(ctx, t, conn); !slices.Equal(got, approvalHidden) {
		t.Fatalf("approval mode: hidden = %v, want %v", got, approvalHidden)
	}
	if got, want := discoveredIPs(ctx, t, conn, store.DiscoveredPending), []string{"192.0.2.1", "192.0.2.4", "192.0.2.6"}; !slices.Equal(got, want) {
		t.Fatalf("approval mode: pending = %v, want %v", got, want)
	}
	if got, want := discoveredIPs(ctx, t, conn, store.DiscoveredIgnored), []string{"192.0.2.3", "2001:db8::9"}; !slices.Equal(got, want) {
		t.Fatalf("ignored = %v, want %v", got, want)
	}
	for ip, want := range map[string]bool{"192.0.2.1": true, "192.0.2.2": false, "192.0.2.3": true, "192.0.2.8": false, "2001:db8::9": true} {
		got, err := store.IsDeviceHidden(ctx, conn, netip.MustParseAddr(ip))
		if err != nil || got != want {
			t.Fatalf("approval mode: IsDeviceHidden(%s) = %v, %v; want %v", ip, got, err, want)
		}
	}

	// "Forgotten" means what it did before, in either mode.
	if got := forgottenNow(ctx, t, conn); !slices.Equal(got, forgotten) {
		t.Fatalf("forgotten = %v, want %v", got, forgotten)
	}

	// What ingest drops: the ignored senders, whatever the mode.
	ignored, err := store.IgnoredExporters(ctx, conn)
	if err != nil {
		t.Fatalf("ignored exporters: %v", err)
	}
	slices.SortFunc(ignored, func(a, b netip.Addr) int { return a.Compare(b) })
	if want := []netip.Addr{netip.MustParseAddr("192.0.2.3"), netip.MustParseAddr("2001:db8::9")}; !slices.Equal(ignored, want) {
		t.Fatalf("ignored exporters = %v, want %v", ignored, want)
	}

	// Back to auto: pending senders are listed again, decisions kept.
	setMode(ctx, t, conn, store.NewDevicesAuto)
	if got := hiddenNow(ctx, t, conn); !slices.Equal(got, autoHidden) {
		t.Fatalf("back in auto mode: hidden = %v, want %v", got, autoHidden)
	}
}

// Switching from auto to approval hides nothing that is listed: every
// listed sender is added first. Senders first heard from afterwards
// are pending, and the Devices list, the device detail and the
// heard-from count leave them out.
func TestSetNewDevicesMode_GrandfathersListedDevices(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC()
	tr := store.TimeRange{Window: time.Hour}

	// .1 and .2 send flows; .3 is SNMP-only; .4 is ignored; .5 is
	// forgotten and silent.
	insertFlowsFrom(ctx, t, conn, "192.0.2.1", now.Add(-time.Minute))
	insertFlowsFrom(ctx, t, conn, "192.0.2.2", now.Add(-time.Minute))
	walkedAt(ctx, t, conn, "192.0.2.3", "snmp-only", now.Add(-10*time.Minute))
	heardAt(ctx, t, conn, "192.0.2.4", "flows", now.Add(-time.Minute))
	decide(ctx, t, conn, store.DecisionIgnored, now.Add(-time.Hour), "192.0.2.4")
	heardAt(ctx, t, conn, "192.0.2.5", "flows", now.Add(-24*time.Hour))
	forget(ctx, t, conn, "192.0.2.5", now.Add(-time.Hour))

	listed := []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}
	if got := deviceIPs(ctx, t, conn); !slices.Equal(got, listed) {
		t.Fatalf("auto mode: devices = %v, want %v", got, listed)
	}

	if n := setMode(ctx, t, conn, store.NewDevicesApproval); n != 3 {
		t.Fatalf("switching to approval added %d senders, want 3 (.1, .2 and SNMP-only .3)", n)
	}
	if got := deviceIPs(ctx, t, conn); !slices.Equal(got, listed) {
		t.Fatalf("after switching to approval: devices = %v, want %v unchanged", got, listed)
	}
	if got := discoveredIPs(ctx, t, conn, store.DiscoveredPending); len(got) != 0 {
		t.Fatalf("after switching to approval: pending = %v, want none", got)
	}
	// Setting approval again adds nothing: senders that turned up in
	// between stay pending.
	insertFlowsFrom(ctx, t, conn, "192.0.2.6", time.Now().UTC())
	if n := setMode(ctx, t, conn, store.NewDevicesApproval); n != 0 {
		t.Fatalf("setting approval again added %d senders, want 0", n)
	}
	if got := deviceIPs(ctx, t, conn); !slices.Equal(got, listed) {
		t.Fatalf("with .6 pending: devices = %v, want %v", got, listed)
	}
	if _, err := store.QueryDevice(ctx, conn, netip.MustParseAddr("192.0.2.6"), tr); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("QueryDevice(pending .6): err = %v, want ErrNotFound", err)
	}
	// Heard from in the last hour: .1, .2 and .6 (pending) and .4
	// (ignored). Only the two devices count.
	if n, err := store.QueryExportersHeard(ctx, conn, time.Hour); err != nil || n != 2 {
		t.Fatalf("exporters heard = %d, %v; want 2", n, err)
	}

	page, err := store.QueryDiscovered(ctx, conn, store.DiscoveredPending, 10, 0)
	if err != nil {
		t.Fatalf("query discovered: %v", err)
	}
	if page.Mode != store.NewDevicesApproval || page.Total != 1 || page.PendingTotal != 1 || page.IgnoredTotal != 1 || len(page.Rows) != 1 {
		t.Fatalf("discovered page = %+v, want approval mode, 1 pending, 1 ignored", page)
	}
	p := page.Rows[0]
	if p.Exporter != "192.0.2.6" || p.State != store.DiscoveredPending || !slices.Equal(p.Sources, []string{"flows"}) ||
		p.Flows5m != 1 || p.LastHeard == nil || p.DecidedAt != nil || p.DecidedBy != "" {
		t.Fatalf("pending row = %+v, want .6 sending flows, 1 row in 5 min, no decision", p)
	}

	// Adding .6 lists it, with the flow stored while it waited.
	decide(ctx, t, conn, store.DecisionAdded, time.Now().UTC(), "192.0.2.6")
	if got, want := deviceIPs(ctx, t, conn), append(slices.Clone(listed), "192.0.2.6"); !slices.Equal(got, want) {
		t.Fatalf("after adding .6: devices = %v, want %v", got, want)
	}
	d, err := store.QueryDevice(ctx, conn, netip.MustParseAddr("192.0.2.6"), tr)
	if err != nil || d.Flows != 1 {
		t.Fatalf("QueryDevice(.6) after add = %+v, %v; want its stored flow", d, err)
	}

	// The ignored list says who and when, and is paged with a total.
	decide(ctx, t, conn, store.DecisionIgnored, time.Now().UTC(), "192.0.2.1", "192.0.2.2")
	page, err = store.QueryDiscovered(ctx, conn, store.DiscoveredIgnored, 2, 0)
	if err != nil {
		t.Fatalf("query ignored: %v", err)
	}
	if page.Total != 3 || len(page.Rows) != 2 {
		t.Fatalf("ignored page: total=%d rows=%d, want total 3 in a page of 2", page.Total, len(page.Rows))
	}
	for _, r := range page.Rows {
		if r.DecidedBy != "tester" || r.DecidedAt == nil || r.State != store.DiscoveredIgnored {
			t.Fatalf("ignored row = %+v, want who and when", r)
		}
	}
	rest, err := store.QueryDiscovered(ctx, conn, store.DiscoveredIgnored, 2, 2)
	if err != nil || len(rest.Rows) != 1 {
		t.Fatalf("second ignored page: rows=%v err=%v, want the 1 remaining", rest, err)
	}
	if got, want := deviceIPs(ctx, t, conn), []string{"192.0.2.3", "192.0.2.6"}; !slices.Equal(got, want) {
		t.Fatalf("after ignoring .1 and .2: devices = %v, want %v", got, want)
	}

	if _, err := store.SetNewDevicesMode(ctx, conn, "sometimes", "tester"); err == nil {
		t.Fatal("an unknown mode was stored")
	}
}

// A device listed without ever having been heard from (walked by SNMP,
// or bound to a credential) is added at the switch to approval too, and
// one bound afterwards is added with its binding, so neither becomes
// pending when it first sends.
func TestApprovalMode_SNMPListedDeviceThatLaterSends(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC()
	addr := netip.MustParseAddr

	// .1 is walked only, .2 is bound only, .3 is bound and ignored, .4
	// was forgotten and has not been back.
	walkedAt(ctx, t, conn, "192.0.2.1", "walked-only", now.Add(-10*time.Minute))
	boundAt(ctx, t, conn, "192.0.2.2", now.Add(-time.Hour))
	boundAt(ctx, t, conn, "192.0.2.3", now.Add(-2*time.Hour))
	decide(ctx, t, conn, store.DecisionIgnored, now.Add(-time.Hour), "192.0.2.3")
	walkedAt(ctx, t, conn, "192.0.2.4", "forgotten", now.Add(-2*time.Hour))
	forget(ctx, t, conn, "192.0.2.4", now.Add(-time.Hour))

	// In auto mode a binding records no decision.
	if added, err := store.AddBoundDevice(ctx, conn, addr("192.0.2.2"), time.Now().UTC(), "tester"); err != nil || added {
		t.Fatalf("auto mode: AddBoundDevice = %v, %v; want nothing written", added, err)
	}
	if n := setMode(ctx, t, conn, store.NewDevicesApproval); n != 2 {
		t.Fatalf("switching to approval added %d senders, want 2 (.1 and .2; not ignored .3 or forgotten .4)", n)
	}

	// Each of them now sends for the first time.
	for _, ip := range []string{"192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.4"} {
		heardAt(ctx, t, conn, ip, "flows", time.Now().UTC())
	}
	if got, want := deviceIPs(ctx, t, conn), []string{"192.0.2.1", "192.0.2.2"}; !slices.Equal(got, want) {
		t.Fatalf("after the SNMP-listed devices sent: devices = %v, want %v", got, want)
	}
	// The forgotten device that came back waits for approval.
	if got, want := discoveredIPs(ctx, t, conn, store.DiscoveredPending), []string{"192.0.2.4"}; !slices.Equal(got, want) {
		t.Fatalf("pending = %v, want %v", got, want)
	}

	// .5 is bound after the switch: the binding adds it, once.
	boundAt(ctx, t, conn, "192.0.2.5", time.Now().UTC())
	if added, err := store.AddBoundDevice(ctx, conn, addr("192.0.2.5"), time.Now().UTC(), "tester"); err != nil || !added {
		t.Fatalf("approval mode: AddBoundDevice(.5) = %v, %v; want added", added, err)
	}
	if added, err := store.AddBoundDevice(ctx, conn, addr("192.0.2.5"), time.Now().UTC(), "tester"); err != nil || added {
		t.Fatalf("AddBoundDevice(.5) again = %v, %v; want nothing written", added, err)
	}
	heardAt(ctx, t, conn, "192.0.2.5", "flows", time.Now().UTC())
	if hidden, err := store.IsDeviceHidden(ctx, conn, addr("192.0.2.5")); err != nil || hidden {
		t.Fatalf("IsDeviceHidden(bound then heard .5) = %v, %v; want listed", hidden, err)
	}
	// Binding an ignored sender does not stop ignoring it.
	if added, err := store.AddBoundDevice(ctx, conn, addr("192.0.2.3"), time.Now().UTC(), "tester"); err != nil || added {
		t.Fatalf("AddBoundDevice(ignored .3) = %v, %v; want nothing written", added, err)
	}
	if hidden, err := store.IsDeviceHidden(ctx, conn, addr("192.0.2.3")); err != nil || !hidden {
		t.Fatalf("IsDeviceHidden(ignored .3) = %v, %v; want hidden", hidden, err)
	}
}

// The inbox is paged in address order, whatever order the senders were
// last heard in, and the loss rows behind Overview leave hidden
// senders out.
func TestDiscovered_AddressOrderAndExporterHealth(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC()
	tr := store.TimeRange{Window: time.Hour}
	healthIPs := func() []string {
		t.Helper()
		rows, err := store.QueryExporterHealth(ctx, conn, tr)
		if err != nil {
			t.Fatalf("query exporter health: %v", err)
		}
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.Exporter)
		}
		slices.Sort(out)
		return out
	}

	// .1 is listed before the switch. .2 and .3 turn up afterwards and
	// are pending; .3 is the more recently heard from (the view on
	// exporter_health stamps the insert time).
	insertHealthT(ctx, t, conn, "192.0.2.1", now.Add(-time.Minute))
	setMode(ctx, t, conn, store.NewDevicesApproval)
	insertHealthT(ctx, t, conn, "192.0.2.2", now.Add(-time.Minute))
	insertHealthT(ctx, t, conn, "192.0.2.3", now.Add(-time.Minute))
	decide(ctx, t, conn, store.DecisionIgnored, now, "192.0.2.9")
	insertHealthT(ctx, t, conn, "192.0.2.9", now.Add(-time.Minute))

	var got []string
	for offset := 0; offset < 2; offset++ {
		page, err := store.QueryDiscovered(ctx, conn, store.DiscoveredPending, 1, offset)
		if err != nil || page.Total != 2 || len(page.Rows) != 1 {
			t.Fatalf("pending page at offset %d = %+v, %v; want 1 row of 2", offset, page, err)
		}
		got = append(got, page.Rows[0].Exporter)
	}
	if want := []string{"192.0.2.2", "192.0.2.3"}; !slices.Equal(got, want) {
		t.Fatalf("pending pages in order = %v, want address order %v", got, want)
	}

	if got, want := healthIPs(), []string{"192.0.2.1"}; !slices.Equal(got, want) {
		t.Fatalf("approval mode: exporter health rows = %v, want %v (pending and ignored left out)", got, want)
	}
	setMode(ctx, t, conn, store.NewDevicesAuto)
	if got, want := healthIPs(), []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}; !slices.Equal(got, want) {
		t.Fatalf("auto mode: exporter health rows = %v, want %v (only the ignored sender left out)", got, want)
	}
}
