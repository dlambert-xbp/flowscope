package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/authz"
	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

func TestCSVText_NeutralisesFormulas(t *testing.T) {
	cases := map[string]string{
		"":                  "",
		"leaf-01":           "leaf-01",
		"core sw 1":         "core sw 1",
		"a=b":               "a=b",
		"=HYPERLINK(\"x\")": "'=HYPERLINK(\"x\")",
		"+1":                "'+1",
		"-1":                "'-1",
		"@SUM(A1)":          "'@SUM(A1)",
		" =1":               "' =1",
		// Control characters are dropped, wherever they are.
		"\tx":    "x",
		"\t=1":   "'=1",
		"\r=1":   "'=1",
		"\n=1":   "'=1",
		"x\n=1":  "x=1",
		"a\x7fb": "ab",
		// ';' starts a cell in semicolon-locale spreadsheets.
		"x;=1+1;":   "x,=1+1,",
		"x;\"=1+1;": "x,\"=1+1,",
		"x;+1":      "x,+1",
	}
	for in, want := range cases {
		if got := csvText(in); got != want {
			t.Errorf("csvText(%q) = %q, want %q", in, got, want)
		}
	}
}

// However a spreadsheet splits the file, comma-separated or (in many
// European locales) semicolon-separated, no cell may start with a
// formula character taken from a device-chosen name.
func TestFlowCSV_NoCellStartsAFormula(t *testing.T) {
	for _, name := range []string{
		`core;=HYPERLINK("http://x");`,
		`x;"=1+1;`,
		"x\t=1+1",
		"x\r\n=1+1",
		`=HYPERLINK("http://x")`,
	} {
		var buf bytes.Buffer
		cw := csv.NewWriter(&buf)
		_ = cw.Write(flowCSVRecord(store.RecentFlow{Exporter: "10.0.0.1", ExporterName: name, Source: "sflow.v5"}))
		cw.Flush()
		line := buf.String()
		if strings.Count(line, "\n") != 1 {
			t.Errorf("name %q: the record spans %d lines: %q", name, strings.Count(line, "\n"), line)
		}
		for _, sep := range []rune{',', ';', '\t'} {
			r := csv.NewReader(strings.NewReader(line))
			r.Comma = sep
			r.LazyQuotes = true
			r.FieldsPerRecord = -1
			fields, err := r.Read()
			if err != nil {
				t.Errorf("name %q, separator %q: %v", name, sep, err)
				continue
			}
			for _, f := range fields {
				if s := strings.TrimLeft(f, ` "`); s != "" && strings.ContainsRune("=+-@", rune(s[0])) {
					t.Errorf("name %q, separator %q: cell %q starts a formula (line %q)", name, sep, f, line)
				}
			}
		}
	}
}

func TestFlowCSVRecord(t *testing.T) {
	f := store.RecentFlow{
		Observed:      time.Date(2026, 12, 11, 18, 7, 20, 123_000_000, time.FixedZone("EST", -5*3600)),
		Exporter:      "10.0.0.1",
		ExporterName:  "=cmd",
		SrcAddr:       "192.0.2.1",
		DstAddr:       "2001:db8::7",
		SrcPort:       51515,
		DstPort:       443,
		Proto:         6,
		Bytes:         1 << 40,
		Packets:       12,
		InputIfIndex:  3,
		OutputIfIndex: 4,
		SrcAS:         65001,
		DstAS:         4294967295,
		TCPFlags:      0x1b,
		Source:        "sflow.v5",
		SamplingRate:  1024,
	}
	want := []string{
		"2026-12-11T23:07:20.123Z", "10.0.0.1", "'=cmd",
		"192.0.2.1", "51515", "2001:db8::7", "443", "6",
		"1099511627776", "12", "3", "4",
		"65001", "4294967295", "27", "sflow.v5", "1024",
	}
	got := flowCSVRecord(f)
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("record =\n%q\nwant\n%q", got, want)
	}
	if len(got) != len(flowExportColumns) {
		t.Errorf("record has %d fields, header %d", len(got), len(flowExportColumns))
	}
}

