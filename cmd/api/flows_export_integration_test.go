//go:build integration

// Integration test for GET /api/flows/export.csv against a real
// ClickHouse: filters, order, the row limit and its truncation flag,
// the file name, and the CSV-injection guard on device-chosen names.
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

	t.Run("filtered, ordered and capped", func(t *testing.T) {
		rec, records := exportCSV(t, h, rangeQ+"&exporter=10.0.0.1&sort=observed&dir=asc&limit=2")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Type"); got != "text/csv; charset=utf-8" {
			t.Errorf("content type = %q", got)
		}
		wantName := `attachment; filename="flowscope-flows-` +
			t0.Add(-time.Minute).Format("20060102T150405Z") + "-" + t0.Add(time.Minute).Format("20060102T150405Z") +
			`-first-2-rows.csv"`
		if got := rec.Header().Get("Content-Disposition"); got != wantName {
			t.Errorf("content disposition = %q, want %q", got, wantName)
		}
		for hdr, want := range map[string]string{"X-Flowscope-Rows": "2", "X-Flowscope-Limit": "2", "X-Flowscope-Truncated": "true"} {
			if got := rec.Header().Get(hdr); got != want {
				t.Errorf("%s = %q, want %q", hdr, got, want)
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

	t.Run("exactly the limit is not truncated", func(t *testing.T) {
		rec, records := exportCSV(t, h, rangeQ+"&exporter=10.0.0.1&sort=bytes&dir=desc&limit=3")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-Flowscope-Truncated"); got != "false" {
			t.Errorf("truncated = %q, want false", got)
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
		if len(records) != 4 || rec.Header().Get("X-Flowscope-Truncated") != "false" {
			t.Errorf("got %d records, truncated %s; want header + 3, false", len(records), rec.Header().Get("X-Flowscope-Truncated"))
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
		// The name's range takes in the row: it starts an hour before the
		// request and ends just after the row.
		name := rec.Header().Get("Content-Disposition")
		var fromS, toS string
		if i := strings.Index(name, "flowscope-flows-"); i >= 0 && len(name) >= i+16+33 {
			fromS, toS = name[i+16:i+32], name[i+33:i+49]
		}
		fromT, err1 := time.Parse("20060102T150405Z", fromS)
		toT, err2 := time.Parse("20060102T150405Z", toS)
		wantTo := ahead.Truncate(time.Second).Add(time.Second)
		if err1 != nil || err2 != nil || !toT.Equal(wantTo) ||
			fromT.Before(before.Add(-time.Hour)) || fromT.After(before.Add(-time.Hour+5*time.Second)) {
			t.Errorf("file name %q: want it to run from an hour before the request to %s", name, wantTo.Format("20060102T150405Z"))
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
	})
}
