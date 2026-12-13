package main

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/dlambert-xbp/flowscope/internal/authz"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// flowExportsMax is how many flow exports one api replica builds at a
// time. Each holds its file in memory (up to ~15 MB at the row cap)
// and runs one ClickHouse query.
const flowExportsMax = 2

// flowExportWriteTimeout is how long sending an export may go without
// progress, so a client that stops reading (a paused or hung download)
// gives its slot back instead of holding it until the connection
// closes. A slow client that keeps reading is not cut off: the
// deadline restarts with every chunk. A variable so tests can shorten
// it.
var flowExportWriteTimeout = 2 * time.Minute

// flowExportWriteChunk is how much of a file goes out under one write
// deadline.
const flowExportWriteChunk = 256 << 10

// flowExportGate admits at most flowExportsMax exports at a time. Its
// zero value is ready to use.
type flowExportGate struct {
	mu      sync.Mutex // guards running
	running int
}

func (g *flowExportGate) tryAcquire() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running >= flowExportsMax {
		return false
	}
	g.running++
	return true
}

func (g *flowExportGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.running--
}

// flowExportColumns is the CSV header row, one name per field that
// flowCSVRecord writes, in the same order.
var flowExportColumns = []string{
	"observed", "exporter", "exporter_name",
	"src_addr", "src_port", "dst_addr", "dst_port", "proto",
	"bytes", "packets", "input_ifindex", "output_ifindex",
	"src_as", "dst_as", "tcp_flags", "source", "sampling_rate",
}

// flowExportTimeLayout is RFC 3339 in UTC with milliseconds, the
// precision flows are stored at.
const flowExportTimeLayout = "2006-01-02T15:04:05.000Z07:00"

// flowCSVRecord renders one flow as CSV fields. Addresses are plain
// IPv4 or IPv6 text, numbers are decimal, and protocol and TCP flags
// stay numeric so a spreadsheet can filter on them.
func flowCSVRecord(f store.RecentFlow) []string {
	return []string{
		f.Observed.UTC().Format(flowExportTimeLayout),
		f.Exporter,
		csvText(f.ExporterName),
		f.SrcAddr,
		strconv.FormatUint(uint64(f.SrcPort), 10),
		f.DstAddr,
		strconv.FormatUint(uint64(f.DstPort), 10),
		strconv.FormatUint(uint64(f.Proto), 10),
		strconv.FormatUint(f.Bytes, 10),
		strconv.FormatUint(f.Packets, 10),
		strconv.FormatUint(uint64(f.InputIfIndex), 10),
		strconv.FormatUint(uint64(f.OutputIfIndex), 10),
		strconv.FormatUint(uint64(f.SrcAS), 10),
		strconv.FormatUint(uint64(f.DstAS), 10),
		strconv.FormatUint(uint64(f.TCPFlags), 10),
		csvText(f.Source),
		strconv.FormatUint(uint64(f.SamplingRate), 10),
	}
}

// csvText keeps a text field from being read as a formula when the file
// is opened in a spreadsheet (CSV injection). A device chooses its own
// SNMP sysName, so an exporter name such as =HYPERLINK(...) would
// otherwise run.
//
// A formula can start a cell anywhere a spreadsheet starts one, not only
// at the start of the field: Excel in many European locales splits
// cells at ';', and tab, CR and LF split cells or rows when text is
// pasted. So control characters are dropped and ';' becomes ','. A
// field containing ',' is quoted by encoding/csv, and a quoted field is
// one cell whatever the separator. A value whose first non-space
// character is then =, +, - or @ gets a leading apostrophe, which makes
// spreadsheets treat the cell as text.
func csvText(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r < 0x20 || r == 0x7f:
			return -1
		case r == ';':
			return ','
		}
		return r
	}, s)
	if t := strings.TrimLeft(s, " "); t != "" && strings.ContainsRune("=+-@", rune(t[0])) {
		return "'" + s
	}
	return s
}

// flowExportFileName names the file after the range it covers, in UTC.
// A file holding only the first rows of a larger match says so in its
// name, so it cannot pass for the whole set once it leaves the browser.
func flowExportFileName(from, to time.Time, rows int, truncated bool) string {
	const stamp = "20060102T150405Z"
	name := fmt.Sprintf("flowscope-flows-%s-%s", from.UTC().Format(stamp), to.UTC().Format(stamp))
	if truncated {
		name += fmt.Sprintf("-first-%d-rows", rows)
	}
	return name + ".csv"
}