func TestFlowExportFileName(t *testing.T) {
	from := time.Date(2026, 12, 11, 17, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 11, 13, 15, 30, 0, time.FixedZone("EST", -5*3600))
	if got, want := flowExportFileName(from, to), "flowscope-flows-20261211T170000Z-20261211T181530Z.csv"; got != want {
		t.Errorf("file name = %q, want %q", got, want)
	}
}

func TestFlowExportGate(t *testing.T) {
	var g flowExportGate
	for i := 0; i < flowExportsMax; i++ {
		if !g.tryAcquire() {
			t.Fatalf("acquire %d refused below the limit", i+1)
		}
	}
	if g.tryAcquire() {
		t.Fatal("acquire past the limit admitted")
	}
	g.release()
	if !g.tryAcquire() {
		t.Fatal("acquire after a release refused")
	}
}

// An export arriving while the gate is full is turned away before it
// touches ClickHouse (the handler has no connection here).
func TestFlowsExport_BusyAnswersTooManyRequests(t *testing.T) {
	h := &handlers{}
	for i := 0; i < flowExportsMax; i++ {
		h.flowExports.tryAcquire()
	}
	rec := httptest.NewRecorder()
	h.flowsExport(rec, httptest.NewRequest(http.MethodGet, "/api/flows/export.csv?window=5m", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	var body struct{ Error string }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error == "" {
		t.Errorf("body = %q, want a JSON error", rec.Body.String())
	}
}

// The SPA's form post is answered in plain text, which it reads out of
// the hidden frame the answer loads in.
func TestFlowsExport_FormPostRefusalIsPlainText(t *testing.T) {
	srv, h, _ := exportServer(t, &fakeExport{n: 3}, nil)
	for i := 0; i < flowExportsMax; i++ {
		h.flowExports.tryAcquire()
	}
	resp, err := http.Post(srv.URL+"/api/flows/export.csv?window=5m", "application/x-www-form-urlencoded", strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
		t.Errorf("content type = %q, want plain text", got)
	}
	if got := strings.TrimSpace(string(body)); got != "another flow export is running; try again when it finishes" {
		t.Errorf("body = %q, want the reason alone", got)
	}
	for i := 0; i < flowExportsMax; i++ {
		h.flowExports.release()
	}

	// With a slot free the same post is the file.
	resp, err = http.Post(srv.URL+"/api/flows/export.csv?window=5m", "application/x-www-form-urlencoded", strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	records, err := csv.NewReader(resp.Body).ReadAll()
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || err != nil || len(records) != 4 {
		t.Errorf("status = %d, %d records (err %v); want 200 and the header with 3 rows", resp.StatusCode, len(records), err)
	}
	if got := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(got, "attachment") {
		t.Errorf("content disposition = %q, want an attachment", got)
	}
}

// fakeExport stands in for the ClickHouse query behind an export. It
// makes its rows one at a time, as asked, so a test can export more
// rows than it could hold.
type fakeExport struct {
	ctx context.Context
	n   int // rows to return before the end
	i   int // rows returned

	failAt  int   // with failErr set: Next fails once failAt rows have been returned
	failErr error // nil = never
	// hold set: once holdAt rows have been returned (0 = before the
	// first), Next waits for hold to close, or fails with the context's
	// error if that ends first. A failure at the same row comes after
	// the wait.
	holdAt int
	hold   chan struct{}
	// holding, when set, is closed as that wait begins.
	holding chan struct{}

	closed atomic.Bool
}

func (e *fakeExport) Next() (store.RecentFlow, bool, error) {
	if e.hold != nil && e.i == e.holdAt {
		if e.holding != nil {
			close(e.holding)
			e.holding = nil
		}
		select {
		case <-e.hold:
		case <-e.ctx.Done():
			return store.RecentFlow{}, false, e.ctx.Err()
		}
	}
	if e.failErr != nil && e.i == e.failAt {
		return store.RecentFlow{}, false, e.failErr
	}
	if e.i >= e.n {
		return store.RecentFlow{}, false, nil
	}
	e.i++
	return store.RecentFlow{
		Observed: time.Date(2026, 12, 11, 18, 0, 0, 0, time.UTC).Add(time.Duration(e.i) * time.Millisecond),
		Exporter: "192.0.2.10", ExporterName: "edge-01",
		SrcAddr: "198.51.100.7", DstAddr: "203.0.113.9",
		SrcPort: uint16(e.i), DstPort: 443, Proto: 6,
		Bytes: uint64(e.i), Packets: 1, Source: "sflow.v5",
	}, true, nil
}

func (e *fakeExport) Close() { e.closed.Store(true) }

// exportCall is what the handler asked the store for.
type exportCall struct {
	limit  int
	filter store.FlowFilter
	sort   store.FlowsListSort
	dir    store.FlowsListDir
}

// exportServer serves the export through the middleware every api
// request passes (panic recovery and the request log, as cmd/api's
// run() mounts them), reading rows from src. openErr, when set, fails
// the query before any row.
func exportServer(t *testing.T, src *fakeExport, openErr error) (*httptest.Server, *handlers, *exportCall) {
	t.Helper()
	call := &exportCall{limit: -1}
	h := &handlers{}
	h.openFlowExport = func(
		ctx context.Context, _ store.TimeRange, sort store.FlowsListSort, dir store.FlowsListDir,
		f store.FlowFilter, limit int,
	) (flowExportRows, error) {
		*call = exportCall{limit: limit, filter: f, sort: sort, dir: dir}
		if openErr != nil {
			return nil, openErr
		}
		src.ctx = ctx
		return src, nil
	}
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.Recoverer)
	r.Use(requestLogger)
	r.Get("/api/flows/export.csv", h.flowsExport)
	r.With(flowExportFormToken).Post("/api/flows/export.csv", h.flowsExport)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv, h, call
}

// slotFree waits for the handler to give its export slot back: it
// returns (or aborts) a moment after the client sees the response end.
func slotFree(t *testing.T, h *handlers) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.flowExports.mu.Lock()
		running := h.flowExports.running
		h.flowExports.mu.Unlock()
		if running == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d export slot(s) still held", running)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func aborted(reason string) float64 {
	return testutil.ToFloat64(obs.FlowExportAbortedTotal.WithLabelValues(reason))
}

// The export has no row cap: every row the query returns is in the
// file, far past the 100,000 the export used to stop at, and the
// response says nothing it cannot know up front.
func TestFlowsExport_StreamsEveryRow(t *testing.T) {
	const want = 250_000
	src := &fakeExport{n: want}
	srv, h, call := exportServer(t, src, nil)

	resp, err := http.Get(srv.URL + "/api/flows/export.csv?from=2026-12-11T17:00:00Z&to=2026-12-11T18:00:00Z&exporter=192.0.2.10&sort=bytes&dir=asc")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/csv; charset=utf-8" {
		t.Errorf("content type = %q", got)
	}
	if got, want := resp.Header.Get("Content-Disposition"), `attachment; filename="flowscope-flows-20261211T170000Z-20261211T180000Z.csv"`; got != want {
		t.Errorf("content disposition = %q, want %q", got, want)
	}
	// The length is not known when the headers go out.
	if resp.ContentLength != -1 || len(resp.TransferEncoding) != 1 || resp.TransferEncoding[0] != "chunked" {
		t.Errorf("content length = %d, transfer encoding = %v; want a chunked body of unknown length", resp.ContentLength, resp.TransferEncoding)
	}
	for _, name := range []string{"X-Flowscope-Rows", "X-Flowscope-Limit", "X-Flowscope-Truncated"} {
		if v := resp.Header.Get(name); v != "" {
			t.Errorf("%s = %q: the row count is not known when the headers are sent", name, v)
		}
	}
	cr := csv.NewReader(resp.Body)
	header, err := cr.Read()
	if err != nil || strings.Join(header, ",") != strings.Join(flowExportColumns, ",") {
		t.Fatalf("header = %q, err %v", header, err)
	}
	rows := 0
	var last []string
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("after %d rows: %v", rows, err)
		}
		rows++
		last = rec
	}
	if rows != want {
		t.Fatalf("got %d rows, want %d", rows, want)
	}
	if last[8] != strconv.Itoa(want) {
		t.Errorf("last row bytes = %q, want %d (rows in the order the query returned them)", last[8], want)
	}
	slotFree(t, h)
	if call.limit != 0 {
		t.Errorf("limit passed to the query = %d, want 0 (none)", call.limit)
	}
	if call.filter.Exporter != "192.0.2.10" || call.sort != store.FlowsListSortBytes || call.dir != store.FlowsListDirAsc {
		t.Errorf("query = %+v, want the request's filter and order", call)
	}
	if !src.closed.Load() {
		t.Error("the query was not closed")
	}
}

