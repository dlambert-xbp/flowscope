package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/go-chi/chi/v5"

	"github.com/dlambert-xbp/flowscope/internal/audit"
	"github.com/dlambert-xbp/flowscope/internal/authz"
	"github.com/dlambert-xbp/flowscope/internal/notifier"
	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/rdns"
	"github.com/dlambert-xbp/flowscope/internal/ringtail"
	"github.com/dlambert-xbp/flowscope/internal/snmpx"
	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/internal/stream"
)

// handlers groups HTTP handler methods that share a ClickHouse
// connection. The optional creds store powers the Settings → SNMP
// admin endpoints; when nil those endpoints return 503. settings
// carries the broader Settings/Services collaborators added in the
// 000005 settings slice — store, audit writer, audit reader, and
// the in-process service-name resolver. crypter and testDispatcher
// are wired only when FLOWSCOPE_SNMP_KEY is set; the webhook test
// endpoint returns 503 otherwise.
type handlers struct {
	conn             driver.Conn
	creds            snmpx.CredentialStore
	crypter          *snmpx.Crypter
	testDispatcher   *notifier.Dispatcher
	settings         settingsDeps
	ingestHealthURL  string
	ingestHealthHTTP *http.Client
	rdns             *rdns.Cache
	// authz is the gate configuration the routes were mounted with.
	// Read-only after startup; /api/config/effective reports its mode.
	authz authz.Config
	// auth carries the OIDC login-flow collaborators (Phase 2). The
	// signer is nil when FLOWSCOPE_SESSION_KEY_REF is unset — in that
	// case the /auth/* endpoints return 503 and the session-source on
	// the authz middleware is left unwired.
	auth authDeps
	// topoCache memoises the topology snapshot for ~30s: /api/topology
	// serves its graph and /api/topology/trace follows its links, so a
	// page that polls does not rebuild it each time. Guarded by
	// topoCache.mu; the snapshot it points at is never modified.
	topoCache topologyCache
	// scans holds in-flight and completed bulk-discovery scan jobs.
	// In-memory only: scans are short-lived and survive process
	// restarts only if the operator was actively reviewing one (they
	// kick off a new scan). nil when h.creds is nil — discovery is
	// useless without a profile library.
	scans *scanRegistry
	// flowExports limits how many CSV exports run at once.
	flowExports flowExportGate
	// openFlowExport starts an export's query. nil outside tests: the
	// export then reads h.conn (store.OpenFlowsExport).
	openFlowExport flowExportOpener
	// streamHub serves WS /api/stream. nil only in tests that build
	// handlers without it; the route then answers 503.
	streamHub *stream.Hub
	// ringTail answers the live tail (/api/flows/recent and the "flows"
	// stream) from ingest's hot rings. nil: ClickHouse only (tests, and
	// FLOWSCOPE_INGEST_RING_URLS=off).
	ringTail *ringtail.Tail
	// retentionMu serialises applying a saved retention setting to its
	// tables (settings_retention.go): the read of the stored value and
	// the ALTERs run under it, so the TTL ends at the value saved last.
	retentionMu sync.Mutex
}

// health is a minimal liveness probe used by Kubernetes / Container
// Apps. It does not query ClickHouse — readiness via /api/summary is
// the right probe for "can serve traffic".
func (h *handlers) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"service": "flowscope-api",
		"time":    time.Now().UTC(),
	})
}

// summary returns the Overview-tab aggregates over a time range.
//
//	GET /api/summary?window=300s
//	GET /api/summary?from=2026-05-07T14:00:00Z&to=2026-05-07T15:00:00Z
//
// Window defaults to 5 minutes; values from "1s" to "168h" are accepted.
// Absolute from/to (RFC3339) take precedence when both are supplied.
func (h *handlers) summary(w http.ResponseWriter, r *http.Request) {
	tr := parseTimeRange(r, 5*time.Minute)
	s, err := store.QuerySummary(r.Context(), h.conn, tr)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// dnsLookup performs reverse DNS for one or more IPs and returns
// a map keyed by the input IP. Private IPs (RFC 1918, etc.) are
// returned as skipped=true with no hostname. Public IPs are looked
// up against the api service's local resolver with a 200ms timeout
// per lookup, cached in-memory for an hour on success, 5min on
// no-PTR, 30s on resolver error.
//
//	GET /api/dns/lookup?ip=8.8.8.8
//	GET /api/dns/lookup?ip=8.8.8.8&ip=1.1.1.1
func (h *handlers) dnsLookup(w http.ResponseWriter, r *http.Request) {
	ips := r.URL.Query()["ip"]
	if len(ips) == 0 {
		writeError(w, http.StatusBadRequest, "ip query param is required (one or more)")
		return
	}
	// Cap input to keep one bad request from spawning thousands of
	// concurrent lookups. The Flows tab batches at most ~50 IPs
	// per visible page; 100 here is comfortable headroom.
	if len(ips) > 100 {
		ips = ips[:100]
	}
	results := h.rdns.LookupBatch(r.Context(), ips)
	writeJSON(w, http.StatusOK, map[string]any{
		"count":   len(results),
		"results": results,
	})
}

// healthIngest proxies the ingest service's /health/ingest JSON
// snapshot. The URL is configured via FLOWSCOPE_INGEST_HEALTH_URL
// (typical: http://flowscope-ingest:9100/health/ingest); when
// unset this returns a 503 with a clear hint so the Overview
// IngestPanel can show "ingest health not configured" instead of
// hard-erroring.
//
//	GET /api/health/ingest
func (h *handlers) healthIngest(w http.ResponseWriter, r *http.Request) {
	if h.ingestHealthURL == "" {
		writeError(w, http.StatusServiceUnavailable,
			"FLOWSCOPE_INGEST_HEALTH_URL not set on the api service; ingest health not exposed",
		)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, h.ingestHealthURL, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp, err := h.ingestHealthHTTP.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "ingest health fetch: "+err.Error())
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// healthExporters returns per-exporter loss aggregated over the
// time range. Powers the Overview "Exporter accuracy" panel.
//
//	GET /api/health/exporters?window=300s
func (h *handlers) healthExporters(w http.ResponseWriter, r *http.Request) {
	tr := parseTimeRange(r, 5*time.Minute)
	rows, err := store.QueryExporterHealth(r.Context(), h.conn, tr)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":  len(rows),
		"rows":   rows,
		"window": tr.WindowDuration().String(),
	})
}

