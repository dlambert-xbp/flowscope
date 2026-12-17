package alertclass

import (
	"reflect"
	"testing"
)

func TestDefault(t *testing.T) {
	for id, want := range map[string]string{
		"top_talker_baseline_anomaly": Anomaly,
		"heavy_talker":                Alert,
		"exporter_silent":             Alert,
		"":                            Alert,
		"no_such_template":            Alert,
	} {
		if got := Default(id); got != want {
			t.Errorf("Default(%q) = %q, want %q", id, got, want)
		}
	}
}

func TestEffective(t *testing.T) {
	cases := []struct {
		override, template, want string
	}{
		{"", "top_talker_baseline_anomaly", Anomaly},
		{"", "heavy_talker", Alert},
		// An instance may move its rule either way.
		{Alert, "top_talker_baseline_anomaly", Alert},
		{Anomaly, "heavy_talker", Anomaly},
		// A value that is neither class is treated as not set.
		{"page", "heavy_talker", Alert},
		{"page", "top_talker_baseline_anomaly", Anomaly},
	}
	for _, c := range cases {
		if got := Effective(c.override, c.template); got != c.want {
			t.Errorf("Effective(%q, %q) = %q, want %q", c.override, c.template, got, c.want)
		}
	}
}

func TestValidOverride(t *testing.T) {
	for s, want := range map[string]bool{
		"": true, Alert: true, Anomaly: true,
		"Alert": false, "anomalies": false, " alert": false, "info": false,
	} {
		if got := ValidOverride(s); got != want {
			t.Errorf("ValidOverride(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestAnomalyTemplates(t *testing.T) {
	want := []string{"top_talker_baseline_anomaly"}
	if got := AnomalyTemplates(); !reflect.DeepEqual(got, want) {
		t.Errorf("AnomalyTemplates() = %v, want %v", got, want)
	}
}

// The burst rule is how anomalies become an alert. Were it an anomaly
// by default it would notify nobody, and it would count itself.
func TestAnomalyBurstIsAnAlert(t *testing.T) {
	if got := Default("anomaly_burst"); got != Alert {
		t.Errorf("Default(anomaly_burst) = %q, want %q", got, Alert)
	}
	for _, id := range AnomalyTemplates() {
		if id == "anomaly_burst" {
			t.Error("anomaly_burst is listed among the anomaly templates")
		}
	}
}