// Rows reach the client while the query is still producing them: the
// file is not gathered in the api first.
func TestFlowsExport_RowsArriveBeforeTheQueryEnds(t *testing.T) {
	// 10,000 rows are about 1 MB, several write chunks.
	src := &fakeExport{n: 20_000, holdAt: 10_000, hold: make(chan struct{})}
	srv, _, _ := exportServer(t, src, nil)

	resp, err := http.Get(srv.URL + "/api/flows/export.csv?window=5m")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	br := bufio.NewReader(resp.Body)
	got := make(chan error, 1)
	go func() {
		// The header and the first 1,000 rows, while the query waits.
		for i := 0; i < 1001; i++ {
			if _, err := br.ReadString('\n'); err != nil {
				got <- err
				return
			}
		}
		got <- nil
	}()
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("reading the first rows: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no rows arrived while the query was still running")
	}
	close(src.hold)
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("reading the rest: %v", err)
	}
	if n := bytes.Count(rest, []byte("\n")); n != 20_000-1000 {
		t.Errorf("%d rows after the first 1,000, want %d", n, 20_000-1000)
	}
}

// An explicit limit is passed to the query whatever its size; one that
// is not a row count is refused before the query starts.
func TestFlowsExport_Limit(t *testing.T) {
	for query, want := range map[string]int{
		"window=5m":               0,
		"window=5m&limit=7":       7,
		"window=5m&limit=100000":  100_000,
		"window=5m&limit=5000000": 5_000_000,
	} {
		src := &fakeExport{n: 3}
		srv, h, call := exportServer(t, src, nil)
		resp, err := http.Get(srv.URL + "/api/flows/export.csv?" + query)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		slotFree(t, h)
		if resp.StatusCode != http.StatusOK || call.limit != want {
			t.Errorf("%s: status %d, limit passed to the query = %d, want 200 and %d", query, resp.StatusCode, call.limit, want)
		}
	}
	for _, bad := range []string{"0", "-1", "abc", "1.5"} {
		src := &fakeExport{n: 3}
		srv, h, call := exportServer(t, src, nil)
		resp, err := http.Get(srv.URL + "/api/flows/export.csv?window=5m&limit=" + bad)
		if err != nil {
			t.Fatal(err)
		}
		var body struct{ Error string }
		err = json.NewDecoder(resp.Body).Decode(&body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || err != nil || !strings.Contains(body.Error, "limit") {
			t.Errorf("limit=%s: status %d, error %q (%v); want 400 naming the limit", bad, resp.StatusCode, body.Error, err)
		}
		slotFree(t, h)
		if call.limit != -1 {
			t.Errorf("limit=%s: the query was started", bad)
		}
	}
}

// Whatever fails before the first byte is sent answers with a status
// code and a JSON error, not a CSV download.
func TestFlowsExport_EarlyFailureIsAJSONError(t *testing.T) {
	cases := []struct {
		name    string
		src     *fakeExport
		openErr error
		status  int
		message string
	}{
		{"the query cannot start", nil, errors.New("filter exporter: not an address"), http.StatusBadRequest, "not an address"},
		{"the first row cannot be read", &fakeExport{n: 5, failAt: 0, failErr: errors.New("memory limit exceeded")}, nil, http.StatusInternalServerError, "memory limit exceeded"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := aborted("query")
			srv, h, _ := exportServer(t, c.src, c.openErr)
			resp, err := http.Get(srv.URL + "/api/flows/export.csv?window=5m")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != c.status {
				t.Errorf("status = %d, want %d", resp.StatusCode, c.status)
			}
			if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
				t.Errorf("content type = %q, want JSON", got)
			}
			if got := resp.Header.Get("Content-Disposition"); got != "" {
				t.Errorf("content disposition = %q: an error must not be saved as a file", got)
			}
			var body struct{ Error string }
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || !strings.Contains(body.Error, c.message) {
				t.Errorf("error = %q (%v), want it to carry %q", body.Error, err, c.message)
			}
			slotFree(t, h)
			if c.src != nil && !c.src.closed.Load() {
				t.Error("the query was not closed")
			}
			// Nothing was cut off: the client got a whole answer.
			if got := aborted("query"); got != before {
				t.Errorf("aborted{query} went from %v to %v for an error sent as JSON", before, got)
			}
		})
	}
}