// healthStorage returns ClickHouse-side write health: insert lag,
// recent rows/sec, table row-count estimates. Powers the Overview
// Storage panel.
//
//	GET /api/health/storage
func (h *handlers) healthStorage(w http.ResponseWriter, r *http.Request) {
	s, err := store.QueryStorageHealth(r.Context(), h.conn)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// healthStreams returns one row per ingest source observed over the
// time range. Powers the Overview "Streams" panel.
//
//	GET /api/health/streams?window=300s
func (h *handlers) healthStreams(w http.ResponseWriter, r *http.Request) {
	tr := parseTimeRange(r, 5*time.Minute)
	rows, err := store.QuerySourceBreakdown(r.Context(), h.conn, tr)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":  len(rows),
		"rows":   rows,
		"window": tr.WindowDuration().String(),
	})
}

// flowsFlagsTimeseries returns bucketed TCP flag counts over the
// time range, narrowed by the filter. Powers the drawer
// "Connection state" tab.
//
//	GET /api/flows/flags-timeseries?window=300s&bucket=5
//	     &exporter=...&src_addr=...&dst_addr=...&...
//
// Bucket defaults to autoBucket(window) when 0 or missing; same
// auto-bucket curve as /api/flows/timeseries so a drawer with
// both tabs open shows aligned bucket boundaries.
func (h *handlers) flowsFlagsTimeseries(w http.ResponseWriter, r *http.Request) {
	tr := parseTimeRange(r, 5*time.Minute)
	bucket := parseInt(r.URL.Query().Get("bucket"), 0)
	if bucket <= 0 {
		bucket = autoBucket(tr)
	}
	rows, err := store.QueryFlagsTimeseries(r.Context(), h.conn, tr, bucket, parseFilter(r))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":          len(rows),
		"buckets":        rows,
		"bucket_seconds": bucket,
		"window":         tr.WindowDuration().String(),
	})
}

// flowsTimeseries returns bucketed bytes/packets/flows over the
// time range, narrowed by the filter. Powers the drill-in chart on
// the Flows-tab drawer.
//
//	GET /api/flows/timeseries?window=300s&bucket=5
//	     &exporter=...&src_addr=...&dst_addr=...&src_port=...&dst_port=...&proto=...
//
// bucket is in seconds; defaults to autoBucket(window) when 0 or
// missing. All filter keys mirror /api/top/*, so the drawer can
// reuse the same FilterTrigger wiring.
func (h *handlers) flowsTimeseries(w http.ResponseWriter, r *http.Request) {
	tr := parseTimeRange(r, 5*time.Minute)
	bucket := parseInt(r.URL.Query().Get("bucket"), 0)
	if bucket <= 0 {
		bucket = autoBucket(tr)
	}
	rows, err := store.QueryFlowsTimeseries(r.Context(), h.conn, tr, bucket, parseFilter(r))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":          len(rows),
		"points":         rows,
		"bucket_seconds": bucket,
		"window":         tr.WindowDuration().String(),
	})
}

// autoBucket targets ~120 points across the window so the chart is
// dense but readable. Values are clamped to a small set of human-
// friendly multiples (1/5/15/30s, 1/5/15m, 1h) so axes don't show
// awkward intervals.
func autoBucket(tr store.TimeRange) int {
	span := int(tr.Seconds())
	if span < 120 {
		span = 120
	}
	target := span / 120
	switch {
	case target <= 1:
		return 1
	case target <= 5:
		return 5
	case target <= 15:
		return 15
	case target <= 30:
		return 30
	case target <= 60:
		return 60
	case target <= 300:
		return 300
	case target <= 900:
		return 900
	default:
		return 3600
	}
}

// flowsList returns a paginated, filterable, sortable list of flow
// records. Powers the Investigate panel on the Flows tab.
//
//	GET /api/flows/list?window=300s&limit=50&offset=0&sort=observed&dir=desc
//	     &exporter=...&src_addr=...&dst_addr=...&src_port=...&dst_port=...&proto=...
//
// Limit defaults to 50 (max 500); offset defaults to 0 (max 100,000).
// sort ∈ {observed, bytes, packets, exporter, src, dst, proto, service}
// (one per column of the table; see store.FlowsListSort) and dir ∈
// {asc, desc}. All filter keys mirror /api/top/* exactly, so the same
// filter chip set narrows both surfaces.
func (h *handlers) flowsList(w http.ResponseWriter, r *http.Request) {
	tr := parseTimeRange(r, 5*time.Minute)
	q := r.URL.Query()
	limit := parseInt(q.Get("limit"), 50)
	offset := parseInt(q.Get("offset"), 0)
	sort := store.ParseFlowsListSort(q.Get("sort"))
	dir := store.ParseFlowsListDir(q.Get("dir"))
	rows, err := store.QueryFlowsList(
		r.Context(), h.conn, tr, limit, offset, sort, dir, parseFilter(r),
	)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":  len(rows),
		"flows":  rows,
		"limit":  limit,
		"offset": offset,
		"sort":   string(sort),
		"dir":    string(dir),
		"window": tr.WindowDuration().String(),
	})
}

