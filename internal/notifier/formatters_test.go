package notifier

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/store"
)

func sampleEvent() Event {
	return Event{
		Signature: "abc123",
		Timestamp: time.Date(2026, 5, 11, 14, 30, 0, 0, time.UTC),
		RuleID:    "exporter_silent",
		Severity:  "critical",
		State:     "opened",
		Scope:     "exporter=10.0.0.1",
		GroupKey:  "10.0.0.1",
		Title:     "Exporter 10.0.0.1 stopped sending flows",
		Body:      "No flows for 90s; last seen at 14:28:30Z.",
		Runbook:   "https://runbooks.example.com/exporter-silent",
		Labels:    map[string]string{"exporter": "10.0.0.1", "vendor": "cisco"},
	}
}

func TestFormatBody_Slack(t *testing.T) {
	ep := Endpoint{Kind: "slack", URL: "https://hooks.slack.com/x"}
	body, ct, err := FormatBody(ep, sampleEvent())
	if err != nil {
		t.Fatalf("format: %v", err)
	}
	if ct != "application/json" {
		t.Fatalf("content-type = %q, want application/json", ct)
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("body is not valid json: %v\n%s", err, body)
	}
	// Must have a fallback text and a blocks array.
	if _, ok := parsed["text"]; !ok {
		t.Errorf("slack body missing 'text' fallback")
	}
	blocks, ok := parsed["blocks"].([]any)
	if !ok || len(blocks) == 0 {
		t.Errorf("slack body missing 'blocks' array")
	}
	if !strings.Contains(string(body), "Exporter 10.0.0.1") {
		t.Errorf("slack body missing event title:\n%s", body)
	}
}

