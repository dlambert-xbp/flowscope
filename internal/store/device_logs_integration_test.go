//go:build integration

// Integration tests for device syslog storage (migration 000034): the
// device_logs table, the batcher that fills it and the query behind a
// device's Logs tab.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/internal/syslogx"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

const deviceLogsMigration = "000034_device_logs.sql"

// writeLogs stores messages through the real batcher and waits for the
// write by closing it.
func writeLogs(ctx context.Context, t *testing.T, conn driver.Conn, msgs ...syslogx.Message) {
	t.Helper()
	b := store.NewLogBatcher(conn, store.LogBatcherOptions{})
	for _, m := range msgs {
		if err := b.Consume(ctx, m); err != nil {
			t.Fatalf("consume: %v", err)
		}
	}
	if err := b.Close(ctx); err != nil {
		t.Fatalf("close log batcher: %v", err)
	}
	var n uint64
	if err := conn.QueryRow(ctx, `SELECT count() FROM device_logs`).Scan(&n); err != nil {
		t.Fatalf("count device_logs: %v", err)
	}
	if n < uint64(len(msgs)) {
		t.Fatalf("device_logs holds %d rows after writing %d", n, len(msgs))
	}
}

func logMsg(exporter string, at time.Time, seq uint64, severity uint8, app, text string) syslogx.Message {
	return syslogx.Message{
		ReceivedAt: at, Exporter: netip.MustParseAddr(exporter), Seq: seq,
		Facility: 23, Severity: severity, Hostname: "sw1.example.com", App: app, Text: text,
		Format: syslogx.FormatRFC3164,
	}
}

func logsOf(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, q store.DeviceLogsQuery) store.DeviceLogsPage {
	t.Helper()
	if q.Range == (store.TimeRange{}) {
		q.Range = store.TrailingWindow(time.Hour)
	}
	page, err := store.QueryDeviceLogs(ctx, conn, netip.MustParseAddr(exporter), q)
	if err != nil {
		t.Fatalf("query device logs for %s: %v", exporter, err)
	}
	return page
}

func logTexts(page store.DeviceLogsPage) []string {
	out := make([]string, 0, len(page.Logs))
	for _, l := range page.Logs {
		out = append(out, l.Message)
	}
	return out
}

// The migration creates the table with the sort key, partitioning and
// TTL the reader and cmd/init rely on, can run again without error or
// change, and nothing turns a syslog sender into a device.
func TestDeviceLogs_Migration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	now := time.Now().UTC().Truncate(time.Millisecond)
	writeLogs(ctx, t, conn, logMsg("203.0.113.9", now, 1, 5, "Ebra", "port up"))
	rerunMigration(ctx, t, conn, deviceLogsMigration)
	rerunMigration(ctx, t, conn, deviceLogsMigration)

	var n uint64
	if err := conn.QueryRow(ctx, `SELECT count() FROM device_logs`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("rows after re-running the migration = %d, want 1", n)
	}

	var engine, create string
	if err := conn.QueryRow(ctx, `SELECT engine, create_table_query FROM system.tables WHERE database = currentDatabase() AND name = 'device_logs'`).Scan(&engine, &create); err != nil {
		t.Fatalf("read system.tables: %v", err)
	}
	if engine != "MergeTree" {
		t.Errorf("engine = %q, want MergeTree", engine)
	}
	for _, want := range []string{"PARTITION BY toYYYYMMDD(received_at)", "ORDER BY (exporter, received_at, seq)", "TTL toDateTime(received_at)"} {
		if !strings.Contains(create, want) {
			t.Errorf("create_table_query lacks %q:\n%s", want, create)
		}
	}
	// cmd/init reads the TTL back in this form before it applies the
	// retention setting.
	days, ok, err := store.CurrentTTLDays(ctx, conn, "device_logs")
	if err != nil || !ok || days != 14 {
		t.Errorf("CurrentTTLDays = %d, %v, %v; want 14, true, nil", days, ok, err)
	}

	// Syslog alone must never make a sender a device: no materialized
	// view reads device_logs, and the sender is not "heard from".
	var views uint64
	if err := conn.QueryRow(ctx, `SELECT count() FROM system.tables WHERE database = currentDatabase() AND engine = 'MaterializedView' AND create_table_query LIKE '%device_logs%'`).Scan(&views); err != nil {
		t.Fatalf("count views: %v", err)
	}
	if views != 0 {
		t.Errorf("%d materialized view(s) read device_logs; none may", views)
	}
	if seen := readLastSeen(ctx, t, conn); len(seen) != 0 {
		t.Errorf("exporter_last_seen after syslog only = %v, want empty", seen)
	}
	page, err := store.QueryDiscovered(ctx, conn, "pending", 100, 0)
	if err != nil {
		t.Fatalf("query discovered: %v", err)
	}
	if len(page.Rows) != 0 {
		t.Errorf("Discovered inbox after syslog only = %+v, want empty", page.Rows)
	}
}