// recentFlows returns the most recent flows, newest first. Powers the
// Flows tab's live tail, polled and as the "flows" stream of
// WS /api/stream (which calls this handler).
//
//	GET /api/flows/recent?limit=100
//	     &exporter=...&src_addr=...&dst_addr=...&src_port=...&dst_port=...&proto=...
//
// Limit defaults to 100, max 1000. The filter keys are those of
// /api/top/* (parseFilter), and bad values are treated the same way: a
// port, protocol, ifindex or AS number that does not parse is ignored;
// an address that does not parse is a 400 naming the key.
//
// No time range is taken: the search is always the trailing
// store.RecentFlowsWindowSeconds, reported as window_seconds. A narrow
// filter can therefore return fewer than limit rows.
//
// The rows come from ingest's hot rings when they are configured
// (h.ringTail, FLOWSCOPE_INGEST_RING_URLS), so a flow shows within a
// second of its datagram instead of after the batch flush; from the
// ClickHouse query otherwise, or when the rings cannot answer
// (counted in flowscope_api_stream_ring_fallback_total). "source" says
// which: "ring" or "clickhouse". Either way hidden senders are left
// out.
func (h *handlers) recentFlows(w http.ResponseWriter, r *http.Request) {
	limit := parseInt(r.URL.Query().Get("limit"), 100)
	var (
		flows  []store.RecentFlow
		source = ringtail.SourceClickHouse
		err    error
	)
	if h.ringTail.Enabled() {
		flows, source, err = h.ringTail.Recent(r.Context(), parseFilter(r), limit)
	} else {
		flows, err = store.QueryRecentFlows(r.Context(), h.conn, limit, parseFilter(r))
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":          len(flows),
		"flows":          flows,
		"source":         source,
		"window_seconds": store.RecentFlowsWindowSeconds,
	})
}

// parseFilter pulls the supported filter query parameters off a
// request and returns a store.FlowFilter (store.ParseFlowFilter, which
// the hot ring's /ring/flows reads too). Unknown params are ignored;
// invalid ports and numbers are also ignored (silently dropped) so a
// half-typed URL doesn't break the dashboard. The store's
// where-builders (buildWhere, filterTerms) validate IPs at query time
// and report parse errors, which the handlers answer with a 400.
func parseFilter(r *http.Request) store.FlowFilter {
	return store.ParseFlowFilter(r.URL.Query())
}

// topTalkers / topServices / topProtocols / topConversations all
// share window=, limit= (where applicable), and the filter query
// parameters parsed by parseFilter. Source label = "flows".
func (h *handlers) topTalkers(w http.ResponseWriter, r *http.Request) {
	tr := parseTimeRange(r, 5*time.Minute)
	limit := parseInt(r.URL.Query().Get("limit"), 20)
	sort := store.ParseTopNSort(r.URL.Query().Get("sort"))
	rows, err := store.QueryTopTalkers(r.Context(), h.conn, tr, limit, sort, parseFilter(r))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":  len(rows),
		"rows":   rows,
		"source": "flows",
		"sort":   string(sort),
		"window": tr.WindowDuration().String(),
	})
}

func (h *handlers) topServices(w http.ResponseWriter, r *http.Request) {
	tr := parseTimeRange(r, 5*time.Minute)
	limit := parseInt(r.URL.Query().Get("limit"), 20)
	sort := store.ParseTopNSort(r.URL.Query().Get("sort"))
	rows, err := store.QueryTopServices(r.Context(), h.conn, tr, limit, sort, parseFilter(r))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":  len(rows),
		"rows":   rows,
		"source": "flows",
		"sort":   string(sort),
		"window": tr.WindowDuration().String(),
	})
}

func (h *handlers) topProtocols(w http.ResponseWriter, r *http.Request) {
	tr := parseTimeRange(r, 5*time.Minute)
	sort := store.ParseTopNSort(r.URL.Query().Get("sort"))
	rows, err := store.QueryTopProtocols(r.Context(), h.conn, tr, sort, parseFilter(r))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":  len(rows),
		"rows":   rows,
		"source": "flows",
		"sort":   string(sort),
		"window": tr.WindowDuration().String(),
	})
}

func (h *handlers) topASN(w http.ResponseWriter, r *http.Request) {
	tr := parseTimeRange(r, 5*time.Minute)
	limit := parseInt(r.URL.Query().Get("limit"), 20)
	sort := store.ParseTopNSort(r.URL.Query().Get("sort"))
	rows, err := store.QueryTopASN(r.Context(), h.conn, tr, limit, sort, parseFilter(r))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":  len(rows),
		"rows":   rows,
		"source": "flows",
		"sort":   string(sort),
		"window": tr.WindowDuration().String(),
	})
}

func (h *handlers) topConversations(w http.ResponseWriter, r *http.Request) {
	tr := parseTimeRange(r, 5*time.Minute)
	limit := parseInt(r.URL.Query().Get("limit"), 20)
	sort := store.ParseTopNSort(r.URL.Query().Get("sort"))
	rows, err := store.QueryTopConversations(r.Context(), h.conn, tr, limit, sort, parseFilter(r))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":  len(rows),
		"rows":   rows,
		"source": "flows",
		"sort":   string(sort),
		"window": tr.WindowDuration().String(),
	})
}

func (h *handlers) topInterfaces(w http.ResponseWriter, r *http.Request) {
	tr := parseTimeRange(r, 5*time.Minute)
	limit := parseInt(r.URL.Query().Get("limit"), 20)
	sort := store.ParseTopNSort(r.URL.Query().Get("sort"))
	rows, err := store.QueryTopInterfaces(r.Context(), h.conn, tr, limit, sort, parseFilter(r))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":  len(rows),
		"rows":   rows,
		"source": "flows",
		"sort":   string(sort),
		"window": tr.WindowDuration().String(),
	})
}

// listCredentials returns every configured SNMP binding with all
// secrets REDACTED. The has_community / has_auth_pass / has_priv_pass
// booleans tell the UI whether a secret is present without leaking
// the value.
//
//	GET /api/snmp/credentials
//
// 503 when FLOWSCOPE_SNMP_KEY is unset (no credential store is
// available). The Settings UI surfaces that as a banner.
func (h *handlers) listCredentials(w http.ResponseWriter, r *http.Request) {
	if h.creds == nil {
		writeError(w, http.StatusServiceUnavailable, "credential management disabled (FLOWSCOPE_SNMP_KEY not set)")
		return
	}
	rows, err := h.creds.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":       len(rows),
		"credentials": rows,
	})
}

