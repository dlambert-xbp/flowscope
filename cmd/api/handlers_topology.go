package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// topologyCacheTTL is how long /api/topology results stay cached
// server-side. The walker cadence is 5 minutes, so anything under
// that is upper-bounded by walker freshness anyway — 30 seconds
// strikes a balance between "page load is cheap" and "panning the
// dashboard reflects a new neighbor walking promptly".
const topologyCacheTTL = 30 * time.Second

// topologyCache is a single-entry cache for the graph and the lookups
// a trace follows it with. The graph is fleet-wide and read-mostly so
// a process-level cache is appropriate.
//
// mu guards snap and cachedAt. The snapshot itself is never modified
// once stored, so readers use the pointer after releasing mu.
type topologyCache struct {
	mu       sync.Mutex
	snap     *store.TopologySnapshot
	cachedAt time.Time
}

// topologySnapshot returns the cached graph, loading it when the cache
// is empty or older than topologyCacheTTL. /api/topology and the trace
// both go through it, so within the TTL they follow the same links. A
// failed load is counted and returned; the stale snapshot is not
// served in its place.
func (h *handlers) topologySnapshot(ctx context.Context) (*store.TopologySnapshot, error) {
	h.topoCache.mu.Lock()
	if h.topoCache.snap != nil && time.Since(h.topoCache.cachedAt) < topologyCacheTTL {
		cached := h.topoCache.snap
		h.topoCache.mu.Unlock()
		return cached, nil
	}
	h.topoCache.mu.Unlock()

	snap, err := store.LoadTopology(ctx, h.conn)
	if err != nil {
		// A caller that went away is not a failure of the graph.
		if ctx.Err() == nil {
			obs.TopologyFailuresTotal.WithLabelValues("graph", "query").Inc()
			slog.Warn("topology: load graph", "err", err)
		}
		return nil, err
	}
	h.topoCache.mu.Lock()
	h.topoCache.snap = snap
	h.topoCache.cachedAt = time.Now()
	h.topoCache.mu.Unlock()
	return snap, nil
}

// topology returns the network graph: the devices, the not-monitored
// neighbours they see, and one edge per physical link. Cached for
// topologyCacheTTL — operators who just configured a new device can
// re-render within 30 seconds.
//
//	GET /api/topology
//
// The shape is store.TopologyResponse; api/openapi.yaml describes it.
func (h *handlers) topology(w http.ResponseWriter, r *http.Request) {
	snap, err := h.topologySnapshot(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, snap.Response)
}

// parseTraceQuery reads a trace request. Unlike the shared filter
// parsers it refuses what it cannot read: a mistyped address or port
// silently dropped would turn the trace into a scan of a different,
// much larger set of flows. The string is the 400 message, "" when the
// request is good.
func parseTraceQuery(r *http.Request) (store.TraceQuery, store.TimeRange, string) {
	var (
		q   store.TraceQuery
		tr  store.TimeRange
		err error
	)
	v := r.URL.Query()
	addr := func(name string) (netip.Addr, string) {
		raw := v.Get(name)
		if raw == "" {
			return netip.Addr{}, name + " is required"
		}
		a, err := netip.ParseAddr(raw)
		if err != nil || a.Zone() != "" {
			return netip.Addr{}, name + " is not an IP address"
		}
		return a.Unmap(), ""
	}
	var msg string
	if q.Src, msg = addr("src_addr"); msg != "" {
		return q, tr, msg
	}
	if q.Dst, msg = addr("dst_addr"); msg != "" {
		return q, tr, msg
	}
	number := func(name string, max uint64) (uint64, string) {
		raw := v.Get(name)
		if raw == "" {
			return 0, ""
		}
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || n < 1 || n > max {
			return 0, name + " must be a number from 1 to " + strconv.FormatUint(max, 10)
		}
		return n, ""
	}
	var n uint64
	if n, msg = number("proto", 255); msg != "" {
		return q, tr, msg
	}
	q.Proto = uint8(n)
	if n, msg = number("src_port", 65535); msg != "" {
		return q, tr, msg
	}
	q.SrcPort = uint16(n)
	if n, msg = number("dst_port", 65535); msg != "" {
		return q, tr, msg
	}
	q.DstPort = uint16(n)

	fromStr, toStr := v.Get("from"), v.Get("to")
	switch {
	case fromStr != "" || toStr != "":
		if fromStr == "" || toStr == "" {
			return q, tr, "from and to must be given together"
		}
		var from, to time.Time
		if from, err = time.Parse(time.RFC3339, fromStr); err != nil {
			return q, tr, "from is not an RFC 3339 time"
		}
		if to, err = time.Parse(time.RFC3339, toStr); err != nil {
			return q, tr, "to is not an RFC 3339 time"
		}
		if !to.After(from) {
			return q, tr, "to must be after from"
		}
		tr = store.TimeRange{From: from, To: to}
	case v.Get("window") != "":
		d, err := time.ParseDuration(v.Get("window"))
		if err != nil || d < time.Second {
			return q, tr, "window must be a duration of at least 1s, such as 15m or 1h"
		}
		tr = store.TimeRange{Window: d}
	default:
		tr = store.TimeRange{Window: store.TraceDefaultWindow}
	}
	return q, tr, ""
}