func TestFormatBody_Teams(t *testing.T) {
	ep := Endpoint{Kind: "teams", URL: "https://outlook.office.com/webhook/x"}
	body, _, err := FormatBody(ep, sampleEvent())
	if err != nil {
		t.Fatalf("format: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("body is not valid json: %v\n%s", err, body)
	}
	if parsed["@type"] != "MessageCard" {
		t.Errorf("@type = %v, want MessageCard", parsed["@type"])
	}
	if parsed["themeColor"] == nil {
		t.Errorf("missing themeColor")
	}
	if parsed["potentialAction"] == nil {
		t.Errorf("missing potentialAction for runbook link")
	}
}

func TestFormatBody_PagerDuty_Trigger(t *testing.T) {
	ep := Endpoint{Kind: "pagerduty", URL: "https://events.pagerduty.com/v2/enqueue", Secret: "routing-key-123"}
	body, _, err := FormatBody(ep, sampleEvent())
	if err != nil {
		t.Fatalf("format: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("body is not valid json: %v\n%s", err, body)
	}
	if parsed["routing_key"] != "routing-key-123" {
		t.Errorf("routing_key = %v, want routing-key-123", parsed["routing_key"])
	}
	if parsed["event_action"] != "trigger" {
		t.Errorf("event_action = %v, want trigger", parsed["event_action"])
	}
	if parsed["dedup_key"] != "10.0.0.1" {
		t.Errorf("dedup_key = %v, want 10.0.0.1", parsed["dedup_key"])
	}
	payload, ok := parsed["payload"].(map[string]any)
	if !ok {
		t.Fatalf("payload not a map: %T", parsed["payload"])
	}
	if payload["severity"] != "critical" {
		t.Errorf("payload.severity = %v, want critical", payload["severity"])
	}
}

func TestFormatBody_PagerDuty_Resolve(t *testing.T) {
	ev := sampleEvent()
	ev.State = "closed"
	ep := Endpoint{Kind: "pagerduty", Secret: "routing-key-123"}
	body, _, err := FormatBody(ep, ev)
	if err != nil {
		t.Fatalf("format: %v", err)
	}
	var parsed map[string]any
	_ = json.Unmarshal(body, &parsed)
	if parsed["event_action"] != "resolve" {
		t.Errorf("event_action = %v, want resolve", parsed["event_action"])
	}
	// resolve actions must NOT include a payload (PD rejects with one).
	if _, present := parsed["payload"]; present {
		t.Errorf("resolve action should omit payload field")
	}
}

func TestFormatBody_PagerDuty_MissingRoutingKey(t *testing.T) {
	ep := Endpoint{Kind: "pagerduty"}
	_, _, err := FormatBody(ep, sampleEvent())
	if err == nil {
		t.Fatalf("expected error when routing key (secret) is empty")
	}
}

func TestFormatBody_HTTP(t *testing.T) {
	ep := Endpoint{Kind: "http"}
	body, _, err := FormatBody(ep, sampleEvent())
	if err != nil {
		t.Fatalf("format: %v", err)
	}
	var ev Event
	if err := json.Unmarshal(body, &ev); err != nil {
		t.Fatalf("http body should round-trip as Event: %v\n%s", err, body)
	}
	if ev.RuleID != "exporter_silent" {
		t.Errorf("rule_id round-trip = %q, want exporter_silent", ev.RuleID)
	}
}

func TestFormatBody_UnknownKind(t *testing.T) {
	ep := Endpoint{Kind: "discord"}
	_, _, err := FormatBody(ep, sampleEvent())
	if err == nil {
		t.Fatalf("expected error for unknown kind")
	}
}

func TestSeverityAllowed(t *testing.T) {
	cases := []struct {
		name   string
		filter []string
		sev    string
		want   bool
	}{
		{"empty filter accepts critical", nil, "critical", true},
		{"empty filter accepts info", nil, "info", true},
		{"explicit match", []string{"critical", "warning"}, "warning", true},
		{"explicit miss", []string{"critical"}, "info", false},
		{"case-insensitive", []string{"Critical"}, "critical", true},
		{"whitespace tolerated", []string{" warning "}, "warning", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ep := Endpoint{SeverityFilter: tc.filter}
			if got := ep.SeverityAllowed(tc.sev); got != tc.want {
				t.Errorf("SeverityAllowed(%q) = %v, want %v", tc.sev, got, tc.want)
			}
		})
	}
}

func TestSignatureFor_Stable(t *testing.T) {
	ts := time.Date(2026, 5, 11, 14, 30, 0, 0, time.UTC)
	s1 := SignatureFor(ts, "rule", "scope", "gk", "opened")
	s2 := SignatureFor(ts, "rule", "scope", "gk", "opened")
	if s1 != s2 {
		t.Errorf("signature not stable across calls: %s != %s", s1, s2)
	}
	if len(s1) != 64 {
		t.Errorf("signature length = %d, want 64 (sha256 hex)", len(s1))
	}
	s3 := SignatureFor(ts, "rule", "scope", "gk", "closed")
	if s1 == s3 {
		t.Errorf("signature should differ for different state")
	}
}

// An escalation reads ESCALATED on Slack, names its state on Teams, and
// is a PagerDuty trigger with the open's dedup_key, so it updates the
// same incident; its signature differs from the open's.
func TestFormatBody_Escalated(t *testing.T) {
	ev := sampleEvent()
	ev.State = "escalated"

	body, _, err := FormatBody(Endpoint{Kind: "slack"}, ev)
	if err != nil {
		t.Fatalf("slack: %v", err)
	}
	var slack map[string]any
	if err := json.Unmarshal(body, &slack); err != nil {
		t.Fatalf("slack body is not valid json: %v", err)
	}
	if text, _ := slack["text"].(string); !strings.Contains(text, "ESCALATED") {
		t.Errorf("slack text = %q, want it to say ESCALATED", text)
	}

	body, _, err = FormatBody(Endpoint{Kind: "teams"}, ev)
	if err != nil {
		t.Fatalf("teams: %v", err)
	}
	if !strings.Contains(string(body), "FlowScope alert · escalated") {
		t.Errorf("teams body does not name the escalated state:\n%s", body)
	}

	open, _, err := FormatBody(Endpoint{Kind: "pagerduty", Secret: "k"}, sampleEvent())
	if err != nil {
		t.Fatalf("pagerduty open: %v", err)
	}
	body, _, err = FormatBody(Endpoint{Kind: "pagerduty", Secret: "k"}, ev)
	if err != nil {
		t.Fatalf("pagerduty escalated: %v", err)
	}
	var pdOpen, pd map[string]any
	_ = json.Unmarshal(open, &pdOpen)
	_ = json.Unmarshal(body, &pd)
	if pd["event_action"] != "trigger" || pd["dedup_key"] != pdOpen["dedup_key"] {
		t.Errorf("pagerduty escalated = action %v dedup %v, want trigger with the open's dedup %v",
			pd["event_action"], pd["dedup_key"], pdOpen["dedup_key"])
	}
	if p, _ := pd["payload"].(map[string]any); p == nil || p["severity"] != "critical" {
		t.Errorf("pagerduty escalated payload = %v, want severity critical", pd["payload"])
	}

	body, _, err = FormatBody(Endpoint{Kind: "http"}, ev)
	if err != nil {
		t.Fatalf("http: %v", err)
	}
	var got Event
	if err := json.Unmarshal(body, &got); err != nil || got.State != "escalated" {
		t.Errorf("http state = %q (err %v), want escalated", got.State, err)
	}

	ts := ev.Timestamp
	if SignatureFor(ts, ev.RuleID, ev.Scope, ev.GroupKey, "opened") == SignatureFor(ts, ev.RuleID, ev.Scope, ev.GroupKey, "escalated") {
		t.Errorf("escalated signature equals the opened one")
	}
}

// Opens and escalations go where their severity passes the filter. A
// close with the notified_severities label goes to every endpoint that
// passes one of them, whatever its own (peak) severity; one without the
// label is routed by its severity.
func TestRoutes(t *testing.T) {
	warnOnly := Endpoint{SeverityFilter: []string{"warning"}}
	critOnly := Endpoint{SeverityFilter: []string{"critical"}}
	infoOnly := Endpoint{SeverityFilter: []string{"info"}}
	all := Endpoint{}
	closeAt := func(sev, notified string) Event {
		ev := Event{State: "closed", Severity: sev}
		if notified != "" {
			ev.Labels = map[string]string{store.LabelNotifiedSeverities: notified}
		}
		return ev
	}
	cases := []struct {
		name string
		ep   Endpoint
		ev   Event
		want bool
	}{
		{"opened warning to warning-only", warnOnly, Event{State: "opened", Severity: "warning"}, true},
		{"escalated critical skips warning-only", warnOnly, Event{State: "escalated", Severity: "critical"}, false},
		{"escalated critical to critical-only", critOnly, Event{State: "escalated", Severity: "critical"}, true},
		{"peak close reaches warning-only that got the open", warnOnly, closeAt("critical", "warning,critical"), true},
		{"peak close reaches critical-only that got the escalation", critOnly, closeAt("critical", "warning,critical"), true},
		{"close skips an endpoint never notified", infoOnly, closeAt("critical", "warning,critical"), false},
		{"close of a second rise skips critical-only", critOnly, closeAt("critical", "info,warning"), false},
		{"unfiltered endpoint gets every close", all, closeAt("critical", "warning"), true},
		{"close without label routed by severity", warnOnly, closeAt("warning", ""), true},
		{"close without label routed by severity, miss", critOnly, closeAt("warning", ""), false},
		{"label ignored on a non-close", warnOnly, Event{State: "opened", Severity: "critical", Labels: map[string]string{store.LabelNotifiedSeverities: "warning"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Routes(tc.ep, tc.ev); got != tc.want {
				t.Errorf("Routes = %v, want %v", got, tc.want)
			}
		})
	}
}
