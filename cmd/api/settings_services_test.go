package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A search that matches nothing must encode rows as [], not null: the
// Services library view iterates it, and null threw during render.
func TestServicesLibrary_NoMatchEncodesEmptyRows(t *testing.T) {
	h := &handlers{}
	rec := httptest.NewRecorder()
	h.servicesLibrary(rec, httptest.NewRequest(http.MethodGet, "/api/services/library?q=zzzz-no-such-service", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var got struct {
		Total int             `json:"total"`
		Rows  json.RawMessage `json:"rows"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Total != 0 || string(got.Rows) != "[]" {
		t.Fatalf("total = %d, rows = %s; want 0 and []", got.Total, got.Rows)
	}
}
