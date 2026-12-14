package main

import (
	"bufio"
	"context"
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
	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// flowExportsMax is how many flow exports one api replica runs at a
// time. Each holds one ClickHouse query and connection open for as long
// as its client takes to download the file, and the query may sort
// every flow in its range.
const flowExportsMax = 2

// flowExportWriteTimeout is how long the client may take to accept one
// chunk of an export (see flowExportBody). A variable so tests can
// shorten it.
var flowExportWriteTimeout = 2 * time.Minute

// flowExportFirstRowWait is how long an export waits for its first row
// before it sends the response headers and the CSV header line anyway.
// An export with no row limit sorts every matching row before ClickHouse
// returns the first, which for a large one takes minutes, and a client
// or proxy that has been sent nothing by then gives up (Firefox after
// 5 minutes, a front proxy after its own response timeout). Once the
// headers are out the browser also lists the download. The price: a
// query that fails later than this fails the download instead of
// answering with a status and a message. A variable so tests can
// shorten it.
var flowExportFirstRowWait = 20 * time.Second

// flowExportWriteChunk is how much of a file goes out under one write
// deadline, and how much CSV is gathered before it is handed to
// net/http.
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

// flowExportFileName names the file after the time range that was asked
// for, in UTC. The rows are not known when the name is sent, so it
// carries no row count and cannot be widened to the rows' own stamps.
// For an absolute range every row lies inside it. For a trailing window
// the name is the window ending when the request arrived, while the
// rows are "observed within the window" by ClickHouse's clock with no
// upper bound: a row an exporter's fast clock stamped later than the
// name's end is in the file all the same.
func flowExportFileName(from, to time.Time) string {
	const stamp = "20060102T150405Z"
	return fmt.Sprintf("flowscope-flows-%s-%s.csv", from.UTC().Format(stamp), to.UTC().Format(stamp))
}

// flowExportRows is an export's open query: store.FlowsExport, or a
// fake in tests.
type flowExportRows interface {
	// Next returns the next row; ok is false at the end. An error means
	// the rows stopped early.
	Next() (f store.RecentFlow, ok bool, err error)
	// Close stops the query and releases its connection.
	Close()
}

// flowExportOpener starts an export's query. limit 0 means every row.
type flowExportOpener func(
	ctx context.Context, tr store.TimeRange, sort store.FlowsListSort, dir store.FlowsListDir,
	f store.FlowFilter, limit int,
) (flowExportRows, error)

func (h *handlers) openExport(
	ctx context.Context, tr store.TimeRange, sort store.FlowsListSort, dir store.FlowsListDir,
	f store.FlowFilter, limit int,
) (flowExportRows, error) {
	if h.openFlowExport != nil {
		return h.openFlowExport(ctx, tr, sort, dir, f, limit)
	}
	e, err := store.OpenFlowsExport(ctx, h.conn, tr, sort, dir, f, limit)
	if err != nil {
		return nil, err // not e: a nil *store.FlowsExport in the interface is not nil
	}
	return e, nil
}

// flowExportFormToken lets a browser start an export as a native
// download. A download the browser saves itself (a form posted into a
// hidden frame) cannot set the X-Auth-Token header, and a token in the
// URL would be written to proxy access logs and the browser's download
// history. So the SPA posts the token as the form field auth_token, in
// the body, and this copies it to the header the auth middleware reads.
// The export's own parameters stay in the query string. It must run
// before the auth middleware.
func flowExportFormToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			// Read the (small) body whether or not a token is needed:
			// net/http only notices a client that went away once the
			// body has been read to its end.
			r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
			if err := r.ParseForm(); err != nil {
				flowExportError(w, r, http.StatusBadRequest, "the export form could not be read")
				return
			}
			if t := r.PostForm.Get("auth_token"); t != "" && r.Header.Get("X-Auth-Token") == "" {
				r.Header.Set("X-Auth-Token", t)
			}
		}
		next.ServeHTTP(w, r)
	})
}

// flowExportError answers an export that is refused before any of the
// file has been sent. An API client (GET) gets the JSON error every
// other endpoint sends. The SPA's form post gets the same message as
// plain text: its answer loads as a page in a hidden frame, where the
// SPA reads it, and plain text is the same one line in every browser
// (Firefox would put JSON inside its JSON viewer). The auth
// middleware's own refusals are plain text already.
func flowExportError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	if r.Method == http.MethodPost {
		http.Error(w, msg, status)
		return
	}
	writeError(w, status, msg)
}