// A query that fails after rows have gone out cannot change the status
// any more. The connection is dropped so the client's download fails;
// it must not end cleanly, which would leave a short file that looks
// whole. Checked as a browser sends it and as nginx's proxy does
// (HTTP/1.1 with "Connection: close", per web/nginx.conf).
func TestFlowsExport_LateFailureBreaksTheDownload(t *testing.T) {
	for _, connHeader := range []string{"", "close"} {
		t.Run("Connection "+connHeader, func(t *testing.T) {
			before := aborted("query")
			src := &fakeExport{n: 50_000, failAt: 20_000, failErr: errors.New("clickhouse: timeout exceeded")}
			srv, h, _ := exportServer(t, src, nil)

			req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/flows/export.csv?window=5m", nil)
			if connHeader != "" {
				req.Header.Set("Connection", connHeader)
			}
			resp, err := http.DefaultTransport.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want the 200 already sent", resp.StatusCode)
			}
			if len(resp.TransferEncoding) != 1 || resp.TransferEncoding[0] != "chunked" {
				t.Fatalf("transfer encoding = %v: without chunking a dropped connection reads as the end of the file", resp.TransferEncoding)
			}
			body, err := io.ReadAll(resp.Body)
			if err == nil {
				t.Fatalf("the body ended cleanly after %d bytes: a cut-off export would pass for a whole file", len(body))
			}
			if n := bytes.Count(body, []byte("\n")); n > 20_001 {
				t.Errorf("%d lines received, more than the header and the 20,000 rows before the failure", n)
			}
			if bytes.Contains(body, []byte("error")) || bytes.Contains(body, []byte("Internal Server Error")) {
				t.Error("an error message was appended to the CSV")
			}
			slotFree(t, h)
			if !src.closed.Load() {
				t.Error("the query was not closed")
			}
			if got := aborted("query"); got != before+1 {
				t.Errorf("aborted{query} = %v, want %v", got, before+1)
			}
		})
	}
}

