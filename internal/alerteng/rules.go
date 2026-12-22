package alerteng

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/alertclass"
	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// DefaultRules returns the v0 built-in rule set. The four extra rules
// added in the P1 push (oper-status change, utilization, errors rate,
// baseline anomaly) live in rules_extra.go. The four device-health
// rules (CPU / memory / storage / unreachable) live in rules_device.go;
// they read the snmp service's tables and require no new ingest path.
// BGP transitions and gNMI-driven unreachability remain deferred until
// bgpPeerTable walks and gNMI ingest land.
func DefaultRules() []Rule {
	return []Rule{
		ExporterSilent{
			SilentSeconds: defaultExporterSilentSeconds,
			ActiveSeconds: defaultExporterActiveSeconds,
		},
		HeavyTalker{
			WindowSeconds:  300,
			BytesThreshold: DefaultHeavyTalkerBytes,
		},
		InterfaceOperStatusChange{
			DebounceSeconds: 60,
			LookbackHours:   24,
			MaxDownDays:     defaultMaxDownDays,
		},
		InterfaceUtilizationHigh{
			ThresholdPct:    80,
			CriticalBumpPct: 15,
			WindowSeconds:   300,
		},
		InterfaceErrorsRate{
			WindowSeconds: 300,
			ErrorsPerMin:  10,
		},
		TopTalkerBaselineAnomaly{
			Multiplier:       3.0,
			MinBaselineBytes: 1_000_000_000, // 1 GB
		},
		AnomalyBurst{
			MinAnomalies:  defaultBurstMinAnomalies,
			WindowSeconds: defaultBurstWindowSeconds,
		},
		DeviceCPUHigh{
			ThresholdPct:    80,
			CriticalBumpPct: 15,
			LookbackSeconds: 1800,
		},
		DeviceMemoryHigh{
			ThresholdPct:    85,
			CriticalBumpPct: 10,
			LookbackSeconds: 1800,
		},
		DeviceStorageHigh{
			ThresholdPct:    85,
			CriticalBumpPct: 10,
			LookbackSeconds: 3600,
		},
		DeviceUnreachable{
			StaleSeconds:  2700,
			LookbackHours: 24,
		},
		DeviceHardwareFault{
			LookbackHours: defaultHardwareLookbackHours,
		},
		BGPNeighborDown{
			EstablishedMinSeconds: 60,
			LookbackSeconds:       3600,
		},
	}
}

/* ----------------------------- ExporterSilent ----------------------------- */

// Defaults for ExporterSilent, for new installs and new instances.
// Stored instances keep the params they were saved with. An install
// seeded before exporter_last_seen had active_seconds 600; migration
// 000024 raises the default instance to these values if nobody has
// edited it. An older engine must not run against settings migrated
// that way: the older rule reads active_seconds over the flows table,
// where a 7-day window rescans a week of flows on every tick.
const (
	defaultExporterSilentSeconds = 60
	defaultExporterActiveSeconds = 7 * 24 * 60 * 60
)

// ExporterSilent fires when an exporter heard from in the last
// ActiveSeconds has sent nothing for SilentSeconds. "Heard from" means
// anything ingest stores for it: flow records, sFlow counter samples,
// or NetFlow v9 and IPFIX datagrams such as templates, as recorded in
// exporter_last_seen (migration 000022). Flow records alone are not
// enough: an sFlow agent on a quiet link can go minutes between flow
// samples while it sends counter samples every few seconds.
//
// ActiveSeconds is how long a silent exporter is remembered, and so how
// long its alert stays open: at the default of 7 days, an exporter that
// dies keeps alerting until it is heard from again or a week passes.
//
// Exporters muted on the Exporters page (an allowlist row with enabled
// off) are skipped, because ingest drops what they send on purpose. A
// row matches the address the alert names; for an sFlow agent that is
// its agent address, which can differ from the UDP source ingest's
// allowlist gate checks.
type ExporterSilent struct {
	SilentSeconds int
	ActiveSeconds int
}

func (ExporterSilent) ID() string              { return "exporter_silent" }
func (ExporterSilent) Severity() string        { return SeverityCritical }
func (ExporterSilent) DefaultSeverity() string { return SeverityCritical }

// DefaultClass: see alertclass for which templates are anomalies.
func (r ExporterSilent) DefaultClass() string { return alertclass.Default(r.ID()) }

func (ExporterSilent) Runbook() string {
	return "Fires when an exporter heard from in the last active_seconds (default 7 days) " +
		"has sent nothing for silent_seconds: no flow records, sFlow counter samples or " +
		"NetFlow v9/IPFIX datagrams. Common causes: device down or rebooting, flow export " +
		"removed or pointed at another collector, or an ACL, firewall or routing change " +
		"dropping UDP to the collector. If the exporter allowlist is in use, an exporter " +
		"missing from it is dropped at ingest and alerts here. The alert closes when the " +
		"exporter is heard from again. A retired exporter alerts until active_seconds " +
		"passes; lower active_seconds to stop it sooner or, if the allowlist is already " +
		"in use, turn the exporter's row off on the Exporters page (rows match the address " +
		"this alert names). Never add a muted row to an empty allowlist: the first row " +
		"turns the allowlist on, and ingest then drops every exporter not listed as enabled."
}
func (r ExporterSilent) DefaultParams() map[string]any {
	return map[string]any{"silent_seconds": r.SilentSeconds, "active_seconds": r.ActiveSeconds}
}

