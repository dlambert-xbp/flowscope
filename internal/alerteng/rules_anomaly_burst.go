package alerteng

// rules_anomaly_burst.go — the one alert that anomalies can raise.
//
// An anomaly notifies nobody (see internal/alertclass): one pair moving
// more than usual is worth a look, not a page. Many of them opening on
// one device within the hour usually share a cause, and that is worth
// telling someone. AnomalyBurst is that step from anomalies back to an
// alert.

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/alertclass"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// Defaults and bounds of AnomalyBurst's parameters. The same numbers
// are in the settings schema (cmd/api/settings.go).
const (
	anomalyBurstID = "anomaly_burst"

	defaultBurstMinAnomalies = 10
	minBurstMinAnomalies     = 2
	maxBurstMinAnomalies     = 1000

	defaultBurstWindowSeconds = 3600
	minBurstWindowSeconds     = 300
	maxBurstWindowSeconds     = 86400
)

// AnomalyBurst fires for a device when at least MinAnomalies distinct
// anomalies opened on it within the trailing WindowSeconds.
//
// An anomaly here is an 'opened' row of alert_events whose owner is an
// anomaly right now (store.SQLAnomalyOwner, the one definition), so a
// rule an operator moved to the anomaly class counts and one moved to
// alert does not. Its device is the row's "exporter" label; a row
// without one (a baseline anomaly from before the label, or a flow-pair
// rule that names no device) counts for no device. Rows are counted
// once per alert (owner, scope, group key), so an anomaly that closed
// and opened again in the window is one. Hidden senders
// (store.SQLHiddenExporters) are left out.
//
// The alert stays open while the count holds and closes once enough of
// the opens have aged out of the window.
type AnomalyBurst struct {
	MinAnomalies  int
	WindowSeconds int
}

func (AnomalyBurst) ID() string              { return anomalyBurstID }
func (AnomalyBurst) Severity() string        { return SeverityWarning }
func (AnomalyBurst) DefaultSeverity() string { return SeverityWarning }

// DefaultClass: see alertclass for which templates are anomalies.
func (r AnomalyBurst) DefaultClass() string { return alertclass.Default(r.ID()) }

// MinInterval: the count moves only when an anomaly opens, and the
// rules that open them run minutes apart, so once a minute loses
// nothing against every 10 s tick.
func (AnomalyBurst) MinInterval() time.Duration { return time.Minute }

func (AnomalyBurst) Runbook() string {
	return "Fires when at least min_anomalies distinct anomalies opened on one device within " +
		"window_seconds. One anomaly is a pair moving more than usual and notifies nobody; " +
		"many at once on one device usually share a cause: a routing change moving traffic " +
		"onto it, a backup or replication job starting, a scan, or an exfiltration spread " +
		"over many destinations. Open Flows → Anomalies filtered to the device to see which " +
		"pairs, then Investigate the busiest. Only anomalies that name a device count, and " +
		"only rules whose class is anomaly (Settings → Per-device rules). Raise min_anomalies " +
		"if a busy device crosses it every day."
}

func (r AnomalyBurst) DefaultParams() map[string]any {
	return map[string]any{
		"min_anomalies":  clampBurstMinAnomalies(r.MinAnomalies),
		"window_seconds": clampBurstWindowSeconds(r.WindowSeconds),
	}
}

// clampBurstMinAnomalies is the threshold held to its bounds, with the
// default for an unset value. Below 2 it would fire on every anomaly,
// which is the notification anomalies exist to avoid.
func clampBurstMinAnomalies(n int) int {
	switch {
	case n <= 0:
		return defaultBurstMinAnomalies
	case n < minBurstMinAnomalies:
		return minBurstMinAnomalies
	case n > maxBurstMinAnomalies:
		return maxBurstMinAnomalies
	}
	return n
}

// clampBurstWindowSeconds is the window held to its bounds, with the
// default for an unset value.
func clampBurstWindowSeconds(n int) int {
	switch {
	case n <= 0:
		return defaultBurstWindowSeconds
	case n < minBurstWindowSeconds:
		return minBurstWindowSeconds
	case n > maxBurstWindowSeconds:
		return maxBurstWindowSeconds
	}
	return n
}

func (r AnomalyBurst) Evaluate(ctx context.Context, conn driver.Conn) ([]Violation, error) {
	return r.EvaluateScoped(ctx, conn, ScopeSelector{}, r.DefaultParams())
}