// topologyTrace answers "which devices carried this conversation, and
// in what order": per direction, each device that reported it with its
// own byte and packet counts per pair of interfaces, chained along the
// graph's links (store.BuildTrace has the rules).
//
//	GET /api/topology/trace?src_addr=&dst_addr=[&proto=&src_port=&dst_port=][&window=|&from=&to=]
//
// It reads raw flows, so it is bounded: a range longer than
// store.TraceMaxWindow is cut to its newest part (the response says so
// with clamped and the range actually read), and a query that runs out
// of time answers 504. Results are not cached.
func (h *handlers) topologyTrace(w http.ResponseWriter, r *http.Request) {
	q, asked, msg := parseTraceQuery(r)
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	tr, clamped := store.ClampTraceRange(asked)
	now := time.Now().UTC()
	from, to := tr.From, tr.To
	if !tr.IsAbsolute() {
		from, to = now.Add(-tr.Window), now
	}

	snap, err := h.topologySnapshot(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	observations, truncated, err := store.QueryTraceObservations(r.Context(), h.conn, tr, q)
	if err != nil {
		switch {
		case r.Context().Err() != nil:
			// The caller went away; there is nobody to answer and
			// nothing failed.
		case store.IsQueryTimeout(err):
			obs.TopologyFailuresTotal.WithLabelValues("trace", "timeout").Inc()
			slog.Warn("topology trace: timed out", "err", err, "seconds", tr.Seconds())
			writeError(w, http.StatusGatewayTimeout, "trace took too long; narrow the time range")
		default:
			obs.TopologyFailuresTotal.WithLabelValues("trace", "query").Inc()
			slog.Warn("topology trace: query", "err", err)
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	if truncated {
		obs.TopologyTraceTruncatedTotal.Inc()
	}
	writeJSON(w, http.StatusOK, store.TopologyTraceResponse{
		From:             from.UTC().Format(time.RFC3339),
		To:               to.UTC().Format(time.RFC3339),
		Clamped:          clamped,
		MaxWindowSeconds: int(store.TraceMaxWindow / time.Second),
		Truncated:        truncated,
		GeneratedAt:      now.Format(time.RFC3339),
		Directions:       store.BuildTrace(snap, q, observations),
	})
}

// deviceNeighbors returns one device's adjacency list — the same
// shape as the lldp_neighbors table plus the resolved local port
// name (already persisted denormalised by the walker).
//
//	GET /api/devices/{exporter}/neighbors
//
// Empty rows is the common case when SNMP hasn't walked the device
// yet, or when the device doesn't implement LLDP / CDP. The Devices
// → Neighbors tab uses this directly when the operator drills into
// one device.
func (h *handlers) deviceNeighbors(w http.ResponseWriter, r *http.Request) {
	exporterStr := chi.URLParam(r, "exporter")
	exporter, err := netip.ParseAddr(exporterStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid exporter address")
		return
	}
	rows, err := store.QueryNeighbors(r.Context(), h.conn, exporter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// What the other devices say about this one comes from the same
	// graph the map draws, so the two cannot disagree about a link.
	snap, err := h.topologySnapshot(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"exporter":  exporter.Unmap().String(),
		"count":     len(rows),
		"neighbors": rows,
		"seen_by":   snap.SeenBy(exporter),
	})
}
