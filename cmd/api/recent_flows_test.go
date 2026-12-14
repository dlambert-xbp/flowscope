package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An address filter that does not parse is the caller's mistake: 400
// naming the key, as on /api/top/*, and never a 500. The store rejects
// it before it touches ClickHouse, so no connection is needed.
func TestRecentFlows_InvalidAddressIs400(t *testing.T) {
	h := &handlers{}
	for key, query := range map[string]string{
		"exporter": "exporter=192.0.2.",
		"src_addr": "src_addr=not-an-address",
		"dst_addr": "limit=20&proto=6&dst_addr=198.51.100.999",
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/flows/recent?"+query, nil)
		rec := httptest.NewRecorder()
		h.recentFlows(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", key, rec.Code)
		}
		if body := rec.Body.String(); !strings.Contains(body, "filter."+key) {
			t.Errorf("%s: body %q does not name the key", key, body)
		}
	}
}