func (r ExporterSilent) Evaluate(ctx context.Context, conn driver.Conn) ([]Violation, error) {
	return r.EvaluateScoped(ctx, conn, ScopeSelector{}, r.DefaultParams())
}

// EvaluateScoped honors scope.Exporters by intersecting the known
// exporter set with it before checking silence — useful when an
// instance only cares about a subset of devices (e.g. "alert if any
// of these critical edge routers stop reporting").
func (r ExporterSilent) EvaluateScoped(ctx context.Context, conn driver.Conn, scope ScopeSelector, params map[string]any) ([]Violation, error) {
	silent := paramInt(params, "silent_seconds", r.SilentSeconds)
	if silent <= 0 {
		silent = defaultExporterSilentSeconds
	}
	active := paramInt(params, "active_seconds", r.ActiveSeconds)
	if active <= 0 {
		active = defaultExporterActiveSeconds
	}
	scopeFrag, scopeArgs := scopeWhere("exporter", "", scope)
	// exporter_last_seen holds a row per (exporter, source) per insert
	// until parts merge, so take the newest per exporter. Rows older
	// than the active window are skipped, which forgets exporters
	// silent for longer than it.
	//
	// Muted exporters (an allowlist row with enabled = 0) are skipped:
	// ingest drops what they send on purpose. So is an exporter added to
	// the allowlist, or turned back on, within the last silent_seconds
	// plus settings.AllowlistRefreshInterval (enabled_changed_at,
	// migration 000023): ingest takes up to that interval to start
	// accepting it, and it then gets the usual silent_seconds to be heard
	// from, instead of alerting at once on the stale last_seen it had
	// while dropped. A label or notes edit leaves enabled_changed_at
	// alone, so it does not close a dead exporter's alert. Adding a row
	// for an exporter that is already silent does: its alert closes,
	// and opens again once the grace has passed. FINAL reads each row's
	// newest version; without it a superseded enabled = 0 row would keep
	// an unmuted exporter skipped until the table merged.
	//
	// Rows match exporter_last_seen's key. For an sFlow agent that is
	// the agent address, while ingest's allowlist gate checks the UDP
	// source; where the two differ, muting the source drops the agent's
	// data but leaves its alert, until a muted row for the agent address
	// is added too.
	//
	// Hidden senders (store.SQLHiddenExporters) are skipped too. A
	// forgotten device: the operator has said this one is gone, so its
	// silence is not news. It is forgotten only until it is heard from
	// again, and an exporter heard from again is not silent, so this
	// never hides a live exporter's alert. An ignored sender: ingest
	// drops what it sends on purpose. A sender pending approval is not
	// a device yet.
	//
	// So is a sender that stopped being ignored (a "cleared" decision)
	// within the last silent_seconds plus
	// settings.AllowlistRefreshInterval, for the reason a re-enabled
	// allowlist row is: its last_seen is as old as the ignore, and
	// ingest takes up to that interval to start accepting it again.
	//
	// Only explicit mutes are skipped. In deny-by-default mode an
	// exporter with no row is dropped at ingest too, but skipping those
	// would also skip any sFlow agent whose agent address differs from
	// the UDP source the allowlist matches, and that agent could then
	// die without an alert.
	q := `
SELECT IPv6NumToString(exporter), max(last_seen)
FROM exporter_last_seen
WHERE last_seen >= now64(3, 'UTC') - INTERVAL ? SECOND` + scopeFrag + `
  AND exporter NOT IN (
      SELECT exporter FROM exporter_allowlist FINAL
      WHERE enabled = 0 OR enabled_changed_at >= now64(3, 'UTC') - INTERVAL ? SECOND)
  AND exporter NOT IN (` + store.SQLHiddenExporters + `)
  AND exporter NOT IN (
      SELECT exporter FROM device_decisions
      WHERE decision = 'cleared' AND decided_at >= now64(3, 'UTC') - INTERVAL ? SECOND)
GROUP BY exporter
HAVING max(last_seen) < now64(3, 'UTC') - INTERVAL ? SECOND`
	grace := uint64(silent) + uint64(settings.AllowlistRefreshInterval/time.Second)
	args := []any{uint64(active)}
	args = append(args, scopeArgs...)
	args = append(args, grace, grace)
	args = append(args, uint64(silent))
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("exporter_silent: %w", err)
	}
	defer rows.Close()
	var out []Violation
	for rows.Next() {
		var (
			raw  string
			seen time.Time
		)
		if err := rows.Scan(&raw, &seen); err != nil {
			return nil, err
		}
		ip := unmap4in6(raw)
		out = append(out, Violation{
			Scope:    ip,
			GroupKey: "silent_" + ip,
			Title:    fmt.Sprintf("Exporter %s has been silent for >%ds", ip, silent),
			Body: fmt.Sprintf(
				"Nothing has been received from this exporter since %s: no flow records, "+
					"sFlow counter samples or NetFlow/IPFIX datagrams. Likely device or path "+
					"failure, or an upstream networking issue.",
				seen.UTC().Format(time.RFC3339),
			),
			Severity: SeverityCritical,
			Labels:   map[string]string{"exporter": ip},
		})
	}
	return out, rows.Err()
}

