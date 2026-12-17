package alerteng

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/alertclass"
	"github.com/dlambert-xbp/flowscope/internal/settings"
)

func TestBuildAnomalyBurstViolation(t *testing.T) {
	v := buildAnomalyBurstViolation("192.0.2.10", 14, 3600, 10)
	if v.Scope != "192.0.2.10" {
		t.Errorf("scope = %q, want the exporter address", v.Scope)
	}
	if v.GroupKey != "anomaly_burst_192.0.2.10" {
		t.Errorf("group key = %q", v.GroupKey)
	}
	if want := "Unusual traffic on 192.0.2.10: 14 anomalies in the last hour"; v.Title != want {
		t.Errorf("title = %q, want %q", v.Title, want)
	}
	for _, part := range []string{"14 distinct anomalies", "the last hour", "fires at 10", "Flows → Anomalies"} {
		if !strings.Contains(v.Body, part) {
			t.Errorf("body does not say %q: %s", part, v.Body)
		}
	}
	if v.Severity != SeverityWarning {
		t.Errorf("severity = %q, want warning", v.Severity)
	}
	wantLabels := map[string]string{"exporter": "192.0.2.10", "count": "14", "window_seconds": "3600"}
	if !reflect.DeepEqual(v.Labels, wantLabels) {
		t.Errorf("labels = %v, want %v", v.Labels, wantLabels)
	}
}

// A burst that grows is still the one alert: the count must not reach
// the alert's identity.
func TestBuildAnomalyBurstViolation_CountIsNotIdentity(t *testing.T) {
	a := buildAnomalyBurstViolation("192.0.2.10", 10, 3600, 10)
	b := buildAnomalyBurstViolation("192.0.2.10", 40, 7200, 10)
	if a.Scope != b.Scope || a.GroupKey != b.GroupKey {
		t.Errorf("identity moved with the count: %q/%q then %q/%q", a.Scope, a.GroupKey, b.Scope, b.GroupKey)
	}
	other := buildAnomalyBurstViolation("192.0.2.11", 10, 3600, 10)
	if other.Scope == a.Scope || other.GroupKey == a.GroupKey {
		t.Errorf("two devices share an identity: %q/%q", other.Scope, other.GroupKey)
	}
}

func TestWindowPhrase(t *testing.T) {
	cases := map[int]string{
		3600:  "the last hour",
		7200:  "the last 2 hours",
		86400: "the last 24 hours",
		300:   "the last 5 minutes",
		5400:  "the last 90 minutes",
		60:    "the last minute",
		450:   "the last 450 seconds",
	}
	for seconds, want := range cases {
		if got := windowPhrase(seconds); got != want {
			t.Errorf("windowPhrase(%d) = %q, want %q", seconds, got, want)
		}
	}
}

func TestAnomalyBurstClamps(t *testing.T) {
	minCases := map[int]int{0: 10, -4: 10, 1: 2, 2: 2, 10: 10, 1000: 1000, 1001: 1000, 50000: 1000}
	for in, want := range minCases {
		if got := clampBurstMinAnomalies(in); got != want {
			t.Errorf("clampBurstMinAnomalies(%d) = %d, want %d", in, got, want)
		}
	}
	windowCases := map[int]int{0: 3600, -1: 3600, 1: 300, 299: 300, 300: 300, 3600: 3600, 86400: 86400, 86401: 86400}
	for in, want := range windowCases {
		if got := clampBurstWindowSeconds(in); got != want {
			t.Errorf("clampBurstWindowSeconds(%d) = %d, want %d", in, got, want)
		}
	}
}

// The template is wired wherever a template has to be: the rule list,
// the registry, the defaults the wizard prefills, its class, its scope
// and its cadence.
func TestAnomalyBurstIsWired(t *testing.T) {
	var asRule Rule
	for _, r := range DefaultRules() {
		if r.ID() == "anomaly_burst" {
			asRule = r
		}
	}
	if asRule == nil {
		t.Fatal("anomaly_burst is not in DefaultRules")
	}
	tpl, ok := BuildTemplateRegistry()["anomaly_burst"]
	if !ok {
		t.Fatal("anomaly_burst is not in the template registry")
	}
	wantParams := map[string]any{"min_anomalies": 10, "window_seconds": 3600}
	if got := tpl.DefaultParams(); !reflect.DeepEqual(got, wantParams) {
		t.Errorf("default params = %v, want %v", got, wantParams)
	}
	// An unset struct still describes the defaults, not zeros.
	if got := (AnomalyBurst{}).DefaultParams(); !reflect.DeepEqual(got, wantParams) {
		t.Errorf("default params of the zero value = %v, want %v", got, wantParams)
	}
	if tpl.DefaultSeverity() != SeverityWarning {
		t.Errorf("default severity = %q, want warning", tpl.DefaultSeverity())
	}
	if tpl.DefaultClass() != alertclass.Alert {
		t.Errorf("default class = %q: the burst is the alert anomalies raise, it must not be one of them", tpl.DefaultClass())
	}
	if tpl.Runbook() == "" {
		t.Error("no runbook text")
	}
	if got := minIntervalOf(asRule); got != time.Minute {
		t.Errorf("MinInterval = %s, want one minute", got)
	}
	if kinds := ScopeKindsFor("anomaly_burst"); !reflect.DeepEqual(kinds, []ScopeKind{ScopeKindExporter}) {
		t.Errorf("scope kinds = %v, want exporter only", kinds)
	}
	if err := ValidateScope("anomaly_burst", ScopeSelector{Exporters: []string{"192.0.2.10"}}); err != nil {
		t.Errorf("an exporter scope is refused: %v", err)
	}
	if err := ValidateScope("anomaly_burst", ScopeSelector{IfIndex: []uint32{3}}); err == nil {
		t.Error("an interface scope is accepted; the rule has no interface")
	}
}

// The legacy override path reads the same two parameters.
func TestAnomalyBurstOverride(t *testing.T) {
	base := AnomalyBurst{MinAnomalies: 10, WindowSeconds: 3600}
	//nolint:staticcheck // the legacy override path still takes the deprecated type
	got := describe(applyOverride(base, settings.AlertRuleSetting{RuleID: "anomaly_burst", Enabled: true, Params: map[string]any{"min_anomalies": float64(25), "window_seconds": float64(900)}}, true))
	want := map[string]any{"min_anomalies": 25, "window_seconds": 900}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("effective params = %v, want %v", got, want)
	}
}
