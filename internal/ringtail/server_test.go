package ringtail

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/record"
)

var t0 = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

func flow(exporter string, port uint16, at time.Time) record.Flow {
	return record.Flow{
		Observed: at,
		Exporter: netip.MustParseAddr(exporter),
		SrcAddr:  netip.MustParseAddr("192.0.2.1"),
		DstAddr:  netip.MustParseAddr("198.51.100.1"),
		SrcPort:  40000,
		DstPort:  port,
		Proto:    6,
		Bytes:    1500,
		Packets:  1,
		Source:   record.SourceSFlowV5,
	}
}

func getPage(t *testing.T, h http.Handler, q url.Values) Page {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, Path+"?"+q.Encode(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: status %d: %s", q.Encode(), rec.Code, rec.Body.String())
	}
	var p Page
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return p
}

func ports(p Page) []uint16 {
	out := make([]uint16, len(p.Flows))
	for i, f := range p.Flows {
		out[i] = f.DstPort
	}
	return out
}

func TestHandler_CursorAndEpoch(t *testing.T) {
	ring := record.NewRing(4)
	h := NewHandler(ring)
	for i := 0; i < 3; i++ {
		ring.Push(flow("10.0.0.1", uint16(i+1), t0.Add(time.Duration(i)*time.Second)))
	}
	p := getPage(t, h, url.Values{})
	if p.Epoch != h.Epoch() || p.Next != 3 || p.Gap || len(p.Flows) != 3 {
		t.Fatalf("first read: %+v", p)
	}
	if got := ports(p); got[0] != 3 || got[2] != 1 {
		t.Fatalf("not newest first: %v", got)
	}
	// From the cursor: only what is new.
	ring.Push(flow("10.0.0.1", 4, t0.Add(3*time.Second)))
	p = getPage(t, h, url.Values{"epoch": {p.Epoch}, "since": {"3"}})
	if got := ports(p); len(got) != 1 || got[0] != 4 || p.Gap || p.Next != 4 {
		t.Fatalf("since 3: %+v", p)
	}
	// Overwritten: a gap.
	for i := 5; i <= 10; i++ {
		ring.Push(flow("10.0.0.1", uint16(i), t0))
	}
	p = getPage(t, h, url.Values{"epoch": {p.Epoch}, "since": {"4"}})
	if !p.Gap || len(p.Flows) != 4 || p.Next != 10 {
		t.Fatalf("overwritten: %+v", p)
	}
	// Another ring's epoch (ingest restarted): a gap, read from the
	// oldest, even with a cursor this ring has not reached.
	p = getPage(t, h, url.Values{"epoch": {"someone-else"}, "since": {"1"}})
	if !p.Gap || len(p.Flows) != 4 {
		t.Fatalf("foreign epoch: %+v", p)
	}
}

func TestHandler_FilterLimitAndRow(t *testing.T) {
	ring := record.NewRing(16)
	h := NewHandler(ring)
	at := time.Date(2026, 12, 23, 12, 0, 0, 123456789, time.FixedZone("x", 3600))
	ring.Push(flow("10.0.0.1", 443, at))
	ring.Push(flow("::ffff:10.0.0.2", 443, at))
	ring.Push(flow("10.0.0.2", 80, at))
	ring.Push(flow("10.0.0.2", 443, at))

	p := getPage(t, h, url.Values{"exporter": {"10.0.0.2"}, "dst_port": {"443"}})
	if len(p.Flows) != 2 {
		t.Fatalf("exporter+port filter: %d rows, want 2 (mapped and plain spelling)", len(p.Flows))
	}
	r := p.Flows[0]
	if r.Exporter != "10.0.0.2" || r.Source != "sflow.v5" || r.ExporterName != "" {
		t.Fatalf("row: %+v", r)
	}
	if want := at.UTC().Truncate(time.Millisecond); !r.Observed.Equal(want) || r.Observed.Nanosecond()%int(time.Millisecond) != 0 {
		t.Fatalf("observed %v, want %v (ms, UTC)", r.Observed, want)
	}
	// A filter key spelled as IPv4-mapped matches too.
	if p := getPage(t, h, url.Values{"exporter": {"::ffff:10.0.0.1"}}); len(p.Flows) != 1 {
		t.Fatalf("mapped filter: %d rows", len(p.Flows))
	}
	// Limit.
	p = getPage(t, h, url.Values{"limit": {"3"}})
	if len(p.Flows) != 3 || !p.Truncated {
		t.Fatalf("limit 3: %d rows truncated=%v", len(p.Flows), p.Truncated)
	}
	// Protocol above 255 is ignored, as in SQL.
	if p := getPage(t, h, url.Values{"proto": {"300"}}); len(p.Flows) != 4 {
		t.Fatalf("proto 300: %d rows, want all 4", len(p.Flows))
	}
}

func TestHandler_BadAddressAndMethod(t *testing.T) {
	h := NewHandler(record.NewRing(4))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, Path+"?src_addr=nope", nil))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "filter.src_addr") {
		t.Fatalf("bad address: %d %q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, Path, nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", rec.Code)
	}
}

func TestHandler_EpochsDiffer(t *testing.T) {
	a, b := NewHandler(record.NewRing(1)), NewHandler(record.NewRing(1))
	if a.Epoch() == b.Epoch() {
		t.Fatal("two handlers drew the same epoch")
	}
}