// getCredential returns one binding with secrets REDACTED. The api
// never serves decrypted passphrases — the only consumer of plaintext
// is the snmp scheduler running in the same trust domain.
//
//	GET /api/snmp/credentials/{exporter}
func (h *handlers) getCredential(w http.ResponseWriter, r *http.Request) {
	if h.creds == nil {
		writeError(w, http.StatusServiceUnavailable, "credential management disabled")
		return
	}
	exporter := chi.URLParam(r, "exporter")
	c, err := h.creds.Get(r.Context(), exporter)
	if err != nil {
		if errors.Is(err, snmpx.ErrCredNotFound) {
			writeError(w, http.StatusNotFound, "no credential configured")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Redact secrets before returning.
	c.Community = ""
	c.V3AuthPass = ""
	c.V3PrivPass = ""
	writeJSON(w, http.StatusOK, c)
}

// putCredential creates or replaces the binding for {exporter}.
//
//	PUT /api/snmp/credentials/{exporter}
//	Content-Type: application/json
//	{ "version": "v3", "v3_username": "noc-ro", ... }
//
// Empty passphrase fields on PUT mean "leave the existing secret
// alone". This lets the UI render a "secret already set" indicator
// without forcing the operator to retype every time they tweak a
// non-secret field like interval or context.
func (h *handlers) putCredential(w http.ResponseWriter, r *http.Request) {
	if h.creds == nil {
		writeError(w, http.StatusServiceUnavailable, "credential management disabled")
		return
	}
	exporter := chi.URLParam(r, "exporter")
	var body snmpx.Credential
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	addr, err := netip.ParseAddr(exporter)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid exporter address")
		return
	}
	addr = addr.Unmap().WithZone("")
	body.Exporter = exporter

	// Preserve existing secrets when the operator left them blank.
	if body.Community == "" || body.V3AuthPass == "" || body.V3PrivPass == "" {
		if existing, err := h.creds.Get(r.Context(), exporter); err == nil {
			if body.Community == "" {
				body.Community = existing.Community
			}
			if body.V3AuthPass == "" {
				body.V3AuthPass = existing.V3AuthPass
			}
			if body.V3PrivPass == "" {
				body.V3PrivPass = existing.V3PrivPass
			}
		}
	}

	if err := h.creds.Set(r.Context(), body, actorFromRequest(r)); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// In approval mode a binding is the operator adding the device: it
	// gets an "added" decision, so it is not hidden as pending when it
	// first sends. The binding is already saved. If the decision fails,
	// say so: the request can be repeated.
	added, err := store.AddBoundDevice(r.Context(), h.conn, addr, time.Now().UTC(), decisionActor(r))
	if err != nil {
		obs.DeviceDecisionWriteFailuresTotal.Inc()
		writeError(w, http.StatusInternalServerError, "credential saved, but the device was not added: "+err.Error())
		return
	}
	if added {
		h.recordAudit(r, audit.ActionUpdate, audit.ResourceDeviceDecision, store.DecisionAdded+" 1", nil,
			map[string]any{"decision": store.DecisionAdded, "reason": "SNMP credential bound", "exporters": []string{addr.String()}})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "exporter": exporter})
}

// deleteCredential removes the binding. Subsequent walks fall back
// to the cluster-wide community / mock client.
//
//	DELETE /api/snmp/credentials/{exporter}
func (h *handlers) deleteCredential(w http.ResponseWriter, r *http.Request) {
	if h.creds == nil {
		writeError(w, http.StatusServiceUnavailable, "credential management disabled")
		return
	}
	exporter := chi.URLParam(r, "exporter")
	if err := h.creds.Delete(r.Context(), exporter); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "exporter": exporter})
}

// testCredential probes the device with the configured binding: the
// system group and the interface table, as the scheduler walks them,
// without the resource tables. It confirms the credential works, and
// that the interface table can be read whole, without the operator
// waiting for the next scheduler tick. Profile-referenced bindings
// resolve the profile before walking so the test exercises the same
// code path the scheduler does.
//
//	POST /api/snmp/credentials/{exporter}/test
func (h *handlers) testCredential(w http.ResponseWriter, r *http.Request) {
	if h.creds == nil {
		writeError(w, http.StatusServiceUnavailable, "credential management disabled")
		return
	}
	exporter := chi.URLParam(r, "exporter")
	cred, err := h.creds.Get(r.Context(), exporter)
	if err != nil {
		if errors.Is(err, snmpx.ErrCredNotFound) {
			writeError(w, http.StatusNotFound, "no credential configured")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var cfg snmpx.Config
	if cred.UsesProfile() {
		p, perr := h.creds.GetProfile(r.Context(), cred.ProfileID)
		if perr != nil {
			writeError(w, http.StatusFailedDependency, "profile lookup failed: "+perr.Error())
			return
		}
		cfg = snmpx.FromProfile(p, cred.Port, cred.Interval)
	} else {
		cfg = snmpx.FromCredential(cred)
	}
	client := snmpx.NewClient(cfg)
	// The interface table of a big device takes several seconds to read
	// in pages that fit one packet, more when replies are lost and sent
	// again; 20s leaves room for both.
	walkCtx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	inv, err := client.Probe(walkCtx, exporter)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":    false,
			"error": err.Error(),
		})
		return
	}
	// status is "partial" when the interface table could not be walked
	// to its end; interfaces is then 0 and problem says why.
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"status":           inv.Status,
		"problem":          inv.Problem,
		"sys_descr":        inv.SysDescr,
		"sys_name":         inv.SysName,
		"interfaces":       len(inv.Interfaces),
		"poll_duration_ms": inv.PollDurationMs,
	})
}

// requestSnmpWalk enqueues an immediate SNMP walk for exporter. The
// snmp scheduler picks the request up on its next dispatch tick (≤ 30s)
// and walks regardless of the configured cadence. Returns 202 Accepted
// once the request is durably queued — the actual walk completes
// asynchronously and the result lands in device_inventory /
// device_snmp_interfaces the way scheduled walks do.
//
//	POST /api/devices/{exporter}/snmp/walk
func (h *handlers) requestSnmpWalk(w http.ResponseWriter, r *http.Request) {
	if h.creds == nil {
		writeError(w, http.StatusServiceUnavailable, "credential management disabled")
		return
	}
	exporter := chi.URLParam(r, "exporter")
	if _, err := netip.ParseAddr(exporter); err != nil {
		writeError(w, http.StatusBadRequest, "invalid exporter address")
		return
	}
	if err := h.creds.RequestWalk(r.Context(), exporter, actorFromRequest(r)); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "exporter": exporter})
}