// flowsExportCount says how many rows an export would hold:
//
//	GET /api/flows/export/count?window=15m&exporter=10.0.0.1
//	→ {"rows": 1234567}
//
// It takes the same time range and filters as /api/flows/export.csv
// (sort, dir and limit do not change the count and are ignored). The
// SPA asks it before an export, to show the size of the download and to
// surface a bad filter as a message instead of a failed download. For a
// trailing window the count is for the moment it was asked.
func (h *handlers) flowsExportCount(w http.ResponseWriter, r *http.Request) {
	n, err := store.CountFlowsExport(r.Context(), h.conn, parseTimeRange(r, 5*time.Minute), parseFilter(r))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": n})
}

// flowsExport streams the Investigate view's rows as a CSV file:
//
//	GET  /api/flows/export.csv?window=15m&sort=observed&dir=desc&exporter=10.0.0.1
//	POST /api/flows/export.csv?...   (form body: auth_token, see flowExportFormToken)
//
// It takes the same time range, filters, sort and dir as
// /api/flows/list and runs the same query without paging. There is no
// row limit unless the request sets one: limit=N (1 or more) stops
// after N rows. A trailing window selects rows exactly as the list does
// (observed within the window, no upper bound).
//
// Rows are written to the response as ClickHouse returns them, so the
// api holds a few blocks of rows at a time whatever the size of the
// file, and the length and row count are not known when the headers go
// out: the response is chunked and carries no row-count header
// (/api/flows/export/count answers that beforehand).
//
// Errors come in two kinds. Nothing is sent until the first row has
// been read or flowExportFirstRowWait has passed, whichever is first,
// so a bad filter, a busy api or a query ClickHouse cannot run, or
// gives up on within that wait, answers with a status code and an error
// message (JSON; plain text for the form post, see flowExportError).
// After that the 200 and the start of the file are already with the
// client, so a failure drops the connection (abort, below): the client
// sees a download that failed, never a short file that looks complete.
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
		flowExportError(w, r, http.StatusTooManyRequests, "another flow export is running; try again when it finishes")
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
	// No limit unless one is asked for. A limit that is not a count is
	// refused rather than ignored: ignoring it would send every row to
	// a caller that asked for a few.
	limit := 0
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			flowExportError(w, r, http.StatusBadRequest, "limit must be a whole number of rows, 1 or more; leave it out for every row")
			return
		}
		limit = n
	}
	filter := parseFilter(r)
	name := flowExportFileName(from, to)
	log = log.With(
		"from", from, "to", to, "trailing", !tr.IsAbsolute(),
		"filter", filter, "sort", sort, "dir", dir, "limit", limit, "file", name)

	started := time.Now()
	// The query's context ends with the request, and cancel ends it
	// sooner when the client stops taking the file while the query is
	// still working towards its first row.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	src, err := h.openExport(ctx, tr, sort, dir, filter, limit)
	if err != nil {
		log.Warn("flows export failed", "err", err)
		flowExportError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	defer src.Close()

	var (
		body *flowExportBody
		bw   *bufio.Writer
		cw   *csv.Writer
		rows int
	)
	defer func() {
		if body != nil {
			body.release()
		}
	}()
	abort := func(reason string, err error) {
		obs.FlowExportAbortedTotal.WithLabelValues(reason).Inc()
		log.Warn("flows export aborted: connection dropped so the download fails",
			"reason", reason, "err", err, "rows_sent", rows, "bytes_sent", body.sent,
			"took", time.Since(started).Round(time.Millisecond))
		// net/http's way to end a response without completing it: the
		// connection closes with the chunked body unterminated. chi's
		// Recoverer re-panics this value untouched, so nothing is
		// appended to the file. Deferred calls above still run: the
		// query is cancelled and the export slot released.
		panic(http.ErrAbortHandler)
	}
	// begin sends the 200 and puts the CSV header line in the write
	// buffer. From here on an error can only be an abort.
	begin := func() error {
		hdr := w.Header()
		hdr.Set("Content-Type", "text/csv; charset=utf-8")
		hdr.Set("Content-Disposition", `attachment; filename="`+name+`"`)
		hdr.Set("Cache-Control", "no-store")
		// Tell a reverse proxy in front not to collect the file before
		// passing it on (nginx honours this; web/nginx.conf also says so).
		hdr.Set("X-Accel-Buffering", "no")
		body = newFlowExportBody(w)
		w.WriteHeader(http.StatusOK)
		bw = bufio.NewWriterSize(body, flowExportWriteChunk)
		cw = csv.NewWriter(bw)
		return cw.Write(flowExportColumns)
	}

	// The first row is read on its own goroutine so the wait for it can
	// be bounded. Only that goroutine touches src until its answer has
	// been received from first, which every path below does before it
	// returns or aborts.
	type firstRow struct {
		f    store.RecentFlow
		more bool
		err  error
	}
	first := make(chan firstRow, 1)
	go func() {
		f, more, err := src.Next()
		first <- firstRow{f, more, err}
	}()
	var (
		got   firstRow
		early bool // the headers went out before the first row was read
	)
	wait := time.NewTimer(flowExportFirstRowWait)
	select {
	case got = <-first:
		wait.Stop()
	case <-wait.C:
		// ClickHouse is still reading and sorting. Send the headers and
		// the header line now, so the client and any proxy in front
		// have a response to wait on (see flowExportFirstRowWait).
		early = true
		sendErr := begin()
		if sendErr == nil {
			cw.Flush()
			sendErr = cw.Error()
		}
		if sendErr == nil {
			sendErr = bw.Flush()
		}
		if sendErr == nil {
			sendErr = body.finish()
		}
		if sendErr != nil {
			cancel() // nobody is taking the file: stop the query
		}
		got = <-first
		if sendErr != nil {
			abort("client_write", sendErr)
		}
	}
	f, more, err := got.f, got.more, got.err
	if err != nil {
		switch {
		case early && r.Context().Err() != nil:
			abort("client_gone", err)
		case early:
			abort("query", err)
		case r.Context().Err() != nil:
			log.Info("flows export: client went away before the first row",
				"waited", time.Since(started).Round(time.Millisecond))
			return
		}
		// Nothing has been sent: a query that failed this soon (out of
		// memory, no room to spill its sort, refused) still answers
		// with an error.
		log.Warn("flows export failed", "err", err)
		flowExportError(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if !early {
		if err := begin(); err != nil {
			abort("client_write", err)
		}
	}
	for more {
		if err := cw.Write(flowCSVRecord(f)); err != nil {
			abort("client_write", err)
		}
		rows++
		f, more, err = src.Next()
		if err != nil {
			if r.Context().Err() != nil {
				abort("client_gone", err)
			}
			abort("query", err)
		}
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		abort("client_write", err)
	}
	if err := bw.Flush(); err != nil {
		abort("client_write", err)
	}
	if err := body.finish(); err != nil {
		abort("client_write", err)
	}
	log.Info("flows export",
		"rows", rows, "bytes", body.sent,
		"took", time.Since(started).Round(time.Millisecond))
}

// flowExportBody writes an export's body under a write deadline, so a
// client that stops reading (a paused or hung download) fails the write
// and gives its export slot and its query back, instead of holding them
// until the connection closes. The deadline restarts with every chunk
// of flowExportWriteChunk bytes: a slow client that keeps reading is
// not cut off.
type flowExportBody struct {
	w     http.ResponseWriter
	rc    *http.ResponseController
	timed bool  // the connection takes a write deadline
	sent  int64 // bytes handed to net/http
}

func newFlowExportBody(w http.ResponseWriter) *flowExportBody {
	b := &flowExportBody{w: w, rc: http.NewResponseController(w)}
	if err := b.rc.SetWriteDeadline(time.Now().Add(flowExportWriteTimeout)); err != nil {
		slog.Warn("flows export: no write deadline", "err", err)
	} else {
		b.timed = true
	}
	return b
}

func (b *flowExportBody) progress() {
	if b.timed {
		_ = b.rc.SetWriteDeadline(time.Now().Add(flowExportWriteTimeout))
	}
}

func (b *flowExportBody) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := min(len(p), flowExportWriteChunk)
		b.progress()
		m, err := b.w.Write(p[:n])
		written += m
		b.sent += int64(m)
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}

// finish sends what net/http still buffers, while a deadline holds, and
// reports a failed write.
func (b *flowExportBody) finish() error {
	b.progress()
	return flushResponse(b.w)
}

// release clears the write deadline: the server sets no WriteTimeout,
// so nothing else would reset it before the next request on a
// keep-alive connection.
func (b *flowExportBody) release() {
	if b.timed {
		_ = b.rc.SetWriteDeadline(time.Time{})
	}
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
