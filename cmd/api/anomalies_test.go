package main

import (
	"encoding/json"
	"net/url"
	"testing"

	"github.com/dlambert-xbp/flowscope/internal/alerteng"
	"github.com/dlambert-xbp/flowscope/internal/settings"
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
		hours, limit, offset, err := parseAnomaliesQuery(q)
		if c.bad {
			if err == nil {
				t.Errorf("%q: accepted as hours %d, limit %d, offset %d; want an error", c.query, hours, limit, offset)
			}
			continue
		}
		if err != nil || hours != c.hours || limit != c.limit || offset != c.offset {
			t.Errorf("%q: hours %d, limit %d, offset %d, err %v; want %d, %d, %d", c.query, hours, limit, offset, err, c.hours, c.limit, c.offset)
		}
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