// forgetStillReporting is how recently a device must have been heard
// from for a forget to be refused: forgetting lasts only until the
// device is heard from again, so forgetting one that is still sending
// would be undone within seconds and look like the button did nothing.
const forgetStillReporting = 5 * time.Minute

// forgetDevice removes a device from the Devices list: it deletes the
// device's SNMP credential binding, so walks stop, and records the
// forget (store.ForgetDevice). Flow history and past SNMP data are
// kept. The device comes back by itself when it sends flows, counter
// samples or templates again, or when a credential is bound to it.
//
// A device heard from in the last forgetStillReporting is refused with
// 409, unless the request also ignores it. Forgetting an address
// FlowScope never saw succeeds and changes nothing visible.
//
// With ?ignore=1 ("forget and ignore") the device is also recorded as
// ignored: ingest drops what it sends and it stays hidden until an
// operator stops ignoring it. That is what keeps a live device from
// coming back, so the still-reporting refusal does not apply.
//
// In approval mode a forgotten device that sends again is pending,
// not listed: the forget outlives its earlier "added" decision.
//
//	DELETE /api/devices/{exporter}
//	DELETE /api/devices/{exporter}?ignore=1
func (h *handlers) forgetDevice(w http.ResponseWriter, r *http.Request) {
	// The web client percent-encodes the address, and chi hands back
	// the path segment still encoded when it holds an escape: an IPv6
	// address arrives as 2001%3Adb8%3A%3A1.
	raw, err := url.PathUnescape(chi.URLParam(r, "exporter"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid exporter address")
		return
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid exporter address")
		return
	}
	exporter := addr.Unmap().String()
	var andIgnore bool
	switch r.URL.Query().Get("ignore") {
	case "", "0", "false":
	case "1", "true":
		andIgnore = true
	default:
		writeError(w, http.StatusBadRequest, "ignore must be 1 or 0")
		return
	}
	now := time.Now().UTC()
	if !andIgnore {
		heard, ok, err := store.ExporterLastHeard(r.Context(), h.conn, addr)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if ok && now.Sub(heard) < forgetStillReporting {
			writeError(w, http.StatusConflict, fmt.Sprintf(
				"%s is still reporting (last heard from %s ago), so it would come straight back. "+
					"To stop it coming back, forget and ignore it.",
				exporter, now.Sub(heard).Round(time.Second)))
			return
		}
	}
	// The binding goes first: if the forget row then fails, the device
	// is merely unbound and the operator can retry, whereas a forget
	// row with the binding still in place would be undone by nothing
	// and leave a credential behind for a device that is hidden.
	if h.creds != nil {
		if err := h.creds.Delete(r.Context(), exporter); err != nil {
			writeError(w, http.StatusInternalServerError, "delete SNMP credential: "+err.Error())
			return
		}
	}
	// A moment later than now, so the forget is newer than a binding or
	// last-seen row stamped in this same millisecond.
	at := time.Now().UTC().Add(time.Millisecond)
	subj := authz.SubjectFrom(r.Context())
	actor := subj.Actor
	if actor == "" {
		actor = actorFromRequest(r)
	}
	if err := store.ForgetDevice(r.Context(), h.conn, addr, at, actor); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.recordAudit(r, audit.ActionDelete, audit.ResourceDevice, exporter, nil, nil)
	if andIgnore {
		// The forget is already recorded. If the ignore fails, say so:
		// a device that is still sending will be back, and the request
		// can be repeated.
		if err := store.RecordDeviceDecisions(r.Context(), h.conn, []netip.Addr{addr.Unmap()}, store.DecisionIgnored, at, actor); err != nil {
			obs.DeviceDecisionWriteFailuresTotal.Inc()
			writeError(w, http.StatusInternalServerError, "forgotten, but not ignored: "+err.Error())
			return
		}
		h.recordAudit(r, audit.ActionUpdate, audit.ResourceDeviceDecision, store.DecisionIgnored+" 1", nil,
			map[string]any{"decision": store.DecisionIgnored, "exporters": []string{exporter}})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "exporter": exporter, "forgotten_at": at, "ignored": andIgnore})
}

