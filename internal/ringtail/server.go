// Package ringtail serves the live flow tail from ingest's in-process
// hot ring (record.Ring), so the tail is as fresh as the last datagram
// rather than the last ClickHouse batch flush.
//
// Two halves:
//
//   - Handler, in ingest: GET /ring/flows on ingest's ring listener
//     (FLOWSCOPE_RING_ADDR). Read-only; it reads the ring under its read
//     lock and answers at most MaxRows flows.
//   - Tail, in api: answers /api/flows/recent (and so the "flows"
//     stream of WS /api/stream, which calls that handler) from every
//     ingest replica's ring, merged by time, and falls back to the
//     ClickHouse query when the rings cannot give a complete answer.
//
// # Wire format
//
//	GET /ring/flows?since=<n>&epoch=<e>&limit=<n>&<filter keys>
//
// The filter keys are the live tail's own (store.ParseFlowFilter):
// exporter, src_addr, dst_addr, src_port, dst_port, proto,
// input_ifindex, output_ifindex, src_as, dst_as. The answer is a Page:
// the matching flows pushed since the cursor, newest first, at most
// limit (default and maximum MaxRows), with the cursor for the next
// call.
//
// A cursor is (epoch, next). epoch names one ring: a random value
// drawn when ingest starts, so a cursor from before a restart is not
// taken for a position in the new ring. next is the ring's sequence
// number (record.Ring.Since). A call without epoch, or with another
// ring's epoch, reads from the oldest flow held. gap says the cursor
// named flows the ring no longer holds (overwritten, or another ring);
// truncated says more than limit flows matched and the older ones
// were skipped.
package ringtail

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/record"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// Path is where ingest serves the ring.
const Path = "/ring/flows"

// MaxRows is the most flows one Page carries, and the most the live
// tail shows (the limit /api/flows/recent clamps to).
const MaxRows = 1000

// Page is one answer of GET /ring/flows.
type Page struct {
	// Epoch names the ring the cursor belongs to.
	Epoch string `json:"epoch"`
	// Next is the cursor for the next call (with Epoch).
	Next uint64 `json:"next"`
	// Gap: the cursor named flows the ring no longer holds; the read
	// started at the oldest flow held.
	Gap bool `json:"gap"`
	// Truncated: more than the limit matched; Flows are the newest.
	Truncated bool `json:"truncated"`
	// Flows are the matching flows, newest first (by arrival). Their
	// exporter_name is empty: the ring does not know it.
	Flows []store.RecentFlow `json:"flows"`
}

// Handler serves GET /ring/flows from one ring.
type Handler struct {
	ring  *record.Ring
	epoch string
}

// NewHandler returns the handler for ring. Its epoch is drawn now: make
// one Handler per ring, for the life of the process.
func NewHandler(ring *record.Ring) *Handler {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on supported platforms; a clock
		// value still differs from one start to the next.
		return &Handler{ring: ring, epoch: strconv.FormatInt(time.Now().UnixNano(), 16)}
	}
	return &Handler{ring: ring, epoch: hex.EncodeToString(b[:])}
}

// Epoch is the handler's ring epoch.
func (h *Handler) Epoch() string { return h.epoch }

// ServeHTTP implements GET /ring/flows. An address filter that does not
// parse is a 400 naming the key; every other bad value is ignored as
// on the REST endpoints.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	m, err := Compile(store.ParseFlowFilter(q))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	limit := MaxRows
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 && n < MaxRows {
		limit = n
	}
	var cursor uint64
	switch e := q.Get("epoch"); {
	case e == "":
		// First read: from the oldest held.
	case e != h.epoch:
		// Another ring's cursor (ingest restarted): a gap.
		cursor = math.MaxUint64
	default:
		cursor, _ = strconv.ParseUint(q.Get("since"), 10, 64)
	}
	res := h.ring.Since(cursor, limit, m.Match)
	page := Page{
		Epoch:     h.epoch,
		Next:      res.Next,
		Gap:       res.Gap,
		Truncated: res.Truncated,
		Flows:     make([]store.RecentFlow, len(res.Flows)),
	}
	for i := range res.Flows {
		page.Flows[i] = Row(&res.Flows[i])
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(page)
}

// Row is a ring flow as the live tail shows it, spelled the way
// QueryRecentFlows reads the same flow back from ClickHouse once the
// batcher has written it: observed in UTC to the millisecond (the
// column is DateTime64(3)), addresses with IPv4 unmapped, the zero
// address as "::" (the batcher stores it as all zeros), source as its
// label. ExporterName is left empty.
func Row(f *record.Flow) store.RecentFlow {
	return store.RecentFlow{
		Observed:      f.Observed.UTC().Truncate(time.Millisecond),
		Exporter:      addrString(f.Exporter),
		SrcAddr:       addrString(f.SrcAddr),
		DstAddr:       addrString(f.DstAddr),
		SrcPort:       f.SrcPort,
		DstPort:       f.DstPort,
		Proto:         f.Proto,
		Bytes:         f.Bytes,
		Packets:       f.Packets,
		InputIfIndex:  f.InputIfIndex,
		OutputIfIndex: f.OutputIfIndex,
		SrcAS:         f.SrcAS,
		DstAS:         f.DstAS,
		TCPFlags:      f.TCPFlags,
		Source:        f.Source.String(),
		SamplingRate:  f.SamplingRate,
	}
}

func addrString(a netip.Addr) string {
	return canon(a).String()
}

// canon is an address as the flows table holds it, read back: the
// zero Addr is ::, an IPv4-mapped address is IPv4, a zone is dropped.
func canon(a netip.Addr) netip.Addr {
	if !a.IsValid() {
		return netip.IPv6Unspecified()
	}
	return a.Unmap().WithZone("")
}