/* ----------------------------- HeavyTalker ----------------------------- */

// HeavyTalker fires when one (src_addr, dst_addr) pair has moved more
// than BytesThreshold bytes in the trailing window. A simple but
// useful "what's the elephant" alarm. Real-world tuning replaces the
// fixed threshold with a baseline comparison once we have history.
type HeavyTalker struct {
	WindowSeconds  int
	BytesThreshold uint64
}

// DefaultHeavyTalkerBytes is the heavy_talker default: 100 GiB between
// one pair in five minutes, about 2.9 Gbit/s sustained. It was 1 GiB
// while sFlow rows held one unscaled sample each, when 1 GiB of samples
// meant roughly 1 TiB on the wire; against real volumes 1 GiB is 29
// Mbit/s, which any backup crosses.
const DefaultHeavyTalkerBytes uint64 = 100 << 30

func (HeavyTalker) ID() string              { return "heavy_talker" }
func (HeavyTalker) Severity() string        { return SeverityWarning }
func (HeavyTalker) DefaultSeverity() string { return SeverityWarning }
func (HeavyTalker) Runbook() string         { return "heavy-talker.md" }
func (r HeavyTalker) DefaultParams() map[string]any {
	return map[string]any{"window_seconds": r.WindowSeconds, "bytes_threshold": r.BytesThreshold}
}

// DefaultClass: see alertclass for which templates are anomalies.
func (r HeavyTalker) DefaultClass() string { return alertclass.Default(r.ID()) }

func (r HeavyTalker) Evaluate(ctx context.Context, conn driver.Conn) ([]Violation, error) {
	return r.EvaluateScoped(ctx, conn, ScopeSelector{}, r.DefaultParams())
}

// EvaluateScoped ignores scope — heavy-talker is flow-pair level and
// the scope dimensions (exporter, ifindex) don't apply. The api's
// ScopeKindsFor returns nil for this template so a non-empty scope
// fails ValidateScope before reaching here.
func (r HeavyTalker) EvaluateScoped(ctx context.Context, conn driver.Conn, _ ScopeSelector, params map[string]any) ([]Violation, error) {
	window := paramInt(params, "window_seconds", r.WindowSeconds)
	if window <= 0 {
		window = 300
	}
	threshold := paramUint64(params, "bytes_threshold", r.BytesThreshold)
	if threshold == 0 {
		threshold = DefaultHeavyTalkerBytes
	}
	const q = `
SELECT IPv6NumToString(src_addr) AS src,
       IPv6NumToString(dst_addr) AS dst,
       sum(bytes) AS total
FROM flows
WHERE observed >= now() - INTERVAL ? SECOND
GROUP BY src_addr, dst_addr
HAVING total >= ?
ORDER BY total DESC
LIMIT 20`
	rows, err := conn.Query(ctx, q, uint64(window), threshold)
	if err != nil {
		return nil, fmt.Errorf("heavy_talker: %w", err)
	}
	defer rows.Close()
	var out []Violation
	for rows.Next() {
		var (
			rawSrc, rawDst string
			total          uint64
		)
		if err := rows.Scan(&rawSrc, &rawDst, &total); err != nil {
			return nil, err
		}
		src := unmap4in6(rawSrc)
		dst := unmap4in6(rawDst)
		scope := src + " → " + dst
		out = append(out, Violation{
			Scope:    scope,
			GroupKey: "talker_" + src + "_" + dst,
			Title:    fmt.Sprintf("Heavy talker · %s moved %s in last %ds", scope, fmtBytes(total), window),
			Body: fmt.Sprintf(
				"This src→dst pair has moved %s in the trailing %d-second window. "+
					"Investigate before treating as malicious — could be a backup, replication, or video stream.",
				fmtBytes(total), window,
			),
			Severity: SeverityWarning,
			Labels: map[string]string{
				"src_addr": src,
				"dst_addr": dst,
				"bytes":    fmt.Sprintf("%d", total),
			},
		})
	}
	return out, rows.Err()
}

/* ----------------------------- helpers ----------------------------- */

// unmap4in6 strips ClickHouse's "::ffff:" prefix that IPv6NumToString
// emits for IPv4-mapped IPv6 values, leaving the v4 dotted form
// alone. Pure IPv6 addresses pass through unchanged.
func unmap4in6(s string) string {
	const pfx = "::ffff:"
	if len(s) > len(pfx) && s[:len(pfx)] == pfx {
		return s[len(pfx):]
	}
	return s
}

// fmtBytes formats a byte count with SI-binary units. Local copy to
// avoid pulling in the api layer here.
func fmtBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