// anomalies lists the anomaly-class alerts of a window, newest opened
// first, open or closed.
//
//	GET /api/anomalies?hours=24&limit=100&offset=0
//	GET /api/anomalies?from=<RFC3339>&to=<RFC3339>&exporter=192.0.2.1&addr=198.51.100.7
//
// They are the alerts /api/alerts leaves out (store.SQLAnomalyOwner).
// The window is the trailing hours, or from..to when both are given;
// an anomaly is in it when the time it was active overlaps it. With
// from..to an anomaly that has come back since is still found, and is
// described as it was in that window (see store.QueryAnomalies).
// exporter keeps the anomalies about one device and addr those whose
// source or destination is that address. server_time is ClickHouse's
// clock, the one opened_at and ended_at were stamped against, so the
// page can age them without trusting the browser's. from and to in the
// answer are the window that was read.
func (h *handlers) anomalies(w http.ResponseWriter, r *http.Request) {
	q, err := parseAnomaliesQuery(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	rows, total, err := store.QueryAnomalies(r.Context(), h.conn, q)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now, err := store.ServerNow(r.Context(), h.conn)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	from, to, hours := anomaliesWindow(q, now)
	writeJSON(w, http.StatusOK, map[string]any{
		"anomalies":   rows,
		"total":       total,
		"hours":       hours,
		"from":        from,
		"to":          to,
		"server_time": now,
	})
}

// anomaliesWindow is the window a query read, as the answer reports
// it: the one it named, or the trailing hours up to now. hours is the
// trailing window asked for, or the named window's length in hours,
// rounded up.
func anomaliesWindow(q store.AnomalyQuery, now time.Time) (from, to time.Time, hours int) {
	if !q.From.IsZero() && !q.To.IsZero() {
		span := q.To.Sub(q.From)
		hours = int(span / time.Hour)
		if span%time.Hour != 0 {
			hours++
		}
		return q.From.UTC(), q.To.UTC(), hours
	}
	now = now.UTC()
	return now.Add(-time.Duration(q.Hours) * time.Hour), now, q.Hours
}

// parseAnomaliesQuery reads the parameters of /api/anomalies. hours,
// limit or offset left out, or not a number, takes its default; one
// outside its bounds is an error rather than being quietly changed, so
// a caller never reads a shorter window than it asked for.
//
// from and to name a window of their own and come together: one
// without the other, one that is not RFC 3339, to not after from, or a
// span longer than the ledger keeps is an error. With them hours is
// not read at all.
//
// exporter and addr are IP addresses in any form the api writes one
// (an IPv4-mapped address is the IPv4 one); anything else is an error,
// not an unfiltered list.
func parseAnomaliesQuery(q url.Values) (store.AnomalyQuery, error) {
	var out store.AnomalyQuery
	fromText, toText := strings.TrimSpace(q.Get("from")), strings.TrimSpace(q.Get("to"))
	switch {
	case fromText != "" && toText != "":
		from, err := time.Parse(time.RFC3339, fromText)
		if err != nil {
			return out, fmt.Errorf("from must be an RFC 3339 time")
		}
		to, err := time.Parse(time.RFC3339, toText)
		if err != nil {
			return out, fmt.Errorf("to must be an RFC 3339 time")
		}
		if !to.After(from) {
			return out, fmt.Errorf("to must be after from")
		}
		if to.Sub(from) > store.AnomaliesMaxHours*time.Hour {
			return out, fmt.Errorf("from and to must be at most %d hours apart", store.AnomaliesMaxHours)
		}
		out.From, out.To = from.UTC(), to.UTC()
	case fromText != "" || toText != "":
		return out, fmt.Errorf("from and to must be given together")
	default:
		out.Hours = parseInt(q.Get("hours"), store.AnomaliesDefaultHours)
		if out.Hours < 1 || out.Hours > store.AnomaliesMaxHours {
			return out, fmt.Errorf("hours must be between 1 and %d", store.AnomaliesMaxHours)
		}
	}
	out.Limit = parseInt(q.Get("limit"), store.AnomaliesDefaultLimit)
	if out.Limit < 1 || out.Limit > store.AnomaliesMaxLimit {
		return out, fmt.Errorf("limit must be between 1 and %d", store.AnomaliesMaxLimit)
	}
	out.Offset = parseInt(q.Get("offset"), 0)
	if out.Offset < 0 {
		return out, fmt.Errorf("offset must not be negative")
	}
	var err error
	if out.Exporter, err = parseAnomalyAddr(q.Get("exporter")); err != nil {
		return out, fmt.Errorf("exporter must be an IP address")
	}
	if out.Addr, err = parseAnomalyAddr(q.Get("addr")); err != nil {
		return out, fmt.Errorf("addr must be an IP address")
	}
	return out, nil
}

// parseAnomalyAddr reads an address filter: the zero Addr when it is
// left out, the address without its IPv4 mapping otherwise.
func parseAnomalyAddr(raw string) (netip.Addr, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return netip.Addr{}, nil
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return netip.Addr{}, err
	}
	return addr.Unmap().WithZone(""), nil
}

// alerts lists alerts in the supplied state bucket. Anomalies are not
// among them in any state; /api/anomalies lists those.
//
//	GET /api/alerts?state=open|acknowledged|closed|all&exporter=&from=&to=&limit=
//
// state defaults to "open+acknowledged" combined when omitted. See
// parseAlertsQuery for the rest.
func (h *handlers) alerts(w http.ResponseWriter, r *http.Request) {
	q, err := parseAlertsQuery(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	rows, truncated, err := store.QueryAlertList(r.Context(), h.conn, q)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	body := map[string]any{
		"count":     len(rows),
		"alerts":    rows,
		"state":     r.URL.Query().Get("state"),
		"truncated": truncated,
	}
	if !q.From.IsZero() {
		body["from"], body["to"] = q.From, q.To
	}
	writeJSON(w, http.StatusOK, body)
}

// parseAlertsQuery reads the parameters of /api/alerts. With none of
// them the query is the one /api/alerts has always run: state open,
// acknowledged, closed (in the last 24 hours) or, omitted or unknown,
// open and acknowledged together, every device, no limit.
//
// from and to (RFC 3339) name a window and come together: one without
// the other, one that is not RFC 3339, to not after from, or a span
// over store.AlertsMaxWindowHours is an error. An alert is in the
// window when the time it was active overlaps it, and closed then
// means closed alerts in the window instead of the last 24 hours.
// state=all (opened, acknowledged and closed) needs a window.
//
// exporter is an IP address in any form (an IPv4-mapped address is the
// IPv4 one); anything else is an error, not an unfiltered list. limit
// is 1..store.AlertsMaxLimit and anything else, a non-number included,
// is an error; left out it is no limit, or
// store.AlertsDefaultWindowLimit with a window.
func parseAlertsQuery(q url.Values) (store.AlertQuery, error) {
	out := store.AlertQuery{State: q.Get("state")}
	fromText, toText := strings.TrimSpace(q.Get("from")), strings.TrimSpace(q.Get("to"))
	switch {
	case fromText != "" && toText != "":
		from, err := time.Parse(time.RFC3339, fromText)
		if err != nil {
			return out, fmt.Errorf("from must be an RFC 3339 time")
		}
		to, err := time.Parse(time.RFC3339, toText)
		if err != nil {
			return out, fmt.Errorf("to must be an RFC 3339 time")
		}
		if !to.After(from) {
			return out, fmt.Errorf("to must be after from")
		}
		if to.Sub(from) > store.AlertsMaxWindowHours*time.Hour {
			return out, fmt.Errorf("from and to must be at most %d hours apart", store.AlertsMaxWindowHours)
		}
		out.From, out.To = from.UTC(), to.UTC()
		out.Limit = store.AlertsDefaultWindowLimit
	case fromText != "" || toText != "":
		return out, fmt.Errorf("from and to must be given together")
	case out.State == store.AlertStateAll:
		return out, fmt.Errorf("state=all needs from and to")
	}
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > store.AlertsMaxLimit {
			return out, fmt.Errorf("limit must be between 1 and %d", store.AlertsMaxLimit)
		}
		out.Limit = n
	}
	exp, err := parseAnomalyAddr(q.Get("exporter"))
	if err != nil {
		return out, fmt.Errorf("exporter must be an IP address")
	}
	out.Exporter = exp
	return out, nil
}