// A client that goes away while the api waits on ClickHouse cancels the
// query through the request context.
func TestFlowsExport_ClientGoneCancelsTheQuery(t *testing.T) {
	before := aborted("client_gone")
	// The hold is never released: only the context ends the wait. The
	// 1,000 rows before it are still in the api's write buffer, so the
	// handler is not writing when the client leaves.
	holding := make(chan struct{})
	src := &fakeExport{n: 20_000, holdAt: 1000, hold: make(chan struct{}), holding: holding}
	srv, h, _ := exportServer(t, src, nil)

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("GET /api/flows/export.csv?window=5m HTTP/1.1\r\nHost: test\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-holding:
	case <-time.After(10 * time.Second):
		t.Fatal("the export never reached its wait for more rows")
	}
	_ = conn.Close()

	slotFree(t, h)
	if !src.closed.Load() {
		t.Error("the query was not closed")
	}
	if got := aborted("client_gone"); got != before+1 {
		t.Errorf("aborted{client_gone} = %v, want %v", got, before+1)
	}
}

// shortFirstRowWait makes the export send its headers after 50 ms
// without a first row, for the length of one test.
func shortFirstRowWait(t *testing.T) {
	t.Helper()
	prev := flowExportFirstRowWait
	flowExportFirstRowWait = 50 * time.Millisecond
	t.Cleanup(func() { flowExportFirstRowWait = prev })
}

