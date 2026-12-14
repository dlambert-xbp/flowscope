package main

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dlambert-xbp/flowscope/internal/store"
)

// errSearchQuery is a /api/search request the handler refuses.
var errSearchQuery = errors.New("invalid search")

// parseSearchParams validates the q and limit parameters of
// /api/search. q is trimmed; run is false when it is too short to
// search for, which is an empty answer rather than an error, so the
// box can be typed into one character at a time. limit is the
// per-group limit: SearchDefaultLimit when absent, at most
// SearchMaxLimit.
func parseSearchParams(rawQ, rawLimit string) (q string, limit int, run bool, err error) {
	q = strings.TrimSpace(rawQ)
	if !utf8.ValidString(q) {
		return "", 0, false, fmt.Errorf("%w: q is not valid UTF-8", errSearchQuery)
	}
	n := utf8.RuneCountInString(q)
	if n > store.SearchMaxQueryLen {
		return "", 0, false, fmt.Errorf("%w: q is longer than %d characters", errSearchQuery, store.SearchMaxQueryLen)
	}
	if strings.ContainsFunc(q, unicode.IsControl) {
		return "", 0, false, fmt.Errorf("%w: q contains control characters", errSearchQuery)
	}
	limit = store.SearchDefaultLimit
	if rawLimit != "" {
		v, convErr := strconv.Atoi(rawLimit)
		if convErr != nil || v < 1 {
			return "", 0, false, fmt.Errorf("%w: limit must be a number from 1 to %d", errSearchQuery, store.SearchMaxLimit)
		}
		limit = store.ClampSearchLimit(v)
	}
	return q, limit, n >= store.SearchMinQueryLen, nil
}

// search finds devices and interfaces by text, for the header search
// box. Devices match on their SNMP name or their address; interfaces
// on their SNMP name (ifDescr) or description (ifAlias); all as
// case-insensitive substrings. Hidden senders are left out, as on the
// Devices list.
//
//	GET /api/search?q=core&limit=8
//
// Response shape:
//
//	{
//	  "query": "core",
//	  "limit": 8,
//	  "devices":    [{"exporter": "192.0.2.1", "sys_name": "core-01", "last_heard": "..."}],
//	  "interfaces": [{"exporter": "192.0.2.1", "sys_name": "core-01", "ifindex": 7,
//	                  "if_descr": "Ethernet7", "if_alias": "to core-02"}],
//	  "truncated":  {"devices": false, "interfaces": true}
//	}
//
// limit is per group (default 8, at most 25); truncated says which
// groups had more matches than that. A q shorter than two characters
// answers with empty groups; one longer than 100 is a 400.
func (h *handlers) search(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	q, limit, run, err := parseSearchParams(query.Get("q"), query.Get("limit"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	devices := []store.SearchDevice{}
	interfaces := []store.SearchInterface{}
	var moreDevices, moreInterfaces bool
	if run {
		devices, moreDevices, err = store.SearchDevices(r.Context(), h.conn, q, limit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		interfaces, moreInterfaces, err = store.SearchInterfaces(r.Context(), h.conn, q, limit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"query":      q,
		"limit":      limit,
		"devices":    devices,
		"interfaces": interfaces,
		"truncated": map[string]bool{
			"devices":    moreDevices,
			"interfaces": moreInterfaces,
		},
	})
}
