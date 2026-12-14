//go:build integration

// Integration test for SNMP discovery's exporter list: it is read from
// exporter_last_seen's flows rows, and a failed read falls back to
// scanning a day of raw flows.
//
// Run with:
//
//	go test -tags=integration ./internal/snmpx/...
package snmpx

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

func discoverIP(t *testing.T, s string) []byte {
	t.Helper()
	b, err := ipv6Bytes(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func insertDiscoverFlow(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, observed time.Time) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO flows (observed, exporter, src_addr, dst_addr, source)`)
	if err != nil {
		t.Fatalf("prepare flows batch: %v", err)
	}
	if err := batch.Append(observed, discoverIP(t, exporter),
		discoverIP(t, "198.51.100.1"), discoverIP(t, "203.0.113.1"), "sflow.v5"); err != nil {
		t.Fatalf("append flow: %v", err)
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send flows batch: %v", err)
	}
}

func insertLastSeen(ctx context.Context, t *testing.T, conn driver.Conn, exporter, source string, at time.Time) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO exporter_last_seen (exporter, source, last_seen)`)
	if err != nil {
		t.Fatalf("prepare exporter_last_seen batch: %v", err)
	}
	if err := batch.Append(discoverIP(t, exporter), source, at); err != nil {
		t.Fatalf("append exporter_last_seen: %v", err)
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send exporter_last_seen batch: %v", err)
	}
}

func discoverSorted(ctx context.Context, t *testing.T, s *Scheduler) []string {
	t.Helper()
	s.mu.Lock()
	s.flowExportersExpires = time.Time{}
	s.mu.Unlock()
	got, err := s.discoverExporters(ctx, nil)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	slices.Sort(got)
	return got
}

func TestDiscoverExporters_Integration(t *testing.T) {
	ctx := context.Background()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC()

	// 192.0.2.1 sends flows now: the materialized view on flows records
	// it in exporter_last_seen with the insert time, even though the
	// flow's own time is two days old (an exporter clock running behind).
	insertDiscoverFlow(ctx, t, conn, "192.0.2.1", now.Add(-48*time.Hour))
	// 2001:db8::5 is an IPv6 exporter with current flows.
	insertDiscoverFlow(ctx, t, conn, "2001:db8::5", now)
	// 192.0.2.2 last sent flows two days ago: out of the 24 h window.
	insertLastSeen(ctx, t, conn, "192.0.2.2", "flows", now.Add(-48*time.Hour))
	// 192.0.2.3 sends only counter samples, and 192.0.2.4 only NetFlow
	// v9 templates: neither was ever in flows, so neither is discovered
	// (the same set the flows scan found).
	insertLastSeen(ctx, t, conn, "192.0.2.3", "counters", now)
	insertLastSeen(ctx, t, conn, "192.0.2.4", "netflow_v9", now)
	// 192.0.2.5 has an old row and a current one (unmerged
	// ReplacingMergeTree parts): the newest counts.
	insertLastSeen(ctx, t, conn, "192.0.2.5", "flows", now.Add(-72*time.Hour))
	insertLastSeen(ctx, t, conn, "192.0.2.5", "flows", now.Add(-time.Hour))

	s := NewScheduler(conn, nil, nil, time.Minute, 1)
	got := discoverSorted(ctx, t, s)
	want := []string{"192.0.2.1", "192.0.2.5", "2001:db8::5"}
	if !slices.Equal(got, want) {
		t.Fatalf("discover from exporter_last_seen = %v, want %v", got, want)
	}

	// Make the exporter_last_seen read fail: discovery scans flows
	// instead, which uses the flows' own times, so 192.0.2.1 (a flow
	// two days old) drops out and the rows only in exporter_last_seen
	// are not seen.
	if err := conn.Exec(ctx, `RENAME TABLE exporter_last_seen TO exporter_last_seen_moved`); err != nil {
		t.Fatalf("rename exporter_last_seen: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Exec(context.Background(), `RENAME TABLE exporter_last_seen_moved TO exporter_last_seen`)
	})
	before := failures("last_seen")
	got = discoverSorted(ctx, t, s)
	if want := []string{"2001:db8::5"}; !slices.Equal(got, want) {
		t.Fatalf("discover from the flows fallback = %v, want %v", got, want)
	}
	if d := failures("last_seen") - before; d != 1 {
		t.Fatalf("last_seen failures rose by %v, want 1", d)
	}
}