// An export with no row limit sorts every row before ClickHouse returns
// the first. A client or proxy sent nothing for that long gives up, so
// the headers and the CSV header line go out after a bounded wait, and
// the rows follow when the query has them.
func TestFlowsExport_HeadersGoOutWhileTheQueryStillSorts(t *testing.T) {
	shortFirstRowWait(t)
	src := &fakeExport{n: 3, hold: make(chan struct{})} // held before its first row
	srv, h, _ := exportServer(t, src, nil)

	// Returns once the response headers are in: the query is still held.
	resp, err := http.Get(srv.URL + "/api/flows/export.csv?window=5m")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(got, "attachment") {
		t.Errorf("content disposition = %q, want an attachment", got)
	}
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != strings.Join(flowExportColumns, ",") {
		t.Fatalf("first line = %q (%v), want the CSV header before any row exists", line, err)
	}
	if src.closed.Load() {
		t.Fatal("the query was closed while it was still working")
	}
	close(src.hold)
	records, err := csv.NewReader(br).ReadAll()
	if err != nil || len(records) != 3 {
		t.Fatalf("%d rows after the header (err %v), want 3", len(records), err)
	}
	slotFree(t, h)
}

// Once the headers have gone out early, a query that then fails before
// its first row can no longer answer with a status: the download is
// broken off and counted, as for a failure part-way.
func TestFlowsExport_FailureAfterEarlyHeadersBreaksTheDownload(t *testing.T) {
	shortFirstRowWait(t)
	before := aborted("query")
	src := &fakeExport{n: 3, hold: make(chan struct{}), failErr: errors.New("clickhouse: temporary data limit exceeded")}
	srv, h, _ := exportServer(t, src, nil)

	resp, err := http.Get(srv.URL + "/api/flows/export.csv?window=5m")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want the 200 sent while the query was working", resp.StatusCode)
	}
	close(src.hold)
	body, err := io.ReadAll(resp.Body)
	if err == nil {
		t.Fatalf("the body ended cleanly after %d bytes: a failed export would pass for an empty file", len(body))
	}
	if bytes.Contains(body, []byte("temporary data")) {
		t.Error("the error message was appended to the CSV")
	}
	slotFree(t, h)
	if !src.closed.Load() {
		t.Error("the query was not closed")
	}
	if got := aborted("query"); got != before+1 {
		t.Errorf("aborted{query} = %v, want %v", got, before+1)
	}
}

// A client that leaves after the early headers, while the query is
// still working, cancels the query.
func TestFlowsExport_ClientGoneAfterEarlyHeadersCancelsTheQuery(t *testing.T) {
	shortFirstRowWait(t)
	before := aborted("client_gone")
	src := &fakeExport{n: 3, hold: make(chan struct{})} // never released
	srv, h, _ := exportServer(t, src, nil)

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("GET /api/flows/export.csv?window=5m HTTP/1.1\r\nHost: test\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := http.ReadResponse(bufio.NewReader(conn), nil); err != nil {
		t.Fatalf("no response headers while the query was working: %v", err)
	}
	_ = conn.Close()

	slotFree(t, h)
	if !src.closed.Load() {
		t.Error("the query was not closed")
	}
	if got := aborted("client_gone"); got != before+1 {
		t.Errorf("aborted{client_gone} = %v, want %v", got, before+1)
	}
}