// A message goes through the batcher and comes back whole: receive
// time to the millisecond, no device time as nil, the truncated flag,
// and an IPv4 sender found by its plain address.
func TestLogBatcher_RoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	now := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Minute)
	withStamp := now.Add(123 * time.Millisecond)
	deviceTime := now.Add(-3 * time.Second).Truncate(time.Millisecond)
	writeLogs(ctx, t, conn,
		syslogx.Message{
			ReceivedAt: now, Exporter: netip.MustParseAddr("192.0.2.10"), Seq: 7,
			Facility: 23, Severity: 5, Text: strings.Repeat("x", syslogx.MaxMessageBytes), Truncated: true,
			Format: syslogx.FormatRaw,
		},
		syslogx.Message{
			ReceivedAt: withStamp, Exporter: netip.MustParseAddr("192.0.2.10"), Seq: 8,
			Facility: 4, Severity: 6, Hostname: "sw1.example.com", App: "sshd", ProcID: "4721", MsgID: "ID47",
			Text: "Accepted publickey for admin from 192.0.2.7", DeviceTime: deviceTime,
			Format: syslogx.FormatRFC5424,
		},
		syslogx.Message{
			ReceivedAt: now, Exporter: netip.MustParseAddr("2001:db8::10"), Seq: 9,
			Severity: 3, Text: "from an IPv6 sender", Format: syslogx.FormatRaw,
		},
	)

	page := logsOf(ctx, t, conn, "192.0.2.10", store.DeviceLogsQuery{})
	if len(page.Logs) != 2 || page.HasMore || page.NextBefore != "" {
		t.Fatalf("page = %d rows, has_more %v, next %q; want 2, false, empty", len(page.Logs), page.HasMore, page.NextBefore)
	}
	newest, older := page.Logs[0], page.Logs[1]
	if !newest.ReceivedAt.Equal(withStamp) || !older.ReceivedAt.Equal(now) {
		t.Errorf("receive times = %v, %v; want %v, %v (to the millisecond, newest first)", newest.ReceivedAt, older.ReceivedAt, withStamp, now)
	}
	if newest.DeviceTime == nil || !newest.DeviceTime.Equal(deviceTime) {
		t.Errorf("device_time = %v, want %v", newest.DeviceTime, deviceTime)
	}
	if older.DeviceTime != nil {
		t.Errorf("device_time of a message without a stamp = %v, want nil", older.DeviceTime)
	}
	if newest.Facility != 4 || newest.Severity != 6 || newest.Hostname != "sw1.example.com" || newest.App != "sshd" ||
		newest.ProcID != "4721" || newest.MsgID != "ID47" || newest.Format != syslogx.FormatRFC5424 || newest.Truncated {
		t.Errorf("stored fields came back changed: %+v", newest)
	}
	if !older.Truncated || len(older.Message) != syslogx.MaxMessageBytes || older.Format != syslogx.FormatRaw {
		t.Errorf("truncated message: truncated %v, len %d, format %q", older.Truncated, len(older.Message), older.Format)
	}
	wantID := store.DeviceLogCursor{ReceivedMs: withStamp.UnixMilli(), Seq: 8}.String()
	if newest.ID != wantID {
		t.Errorf("id = %q, want %q", newest.ID, wantID)
	}

	v6 := logsOf(ctx, t, conn, "2001:db8::10", store.DeviceLogsQuery{})
	if len(v6.Logs) != 1 || v6.Logs[0].Message != "from an IPv6 sender" {
		t.Errorf("IPv6 sender's logs = %+v", v6.Logs)
	}
	// An address with no messages is an empty list, not an error and
	// not nil (the API answers "logs": []).
	none := logsOf(ctx, t, conn, "192.0.2.99", store.DeviceLogsQuery{})
	if none.Logs == nil || len(none.Logs) != 0 || none.HasMore {
		t.Errorf("no messages: logs %v (nil %v), has_more %v", none.Logs, none.Logs == nil, none.HasMore)
	}
}