// Discovery leaves out ignored senders in either mode, and senders
// pending approval in approval mode, and autoBind does not probe them.
func TestDiscoverExporters_SkipsIgnoredAndPendingSenders(t *testing.T) {
	ctx := context.Background()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC()
	put := func(insert string, values ...any) {
		t.Helper()
		batch, err := conn.PrepareBatch(ctx, insert)
		if err != nil {
			t.Fatalf("prepare %q: %v", insert, err)
		}
		if err := batch.Append(values...); err != nil {
			t.Fatalf("append %q: %v", insert, err)
		}
		if err := batch.Send(); err != nil {
			t.Fatalf("send %q: %v", insert, err)
		}
	}
	decide := func(exporter, decision string) {
		t.Helper()
		put(`INSERT INTO device_decisions (exporter, decision, decided_at, decided_by)`,
			discoverIP(t, exporter), decision, time.Now().UTC(), "tester")
	}

	// .1 has no decision, .2 is added, .3 is ignored.
	for _, ip := range []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"} {
		insertLastSeen(ctx, t, conn, ip, "flows", now)
	}
	decide("192.0.2.2", "added")
	decide("192.0.2.3", "ignored")

	creds := &profileCountingCreds{}
	s := NewScheduler(conn, nil, nil, time.Minute, 1)
	if got, want := discoverSorted(ctx, t, s), []string{"192.0.2.1", "192.0.2.2"}; !slices.Equal(got, want) {
		t.Fatalf("auto mode: discovered = %v, want %v", got, want)
	}
	// A manual walk request does not get an ignored sender walked.
	s.mu.Lock()
	s.flowExportersExpires = time.Time{}
	s.mu.Unlock()
	forced, err := s.discoverExporters(ctx, map[string]time.Time{"192.0.2.3": now})
	if err != nil || slices.Contains(forced, "192.0.2.3") {
		t.Fatalf("forced walk of an ignored sender: %v, %v; want it left out", forced, err)
	}

	put(`INSERT INTO app_settings (name, value_json, updated_at, updated_by)`,
		"new_devices", `"approval"`, time.Now().UTC(), "tester")
	if got, want := discoverSorted(ctx, t, s), []string{"192.0.2.2"}; !slices.Equal(got, want) {
		t.Fatalf("approval mode: discovered = %v, want %v", got, want)
	}

	// autoBind stops before reading profiles for a pending or an
	// ignored sender, and goes on for an added one.
	b := NewScheduler(conn, creds, nil, time.Minute, 1)
	for _, ip := range []string{"192.0.2.1", "192.0.2.3"} {
		if c := b.autoBind(ctx, ip); c != nil || creds.calls != 0 {
			t.Fatalf("autoBind(%s): client=%v, profile reads=%d; want nil and 0", ip, c, creds.calls)
		}
	}
	if c := b.autoBind(ctx, "192.0.2.2"); c != nil || creds.calls != 1 {
		t.Fatalf("autoBind(added .2): client=%v, profile reads=%d; want nil (no profiles) and 1", c, creds.calls)
	}

	// Adding the pending sender brings it into discovery.
	decide("192.0.2.1", "added")
	if got, want := discoverSorted(ctx, t, s), []string{"192.0.2.1", "192.0.2.2"}; !slices.Equal(got, want) {
		t.Fatalf("after adding .1: discovered = %v, want %v", got, want)
	}
}

// A device listed only for its SNMP walks when the site switches to
// approval is added at the switch, so discovery still returns it once
// it starts sending flows.
func TestDiscoverExporters_KeepsSNMPListedDeviceAfterApprovalSwitch(t *testing.T) {
	ctx := context.Background()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC()

	batch, err := conn.PrepareBatch(ctx, `INSERT INTO device_inventory
        (polled_at, exporter, sys_descr, sys_object_id, sys_uptime_ms,
         sys_name, sys_location, sys_contact, iface_count, poll_duration_ms, poll_status)`)
	if err != nil {
		t.Fatalf("prepare device_inventory batch: %v", err)
	}
	if err := batch.Append(now.Add(-10*time.Minute), discoverIP(t, "192.0.2.1"), "", "", uint64(0),
		"walked-only", "", "", uint32(0), uint32(0), "ok"); err != nil {
		t.Fatalf("append device_inventory: %v", err)
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send device_inventory batch: %v", err)
	}
	if n, err := store.SetNewDevicesMode(ctx, conn, store.NewDevicesApproval, "tester"); err != nil || n != 1 {
		t.Fatalf("switch to approval added %d senders, %v; want the 1 walked device", n, err)
	}
	// .1 sends its first flows; .2 is new and waits for approval.
	insertLastSeen(ctx, t, conn, "192.0.2.1", "flows", time.Now().UTC())
	insertLastSeen(ctx, t, conn, "192.0.2.2", "flows", time.Now().UTC())

	s := NewScheduler(conn, nil, nil, time.Minute, 1)
	if got, want := discoverSorted(ctx, t, s), []string{"192.0.2.1"}; !slices.Equal(got, want) {
		t.Fatalf("approval mode: discovered = %v, want %v", got, want)
	}
}
