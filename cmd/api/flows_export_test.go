package main

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"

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
	if got, want := flowExportFileName(from, to, 42, false), "flowscope-flows-20261211T170000Z-20261211T181530Z.csv"; got != want {
		t.Errorf("file name = %q, want %q", got, want)
	}
	if got, want := flowExportFileName(from, to, 100000, true), "flowscope-flows-20261211T170000Z-20261211T181530Z-first-100000-rows.csv"; got != want {
		t.Errorf("truncated file name = %q, want %q", got, want)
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

// A client that stops reading must not keep an export, and so its slot,
// forever: the body write gives up at the deadline and returns. The
// writer is wrapped the way requestLogger wraps every api response, so
// this also checks the deadline reaches the connection through it.
func TestSendFlowExport_StalledReaderGivesUp(t *testing.T) {
	prev := flowExportWriteTimeout
	flowExportWriteTimeout = 300 * time.Millisecond
	t.Cleanup(func() { flowExportWriteTimeout = prev })

	body := bytes.Repeat([]byte("x"), 32<<20) // far more than loopback socket buffers hold
	done := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		done <- sendFlowExport(middleware.NewWrapResponseWriter(w, r.ProtoMajor), body)
	}))
	defer srv.Close()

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
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: test\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	// The response is never read.
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("32 MiB written to a client that reads nothing")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the write did not give up within 10 s of a 300 ms deadline")
	}
}

// A client that keeps reading gets the whole file however long that
// takes: the deadline catches a stall, not a slow download.
func TestSendFlowExport_SlowSteadyReaderGetsEverything(t *testing.T) {
	prev := flowExportWriteTimeout
	flowExportWriteTimeout = time.Second
	t.Cleanup(func() { flowExportWriteTimeout = prev })

	body := bytes.Repeat([]byte("0123456789abcdef"), (24<<20)/16)
	done := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		done <- sendFlowExport(middleware.NewWrapResponseWriter(w, r.ProtoMajor), body)
	}))
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(64 << 10)
	}
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: test\r\n\r\n")); err != nil {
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
	got := 0
	for {
		n, err := resp.Body.Read(buf)
		got += n
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read failed after %d of %d bytes: %v", got, len(body), err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	took := time.Since(started)
	if got != len(body) {
		t.Fatalf("got %d bytes, want %d", got, len(body))
	}
	if took < 2*flowExportWriteTimeout {
		t.Fatalf("the transfer took %v; it must outlast the deadline for this test to mean anything", took)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("sendFlowExport: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("sendFlowExport did not return")
	}
}