// validAlertID reports whether id has the form the api renders alert
// ids in: 16 hex digits.
func validAlertID(id string) bool {
	if len(id) != 16 {
		return false
	}
	for _, c := range id {
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'f'
		isUpper := c >= 'A' && c <= 'F'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return true
}

// alertDetail returns the full timeline + linked flows for one alert.
//
//	GET /api/alerts/{id}
//
// Powers the alert detail modal: a click on an alert row opens the
// dialog with (a) the alert summary, (b) every alert_events row for
// this (rule, scope, group_key) as a chronological timeline, and (c)
// a short list of linked flows derived from the rule's labels.
func (h *handlers) alertDetail(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "id is required")
		return
	}
	// An id no alert can have is not found, without asking ClickHouse
	// to unhex it. Links carry ids (?tab=alerts&alert=…), so a mangled
	// one is an ordinary 404, not a 500.
	if !validAlertID(id) {
		writeError(w, http.StatusNotFound, "alert not found")
		return
	}
	d, err := store.QueryAlertDetail(r.Context(), h.conn, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "alert not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// alertSummary returns the four-bucket counts for the Alerts tab
// summary stats.
//
//	GET /api/alerts/summary
func (h *handlers) alertSummary(w http.ResponseWriter, r *http.Request) {
	s, err := store.QueryAlertSummary(r.Context(), h.conn)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// ackAlert marks one opened alert as acknowledged.
//
//	POST /api/alerts/{id}/ack
//
// 409 when the alert is not opened (already acknowledged or closed).
func (h *handlers) ackAlert(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	actor := actorFromRequest(r)
	if err := store.AckAlert(r.Context(), h.conn, id, actor); err != nil {
		writeAlertActionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "state": "acknowledged"})
}

// closeAlert closes one opened or acknowledged alert manually.
//
//	POST /api/alerts/{id}/close
//
// 409 when the alert is already closed.
func (h *handlers) closeAlert(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	actor := actorFromRequest(r)
	if err := store.CloseAlert(r.Context(), h.conn, id, actor); err != nil {
		writeAlertActionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "state": "closed"})
}

// writeAlertActionError maps an ack / close failure to its status: 404
// for an unknown id, 409 when the alert is not in a state the action
// applies to (acknowledging an alert that is already acknowledged or
// closed, closing a closed one), 500 otherwise.
func writeAlertActionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "alert not found")
	case errors.Is(err, store.ErrAlertNotOpen):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// actorFromRequest pulls the operator identity. With OIDC the actor
// comes from the JWT subject claim; until that ships we accept an
// X-Operator header and fall back to "anonymous".
func actorFromRequest(r *http.Request) string {
	if v := r.Header.Get("X-Operator"); v != "" {
		return v
	}
	return "anonymous"
}

// devices lists every known exporter (see store.QueryDevices) with its
// traffic in the time range. server_time is ClickHouse's clock, which
// stamps last_heard, for a reader to age each device's last_heard
// against instead of its own.
//
//	GET /api/devices?window=300s
//	GET /api/devices?from=...&to=...
func (h *handlers) devices(w http.ResponseWriter, r *http.Request) {
	tr := parseTimeRange(r, 5*time.Minute)
	rows, err := store.QueryDevices(r.Context(), h.conn, tr)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now, err := store.ServerNow(r.Context(), h.conn)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, devicesResponse(rows, tr, now))
}

// devicesResponse is the /api/devices body.
func devicesResponse(rows []store.Device, tr store.TimeRange, now time.Time) map[string]any {
	return map[string]any{
		"count":       len(rows),
		"devices":     rows,
		"window":      tr.WindowDuration().String(),
		"server_time": now.UTC(),
	}
}

// deviceResources returns the per-component CPU / memory / storage
// timeseries for one exporter over the requested window. The body
// shape is one entry per (kind, component), each carrying the
// freshest reading plus a small sparkline array of percent values.
// Drives the Devices Summary tab tiles + sparklines.
//
//	GET /api/devices/{exporter}/resources?window=24h
//	GET /api/devices/{exporter}/resources?from=...&to=...
//
// Empty rows array is the normal "no SNMP yet" case — the UI shows
// the "no resource data" empty state instead of an error.
func (h *handlers) deviceResources(w http.ResponseWriter, r *http.Request) {
	exporterStr := chi.URLParam(r, "exporter")
	exporter, err := netip.ParseAddr(exporterStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid exporter address")
		return
	}
	tr := parseTimeRange(r, 24*time.Hour)
	rows, err := store.QueryDeviceResources(r.Context(), h.conn, exporter, tr)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"exporter": exporter.Unmap().String(),
		"count":    len(rows),
		"rows":     rows,
		"window":   tr.WindowDuration().String(),
	})
}

// deviceInventory returns the latest SNMP snapshot for one exporter.
//
//	GET /api/devices/{exporter}/inventory
//
// 404 when SNMP has never walked this device. The Devices tab
// surfaces that state as "no SNMP data yet".
func (h *handlers) deviceInventory(w http.ResponseWriter, r *http.Request) {
	exporterStr := chi.URLParam(r, "exporter")
	exporter, err := netip.ParseAddr(exporterStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid exporter address")
		return
	}
	inv, err := store.QueryDeviceInventory(r.Context(), h.conn, exporter)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "no SNMP inventory yet for this exporter")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, inv)
}

// deviceBGP returns the BGP peers an exporter has, grouped by VRF.
// Empty list means we have not observed any BGP peers from this
// device in the last 24h — could be a non-BGP-speaking switch, a
// device the snmp service hasn't walked yet, or a device we walked
// but whose BGP4-MIB is empty (no peers configured).
//
//	GET /api/devices/{exporter}/bgp
func (h *handlers) deviceBGP(w http.ResponseWriter, r *http.Request) {
	exporterStr := chi.URLParam(r, "exporter")
	exporter, err := netip.ParseAddr(exporterStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid exporter address")
		return
	}
	groups, err := store.QueryDeviceBGP(r.Context(), h.conn, exporter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	total := 0
	for _, g := range groups {
		total += g.PeerCount
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"exporter":   exporter.Unmap().String(),
		"vrf_count":  len(groups),
		"peer_count": total,
		"vrfs":       groups,
	})
}

