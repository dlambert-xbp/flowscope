//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// The temperature unit is stored through the general settings endpoint
// and read back by the SPA from /api/config/effective. Only "F" and
// "C" are stored; a refused value leaves the saved one in place.
func TestTemperatureUnitSetting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ch := integration.StartClickHouse(t, ctx)
	t.Cleanup(ch.Cleanup)
	ch.Truncate(ctx, t)

	h := &handlers{conn: ch.Conn}
	h.settings.store = settings.New(ch.Conn, nil)
	srv := discoveredRouter(h)

	put := func(value string) int {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/settings/general/temperature_unit",
			bytes.NewBufferString(`{"value":`+value+`}`)))
		return rec.Code
	}
	effective := func() any {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/config/effective", nil))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode effective config: %v", err)
		}
		return body["temperature_unit"]
	}

	if got := effective(); got != "F" {
		t.Fatalf("nothing stored: temperature_unit = %v, want F", got)
	}
	if code := put(`"C"`); code != http.StatusOK {
		t.Fatalf(`PUT "C" = %d, want 200`, code)
	}
	if got := effective(); got != "C" {
		t.Fatalf(`after "C": temperature_unit = %v, want C`, got)
	}
	for _, bad := range []string{`"K"`, `"c"`, `1`, `null`} {
		if code := put(bad); code != http.StatusBadRequest {
			t.Errorf("PUT %s = %d, want 400", bad, code)
		}
	}
	if got := effective(); got != "C" {
		t.Fatalf("after refused values: temperature_unit = %v, want C", got)
	}
	if code := put(`"F"`); code != http.StatusOK {
		t.Fatalf(`PUT "F" = %d, want 200`, code)
	}
	if got := effective(); got != "F" {
		t.Fatalf(`after "F": temperature_unit = %v, want F`, got)
	}
}
