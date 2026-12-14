//go:build integration

// Integration tests for GET /api/flows/export.csv and
// /api/flows/export/count against a real ClickHouse: filters, order, an
// explicit limit, the file name, the CSV-injection guard on
// device-chosen names, and an export of more rows than the old
// 100,000-row cap allowed.
//
// Run with:
//
//	go test -tags=integration ./cmd/api/...
package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

func ipv6Bytes(s string) net.IP {
	a := netip.MustParseAddr(s).As16()
	return a[:]
}

type exportFixture struct {
	at       time.Time
	exporter string
	srcPort  uint16
	bytes    uint64
}

func insertExportFlows(ctx context.Context, t *testing.T, conn driver.Conn, rows ...exportFixture) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO flows (
        observed, exporter, src_addr, dst_addr, src_port, dst_port, proto, bytes, packets, source)`)
	if err != nil {
		t.Fatalf("prepare flows batch: %v", err)
	}
	for _, r := range rows {
		if err := batch.Append(r.at, ipv6Bytes(r.exporter), ipv6Bytes("192.0.2.1"), ipv6Bytes("2001:db8::7"),
			r.srcPort, uint16(443), uint8(6), r.bytes, uint64(1), "sflow.v5"); err != nil {
			t.Fatalf("append flow: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send flows: %v", err)
	}
}

func exportCSV(t *testing.T, h *handlers, query string) (*httptest.ResponseRecorder, [][]string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.flowsExport(rec, httptest.NewRequest(http.MethodGet, "/api/flows/export.csv?"+query, nil))
	if rec.Code != http.StatusOK {
		return rec, nil
	}
	records, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
	if err != nil {
		t.Fatalf("parse CSV: %v\n%s", err, rec.Body.String())
	}
	return rec, records
}

func TestFlowsExport_CSV(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ch := integration.StartClickHouse(t, ctx)
	t.Cleanup(ch.Cleanup)
	ch.Truncate(ctx, t)

	// The devices name themselves with spreadsheet formulas: one at the
	// start of the name, one after a ";" (a cell break in semicolon
	// locales).
	for exporter, name := range map[string]string{
		"10.0.0.1": `=HYPERLINK("http://x")`,
		"10.0.0.2": `core;=HYPERLINK("http://x");`,
	} {
		if err := ch.Conn.Exec(ctx, `INSERT INTO device_inventory
            (polled_at, exporter, sys_descr, sys_object_id, sys_uptime_ms, sys_name, sys_location,
             sys_contact, iface_count, poll_duration_ms, poll_status)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			time.Now().UTC(), ipv6Bytes(exporter), "", "", uint64(0), name, "",
			"", uint32(0), uint32(0), "ok"); err != nil {
			t.Fatalf("insert inventory: %v", err)
		}
	}
	t0 := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second).Add(250 * time.Millisecond)
	insertExportFlows(ctx, t, ch.Conn,
		exportFixture{t0, "10.0.0.1", 1001, 300},
		exportFixture{t0.Add(time.Second), "10.0.0.1", 1002, 100},
		exportFixture{t0.Add(2 * time.Second), "10.0.0.1", 1003, 200},
		exportFixture{t0.Add(time.Second), "10.0.0.2", 2001, 999},
	)
	h := &handlers{conn: ch.Conn}
	from := t0.Add(-time.Minute).Format(time.RFC3339)
	to := t0.Add(time.Minute).Format(time.RFC3339)
	rangeQ := "from=" + from + "&to=" + to

	t.Run("filtered, ordered and limited on request", func(t *testing.T) {
		rec, records := exportCSV(t, h, rangeQ+"&exporter=10.0.0.1&sort=observed&dir=asc&limit=2")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Type"); got != "text/csv; charset=utf-8" {
			t.Errorf("content type = %q", got)
		}
		wantName := `attachment; filename="flowscope-flows-` +
			t0.Add(-time.Minute).Format("20060102T150405Z") + "-" + t0.Add(time.Minute).Format("20060102T150405Z") +
			`.csv"`
		if got := rec.Header().Get("Content-Disposition"); got != wantName {
			t.Errorf("content disposition = %q, want %q", got, wantName)
		}
		// The row count is not known when the headers go out, so no
		// header claims one.
		for _, hdr := range []string{"X-Flowscope-Rows", "X-Flowscope-Limit", "X-Flowscope-Truncated", "Content-Length"} {
			if got := rec.Header().Get(hdr); got != "" {
				t.Errorf("%s = %q, want it absent", hdr, got)
			}
		}
		if len(records) != 3 {
			t.Fatalf("got %d CSV records, want header + 2: %q", len(records), records)
		}
		if strings.Join(records[0], ",") != strings.Join(flowExportColumns, ",") {
			t.Errorf("header = %q", records[0])
		}
		first := records[1]
		if first[0] != t0.Format("2006-01-02T15:04:05.000Z") || first[1] != "10.0.0.1" ||
			first[2] != `'=HYPERLINK("http://x")` || first[4] != "1001" || first[5] != "2001:db8::7" || first[8] != "300" {
			t.Errorf("first row = %q", first)
		}
		if records[2][4] != "1002" {
			t.Errorf("second row src_port = %q, want 1002 (oldest first)", records[2][4])
		}
	})

	t.Run("without a limit every row, in the order asked for", func(t *testing.T) {
		rec, records := exportCSV(t, h, rangeQ+"&exporter=10.0.0.1&sort=bytes&dir=desc")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if got := exportCount(t, h, rangeQ+"&exporter=10.0.0.1"); got != 3 {
			t.Errorf("count = %d, want 3", got)
		}
		var bytes []string
		for _, r := range records[1:] {
			bytes = append(bytes, r[8])
		}
		if strings.Join(bytes, ",") != "300,200,100" {
			t.Errorf("bytes column = %v, want largest first", bytes)
		}
	})

	t.Run("a trailing window is named after the window ending now", func(t *testing.T) {
		before := time.Now().UTC().Truncate(time.Second)
		rec, records := exportCSV(t, h, "window=1h&exporter=10.0.0.1")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if len(records) != 4 {
			t.Errorf("got %d records, want header + 3", len(records))
		}
		name := rec.Header().Get("Content-Disposition")
		var fromS, toS string
		if i := strings.Index(name, "flowscope-flows-"); i >= 0 && len(name) >= i+16+33 {
			fromS, toS = name[i+16:i+32], name[i+33:i+49]
		}
		fromT, err1 := time.Parse("20060102T150405Z", fromS)
		toT, err2 := time.Parse("20060102T150405Z", toS)
		if err1 != nil || err2 != nil || toT.Sub(fromT) != time.Hour || toT.Before(before) || toT.After(before.Add(5*time.Second)) {
			t.Errorf("file name %q does not span the hour ending now", name)
		}
	})

	t.Run("a trailing window includes rows stamped ahead of now, as the list does", func(t *testing.T) {
		// An exporter whose clock runs fast stamps its flows in the future.
		// A trailing window has no upper bound, so the Investigate list
		// shows them, and the export of that view must hold them too.
		ahead := time.Now().UTC().Add(3 * time.Minute).Truncate(time.Second).Add(500 * time.Millisecond)
		insertExportFlows(ctx, t, ch.Conn, exportFixture{ahead, "10.0.0.3", 3001, 42})
		before := time.Now().UTC().Truncate(time.Second)
		rec, records := exportCSV(t, h, "window=1h&exporter=10.0.0.3")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if len(records) != 2 || records[1][4] != "3001" || records[1][0] != ahead.Format("2006-01-02T15:04:05.000Z") {
			t.Errorf("export = %q, want header + the flow stamped 3 minutes ahead", records)
		}
		listRec := httptest.NewRecorder()
		h.flowsList(listRec, httptest.NewRequest(http.MethodGet, "/api/flows/list?window=1h&exporter=10.0.0.3", nil))
		var list struct {
			Flows []store.RecentFlow `json:"flows"`
		}
		if err := json.Unmarshal(listRec.Body.Bytes(), &list); err != nil || len(list.Flows) != 1 || list.Flows[0].SrcPort != 3001 {
			t.Errorf("list = %s (err %v), want the same flow", listRec.Body.String(), err)
		}
		// The name is sent before any row is read, so it is the window
		// that was asked for, the hour ending at the request, even
		// though this row is stamped after its end.
		name := rec.Header().Get("Content-Disposition")
		var fromS, toS string
		if i := strings.Index(name, "flowscope-flows-"); i >= 0 && len(name) >= i+16+33 {
			fromS, toS = name[i+16:i+32], name[i+33:i+49]
		}
		fromT, err1 := time.Parse("20060102T150405Z", fromS)
		toT, err2 := time.Parse("20060102T150405Z", toS)
		if err1 != nil || err2 != nil || toT.Sub(fromT) != time.Hour || toT.Before(before) || toT.After(before.Add(5*time.Second)) {
			t.Errorf("file name %q does not span the hour ending at the request", name)
		}
		if got := exportCount(t, h, "window=1h&exporter=10.0.0.3"); got != 1 {
			t.Errorf("count = %d, want the 1 row the export holds", got)
		}
	})

	t.Run("a name with a semicolon cannot start a cell", func(t *testing.T) {
		rec, records := exportCSV(t, h, rangeQ+"&exporter=10.0.0.2")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if len(records) != 2 || records[1][2] != `core,=HYPERLINK("http://x"),` {
			t.Errorf("records = %q, want the name with each semicolon made a comma", records)
		}
		if strings.Contains(rec.Body.String(), ";") {
			t.Errorf("body holds a semicolon: %q", rec.Body.String())
		}
	})

	t.Run("a bad filter is a 400 with a JSON error", func(t *testing.T) {
		rec, _ := exportCSV(t, h, rangeQ+"&exporter=not-an-ip")
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error"`) {
			t.Errorf("status = %d body = %s, want 400 with an error", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Disposition"); got != "" {
			t.Errorf("content disposition = %q on an error", got)
		}
		crec := httptest.NewRecorder()
		h.flowsExportCount(crec, httptest.NewRequest(http.MethodGet, "/api/flows/export/count?"+rangeQ+"&exporter=not-an-ip", nil))
		if crec.Code != http.StatusBadRequest || !strings.Contains(crec.Body.String(), `"error"`) {
			t.Errorf("count: status = %d body = %s, want 400 with an error", crec.Code, crec.Body.String())
		}
	})
}

