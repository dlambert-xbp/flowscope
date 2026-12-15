// Package alertclass says what an alert rule's findings are: alerts,
// which need someone to act, or anomalies, which are worth a look while
// troubleshooting but nobody is paged for. It is a package of its own
// because both internal/alerteng (the templates) and internal/store
// (the queries that list alerts) need the default class of a template,
// and store must not import alerteng.
package alertclass

import "sort"

const (
	// Alert is the class of a finding that is listed in the Alerts tab,
	// counted there and sent to the notification channels.
	Alert = "alert"
	// Anomaly is the class of a finding that is listed under Flows →
	// Anomalies only: not in the Alerts tab or its counts, and not sent
	// to any channel.
	Anomaly = "anomaly"
)

// anomalyByDefault holds the templates whose findings are anomalies
// unless a rule instance says otherwise. Every template not named here
// is an alert by default. It is written once, here, and only read.
var anomalyByDefault = map[string]bool{
	"top_talker_baseline_anomaly": true,
}

// Default returns the class of a template's findings when its rule
// instance does not choose one. An unknown template is an alert: a
// finding nobody classified must not go unseen.
func Default(templateID string) string {
	if anomalyByDefault[templateID] {
		return Anomaly
	}
	return Alert
}

// Effective returns the class of a rule instance: the one it chose
// (override), or its template's default when it chose none. An override
// that is neither class counts as none.
func Effective(override, templateID string) string {
	if override == Alert || override == Anomaly {
		return override
	}
	return Default(templateID)
}

// ValidOverride reports whether s may be stored as a rule instance's
// class: "" (the template's default), Alert or Anomaly.
func ValidOverride(s string) bool {
	return s == "" || s == Alert || s == Anomaly
}

// AnomalyTemplates returns the templates that are anomalies by default,
// sorted, so SQL built from them reads the same on every call.
func AnomalyTemplates() []string {
	out := make([]string, 0, len(anomalyByDefault))
	for id := range anomalyByDefault {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}