// EvaluateScoped honors scope.Exporters: an instance can watch only
// some devices, or watch them with a threshold of their own.
func (r AnomalyBurst) EvaluateScoped(ctx context.Context, conn driver.Conn, scope ScopeSelector, params map[string]any) ([]Violation, error) {
	minAnomalies := clampBurstMinAnomalies(paramInt(params, "min_anomalies", r.MinAnomalies))
	window := clampBurstWindowSeconds(paramInt(params, "window_seconds", r.WindowSeconds))
	// The label is text a rule wrote, so it is parsed leniently: one
	// that is not an address becomes '::' and is dropped, instead of
	// failing the query. Parsing also brings "192.0.2.1" and
	// "::ffff:192.0.2.1" together, and gives the form the hidden-sender
	// list and the scope are compared in.
	//
	// toIPv6OrDefault, not IPv6StringToNumOrDefault: on ClickHouse
	// 24.8 the latter read a plain IPv4 label as ::ffff:0.0.0.0 for some
	// rows once a filter on its result was pushed into the read (the
	// integration test caught a device one anomaly short).
	//
	// This rule's own rows are left out by name. As an alert it is not
	// an anomaly and SQLAnomalyOwner already excludes it, but an
	// operator can set its class to anomaly, and its opens (one per
	// device, labelled with that device) would then count towards the
	// burst they report.
	//
	// The aliases are not column names of alert_events: an alias in a
	// ClickHouse SELECT hides the column of the same name, and
	// SQLAnomalyOwner reads instance_id and rule_id.
	scopeFrag, scopeArgs := scopeWhere("toIPv6(burst_exporter)", "", scope)
	q := `
SELECT burst_exporter, uniqExact(burst_owner, scope, group_key) AS anomalies
FROM (
    SELECT
        toString(toIPv6OrDefault(labels['exporter'])) AS burst_exporter,
        ` + store.AlertOwnerExpr + ` AS burst_owner,
        scope,
        group_key
    FROM alert_events
    WHERE ts >= now64(3, 'UTC') - INTERVAL ? SECOND
      AND state = 'opened'
      AND rule_id != '` + anomalyBurstID + `'
      AND labels['exporter'] != ''
      AND ` + store.SQLAnomalyOwner(store.AlertOwnerExpr, "rule_id") + `
)
WHERE burst_exporter != '::'
  AND toIPv6(burst_exporter) NOT IN (` + store.SQLHiddenExporters + `)` + scopeFrag + `
GROUP BY burst_exporter
HAVING anomalies >= ?
ORDER BY anomalies DESC, burst_exporter ASC`
	args := []any{uint64(window)}
	args = append(args, scopeArgs...)
	args = append(args, uint64(minAnomalies))
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", anomalyBurstID, err)
	}
	defer func() { _ = rows.Close() }()
	var out []Violation
	for rows.Next() {
		var (
			raw   string
			count uint64
		)
		if err := rows.Scan(&raw, &count); err != nil {
			return nil, err
		}
		out = append(out, buildAnomalyBurstViolation(unmap4in6(raw), count, window, minAnomalies))
	}
	return out, rows.Err()
}

// buildAnomalyBurstViolation is split out so unit tests can verify the
// formatting without touching ClickHouse. One violation per device:
// the count is in the title and labels, never in the scope or group
// key, so a growing burst stays one alert.
func buildAnomalyBurstViolation(exporter string, count uint64, windowSeconds, minAnomalies int) Violation {
	within := windowPhrase(windowSeconds)
	return Violation{
		Scope:    exporter,
		GroupKey: "anomaly_burst_" + exporter,
		Title:    fmt.Sprintf("Unusual traffic on %s: %d anomalies in %s", exporter, count, within),
		Body: fmt.Sprintf(
			"%d distinct anomalies opened on this device in %s; this rule fires at %d. "+
				"One anomaly notifies nobody, but this many on one device usually share a cause. "+
				"They are listed under Flows → Anomalies, filtered to this device.",
			count, within, minAnomalies,
		),
		Severity: SeverityWarning,
		Labels: map[string]string{
			"exporter":       exporter,
			"count":          strconv.FormatUint(count, 10),
			"window_seconds": strconv.Itoa(windowSeconds),
		},
	}
}

// windowPhrase writes a window the way a title reads: "the last hour",
// "the last 6 hours", "the last 5 minutes". A window that is not a
// whole number of minutes is given in seconds.
func windowPhrase(seconds int) string {
	switch {
	case seconds == 3600:
		return "the last hour"
	case seconds >= 3600 && seconds%3600 == 0:
		return fmt.Sprintf("the last %d hours", seconds/3600)
	case seconds == 60:
		return "the last minute"
	case seconds >= 60 && seconds%60 == 0:
		return fmt.Sprintf("the last %d minutes", seconds/60)
	}
	return fmt.Sprintf("the last %d seconds", seconds)
}