// exportCount asks /api/flows/export/count and returns its rows.
func exportCount(t *testing.T, h *handlers, query string) uint64 {
	t.Helper()
	rec := httptest.NewRecorder()
	h.flowsExportCount(rec, httptest.NewRequest(http.MethodGet, "/api/flows/export/count?"+query, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("count: status = %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Rows *uint64 `json:"rows"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Rows == nil {
		t.Fatalf("count: body = %s (err %v), want {\"rows\": N}", rec.Body.String(), err)
	}
	return *body.Rows
}

// insertManyFlows writes n flows from exporter in one INSERT ... SELECT:
// one a millisecond from base on, source ports cycling 1000, 1001,
// 1002, each row's bytes its number plus one.
func insertManyFlows(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, base time.Time, n int) {
	t.Helper()
	if err := conn.Exec(ctx, `
INSERT INTO flows (observed, exporter, src_addr, dst_addr, src_port, dst_port, proto, bytes, packets, source)
SELECT fromUnixTimestamp64Milli(toInt64(?) + toInt64(number), 'UTC'),
       toIPv6(?), toIPv6('::ffff:198.51.100.7'), toIPv6('::ffff:203.0.113.9'),
       toUInt16(1000 + number % 3), toUInt16(443), toUInt8(6), number + 1, toUInt64(1), 'sflow.v5'
FROM numbers(?)`, base.UnixMilli(), "::ffff:"+exporter, uint64(n)); err != nil {
		t.Fatalf("insert %d flows for %s: %v", n, exporter, err)
	}
}

// The export has no row cap: 150,000 matching rows, half as many again
// as the cap it used to have, all arrive, and the count the SPA shows
// beforehand agrees.
func TestFlowsExport_NoRowCap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	ch := integration.StartClickHouse(t, ctx)
	t.Cleanup(ch.Cleanup)
	ch.Truncate(ctx, t)

	const many = 150_000
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
	insertManyFlows(ctx, t, ch.Conn, "192.0.2.50", base, many)
	h := &handlers{conn: ch.Conn}
	rangeQ := "from=" + base.Add(-time.Minute).Format(time.RFC3339) + "&to=" + base.Add(10*time.Minute).Format(time.RFC3339)

	// dataRows exports query and returns its data rows.
	dataRows := func(t *testing.T, query string) [][]string {
		t.Helper()
		rec, records := exportCSV(t, h, query)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if len(records) == 0 || strings.Join(records[0], ",") != strings.Join(flowExportColumns, ",") {
			t.Fatalf("no header row")
		}
		return records[1:]
	}

	t.Run("every row, in order", func(t *testing.T) {
		rows := dataRows(t, rangeQ+"&sort=observed&dir=asc")
		if len(rows) != many {
			t.Fatalf("export holds %d rows, want %d", len(rows), many)
		}
		if got := exportCount(t, h, rangeQ); got != many {
			t.Errorf("count = %d, want %d", got, many)
		}
		if first, last := rows[0][0], rows[many-1][0]; first != base.Format("2006-01-02T15:04:05.000Z") ||
			last != base.Add((many-1)*time.Millisecond).Format("2006-01-02T15:04:05.000Z") {
			t.Errorf("first and last rows observed at %s and %s, want the oldest and the newest flow", first, last)
		}
		// The stamps have a fixed width, so text order is time order.
		for i := 1; i < len(rows); i++ {
			if rows[i][0] < rows[i-1][0] {
				t.Fatalf("row %d (%s) comes after a later row (%s)", i+1, rows[i][0], rows[i-1][0])
			}
		}
	})

	t.Run("a filter narrows the export and the count alike", func(t *testing.T) {
		rows := dataRows(t, rangeQ+"&src_port=1001")
		if len(rows) != many/3 {
			t.Fatalf("export holds %d rows, want %d", len(rows), many/3)
		}
		for i, r := range rows {
			if r[4] != "1001" {
				t.Fatalf("row %d has src_port %s, want 1001", i+1, r[4])
			}
		}
		if got := exportCount(t, h, rangeQ+"&src_port=1001"); got != many/3 {
			t.Errorf("count = %d, want %d", got, many/3)
		}
	})

	t.Run("an explicit limit above the old cap is honoured", func(t *testing.T) {
		if rows := dataRows(t, rangeQ+"&limit=120000"); len(rows) != 120_000 {
			t.Errorf("export holds %d rows, want 120000", len(rows))
		}
	})

	t.Run("a hidden sender is left out of the export and the count", func(t *testing.T) {
		insertManyFlows(ctx, t, ch.Conn, "192.0.2.51", base, 1000)
		if rows := dataRows(t, rangeQ); len(rows) != many+1000 {
			t.Fatalf("with a second sender the export holds %d rows, want %d", len(rows), many+1000)
		}
		if got := exportCount(t, h, rangeQ); got != many+1000 {
			t.Errorf("with a second sender count = %d, want %d", got, many+1000)
		}
		// Forgotten just after the insert above stamped it as heard.
		if err := store.ForgetDevice(ctx, ch.Conn, netip.MustParseAddr("192.0.2.51"), time.Now().UTC().Add(time.Second), "tester"); err != nil {
			t.Fatalf("forget: %v", err)
		}
		rows := dataRows(t, rangeQ)
		if len(rows) != many {
			t.Fatalf("export holds %d rows, want the %d of the sender still shown", len(rows), many)
		}
		for i, r := range rows {
			if r[1] != "192.0.2.50" {
				t.Fatalf("row %d is from %s, a hidden sender", i+1, r[1])
			}
		}
		if got := exportCount(t, h, rangeQ); got != many {
			t.Errorf("count = %d, want %d", got, many)
		}
		// A filter that names the hidden sender shows nothing either.
		if rows := dataRows(t, rangeQ+"&exporter=192.0.2.51"); len(rows) != 0 {
			t.Errorf("filtered on the hidden sender the export holds %d rows, want none", len(rows))
		}
		if got := exportCount(t, h, rangeQ+"&exporter=192.0.2.51"); got != 0 {
			t.Errorf("filtered on the hidden sender count = %d, want 0", got)
		}
	})
}