// device returns the summary for a single exporter.
//
//	GET /api/devices/{exporter}?window=300s
//	GET /api/devices/{exporter}?from=...&to=...
func (h *handlers) device(w http.ResponseWriter, r *http.Request) {
	exporterStr := chi.URLParam(r, "exporter")
	exporter, err := netip.ParseAddr(exporterStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid exporter address")
		return
	}
	tr := parseTimeRange(r, 5*time.Minute)
	d, err := store.QueryDevice(r.Context(), h.conn, exporter, tr)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "exporter not found in flows or SNMP inventory")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// interfaces returns one row per (exporter, ifindex) seen in the
// time range, ranked by peak bandwidth. Across all exporters the list
// is capped (count is the rows returned); total is every interface
// with counter samples in the range. With exporter, all of its
// interfaces are returned.
//
//	GET /api/interfaces?window=300s&exporter=10.2.0.11
//	GET /api/interfaces?from=...&to=...&exporter=10.2.0.11
func (h *handlers) interfaces(w http.ResponseWriter, r *http.Request) {
	tr := parseTimeRange(r, 5*time.Minute)
	exporter := r.URL.Query().Get("exporter")
	rows, total, err := store.QueryInterfaces(r.Context(), h.conn, tr, exporter)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Each row says where its rates come from. The list as a whole is
	// "flows" only when every row is a flow-record estimate.
	source := "counters"
	if len(rows) > 0 {
		source = "flows"
		for _, row := range rows {
			if row.Source != "flows" {
				source = "counters"
				break
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":      len(rows),
		"total":      total,
		"interfaces": rows,
		"source":     source,
		"window":     tr.WindowDuration().String(),
	})
}

// maxExportersHeardSeconds is exporter_last_seen's TTL: an exporter not
// heard from for longer has aged out of the table.
const maxExportersHeardSeconds = 30 * 24 * 3600

// exportersHeard counts the exporters heard from in the last N seconds
// by any means (flows, sFlow counter samples, NetFlow v9 / IPFIX
// datagrams). Powers the top strip's exporter count. The window always
// ends now: the table keeps only each exporter's newest time.
//
//	GET /api/exporters/heard?seconds=60
func (h *handlers) exportersHeard(w http.ResponseWriter, r *http.Request) {
	secs := parseInt(r.URL.Query().Get("seconds"), 60)
	if secs < 1 || secs > maxExportersHeardSeconds {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("seconds must be between 1 and %d", maxExportersHeardSeconds))
		return
	}
	within := time.Duration(secs) * time.Second
	n, err := store.QueryExportersHeard(r.Context(), h.conn, within)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"heard":  n,
		"window": within.String(),
	})
}

// interfaceTimeseries returns bytes/sec rates derived from successive
// counter samples. Per VISION.md §3.3, this is the AUTHORITATIVE rate.
// An interface with no counter samples in the range is estimated from
// flow records instead, and the response says "source": "flows".
//
//	GET /api/interfaces/{exporter}/{ifindex}/timeseries?seconds=300
//	GET /api/interfaces/{exporter}/{ifindex}/timeseries?from=...&to=...
func (h *handlers) interfaceTimeseries(w http.ResponseWriter, r *http.Request) {
	exporterStr := chi.URLParam(r, "exporter")
	ifindexStr := chi.URLParam(r, "ifindex")

	exporter, err := netip.ParseAddr(exporterStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid exporter address")
		return
	}
	ifindex64, err := strconv.ParseUint(ifindexStr, 10, 32)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid ifindex")
		return
	}

	// Prefer absolute from/to when both are present; otherwise honor the
	// `seconds` param for backwards compatibility, and finally fall back
	// to the trailing `window` form.
	q := r.URL.Query()
	var tr store.TimeRange
	if from, errFrom := time.Parse(time.RFC3339, q.Get("from")); errFrom == nil {
		if to, errTo := time.Parse(time.RFC3339, q.Get("to")); errTo == nil {
			tr = store.AbsoluteRange(from, to)
		}
	}
	if !tr.IsAbsolute() {
		if s := q.Get("seconds"); s != "" {
			seconds := parseInt(s, 300)
			if seconds < 1 {
				seconds = 1
			}
			if seconds > 24*60*60 {
				seconds = 24 * 60 * 60
			}
			tr = store.TrailingWindow(time.Duration(seconds) * time.Second)
		} else {
			tr = store.TrailingWindow(parseWindow(q.Get("window"), 5*time.Minute))
		}
	}

	ts, err := store.QueryInterfaceTimeseries(r.Context(), h.conn, exporter, uint32(ifindex64), tr)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ts)
}

// parseWindow parses a Go duration string with a default. Bounded to
// [1s, 168h] to keep the SQL bounded.
func parseWindow(s string, def time.Duration) time.Duration {
	if s == "" {
		return def
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return def
	}
	if d < time.Second {
		return time.Second
	}
	if d > 168*time.Hour {
		return 168 * time.Hour
	}
	return d
}

// parseTimeRange returns a TimeRange from the request's query string.
// When both `from` and `to` are present and parseable as RFC3339
// timestamps, it returns an absolute range. Otherwise it falls back to
// the trailing `window` parameter (or the supplied default).
func parseTimeRange(r *http.Request, defWindow time.Duration) store.TimeRange {
	q := r.URL.Query()
	fromStr := q.Get("from")
	toStr := q.Get("to")
	if fromStr != "" && toStr != "" {
		from, errFrom := time.Parse(time.RFC3339, fromStr)
		to, errTo := time.Parse(time.RFC3339, toStr)
		if errFrom == nil && errTo == nil && !from.IsZero() && !to.IsZero() {
			return store.AbsoluteRange(from, to)
		}
	}
	return store.TrailingWindow(parseWindow(q.Get("window"), defWindow))
}

func parseInt(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
