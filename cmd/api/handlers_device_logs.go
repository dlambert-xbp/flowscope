package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dlambert-xbp/flowscope/internal/store"
)

// deviceLogs returns one page of the syslog messages received from a
// device, newest first by receive time.
//
//	GET /api/devices/{exporter}/logs?window=1h
//	GET /api/devices/{exporter}/logs?from=...&to=...
//	GET /api/devices/{exporter}/logs?severity=3          error or worse
//	GET /api/devices/{exporter}/logs?q=bgp               message or app contains "bgp"
//	GET /api/devices/{exporter}/logs?limit=200&before=<next_before of the previous page>
//
// A hidden sender (forgotten, ignored, or pending in approval mode)
// answers 404, as its device page does. A device that has sent nothing
// answers an empty list.
func (h *handlers) deviceLogs(w http.ResponseWriter, r *http.Request) {
	exporter, err := netip.ParseAddr(chi.URLParam(r, "exporter"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid exporter address")
		return
	}
	q, err := parseDeviceLogsQuery(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	page, err := store.QueryDeviceLogs(r.Context(), h.conn, exporter, q)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "device not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now, err := store.ServerNow(r.Context(), h.conn)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"exporter":    exporter.Unmap().String(),
		"window":      q.Range.WindowDuration().String(),
		"server_time": now,
		"count":       len(page.Logs),
		"has_more":    page.HasMore,
		"next_before": page.NextBefore,
		"logs":        page.Logs,
	})
}

// parseDeviceLogsQuery reads the query string of
// /api/devices/{exporter}/logs. A parameter left out takes its
// default. One that is present but not a number, or outside its
// bounds, is an error rather than being quietly changed: a caller that
// asked for "error or worse" must not be shown every severity because
// of a typo. The time range follows the shared window / from / to
// rules (default 1h).
func parseDeviceLogsQuery(r *http.Request) (store.DeviceLogsQuery, error) {
	v := r.URL.Query()
	q := store.DeviceLogsQuery{
		Range: parseTimeRange(r, time.Hour),
		Limit: store.DeviceLogsDefaultLimit,
		Text:  v.Get("q"),
	}
	if s := v.Get("severity"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 || n > 7 {
			return store.DeviceLogsQuery{}, errors.New("severity must be a whole number from 0 (emergency) to 7 (debug)")
		}
		sev := uint8(n)
		q.MaxSeverity = &sev
	}
	if s := v.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > store.DeviceLogsMaxLimit {
			return store.DeviceLogsQuery{}, fmt.Errorf("limit must be a whole number from 1 to %d", store.DeviceLogsMaxLimit)
		}
		q.Limit = n
	}
	if len(q.Text) > store.DeviceLogsMaxQueryLen {
		return store.DeviceLogsQuery{}, fmt.Errorf("q must be at most %d bytes", store.DeviceLogsMaxQueryLen)
	}
	if s := v.Get("before"); s != "" {
		cur, err := store.ParseDeviceLogCursor(s)
		if err != nil {
			return store.DeviceLogsQuery{}, errors.New("before must be the next_before value of a previous page")
		}
		q.Before = &cur
	}
	return q, nil
}