func TestQueryDeviceLogs_Filters(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	const dev, other = "192.0.2.10", "192.0.2.11"
	base := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }
	writeLogs(ctx, t, conn,
		logMsg(dev, at(1), 1, 7, "Ebra", "debug chatter"),
		logMsg(dev, at(2), 2, 6, "Ebra", "info line"),
		logMsg(dev, at(3), 3, 5, "Ebra", "%LINEPROTO-5-UPDOWN: Line protocol on Interface Ethernet1, changed state to down"),
		logMsg(dev, at(4), 4, 4, "Bgp", "warning: peer 192.0.2.1 slow"),
		logMsg(dev, at(5), 5, 3, "Bgp", "%BGP-3-NOTIFICATION: sent to neighbor 192.0.2.1"),
		logMsg(dev, at(6), 6, 2, "Fru", "critical: fan tray 2 failed"),
		logMsg(dev, at(7), 7, 0, "Kernel", "100% of memory in use_now"),
		logMsg(other, at(8), 8, 0, "Ebra", "another device's emergency"),
	)

	t.Run("newest first, one device only", func(t *testing.T) {
		page := logsOf(ctx, t, conn, dev, store.DeviceLogsQuery{})
		if len(page.Logs) != 7 || page.HasMore {
			t.Fatalf("got %d rows, has_more %v; want 7, false", len(page.Logs), page.HasMore)
		}
		for i := 1; i < len(page.Logs); i++ {
			if page.Logs[i].ReceivedAt.After(page.Logs[i-1].ReceivedAt) {
				t.Fatalf("row %d is newer than the row before it: %v", i, logTexts(page))
			}
		}
		for _, l := range page.Logs {
			if strings.Contains(l.Message, "another device") {
				t.Fatalf("another exporter's row returned: %v", logTexts(page))
			}
		}
	})

	t.Run("severity keeps this bad or worse", func(t *testing.T) {
		sev := uint8(3)
		page := logsOf(ctx, t, conn, dev, store.DeviceLogsQuery{MaxSeverity: &sev})
		if len(page.Logs) != 3 {
			t.Fatalf("severity<=3 returned %d rows (%v), want 3", len(page.Logs), logTexts(page))
		}
		for _, l := range page.Logs {
			if l.Severity > 3 {
				t.Errorf("severity %d returned for max 3", l.Severity)
			}
		}
		zero := uint8(0)
		if page := logsOf(ctx, t, conn, dev, store.DeviceLogsQuery{MaxSeverity: &zero}); len(page.Logs) != 1 {
			t.Errorf("severity<=0 returned %d rows, want 1 (a zero filter is a filter, not 'unset')", len(page.Logs))
		}
	})

	t.Run("text matches message or app, any case, literally", func(t *testing.T) {
		for text, want := range map[string]int{
			"lineproto": 1, // message, case-insensitive
			"bgp":       2, // app "Bgp" on both; one also has it in the message
			"FRU":       1, // app only
			"%":         3, // a percent sign is itself, not "anything"
			"_":         1, // so is an underscore: only "use_now" has one
			"100%":      1,
			"nomatch":   0,
			"' OR 1=1":  0, // bound as a value
			`\`:         0, // a backslash is itself too
		} {
			page := logsOf(ctx, t, conn, dev, store.DeviceLogsQuery{Text: text})
			if len(page.Logs) != want {
				t.Errorf("text %q returned %d rows (%v), want %d", text, len(page.Logs), logTexts(page), want)
			}
		}
	})

	t.Run("severity and text together", func(t *testing.T) {
		sev := uint8(4)
		page := logsOf(ctx, t, conn, dev, store.DeviceLogsQuery{MaxSeverity: &sev, Text: "bgp"})
		if len(page.Logs) != 2 {
			t.Errorf("got %d rows (%v), want 2", len(page.Logs), logTexts(page))
		}
	})

	t.Run("absolute range", func(t *testing.T) {
		page := logsOf(ctx, t, conn, dev, store.DeviceLogsQuery{Range: store.AbsoluteRange(at(3), at(6))})
		// [from, to): seconds 3, 4 and 5.
		if len(page.Logs) != 3 || page.Logs[0].Severity != 3 || page.Logs[2].Severity != 5 {
			t.Errorf("range rows = %v, want the three from seconds 3..5", logTexts(page))
		}
	})

	t.Run("limit and has_more", func(t *testing.T) {
		page := logsOf(ctx, t, conn, dev, store.DeviceLogsQuery{Limit: 7})
		if len(page.Logs) != 7 || page.HasMore || page.NextBefore != "" {
			t.Errorf("limit equal to the row count: %d rows, has_more %v, next %q", len(page.Logs), page.HasMore, page.NextBefore)
		}
		page = logsOf(ctx, t, conn, dev, store.DeviceLogsQuery{Limit: 6})
		if len(page.Logs) != 6 || !page.HasMore || page.NextBefore != page.Logs[5].ID {
			t.Errorf("limit one under: %d rows, has_more %v, next %q", len(page.Logs), page.HasMore, page.NextBefore)
		}
	})
}

// Paging must neither repeat nor skip a row when several arrive in the
// same millisecond, which is what a reload or a flap storm produces.
func TestQueryDeviceLogs_PagesWithinOneMillisecond(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	const dev = "192.0.2.10"
	same := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Minute)
	// seq as the listener assigns it: far beyond what a float holds
	// exactly, so a cursor that lost precision would repeat rows.
	const seqBase = uint64(1797500000000000000)
	writeLogs(ctx, t, conn,
		logMsg(dev, same, seqBase+1, 5, "Ebra", "m1"),
		logMsg(dev, same, seqBase+2, 5, "Ebra", "m2"),
		logMsg(dev, same, seqBase+3, 5, "Ebra", "m3"),
		logMsg(dev, same, seqBase+4, 5, "Ebra", "m4"),
		logMsg(dev, same, seqBase+5, 5, "Ebra", "m5"),
		logMsg(dev, same.Add(-time.Millisecond), seqBase+9, 5, "Ebra", "m0"),
	)

	var got []string
	var before *store.DeviceLogCursor
	for pageNo := 1; ; pageNo++ {
		if pageNo > 4 {
			t.Fatalf("paging did not end; rows so far %v", got)
		}
		page := logsOf(ctx, t, conn, dev, store.DeviceLogsQuery{Limit: 2, Before: before})
		got = append(got, logTexts(page)...)
		if !page.HasMore {
			if page.NextBefore != "" {
				t.Errorf("last page carries next_before %q", page.NextBefore)
			}
			break
		}
		cur, err := store.ParseDeviceLogCursor(page.NextBefore)
		if err != nil {
			t.Fatalf("page %d next_before %q: %v", pageNo, page.NextBefore, err)
		}
		before = &cur
	}
	want := []string{"m5", "m4", "m3", "m2", "m1", "m0"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("paged rows = %v, want %v (no repeat, no gap)", got, want)
	}
}

// A hidden sender's logs are stored but not served, exactly like its
// device page; un-hiding it serves them from the first message.
func TestQueryDeviceLogs_HiddenSenders(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)
	conn := h.Conn

	const ignored, pending, syslogOnly = "192.0.2.20", "192.0.2.21", "192.0.2.22"
	now := time.Now().UTC().Truncate(time.Millisecond)
	writeLogs(ctx, t, conn,
		logMsg(ignored, now.Add(-time.Minute), 1, 5, "Ebra", "from the ignored one"),
		logMsg(pending, now.Add(-time.Minute), 2, 5, "Ebra", "from the pending one"),
		logMsg(syslogOnly, now.Add(-time.Minute), 3, 5, "Ebra", "from a host that only sends syslog"),
	)
	query := func(exporter string) (store.DeviceLogsPage, error) {
		return store.QueryDeviceLogs(ctx, conn, netip.MustParseAddr(exporter), store.DeviceLogsQuery{Range: store.TrailingWindow(time.Hour)})
	}

	decide(ctx, t, conn, store.DecisionIgnored, now.Add(-30*time.Second), ignored)
	if _, err := query(ignored); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("ignored sender: err = %v, want ErrNotFound", err)
	}

	// Approval mode: a sender heard from with no decision is pending.
	setMode(ctx, t, conn, store.NewDevicesApproval)
	insertFlowsFrom(ctx, t, conn, pending, now)
	if _, err := query(pending); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("pending sender in approval mode: err = %v, want ErrNotFound", err)
	}
	// A host that only ever sent syslog was never "heard from", so it
	// is not pending and not a device; its messages are kept and can
	// be read by address.
	if page, err := query(syslogOnly); err != nil || len(page.Logs) != 1 {
		t.Errorf("syslog-only sender: %d rows, err %v; want 1, nil", len(page.Logs), err)
	}

	// Adding the pending sender shows what it logged while it waited.
	decide(ctx, t, conn, store.DecisionAdded, time.Now().UTC(), pending)
	page, err := query(pending)
	if err != nil || len(page.Logs) != 1 || page.Logs[0].Message != "from the pending one" {
		t.Errorf("after adding the pending sender: %+v, err %v", page.Logs, err)
	}
}
