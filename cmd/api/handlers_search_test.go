package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dlambert-xbp/flowscope/internal/store"
)

func TestParseSearchParams(t *testing.T) {
	long := strings.Repeat("a", store.SearchMaxQueryLen)
	// Length is counted in characters, not bytes.
	longUTF8 := strings.Repeat("é", store.SearchMaxQueryLen)
	cases := []struct {
		name      string
		q, limit  string
		wantQ     string
		wantLimit int
		wantRun   bool
		wantErr   bool
	}{
		{name: "empty", wantLimit: store.SearchDefaultLimit},
		{name: "blank", q: "   ", wantLimit: store.SearchDefaultLimit},
		{name: "one character", q: " c ", wantQ: "c", wantLimit: store.SearchDefaultLimit},
		{name: "two characters", q: "co", wantQ: "co", wantLimit: store.SearchDefaultLimit, wantRun: true},
		{name: "trimmed", q: "  core-01\t", wantQ: "core-01", wantLimit: store.SearchDefaultLimit, wantRun: true},
		{name: "like metacharacters pass through", q: `50%_\x`, wantQ: `50%_\x`, wantLimit: store.SearchDefaultLimit, wantRun: true},
		{name: "longest allowed", q: long, wantQ: long, wantLimit: store.SearchDefaultLimit, wantRun: true},
		{name: "longest allowed, multibyte", q: longUTF8, wantQ: longUTF8, wantLimit: store.SearchDefaultLimit, wantRun: true},
		{name: "too long", q: long + "a", wantErr: true},
		{name: "control character", q: "co\x00re", wantErr: true},
		{name: "not utf-8", q: "co\xffre", wantErr: true},
		{name: "limit", q: "core", limit: "3", wantQ: "core", wantLimit: 3, wantRun: true},
		{name: "limit capped", q: "core", limit: "500", wantQ: "core", wantLimit: store.SearchMaxLimit, wantRun: true},
		{name: "limit zero", q: "core", limit: "0", wantErr: true},
		{name: "limit negative", q: "core", limit: "-1", wantErr: true},
		{name: "limit not a number", q: "core", limit: "many", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q, limit, run, err := parseSearchParams(c.q, c.limit)
			if c.wantErr {
				if !errors.Is(err, errSearchQuery) {
					t.Fatalf("err = %v, want errSearchQuery", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want none", err)
			}
			if q != c.wantQ || limit != c.wantLimit || run != c.wantRun {
				t.Fatalf("got (%q, %d, %v), want (%q, %d, %v)", q, limit, run, c.wantQ, c.wantLimit, c.wantRun)
			}
		})
	}
}

func TestClampSearchLimit(t *testing.T) {
	for in, want := range map[int]int{
		-5:                       store.SearchDefaultLimit,
		0:                        store.SearchDefaultLimit,
		1:                        1,
		store.SearchMaxLimit:     store.SearchMaxLimit,
		store.SearchMaxLimit + 1: store.SearchMaxLimit,
	} {
		if got := store.ClampSearchLimit(in); got != want {
			t.Errorf("ClampSearchLimit(%d) = %d, want %d", in, got, want)
		}
	}
}

// The handler answers a refused or too-short query without touching
// the store: the handlers value here has no connection.
func TestSearchHandlerValidation(t *testing.T) {
	h := &handlers{}
	r := chi.NewRouter()
	r.Get("/api/search", h.search)
	get := func(params url.Values) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/search?"+params.Encode(), nil))
		return rec
	}

	for name, params := range map[string]url.Values{
		"q too long":      {"q": {strings.Repeat("a", store.SearchMaxQueryLen+1)}},
		"bad limit":       {"q": {"core"}, "limit": {"x"}},
		"control in q":    {"q": {"a\x01b"}},
		"zero limit":      {"q": {"core"}, "limit": {"0"}},
		"too long, short": {"q": {" " + strings.Repeat("b", store.SearchMaxQueryLen+1)}},
	} {
		rec := get(params)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400: %s", name, rec.Code, rec.Body.String())
		}
		var body struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error == "" {
			t.Errorf("%s: body = %s, want an error message (%v)", name, rec.Body.String(), err)
		}
	}

	type searchBody struct {
		Query      string                  `json:"query"`
		Limit      int                     `json:"limit"`
		Devices    []store.SearchDevice    `json:"devices"`
		Interfaces []store.SearchInterface `json:"interfaces"`
		Truncated  map[string]bool         `json:"truncated"`
	}
	for name, params := range map[string]url.Values{
		"no q":          {},
		"empty q":       {"q": {""}},
		"blank q":       {"q": {"  "}},
		"one character": {"q": {" c "}, "limit": {"5"}},
	} {
		rec := get(params)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200: %s", name, rec.Code, rec.Body.String())
		}
		var body searchBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: decode: %v", name, err)
		}
		// Empty groups are arrays, not null: the SPA reads their length.
		if body.Devices == nil || body.Interfaces == nil || len(body.Devices) != 0 || len(body.Interfaces) != 0 {
			t.Errorf("%s: devices = %v, interfaces = %v, want two empty arrays", name, body.Devices, body.Interfaces)
		}
		if body.Truncated["devices"] || body.Truncated["interfaces"] || len(body.Truncated) != 2 {
			t.Errorf("%s: truncated = %v, want both false", name, body.Truncated)
		}
		if want := strings.TrimSpace(params.Get("q")); body.Query != want {
			t.Errorf("%s: query = %q, want %q", name, body.Query, want)
		}
	}
}
