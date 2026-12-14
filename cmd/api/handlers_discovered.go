package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/audit"
	"github.com/dlambert-xbp/flowscope/internal/authz"
	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// The Discovered inbox pages its list: a production install can have
// thousands of senders waiting, and nobody reads them in one response.
const (
	discoveredDefaultLimit = 100
	discoveredMaxLimit     = 1000
	// discoveredMaxBulk caps the addresses one add / ignore / clear
	// call may carry.
	discoveredMaxBulk = 1000
)

// discovered lists the senders that are not devices and are waiting
// on, or have had, an operator's decision: pending ones (approval mode
// only) or ignored ones. It also carries the current mode, the server
// time (so a client judges "last heard" against the clock that stamped
// it: ClickHouse's) and both totals.
//
//	GET /api/devices/discovered?state=pending|ignored&limit=100&offset=0
func (h *handlers) discovered(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	state := q.Get("state")
	if state == "" {
		state = store.DiscoveredPending
	}
	if state != store.DiscoveredPending && state != store.DiscoveredIgnored {
		writeError(w, http.StatusBadRequest, "state must be pending or ignored")
		return
	}
	limit := parseInt(q.Get("limit"), discoveredDefaultLimit)
	if limit < 1 || limit > discoveredMaxLimit {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("limit must be between 1 and %d", discoveredMaxLimit))
		return
	}
	offset := parseInt(q.Get("offset"), 0)
	if offset < 0 {
		writeError(w, http.StatusBadRequest, "offset must not be negative")
		return
	}
	page, err := store.QueryDiscovered(r.Context(), h.conn, state, limit, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now, err := store.ServerNow(r.Context(), h.conn)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, struct {
		*store.DiscoveredPage
		ServerTime time.Time `json:"server_time"`
	}{page, now.UTC()})
}

// decisionActor names who is making a decision: the authenticated
// subject, else the X-Operator header, as a forget does.
func decisionActor(r *http.Request) string {
	if subj := authz.SubjectFrom(r.Context()); subj.Actor != "" {
		return subj.Actor
	}
	return actorFromRequest(r)
}

// discoveredResult is one address's outcome in a bulk call.
type discoveredResult struct {
	Exporter string `json:"exporter"`
	OK       bool   `json:"ok"`
	Error    string `json:"error,omitempty"`
}

// addDiscovered makes senders devices: listed at once, with the
// history stored while they waited.
//
//	POST /api/devices/discovered/add     {"exporters": ["192.0.2.1", ...]}
func (h *handlers) addDiscovered(w http.ResponseWriter, r *http.Request) {
	h.decideDiscovered(w, r, store.DecisionAdded)
}

// ignoreDiscovered hides senders and has ingest drop what they send,
// within its allowlist refresh interval. Nothing is deleted, and SNMP
// walks of them stop.
//
//	POST /api/devices/discovered/ignore  {"exporters": [...]}
func (h *handlers) ignoreDiscovered(w http.ResponseWriter, r *http.Request) {
	h.decideDiscovered(w, r, store.DecisionIgnored)
}

// clearDiscovered stops ignoring senders: each has no decision again,
// so it is pending in approval mode and listed in auto mode.
//
//	POST /api/devices/discovered/clear   {"exporters": [...]}
func (h *handlers) clearDiscovered(w http.ResponseWriter, r *http.Request) {
	h.decideDiscovered(w, r, store.DecisionCleared)
}

// decideDiscovered records one decision for every address in the
// request body and answers with a result per address, in request
// order. An address that cannot take the decision (unparseable or
// zoned; an
// ignored sender being added, which has to stop being ignored first;
// a sender that is not ignored being cleared) fails by itself and the
// rest still go through. The rows are written in one batch, so a
// failed write fails every address that was otherwise fine.
func (h *handlers) decideDiscovered(w http.ResponseWriter, r *http.Request, decision string) {
	var body struct {
		Exporters []string `json:"exporters"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if len(body.Exporters) == 0 {
		writeError(w, http.StatusBadRequest, "exporters must list at least one address")
		return
	}
	if len(body.Exporters) > discoveredMaxBulk {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("at most %d addresses per request", discoveredMaxBulk))
		return
	}
	ignoredNow := map[netip.Addr]struct{}{}
	if decision != store.DecisionIgnored {
		ignored, err := store.IgnoredExporters(r.Context(), h.conn)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		for _, a := range ignored {
			ignoredNow[a] = struct{}{}
		}
	}
	results := make([]discoveredResult, len(body.Exporters))
	accepted := make([]netip.Addr, 0, len(body.Exporters))
	acceptedIdx := make([]int, 0, len(body.Exporters))
	seen := make(map[netip.Addr]struct{}, len(body.Exporters))
	for i, raw := range body.Exporters {
		raw = strings.TrimSpace(raw)
		results[i].Exporter = raw
		addr, err := netip.ParseAddr(raw)
		// A zoned address (fe80::1%eth0) is refused: senders are stored
		// without a zone, so it would be written as, but not compared
		// equal to, the zoneless address.
		if err != nil || addr.Zone() != "" {
			results[i].Error = "invalid exporter address"
			continue
		}
		addr = addr.Unmap()
		results[i].Exporter = addr.String()
		_, isIgnored := ignoredNow[addr]
		switch {
		case decision == store.DecisionAdded && isIgnored:
			results[i].Error = "this sender is ignored; stop ignoring it first"
			continue
		case decision == store.DecisionCleared && !isIgnored:
			results[i].Error = "this sender is not ignored"
			continue
		}
		acceptedIdx = append(acceptedIdx, i)
		// A repeated address is answered each time but written once.
		if _, dup := seen[addr]; !dup {
			seen[addr] = struct{}{}
			accepted = append(accepted, addr)
		}
	}
	at := time.Now().UTC()
	writeErr := store.RecordDeviceDecisions(r.Context(), h.conn, accepted, decision, at, decisionActor(r))
	if writeErr != nil {
		obs.DeviceDecisionWriteFailuresTotal.Inc()
	}
	okCount := 0
	for _, i := range acceptedIdx {
		if writeErr != nil {
			results[i].Error = writeErr.Error()
			continue
		}
		results[i].OK = true
		okCount++
	}
	if writeErr == nil && len(accepted) > 0 {
		names := make([]string, len(accepted))
		for i, a := range accepted {
			names[i] = a.String()
		}
		// One ledger row per request: the target says how many, the
		// body names them.
		h.recordAudit(r, audit.ActionUpdate, audit.ResourceDeviceDecision,
			fmt.Sprintf("%s %d", decision, len(accepted)), nil,
			map[string]any{"decision": decision, "exporters": names})
	}
	status := http.StatusOK
	if writeErr != nil {
		status = http.StatusInternalServerError
	}
	writeJSON(w, status, map[string]any{
		"decision": decision,
		"ok":       okCount,
		"failed":   len(results) - okCount,
		"results":  results,
	})
}
