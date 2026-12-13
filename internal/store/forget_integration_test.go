//go:build integration

// Integration tests for "forget device" (migration 000025): the
// device_forgotten table, the one definition of which devices are
// currently forgotten, and the Devices queries that hide them.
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

const forgetMigration = "000025_device_forgotten.sql"

func forgetBatch(ctx context.Context, t *testing.T, conn driver.Conn, insert string, values ...any) {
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

func heardAt(ctx context.Context, t *testing.T, conn driver.Conn, exporter, source string, at time.Time) {
	t.Helper()
	forgetBatch(ctx, t, conn, `INSERT INTO exporter_last_seen (exporter, source, last_seen)`,
		toIPv6BytesT(exporter), source, at)
}

func boundAt(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, at time.Time) {
	t.Helper()
	forgetBatch(ctx, t, conn, `INSERT INTO snmp_credentials (exporter, version, updated_at)`,
		toIPv6BytesT(exporter), "v2c", at)
}

func walkedAt(ctx context.Context, t *testing.T, conn driver.Conn, exporter, sysName string, at time.Time) {
	t.Helper()
	forgetBatch(ctx, t, conn, `INSERT INTO device_inventory
        (polled_at, exporter, sys_descr, sys_object_id, sys_uptime_ms,
         sys_name, sys_location, sys_contact, iface_count, poll_duration_ms, poll_status)`,
		at, toIPv6BytesT(exporter), "", "", uint64(0), sysName, "", "", uint32(0), uint32(0), "ok")
}

func forget(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, at time.Time) {
	t.Helper()
	if err := store.ForgetDevice(ctx, conn, netip.MustParseAddr(exporter), at, "tester"); err != nil {
		t.Fatalf("forget %s: %v", exporter, err)
	}
}

func forgottenNow(ctx context.Context, t *testing.T, conn driver.Conn) []string {
	t.Helper()
	rows, err := conn.Query(ctx, `SELECT IPv6NumToString(exporter) FROM (`+store.SQLForgottenExporters+`)`)
	if err != nil {
		t.Fatalf("forgotten exporters: %v", err)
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

func deviceIPs(ctx context.Context, t *testing.T, conn driver.Conn) []string {
	t.Helper()
	devs, err := store.QueryDevices(ctx, conn, store.TimeRange{Window: time.Hour})
	if err != nil {
		t.Fatalf("query devices: %v", err)
	}
	out := make([]string, 0, len(devs))
	for _, d := range devs {
		out = append(out, d.Exporter)
	}
	slices.Sort(out)
	return out
}

// The migration creates the table, can run again without error or
// change, and keeps a forget's milliseconds and actor.
func TestDeviceForgotten_Migration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	at := time.Date(2026, 12, 13, 10, 0, 0, 123_000_000, time.UTC)
	forget(ctx, t, conn, "192.0.2.1", at)
	rerunMigration(ctx, t, conn, forgetMigration)
	rerunMigration(ctx, t, conn, forgetMigration)

	var (
		n   uint64
		got time.Time
		by  string
	)
	if err := conn.QueryRow(ctx, `SELECT count(), max(forgotten_at), any(forgotten_by) FROM device_forgotten`).Scan(&n, &got, &by); err != nil {
		t.Fatalf("read device_forgotten: %v", err)
	}
	if n != 1 || !got.Equal(at) || by != "tester" {
		t.Fatalf("after re-running the migration: rows=%d at=%v by=%q, want 1 / %v / tester", n, got, at, by)
	}
	var engine string
	if err := conn.QueryRow(ctx, `SELECT engine FROM system.tables WHERE database = currentDatabase() AND name = 'device_forgotten'`).Scan(&engine); err != nil {
		t.Fatalf("read system.tables: %v", err)
	}
	if engine != "MergeTree" {
		t.Fatalf("engine = %q, want MergeTree (append-only: every forget is kept)", engine)
	}
	// No TTL: a forget that aged out would put the device back.
	var create string
	if err := conn.QueryRow(ctx, `SELECT create_table_query FROM system.tables WHERE database = currentDatabase() AND name = 'device_forgotten'`).Scan(&create); err != nil {
		t.Fatalf("read create_table_query: %v", err)
	}
	if strings.Contains(create, "TTL") {
		t.Fatalf("device_forgotten has a TTL: %s", create)
	}
}

// Which devices count as forgotten: until heard from again, or until a
// credential is bound again.
func TestSQLForgottenExporters(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }

	// .1 silent for a day, forgotten an hour ago: forgotten.
	heardAt(ctx, t, conn, "192.0.2.1", "flows", ago(24*time.Hour))
	forget(ctx, t, conn, "192.0.2.1", ago(time.Hour))
	// .2 forgotten an hour ago, sent a counter sample since: back.
	heardAt(ctx, t, conn, "192.0.2.2", "flows", ago(24*time.Hour))
	forget(ctx, t, conn, "192.0.2.2", ago(time.Hour))
	heardAt(ctx, t, conn, "192.0.2.2", "counters", ago(time.Minute))
	// .3 SNMP-only (never heard from), old binding, forgotten: forgotten.
	boundAt(ctx, t, conn, "192.0.2.3", ago(48*time.Hour))
	forget(ctx, t, conn, "192.0.2.3", ago(time.Hour))
	// .4 forgotten, then an operator bound a credential again: back.
	boundAt(ctx, t, conn, "192.0.2.4", ago(48*time.Hour))
	forget(ctx, t, conn, "192.0.2.4", ago(time.Hour))
	boundAt(ctx, t, conn, "192.0.2.4", ago(time.Minute))
	// .5 came back after a first forget and was forgotten again: the
	// newest forget counts.
	forget(ctx, t, conn, "192.0.2.5", ago(3*time.Hour))
	heardAt(ctx, t, conn, "192.0.2.5", "flows", ago(2*time.Hour))
	forget(ctx, t, conn, "192.0.2.5", ago(time.Hour))
	// .6 heard from and bound, never forgotten.
	heardAt(ctx, t, conn, "192.0.2.6", "flows", ago(24*time.Hour))
	boundAt(ctx, t, conn, "192.0.2.6", ago(48*time.Hour))
	// .7 never known to anything, forgotten: forgotten (harmless).
	forget(ctx, t, conn, "192.0.2.7", ago(time.Hour))
	// An IPv6 exporter, heard from in the same millisecond it was
	// forgotten: the forget holds (>=).
	same := ago(time.Hour).Truncate(time.Millisecond)
	heardAt(ctx, t, conn, "2001:db8::9", "flows", same)
	forget(ctx, t, conn, "2001:db8::9", same)

	want := []string{"192.0.2.1", "192.0.2.3", "192.0.2.5", "192.0.2.7", "2001:db8::9"}
	if got := forgottenNow(ctx, t, conn); !slices.Equal(got, want) {
		t.Fatalf("forgotten = %v, want %v", got, want)
	}
	for ip, wantF := range map[string]bool{"192.0.2.1": true, "192.0.2.2": false, "192.0.2.6": false, "192.0.2.8": false} {
		got, err := store.IsDeviceForgotten(ctx, conn, netip.MustParseAddr(ip))
		if err != nil || got != wantF {
			t.Fatalf("IsDeviceForgotten(%s) = %v, %v; want %v", ip, got, err, wantF)
		}
	}

	heard, ok, err := store.ExporterLastHeard(ctx, conn, netip.MustParseAddr("192.0.2.2"))
	if err != nil || !ok || heard.Sub(ago(time.Minute)).Abs() > time.Second {
		t.Fatalf("ExporterLastHeard(.2) = %v, %v, %v; want about a minute ago", heard, ok, err)
	}
	if _, ok, err := store.ExporterLastHeard(ctx, conn, netip.MustParseAddr("192.0.2.3")); err != nil || ok {
		t.Fatalf("ExporterLastHeard(.3) ok=%v err=%v, want not heard from", ok, err)
	}
}

// The Devices list and the device detail hide a forgotten device, even
// with its old flows and its last walk still inside their windows, and
// show it again once it is heard from.
func TestQueryDevices_HidesForgotten(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn
	now := time.Now().UTC()
	tr := store.TimeRange{Window: time.Hour}

	// .1: flows 30 min ago (the insert stamps exporter_last_seen now)
	// and walked 10 min ago. .2: SNMP-only, walked 10 min ago. .3: a
	// device that stays.
	insertFlowsFrom(ctx, t, conn, "192.0.2.1", now.Add(-30*time.Minute))
	walkedAt(ctx, t, conn, "192.0.2.1", "gone-switch", now.Add(-10*time.Minute))
	walkedAt(ctx, t, conn, "192.0.2.2", "snmp-only", now.Add(-10*time.Minute))
	insertFlowsFrom(ctx, t, conn, "192.0.2.3", now.Add(-time.Minute))
	if got, want := deviceIPs(ctx, t, conn), []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}; !slices.Equal(got, want) {
		t.Fatalf("before forgetting: devices = %v, want %v", got, want)
	}

	forget(ctx, t, conn, "192.0.2.1", time.Now().UTC().Add(time.Second))
	forget(ctx, t, conn, "192.0.2.2", time.Now().UTC().Add(time.Second))
	if got, want := deviceIPs(ctx, t, conn), []string{"192.0.2.3"}; !slices.Equal(got, want) {
		t.Fatalf("after forgetting .1 and .2: devices = %v, want %v", got, want)
	}
	for _, ip := range []string{"192.0.2.1", "192.0.2.2"} {
		if _, err := store.QueryDevice(ctx, conn, netip.MustParseAddr(ip), tr); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("QueryDevice(%s) after forget: err = %v, want ErrNotFound", ip, err)
		}
	}
	if _, err := store.QueryDevice(ctx, conn, netip.MustParseAddr("192.0.2.3"), tr); err != nil {
		t.Fatalf("QueryDevice(.3): %v", err)
	}

	// .1 is heard from again, later than its forget: it is back, with
	// its history.
	heardAt(ctx, t, conn, "192.0.2.1", "counters", time.Now().UTC().Add(5*time.Second))
	if got, want := deviceIPs(ctx, t, conn), []string{"192.0.2.1", "192.0.2.3"}; !slices.Equal(got, want) {
		t.Fatalf("after .1 is heard from again: devices = %v, want %v", got, want)
	}
	d, err := store.QueryDevice(ctx, conn, netip.MustParseAddr("192.0.2.1"), tr)
	if err != nil || d.SysName != "gone-switch" || d.Flows != 1 {
		t.Fatalf("QueryDevice(.1) after return = %+v, %v; want its name and flow back", d, err)
	}
}
