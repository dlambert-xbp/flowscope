package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dlambert-xbp/flowscope/internal/store"
)

// With no parameters /api/alerts runs the query it always has; the new
// ones are strict, and a window brings a default limit.
func TestParseAlertsQuery(t *testing.T) {
	from := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	rfc := func(t time.Time) string { return url.QueryEscape(t.Format(time.RFC3339)) }
	window := "from=" + rfc(from) + "&to=" + rfc(from.Add(2*time.Hour))
	cases := []struct {
		name, query string
		want        store.AlertQuery
		bad         bool
	}{
		{name: "nothing", query: "", want: store.AlertQuery{}},
		{name: "a state", query: "state=closed", want: store.AlertQuery{State: "closed"}},
		// Unknown states have always meant open and acknowledged.
		{name: "an unknown state", query: "state=bogus", want: store.AlertQuery{State: "bogus"}},
		{name: "a device", query: "exporter=192.0.2.10", want: store.AlertQuery{Exporter: netip.MustParseAddr("192.0.2.10")}},
		{name: "a mapped device", query: "exporter=" + url.QueryEscape("::ffff:192.0.2.10"), want: store.AlertQuery{Exporter: netip.MustParseAddr("192.0.2.10")}},
		{name: "a limit", query: "limit=7", want: store.AlertQuery{Limit: 7}},
		{
			name: "a window", query: "state=closed&" + window,
			want: store.AlertQuery{State: "closed", From: from, To: from.Add(2 * time.Hour), Limit: store.AlertsDefaultWindowLimit},
		},
		{
			name: "every state in a window, a device, a limit", query: "state=all&exporter=2001:db8::1&limit=1000&" + window,
			want: store.AlertQuery{State: "all", From: from, To: from.Add(2 * time.Hour), Exporter: netip.MustParseAddr("2001:db8::1"), Limit: 1000},
		},
		{
			name: "the web's milliseconds", query: "from=2026-12-01T10:00:00.000Z&to=2026-12-01T11:00:00.500Z",
			want: store.AlertQuery{From: from, To: from.Add(time.Hour + 500*time.Millisecond), Limit: store.AlertsDefaultWindowLimit},
		},
		{
			name: "the longest span", query: "from=" + rfc(from) + "&to=" + rfc(from.Add(2160*time.Hour)),
			want: store.AlertQuery{From: from, To: from.Add(2160 * time.Hour), Limit: store.AlertsDefaultWindowLimit},
		},
		{name: "one second too long", query: "from=" + rfc(from) + "&to=" + rfc(from.Add(2160*time.Hour+time.Second)), bad: true},
		{name: "from alone", query: "from=" + rfc(from), bad: true},
		{name: "to alone", query: "to=" + rfc(from), bad: true},
		{name: "to equals from", query: "from=" + rfc(from) + "&to=" + rfc(from), bad: true},
		{name: "to before from", query: "from=" + rfc(from) + "&to=" + rfc(from.Add(-time.Second)), bad: true},
		{name: "not RFC 3339", query: "from=2026-12-01&to=" + rfc(from), bad: true},
		{name: "a unix time", query: "from=1764583200&to=1764590400", bad: true},
		{name: "every state, no window", query: "state=all", bad: true},
		{name: "a device that is not an address", query: "exporter=core-1", bad: true},
		{name: "limit 0", query: "limit=0", bad: true},
		{name: "limit too big", query: "limit=1001", bad: true},
		{name: "limit not a number", query: "limit=ten", bad: true},
	}
	for _, c := range cases {
		q, err := url.ParseQuery(c.query)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got, err := parseAlertsQuery(q)
		if c.bad {
			if err == nil {
				t.Errorf("%s: accepted as %+v; want an error", c.name, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got.State != c.want.State || !got.From.Equal(c.want.From) || !got.To.Equal(c.want.To) ||
			got.Exporter != c.want.Exporter || got.Limit != c.want.Limit {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// A bad parameter is a 400 before anything is asked of ClickHouse (the
// handler has no connection here).
func TestAlertsHandler_BadParamsAre400(t *testing.T) {
	h := &handlers{}
	for _, raw := range []string{"state=all", "from=2026-12-01T10:00:00Z", "exporter=x", "limit=-1"} {
		req := httptest.NewRequest(http.MethodGet, "/api/alerts?"+raw, nil)
		rec := httptest.NewRecorder()
		h.alerts(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", raw, rec.Code)
		}
	}
}

// An id no alert can have is a 404 without a query, so a mangled link
// reads "not found" rather than failing.
func TestAlertDetail_MalformedIDIs404(t *testing.T) {
	h := &handlers{}
	for _, id := range []string{"abc", "0123456789abcdeg", "0123456789abcdef0", "zzzzzzzzzzzzzzzz"} {
		req := httptest.NewRequest(http.MethodGet, "/api/alerts/"+id, nil)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", id)
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
		rec := httptest.NewRecorder()
		h.alertDetail(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%q: status %d, want 404", id, rec.Code)
		}
	}
	for _, id := range []string{"0123456789abcdef", "0123456789ABCDEF"} {
		if !validAlertID(id) {
			t.Errorf("%q: not valid, want valid", id)
		}
	}
}