// A client that stops reading must not keep an export, and so its slot
// and its query, forever: the write gives up at the deadline and the
// export is aborted.
func TestFlowsExport_StalledReaderGivesUp(t *testing.T) {
	prev := flowExportWriteTimeout
	flowExportWriteTimeout = 300 * time.Millisecond
	t.Cleanup(func() { flowExportWriteTimeout = prev })
	before := aborted("client_write")

	// Hundreds of megabytes: far more than loopback socket buffers hold.
	src := &fakeExport{n: 5_000_000}
	srv, h, _ := exportServer(t, src, nil)

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// Closed before srv.Close, which waits for the handler: if the
	// deadline were missing, this is what would unblock the write.
	defer func() { _ = conn.Close() }()
	// A small receive buffer keeps the stall well short of the body
	// whatever the host's TCP buffer limits are.
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(4096)
	}
	if _, err := conn.Write([]byte("GET /api/flows/export.csv?window=5m HTTP/1.1\r\nHost: test\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	// The response is never read.
	deadline := time.Now().Add(10 * time.Second)
	for aborted("client_write") == before {
		if time.Now().After(deadline) {
			t.Fatal("the export did not give up within 10 s of a 300 ms deadline")
		}
		time.Sleep(20 * time.Millisecond)
	}
	slotFree(t, h)
	if !src.closed.Load() {
		t.Error("the query was not closed")
	}
	if src.i >= src.n {
		t.Error("every row was written to a client that reads nothing")
	}
}

// A client that keeps reading gets the whole file however long that
// takes: the deadline catches a stall, not a slow download.
func TestFlowsExport_SlowSteadyReaderGetsEverything(t *testing.T) {
	prev := flowExportWriteTimeout
	flowExportWriteTimeout = time.Second
	t.Cleanup(func() { flowExportWriteTimeout = prev })
	before := aborted("client_write")

	src := &fakeExport{n: 250_000} // about 24 MB
	srv, _, _ := exportServer(t, src, nil)

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(64 << 10)
	}
	if _, err := conn.Write([]byte("GET /api/flows/export.csv?window=5m HTTP/1.1\r\nHost: test\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	// About 6 MB/s: the transfer takes seconds, several deadlines long,
	// while each chunk is taken in tens of milliseconds.
	started := time.Now()
	buf := make([]byte, 32<<10)
	got, lines := 0, 0
	for {
		n, err := resp.Body.Read(buf)
		got += n
		lines += bytes.Count(buf[:n], []byte("\n"))
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read failed after %d bytes: %v", got, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	took := time.Since(started)
	if lines != src.n+1 {
		t.Fatalf("got %d lines, want the header and %d rows", lines, src.n)
	}
	if took < 2*flowExportWriteTimeout {
		t.Fatalf("the transfer took %v; it must outlast the deadline for this test to mean anything", took)
	}
	if got := aborted("client_write"); got != before {
		t.Errorf("aborted{client_write} went from %v to %v for a download that completed", before, got)
	}
}

// The SPA starts an export as a form post so the browser saves the file
// itself; the token travels in the form body, never the URL.
func TestFlowExportFormToken(t *testing.T) {
	const token = "test-shared-token"
	authCfg := authz.Config{SharedToken: token}
	r := chi.NewRouter()
	r.With(flowExportFormToken, authCfg.RequireRead()).Post("/api/flows/export.csv",
		func(w http.ResponseWriter, r *http.Request) {
			// The export's parameters are read from the query string.
			_, _ = io.WriteString(w, r.URL.Query().Get("window"))
		})

	post := func(form string, header string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/flows/export.csv?window=15m", strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if header != "" {
			req.Header.Set("X-Auth-Token", header)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	if rec := post("auth_token="+token, ""); rec.Code != http.StatusOK || rec.Body.String() != "15m" {
		t.Errorf("token in the form: status %d body %q, want 200 and the query's window", rec.Code, rec.Body.String())
	}
	if rec := post("", token); rec.Code != http.StatusOK {
		t.Errorf("token in the header, empty form: status %d, want 200", rec.Code)
	}
	if rec := post("auth_token=wrong", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token in the form: status %d, want 401", rec.Code)
	}
	if rec := post("", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no token: status %d, want 401", rec.Code)
	}
	// The header wins: a form field cannot replace a token already sent.
	if rec := post("auth_token="+token, "wrong"); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong header with a right form token: status %d, want 401", rec.Code)
	}
	if rec := post("auth_token="+strings.Repeat("x", 32<<10), ""); rec.Code != http.StatusBadRequest {
		t.Errorf("oversized form: status %d, want 400", rec.Code)
	}
}
