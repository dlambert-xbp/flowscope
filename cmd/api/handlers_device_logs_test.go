package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dlambert-xbp/flowscope/internal/store"
)

// Every bad parameter is refused before the store is reached (the
// handler has no connection here, so reaching it would panic), and
// never quietly replaced by a default.
func TestDeviceLogs_RejectsBadRequests(t *testing.T) {
	h := &handlers{}
	r := chi.NewRouter()
	r.Get("/api/devices/{exporter}/logs", h.deviceLogs)

	for name, target := range map[string]string{
		"not an address":       "/api/devices/not-an-ip/logs",
		"severity above 7":     "/api/devices/192.0.2.10/logs?severity=8",
		"negative severity":    "/api/devices/192.0.2.10/logs?severity=-1",
		"severity not numeric": "/api/devices/192.0.2.10/logs?severity=abc",
		"severity as a word":   "/api/devices/192.0.2.10/logs?severity=error",
		"limit zero":           "/api/devices/192.0.2.10/logs?limit=0",
		"limit above the max":  "/api/devices/192.0.2.10/logs?limit=1001",
		"limit not numeric":    "/api/devices/192.0.2.10/logs?limit=all",
		"q too long":           "/api/devices/192.0.2.10/logs?q=" + strings.Repeat("a", store.DeviceLogsMaxQueryLen+1),
		"before is garbage":    "/api/devices/192.0.2.10/logs?before=garbage",
		"before half a cursor": "/api/devices/192.0.2.10/logs?before=1797502502123",
		"before with sql":      "/api/devices/192.0.2.10/logs?before=" + url.QueryEscape("1-2) OR (1=1"),
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("GET %s = %d, want 400; body %s", target, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "error") {
				t.Errorf("400 body carries no error message: %s", rec.Body.String())
			}
		})
	}
}

func TestParseDeviceLogsQuery_Defaults(t *testing.T) {
	q, err := parseDeviceLogsQuery(httptest.NewRequest("GET", "/api/devices/192.0.2.10/logs", nil))
	if err != nil {
		t.Fatal(err)
	}
	if store.DeviceLogsDefaultLimit != 200 {
		t.Errorf("default limit = %d; the spec says 200", store.DeviceLogsDefaultLimit)
	}
	if q.Limit != store.DeviceLogsDefaultLimit {
		t.Errorf("limit = %d, want 200", q.Limit)
	}
	if q.MaxSeverity != nil || q.Text != "" || q.Before != nil {
		t.Errorf("filters set with none asked for: %+v", q)
	}
	if q.Range.IsAbsolute() || q.Range.Window != time.Hour {
		t.Errorf("range = %+v, want a trailing hour", q.Range)
	}
}

func TestParseDeviceLogsQuery_ReadsEveryParameter(t *testing.T) {
	target := "/api/devices/192.0.2.10/logs?severity=0&q=" + url.QueryEscape("100% BGP_x") +
		"&limit=1000&before=1797502502123-1797500000000000042&from=2026-12-17T09:00:00Z&to=2026-12-17T10:00:00Z"
	q, err := parseDeviceLogsQuery(httptest.NewRequest("GET", target, nil))
	if err != nil {
		t.Fatal(err)
	}
	// Severity 0 is a real filter (emergency only), not "unset".
	if q.MaxSeverity == nil || *q.MaxSeverity != 0 {
		t.Errorf("severity = %v, want a pointer to 0", q.MaxSeverity)
	}
	if q.Text != "100% BGP_x" || q.Limit != 1000 {
		t.Errorf("q = %q, limit = %d", q.Text, q.Limit)
	}
	want := store.DeviceLogCursor{ReceivedMs: 1797502502123, Seq: 1797500000000000042}
	if q.Before == nil || *q.Before != want {
		t.Errorf("before = %+v, want %+v", q.Before, want)
	}
	if !q.Range.IsAbsolute() || q.Range.WindowDuration() != time.Hour {
		t.Errorf("range = %+v, want the absolute hour asked for", q.Range)
	}

	// A text filter exactly at the cap is accepted.
	atCap := "/api/devices/192.0.2.10/logs?q=" + strings.Repeat("a", store.DeviceLogsMaxQueryLen)
	if _, err := parseDeviceLogsQuery(httptest.NewRequest("GET", atCap, nil)); err != nil {
		t.Errorf("q of %d bytes refused: %v", store.DeviceLogsMaxQueryLen, err)
	}
	// A range past the 168h bound is narrowed, and the response's
	// window reports the narrowed span.
	long := "/api/devices/192.0.2.10/logs?from=2026-12-01T00:00:00Z&to=2026-12-17T00:00:00Z"
	q, err = parseDeviceLogsQuery(httptest.NewRequest("GET", long, nil))
	if err != nil {
		t.Fatal(err)
	}
	if q.Range.WindowDuration() != 168*time.Hour || !q.Range.To.Equal(time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("16-day range read as %+v, want its most recent 168h", q.Range)
	}
}

// log_retention_days is a general setting, beside the other two
// retention keys.
func TestValidGeneralKey_LogRetention(t *testing.T) {
	for _, k := range []string{"flow_retention_days", "counter_retention_days", "log_retention_days"} {
		if !validGeneralKey(k) {
			t.Errorf("validGeneralKey(%q) = false", k)
		}
	}
	if validGeneralKey("syslog_retention_days") {
		t.Error("an unknown key was accepted")
	}
}
