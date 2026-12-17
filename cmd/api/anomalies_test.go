package main

import (
	"encoding/json"
	"net/netip"
	"net/url"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/alerteng"
	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

func TestParseAnomaliesQuery(t *testing.T) {
	cases := []struct {
		query                string
		hours, limit, offset int
		bad                  bool
	}{
		{query: "", hours: 24, limit: 100},
		{query: "hours=1", hours: 1, limit: 100},
		{query: "hours=168&limit=500&offset=40", hours: 168, limit: 500, offset: 40},
		{query: "hours=2160", hours: 2160, limit: 100},
		// Not a number: the default, like every other integer parameter.
		{query: "hours=day", hours: 24, limit: 100},
		{query: "hours=0", bad: true},
		{query: "hours=-3", bad: true},
		{query: "hours=2161", bad: true},
		{query: "limit=0", bad: true},
		{query: "limit=501", bad: true},
		{query: "offset=-1", bad: true},
	}
	for _, c := range cases {
		q, err := url.ParseQuery(c.query)
		if err != nil {
			t.Fatalf("%q: %v", c.query, err)
		}
		got, err := parseAnomaliesQuery(q)
		if c.bad {
			if err == nil {
				t.Errorf("%q: accepted as %+v; want an error", c.query, got)
			}
			continue
		}
		if err != nil || got.Hours != c.hours || got.Limit != c.limit || got.Offset != c.offset {
			t.Errorf("%q: hours %d, limit %d, offset %d, err %v; want %d, %d, %d", c.query, got.Hours, got.Limit, got.Offset, err, c.hours, c.limit, c.offset)
		}
		if !got.From.IsZero() || !got.To.IsZero() || got.Exporter.IsValid() || got.Addr.IsValid() {
			t.Errorf("%q: a window or filter nobody asked for: %+v", c.query, got)
		}
	}
}

// from and to replace hours, and only as a pair that makes a window
// the ledger can hold.
func TestParseAnomaliesQuery_Window(t *testing.T) {
	from := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	rfc := func(t time.Time) string { return url.QueryEscape(t.Format(time.RFC3339)) }
	cases := []struct {
		name, query string
		from, to    time.Time
		bad         bool
	}{
		{name: "a pair", query: "from=" + rfc(from) + "&to=" + rfc(from.Add(2*time.Hour)), from: from, to: from.Add(2 * time.Hour)},
		{
			name:  "another zone is read as the same instant",
			query: "from=" + url.QueryEscape("2026-12-01T05:00:00-05:00") + "&to=" + rfc(from.Add(time.Hour)),
			from:  from, to: from.Add(time.Hour),
		},
		// hours is not read at all, so one that would be refused by
		// itself does not refuse the request.
		{name: "hours is ignored", query: "hours=0&from=" + rfc(from) + "&to=" + rfc(from.Add(time.Minute)), from: from, to: from.Add(time.Minute)},
		// The web sends milliseconds (Date.toISOString).
		{name: "fractional seconds", query: "from=2026-12-01T10:00:00.000Z&to=2026-12-01T11:00:00.500Z", from: from, to: from.Add(time.Hour + 500*time.Millisecond)},
		{name: "the longest span", query: "from=" + rfc(from) + "&to=" + rfc(from.Add(2160*time.Hour)), from: from, to: from.Add(2160 * time.Hour)},
		{name: "one second too long", query: "from=" + rfc(from) + "&to=" + rfc(from.Add(2160*time.Hour+time.Second)), bad: true},
		{name: "from alone", query: "from=" + rfc(from), bad: true},
		{name: "to alone", query: "to=" + rfc(from), bad: true},
		{name: "to equals from", query: "from=" + rfc(from) + "&to=" + rfc(from), bad: true},
		{name: "to before from", query: "from=" + rfc(from) + "&to=" + rfc(from.Add(-time.Hour)), bad: true},
		{name: "from is not a time", query: "from=yesterday&to=" + rfc(from), bad: true},
		{name: "to is not a time", query: "from=" + rfc(from) + "&to=1764583200", bad: true},
	}
	for _, c := range cases {
		q, err := url.ParseQuery(c.query)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got, err := parseAnomaliesQuery(q)
		if c.bad {
			if err == nil {
				t.Errorf("%s: accepted as %+v; want an error", c.name, got)
			}
			continue
		}
		if err != nil || !got.From.Equal(c.from) || !got.To.Equal(c.to) {
			t.Errorf("%s: from %s, to %s, err %v; want %s, %s", c.name, got.From, got.To, err, c.from, c.to)
		}
		if got.Hours != 0 {
			t.Errorf("%s: hours %d carried along with an explicit window", c.name, got.Hours)
		}
	}
}

// exporter and addr are addresses or the request is refused: a typo
// must not read as "every device".
func TestParseAnomaliesQuery_Addresses(t *testing.T) {
	cases := []struct {
		query          string
		exporter, addr string
		bad            bool
	}{
		{query: "exporter=192.0.2.10", exporter: "192.0.2.10"},
		{query: "exporter=" + url.QueryEscape("::ffff:192.0.2.10"), exporter: "192.0.2.10"},
		{query: "exporter=" + url.QueryEscape("2001:DB8::1"), exporter: "2001:db8::1"},
		{query: "addr=198.51.100.7", addr: "198.51.100.7"},
		{query: "exporter=192.0.2.10&addr=" + url.QueryEscape("::ffff:203.0.113.9"), exporter: "192.0.2.10", addr: "203.0.113.9"},
		{query: "exporter=+192.0.2.10+", exporter: "192.0.2.10"},
		{query: "exporter=&addr="},
		{query: "exporter=edge-01", bad: true},
		{query: "exporter=192.0.2.0/24", bad: true},
		{query: "addr=198.51.100", bad: true},
	}
	for _, c := range cases {
		q, err := url.ParseQuery(c.query)
		if err != nil {
			t.Fatalf("%q: %v", c.query, err)
		}
		got, err := parseAnomaliesQuery(q)
		if c.bad {
			if err == nil {
				t.Errorf("%q: accepted as %+v; want an error", c.query, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.query, err)
			continue
		}
		if text := addrText(got.Exporter); text != c.exporter {
			t.Errorf("%q: exporter %q, want %q", c.query, text, c.exporter)
		}
		if text := addrText(got.Addr); text != c.addr {
			t.Errorf("%q: addr %q, want %q", c.query, text, c.addr)
		}
	}
}

// addrText is an address filter as text, "" for one that was left out.
func addrText(a netip.Addr) string {
	if !a.IsValid() {
		return ""
	}
	return a.String()
}

// The answer names the window that was read, whichever way it was
// asked for.
func TestAnomaliesWindow(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 30, 0, 0, time.UTC)
	from, to, hours := anomaliesWindow(store.AnomalyQuery{Hours: 24}, now)
	if !from.Equal(now.Add(-24*time.Hour)) || !to.Equal(now) || hours != 24 {
		t.Errorf("trailing 24 h: %s .. %s, hours %d; want %s .. %s, 24", from, to, hours, now.Add(-24*time.Hour), now)
	}
	start := now.Add(-3 * time.Hour)
	from, to, hours = anomaliesWindow(store.AnomalyQuery{From: start, To: start.Add(90 * time.Minute)}, now)
	if !from.Equal(start) || !to.Equal(start.Add(90*time.Minute)) || hours != 2 {
		t.Errorf("explicit 90 min: %s .. %s, hours %d; want %s .. %s, 2", from, to, hours, start, start.Add(90*time.Minute))
	}
	if _, _, hours = anomaliesWindow(store.AnomalyQuery{From: start, To: start.Add(2 * time.Hour)}, now); hours != 2 {
		t.Errorf("explicit 2 h: hours %d, want 2", hours)
	}
}

// A request body names its class, names an empty one, or leaves it
// out. The three must be told apart: leaving it out keeps what is
// stored, an empty one goes back to the template's default.
func TestInstanceClass(t *testing.T) {
	cases := []struct {
		name, body, stored, want string
		bad                      bool
	}{
		{name: "left out keeps the stored class", body: `{"name":"n"}`, stored: "anomaly", want: "anomaly"},
		{name: "left out on a create is the default", body: `{"name":"n"}`, stored: "", want: ""},
		{name: "null is left out", body: `{"class":null}`, stored: "alert", want: "alert"},
		{name: "empty goes back to the default", body: `{"class":""}`, stored: "anomaly", want: ""},
		{name: "alert", body: `{"class":"alert"}`, stored: "", want: "alert"},
		{name: "anomaly", body: `{"class":"anomaly"}`, stored: "alert", want: "anomaly"},
		{name: "spaces around it", body: `{"class":" anomaly "}`, stored: "", want: "anomaly"},
		{name: "another word", body: `{"class":"warning"}`, stored: "alert", bad: true},
		{name: "wrong case", body: `{"class":"Anomaly"}`, stored: "", bad: true},
	}
	for _, c := range cases {
		var body alertInstanceBody
		if err := json.Unmarshal([]byte(c.body), &body); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		// The embedded field is never the one decoded into.
		if body.AlertRuleInstance.Class != "" {
			t.Fatalf("%s: class was decoded into the embedded instance (%q)", c.name, body.AlertRuleInstance.Class)
		}
		got, err := instanceClass(body.Class, c.stored)
		if c.bad {
			if err == nil {
				t.Errorf("%s: accepted as %q, want an error", c.name, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: class %q, err %v; want %q", c.name, got, err, c.want)
		}
	}
}

// The api returns the stored choice and what it resolves to side by
// side, and the stored choice stays empty when none was made.
func TestViewAlertInstance(t *testing.T) {
	cases := []struct {
		template, class       string
		wantDefault, wantUsed string
	}{
		{"top_talker_baseline_anomaly", "", "anomaly", "anomaly"},
		{"top_talker_baseline_anomaly", "alert", "anomaly", "alert"},
		{"heavy_talker", "", "alert", "alert"},
		{"heavy_talker", "anomaly", "alert", "anomaly"},
	}
	for _, c := range cases {
		v := viewAlertInstance(&settings.AlertRuleInstance{InstanceID: "inst_x", TemplateID: c.template, Class: c.class})
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got["class"] != c.class || got["class_default"] != c.wantDefault || got["class_effective"] != c.wantUsed {
			t.Errorf("%s with class %q: class %v, class_default %v, class_effective %v; want %q, %q, %q",
				c.template, c.class, got["class"], got["class_default"], got["class_effective"], c.class, c.wantDefault, c.wantUsed)
		}
		if got["instance_id"] != "inst_x" {
			t.Errorf("the instance's own fields are missing from the view: %s", raw)
		}
	}
}

// Only the baseline anomaly is an anomaly by default (issue #156).
func TestTemplateDefaultClasses(t *testing.T) {
	for _, tpl := range alerteng.BuiltinTemplates() {
		want := "alert"
		if tpl.ID() == "top_talker_baseline_anomaly" {
			want = "anomaly"
		}
		if got := tpl.DefaultClass(); got != want {
			t.Errorf("%s: default class %q, want %q", tpl.ID(), got, want)
		}
	}
}