// flowsExport returns the Investigate view's rows as a CSV file:
//
//	GET /api/flows/export.csv?window=15m&sort=observed&dir=desc&exporter=10.0.0.1
//
// It takes the same time range, filters, sort and dir as
// /api/flows/list and runs the same query, plus limit (default and
// maximum store.FlowsExportMaxRows) and no paging. A trailing window
// selects rows exactly as the list does (observed within the window,
// no upper bound, so a row an exporter's fast clock stamped later is
// included). The file is named after the window ending when the
// request arrived, widened to take in any row stamped outside it, so
// the name's range always holds the file's rows.
//
// The file is built in memory before anything is sent, so a query that
// fails part-way answers with an error instead of a download that stops
// short without saying so. X-Flowscope-Rows carries the row count,
// X-Flowscope-Limit the cap that applied, and X-Flowscope-Truncated
// whether more rows matched than the file holds.
func (h *handlers) flowsExport(w http.ResponseWriter, r *http.Request) {
	// Who asked, on every log line below. The raw query string is never
	// logged: the auth middleware accepts a token as ?auth_token=.
	log := slog.With(
		"actor", authz.SubjectFrom(r.Context()).Actor,
		"ip", r.RemoteAddr,
		"req_id", middleware.GetReqID(r.Context()),
	)
	if !h.flowExports.tryAcquire() {
		log.Warn("flows export refused: export slots busy")
		writeError(w, http.StatusTooManyRequests, "another flow export is running; try again when it finishes")
		return
	}
	defer h.flowExports.release()

	tr := parseTimeRange(r, 5*time.Minute)
	from, to := tr.From, tr.To
	if !tr.IsAbsolute() {
		window := tr.WindowDuration()
		if window <= 0 {
			window = 5 * time.Minute // as TimeRange.Predicate
		}
		to = time.Now().UTC().Truncate(time.Second)
		from = to.Add(-window)
	}
	q := r.URL.Query()
	sort := store.ParseFlowsListSort(q.Get("sort"))
	dir := store.ParseFlowsListDir(q.Get("dir"))
	limit := parseInt(q.Get("limit"), store.FlowsExportMaxRows)
	if limit <= 0 || limit > store.FlowsExportMaxRows {
		limit = store.FlowsExportMaxRows
	}
	filter := parseFilter(r)
	log = log.With(
		"from", from, "to", to, "trailing", !tr.IsAbsolute(),
		"filter", filter, "sort", sort, "dir", dir, "limit", limit)

	var buf bytes.Buffer
	cw := csv.NewWriter(&buf)
	if err := cw.Write(flowExportColumns); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rows := 0
	var oldest, newest time.Time
	started := time.Now()
	truncated, err := store.ExportFlows(r.Context(), h.conn, tr, sort, dir, filter, limit,
		func(f store.RecentFlow) error {
			rows++
			if rows == 1 || f.Observed.Before(oldest) {
				oldest = f.Observed
			}
			if rows == 1 || f.Observed.After(newest) {
				newest = f.Observed
			}
			return cw.Write(flowCSVRecord(f))
		})
	if err == nil {
		cw.Flush()
		err = cw.Error()
	}
	if err != nil {
		log.Warn("flows export failed", "err", err)
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// A trailing window has no upper bound, and its lower bound is
	// ClickHouse's clock, not this one: widen the name to every row the
	// file holds. Rows of an absolute range already lie inside it.
	if rows > 0 {
		if oldest.Before(from) {
			from = oldest.UTC().Truncate(time.Second)
		}
		if !newest.Before(to) {
			to = newest.UTC().Truncate(time.Second).Add(time.Second)
		}
	}
	name := flowExportFileName(from, to, rows, truncated)
	log.Info("flows export",
		"rows", rows, "truncated", truncated, "bytes", buf.Len(), "file", name,
		"took", time.Since(started).Round(time.Millisecond))

	hdr := w.Header()
	hdr.Set("Content-Type", "text/csv; charset=utf-8")
	hdr.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	hdr.Set("Content-Length", strconv.Itoa(buf.Len()))
	hdr.Set("Cache-Control", "no-store")
	hdr.Set("X-Flowscope-Rows", strconv.Itoa(rows))
	hdr.Set("X-Flowscope-Limit", strconv.Itoa(limit))
	hdr.Set("X-Flowscope-Truncated", strconv.FormatBool(truncated))
	if err := sendFlowExport(w, buf.Bytes()); err != nil {
		log.Warn("flows export not delivered", "err", err)
	}
}

// sendFlowExport writes the response body in chunks, giving up when the
// client takes longer than flowExportWriteTimeout to accept the next
// one. The deadline is cleared afterwards: the server sets no
// WriteTimeout, so nothing else would reset it before the next request
// on a keep-alive connection.
func sendFlowExport(w http.ResponseWriter, body []byte) error {
	rc := http.NewResponseController(w)
	timed := false
	if err := rc.SetWriteDeadline(time.Now().Add(flowExportWriteTimeout)); err != nil {
		slog.Warn("flows export: no write deadline", "err", err)
	} else {
		timed = true
		defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	}
	progress := func() {
		if timed {
			_ = rc.SetWriteDeadline(time.Now().Add(flowExportWriteTimeout))
		}
	}
	w.WriteHeader(http.StatusOK)
	for len(body) > 0 {
		n := min(len(body), flowExportWriteChunk)
		progress()
		if _, err := w.Write(body[:n]); err != nil {
			return err
		}
		body = body[n:]
	}
	// The last bytes can still sit in net/http's buffers: send them
	// while a deadline holds.
	progress()
	return flushResponse(w)
}

// flushResponse sends what net/http still buffers for w and reports a
// failed write. chi's response wrapper implements only http.Flusher,
// which drops the error, so look beneath it for net/http's FlushError.
func flushResponse(w http.ResponseWriter) error {
	for {
		switch t := w.(type) {
		case interface{ FlushError() error }:
			return t.FlushError()
		case interface{ Unwrap() http.ResponseWriter }:
			w = t.Unwrap()
		default:
			return http.NewResponseController(w).Flush()
		}
	}
}
