package alerteng

// rules_extra.go — built-in alert rules added in the P1 push.
//
// These four rules complement the original ExporterSilent / HeavyTalker
// pair. Two depend on SNMP-derived inventory (oper-status transitions,
// utilization), one on counter-sample diffs (errors / discards rate),
// and one on flow-history baselines (top-talker anomaly).
//
// Each rule is a pure function over ClickHouse: Evaluate runs queries
// and returns the set of currently-violating tuples. The engine handles
// dedup, heartbeat, and auto-close; rules never persist state.
//
// Two rules from the original P1 list — bgp_session_state_change and
// device_unreachable — are intentionally absent. They depend on data
// sources (bgpPeerTable walks, gNMI ingest) that don't exist yet; see
// the PR description.

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/alertclass"
	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

/* ----------------------- InterfaceOperStatusChange ----------------------- */

// InterfaceOperStatusChange fires for an interface that is down now
// after being up: admin up, its newest walked if_oper_status down or
// lowerLayerDown, and seen up by some walk (iface_last_up, migration
// 000036: any time within that table's 90-day retention). The violation
// holds for as long as that is true, so the alert stays open until a
// walk sees the interface up again (or admin down), however long the
// link stays down, and the engine's stability window then closes it.
//
//   - An admin-up port never seen up (an unused access port) does not
//     fire.
//   - LookbackHours bounds how old the device's newest walk may be: a
//     device that stopped being walked for that long drops out and its
//     alert closes. An interface the device no longer reports (missing
//     from the device's newest walk) closes too.
//   - DebounceSeconds is how long the interface must have been down
//     before it fires, counted from the first walk after its last up
//     walk. With walks minutes apart a flap shorter than the walk
//     interval is not seen at all; a larger value (say two walk
//     intervals) waits for more than one walk to see it down.
//   - MaxDownDays (default 7, at most 90) is how long after its last up
//     walk a link still counts: one down longer is treated as retired
//     (a dead or disused port) and does not fire, so its alert closes
//     max_down_days after the link was last up.
//   - Hidden senders (store.SQLHiddenExporters) are left out.
//
// Only down interfaces cost more than one row: the current state comes
// from device_snmp_interfaces_latest and the last up time from
// iface_last_up (one row per interface each, once merged), and the
// walk history in device_snmp_interfaces is read only for the
// interfaces that are down now and were up once, by primary key, over
// LookbackHours.
type InterfaceOperStatusChange struct {
	DebounceSeconds int
	LookbackHours   int // how old the device's newest walk may be; default 24
	MaxDownDays     int // how long after its last up walk a link still fires; default 7
}

// Bounds of max_down_days: the default, and the most iface_last_up
// (90-day TTL) can answer for.
const (
	defaultMaxDownDays = 7
	mostMaxDownDays    = 90
)

// clampMaxDownDays holds max_down_days to 1..90, the default for an
// unset, zero or negative value.
func clampMaxDownDays(n int) int {
	switch {
	case n <= 0:
		return defaultMaxDownDays
	case n > mostMaxDownDays:
		return mostMaxDownDays
	}
	return n
}

func (InterfaceOperStatusChange) ID() string              { return "interface_oper_status_change" }
func (InterfaceOperStatusChange) Severity() string        { return SeverityWarning }
func (InterfaceOperStatusChange) DefaultSeverity() string { return SeverityWarning }

// DefaultClass: see alertclass for which templates are anomalies.
func (r InterfaceOperStatusChange) DefaultClass() string { return alertclass.Default(r.ID()) }

// MinInterval: the state changes only with a walk, and walks are at
// least a minute apart (the scheduler's dispatch tick never goes below
// 30 s and the default interval is 15 min), so evaluating every 10 s
// tick read the same rows six times over. A minute adds at most that
// to opening and closing.
func (InterfaceOperStatusChange) MinInterval() time.Duration { return time.Minute }

func (InterfaceOperStatusChange) Runbook() string {
	return "Fires (critical) when an admin-up interface's SNMP if_oper_status is down or " +
		"lowerLayerDown in the device's newest walk, a walk saw it up within the last " +
		"max_down_days (default 7), and it has been down for debounce_seconds (default 60) since the first " +
		"walk after the last one that saw it up. It stays open, however long the link stays " +
		"down, until a walk sees the interface up again or admin down, or until max_down_days " +
		"have passed since it was last up: a link down longer is treated as retired (a dead or " +
		"disused port) and its alert closes. A port that was never up " +
		"(an unused access port) does not fire. The alert also closes when the device has not " +
		"been walked for lookback_hours (default 24) or no longer reports the interface. " +
		"Investigate the device's interface for a hardware fault, a cable or optic, or an upstream " +
		"link failure."
}
func (r InterfaceOperStatusChange) DefaultParams() map[string]any {
	return map[string]any{
		"debounce_seconds": r.DebounceSeconds,
		"lookback_hours":   r.LookbackHours,
		"max_down_days":    clampMaxDownDays(r.MaxDownDays),
	}
}

func (r InterfaceOperStatusChange) Evaluate(ctx context.Context, conn driver.Conn) ([]Violation, error) {
	return r.EvaluateScoped(ctx, conn, ScopeSelector{}, r.DefaultParams())
}

// operStatusDownQuery is the rule's query. It binds lookback_hours and
// the scope arguments (for the down_ifaces CTE), max_down_days (for
// iface_last_up), lookback_hours again (for the walk history) and
// debounce_seconds.
//
// down_ifaces is the interfaces down now that were up once. The current
// state is each interface's newest row in device_snmp_interfaces_latest
// (argMax: until parts merge a key can have a few rows, and the status
// must be the newest row's, so it is filtered after the GROUP BY). An
// interface missing from its device's newest walk is no longer reported
// and is left out: every row of a walk carries the walk's polled_at, so
// a_latest < a_walk says so. The INNER JOIN with iface_last_up drops
// the interfaces never seen up, and those last up more than
// max_down_days ago (retired).
//
// a_down_since is the first walk after the last up walk, read from
// device_snmp_interfaces for the keys in down_ifaces only
// ((exporter, ifindex) leads its ORDER BY), over lookback_hours. When
// the last up walk is older than that window, the first walk inside it
// stands in: the interface has been down at least since then, about
// lookback_hours (one hour or more), which is past any debounce the
// Settings UI allows (at most 3600 s).
func operStatusDownQuery(scopeFrag string) string {
	return `
WITH down_ifaces AS (
    SELECT exporter, ifindex, a_descr, a_oper, a_last_up
    FROM (
        SELECT exporter, ifindex, a_descr, a_oper
        FROM (
            SELECT
                exporter,
                ifindex,
                argMax(if_descr, polled_at)                      AS a_descr,
                argMax(if_admin_status, polled_at)               AS a_admin,
                argMax(if_oper_status, polled_at)                AS a_oper,
                max(polled_at)                                   AS a_latest,
                max(max(polled_at)) OVER (PARTITION BY exporter) AS a_walk
            FROM device_snmp_interfaces_latest
            WHERE polled_at >= now() - INTERVAL ? HOUR
              AND exporter NOT IN (` + store.SQLHiddenExporters + `)` + scopeFrag + `
            GROUP BY exporter, ifindex
        )
        WHERE a_admin = 'up'
          AND a_oper IN ('down', 'lowerLayerDown')
          AND a_latest = a_walk
    ) AS l
    INNER JOIN (
        SELECT exporter, ifindex, max(last_up) AS a_last_up
        FROM iface_last_up
        GROUP BY exporter, ifindex
        HAVING a_last_up >= now() - INTERVAL ? DAY
    ) AS u USING (exporter, ifindex)
)
SELECT
    IPv6NumToString(d.exporter)                   AS o_exporter,
    d.ifindex                                     AS o_ifindex,
    any(d.a_descr)                                AS o_descr,
    any(d.a_oper)                                 AS o_oper,
    any(d.a_last_up)                              AS o_last_up,
    minIf(r.polled_at, r.polled_at > d.a_last_up) AS o_down_since
FROM (
    SELECT exporter, ifindex, polled_at
    FROM device_snmp_interfaces
    WHERE polled_at >= now() - INTERVAL ? HOUR
      AND (exporter, ifindex) IN (SELECT exporter, ifindex FROM down_ifaces)
) AS r
INNER JOIN down_ifaces AS d ON r.exporter = d.exporter AND r.ifindex = d.ifindex
GROUP BY d.exporter, d.ifindex
HAVING o_down_since > toDateTime64(0, 3, 'UTC')
   AND o_down_since <= now() - INTERVAL ? SECOND`
}

func (r InterfaceOperStatusChange) EvaluateScoped(ctx context.Context, conn driver.Conn, scope ScopeSelector, params map[string]any) ([]Violation, error) {
	debounce := paramInt(params, "debounce_seconds", r.DebounceSeconds)
	if debounce <= 0 {
		debounce = 60
	}
	lookbackHours := paramInt(params, "lookback_hours", r.LookbackHours)
	if lookbackHours <= 0 {
		lookbackHours = 24
	}
	scopeFrag, scopeArgs := scopeWhere("exporter", "ifindex", scope)
	maxDownDays := clampMaxDownDays(paramInt(params, "max_down_days", r.MaxDownDays))
	args := []any{uint64(lookbackHours)}
	args = append(args, scopeArgs...)
	args = append(args, uint64(maxDownDays), uint64(lookbackHours), uint64(debounce))
	rows, err := conn.Query(ctx, operStatusDownQuery(scopeFrag), args...)
	if err != nil {
		return nil, fmt.Errorf("interface_oper_status_change: %w", err)
	}
	defer rows.Close()
	var out []Violation
	for rows.Next() {
		var (
			rawExporter, ifDescr, curr string
			ifindex                    uint32
			lastUp, downSince          time.Time
		)
		if err := rows.Scan(&rawExporter, &ifindex, &ifDescr, &curr, &lastUp, &downSince); err != nil {
			return nil, err
		}
		out = append(out, buildOperStatusViolation(unmap4in6(rawExporter), ifindex, ifDescr, curr, lastUp, downSince))
	}
	return out, rows.Err()
}

// buildOperStatusViolation is split out so unit tests can verify the
// formatting without touching ClickHouse. curr is the interface's
// current status (down or lowerLayerDown); lastUp is the newest walk
// that saw it up and downSince the first walk after that one (or, when
// lastUp is older than lookback_hours, the oldest walk inside it).
//
// The group key is the one the rule has always used, so an alert opened
// before the rule changed stays the same alert.
func buildOperStatusViolation(exporter string, ifindex uint32, ifDescr, curr string, lastUp, downSince time.Time) Violation {
	label := ifDescr
	if label == "" {
		label = fmt.Sprintf("ifindex %d", ifindex)
	}
	scope := fmt.Sprintf("%s · %s", exporter, label)
	return Violation{
		Scope:    scope,
		GroupKey: fmt.Sprintf("operstatus_%s_%d", exporter, ifindex),
		Title:    fmt.Sprintf("Interface %s on %s is %s (up → %s)", label, exporter, curr, curr),
		Body: fmt.Sprintf(
			"SNMP if_oper_status for %s (ifindex %d) on %s is %q while the interface is admin up. "+
				"A walk last saw it up at %s; it has been down at least since the walk at %s. "+
				"This usually indicates a link event: cable or optic, far-end shutdown, or upstream failure.",
			label, ifindex, exporter, curr,
			lastUp.UTC().Format(time.RFC3339), downSince.UTC().Format(time.RFC3339),
		),
		Severity: SeverityCritical,
		Labels: map[string]string{
			"exporter":    exporter,
			"ifindex":     fmt.Sprintf("%d", ifindex),
			"if_descr":    ifDescr,
			"prev_status": "up",
			"curr_status": curr,
			"last_up":     lastUp.UTC().Format(time.RFC3339),
			"down_since":  downSince.UTC().Format(time.RFC3339),
		},
	}
}

/* ----------------------- InterfaceUtilizationHigh ----------------------- */

// InterfaceUtilizationHigh fires when an interface's trailing throughput
// in either direction reaches ThresholdPct of its speed. Each direction
// is judged on its own against if_speed_bps, which a full-duplex link
// carries in each direction at once: a link at 60% in and 60% out is at
// 60%, not 120%, and one at 90% in and 5% out is at 90%, not 47%. The
// alert is the higher direction's, names it, and carries both
// (judgeUtilization).
//
// Rates come from the interface counters (store.CounterWindowSQL): the
// step from the first to the last sample in the trailing WindowSeconds,
// divided by the longer of the window and the time between the two
// samples. A window of store.CounterRollupMinWindow (5 min) or more
// starts at the minute its start falls in and is read from the
// per-minute rollup once the backfill covers it, from the samples before
// that; a shorter one reads the samples from its exact start
// (store.TrailingCounterWindow). Both give the same two samples.
//
//   - A counter that went back in the window (a reset or a wrap), in
//     either direction, skips the interface for that evaluation, as it
//     always has. One sample in the window is no step and no rate.
//   - Speed is the newest walk's (device_snmp_interfaces_latest, last 7
//     days). An interface with counter traffic and no known speed (never
//     walked, or ifSpeed 0) cannot be judged: it is skipped and counted
//     in flowscope_alert_util_unknown_speed_total.
//   - Severity is warning at ThresholdPct and critical at ThresholdPct +
//     critical_bump_pct (default 15); critical_bump_pct 0 keeps it at
//     warning (paramCriticalBump), as on the device rules.
//   - Hidden senders (store.SQLHiddenExporters) are left out.
type InterfaceUtilizationHigh struct {
	ThresholdPct    int
	CriticalBumpPct int
	WindowSeconds   int // bps measurement window, default 300
}

func (InterfaceUtilizationHigh) ID() string              { return "interface_utilization_high" }
func (InterfaceUtilizationHigh) Severity() string        { return SeverityWarning }
func (InterfaceUtilizationHigh) DefaultSeverity() string { return SeverityWarning }

// DefaultClass: see alertclass for which templates are anomalies.
func (r InterfaceUtilizationHigh) DefaultClass() string { return alertclass.Default(r.ID()) }

func (InterfaceUtilizationHigh) Runbook() string {
	return "Fires when an interface's throughput in either direction, averaged over the last " +
		"window_seconds (default 300), reaches threshold_pct of its link speed. Inbound and " +
		"outbound are judged separately, each against the full speed, and the alert names the " +
		"busier direction and gives both percentages. It is critical at threshold_pct + " +
		"critical_bump_pct; critical_bump_pct 0 keeps it at warning. An interface whose speed is " +
		"unknown (not walked by SNMP, or ifSpeed 0) is not judged and is counted in " +
		"flowscope_alert_util_unknown_speed_total; a counter that went back in the window (a " +
		"reboot or a wrap) skips the interface until the window is past it. Check for a heavy " +
		"talker, a backup window, or a saturated uplink. Verify if_speed_bps in the SNMP snapshot " +
		"is correct (a mis-set ifSpeed on legacy devices makes the percentage unreliable)."
}
func (r InterfaceUtilizationHigh) DefaultParams() map[string]any {
	return map[string]any{
		"threshold_pct":     r.ThresholdPct,
		"critical_bump_pct": r.CriticalBumpPct,
		"window_seconds":    r.WindowSeconds,
	}
}

func (r InterfaceUtilizationHigh) Evaluate(ctx context.Context, conn driver.Conn) ([]Violation, error) {
	return r.EvaluateScoped(ctx, conn, ScopeSelector{}, r.DefaultParams())
}

func (r InterfaceUtilizationHigh) EvaluateScoped(ctx context.Context, conn driver.Conn, scope ScopeSelector, params map[string]any) ([]Violation, error) {
	return r.evaluateAt(ctx, conn, scope, params, time.Now())
}

// windowParam reads window_seconds, 300 when unset or not positive.
func windowParam(params map[string]any, fallback int) int {
	window := paramInt(params, "window_seconds", fallback)
	if window <= 0 {
		window = 300
	}
	return window
}

// evaluateAt is EvaluateScoped with the window ending at now, read from
// where store.TrailingCounterWindow says.
func (r InterfaceUtilizationHigh) evaluateAt(ctx context.Context, conn driver.Conn, scope ScopeSelector, params map[string]any, now time.Time) ([]Violation, error) {
	window := windowParam(params, r.WindowSeconds)
	cw, err := store.TrailingCounterWindow(ctx, conn, now, time.Duration(window)*time.Second)
	if err != nil {
		return nil, fmt.Errorf("interface_utilization_high: %w", err)
	}
	return r.evaluateWindow(ctx, conn, scope, params, cw)
}

// utilizationQuery is the rule's query over the counter window cw. It
// binds the window in milliseconds, cw's own argument
// (store.CounterWindowArgs), the scope arguments twice (counters, then
// the speed) and threshold_pct.
//
// It returns the interfaces that may fire, with the rate of each
// direction: those with traffic whose busier direction reaches the
// threshold (bps * 100 >= threshold * speed is floor(bps * 100 / speed)
// >= threshold, exactly), and those with traffic and no known speed,
// for the count. judgeUtilization decides.
func utilizationQuery(cw store.CounterWindow, scopeFrag string) string {
	return `
SELECT
    IPv6NumToString(c.exporter) AS exporter_ip,
    c.ifindex,
    iface.if_descr,
    iface.if_speed_bps,
    c.in_bps,
    c.out_bps
FROM (
    SELECT
        exporter,
        ifindex,
        greatest(toInt64(?), date_diff('millisecond', f_ts, l_ts))   AS span_ms,
        intDiv(toInt64(l_in_octets - f_in_octets) * 8000, span_ms)   AS in_bps,
        intDiv(toInt64(l_out_octets - f_out_octets) * 8000, span_ms) AS out_bps
    FROM (` + store.CounterWindowSQL(cw, `
      AND exporter NOT IN (`+store.SQLHiddenExporters+`)`+scopeFrag) + `
    )
    -- A counter that went back (a reset or a wrap): skip the interface.
    WHERE l_in_octets >= f_in_octets AND l_out_octets >= f_out_octets
) AS c
LEFT JOIN (
    SELECT
        exporter,
        ifindex,
        argMax(if_descr, polled_at)     AS if_descr,
        argMax(if_speed_bps, polled_at) AS if_speed_bps
    FROM device_snmp_interfaces_latest
    WHERE polled_at >= now() - INTERVAL 7 DAY` + scopeFrag + `
    GROUP BY exporter, ifindex
) AS iface USING (exporter, ifindex)
WHERE (c.in_bps > 0 OR c.out_bps > 0)
  AND (iface.if_speed_bps = 0
       OR greatest(c.in_bps, c.out_bps) * 100 >= toInt64(?) * toInt64(iface.if_speed_bps))`
}

// evaluateWindow is the rule over the counter window cw. Tests call it
// with either source to compare the two.
func (r InterfaceUtilizationHigh) evaluateWindow(ctx context.Context, conn driver.Conn, scope ScopeSelector, params map[string]any, cw store.CounterWindow) ([]Violation, error) {
	threshold := paramInt(params, "threshold_pct", r.ThresholdPct)
	if threshold <= 0 {
		threshold = 80
	}
	critAt := criticalAt(params, threshold, r.CriticalBumpPct, 15)
	window := windowParam(params, r.WindowSeconds)
	scopeFrag, scopeArgs := scopeWhere("exporter", "ifindex", scope)
	args := []any{int64(window) * 1000}
	args = append(args, store.CounterWindowArgs(cw)...)
	args = append(args, scopeArgs...)
	args = append(args, scopeArgs...)
	args = append(args, int64(threshold))
	rows, err := conn.Query(ctx, utilizationQuery(cw, scopeFrag), args...)
	if err != nil {
		return nil, fmt.Errorf("interface_utilization_high: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var (
		out     []Violation
		unknown int
	)
	for rows.Next() {
		var (
			rawExporter, ifDescr string
			ifindex              uint32
			ifSpeedBps           uint64
			inBps, outBps        int64
		)
		if err := rows.Scan(&rawExporter, &ifindex, &ifDescr, &ifSpeedBps, &inBps, &outBps); err != nil {
			return nil, err
		}
		if ifSpeedBps == 0 {
			unknown++
			continue
		}
		u, fire := judgeUtilization(nonNegative(inBps), nonNegative(outBps), ifSpeedBps, threshold, critAt)
		if !fire {
			continue
		}
		out = append(out, buildUtilizationViolation(unmap4in6(rawExporter), ifindex, ifDescr, u, threshold, critAt))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if unknown > 0 {
		obs.AlertUtilUnknownSpeedTotal.Add(float64(unknown))
	}
	return out, nil
}

func nonNegative(n int64) uint64 {
	if n < 0 {
		return 0
	}
	return uint64(n)
}

// Directions a utilization alert can name.
const (
	utilDirIn   = "in"
	utilDirOut  = "out"
	utilDirBoth = "both" // the two are at the same percentage
)

// utilReading is one interface's utilization, each direction judged on
// its own against the full speed.
type utilReading struct {
	speedBps      uint64
	inBps, outBps uint64
	inPct, outPct int
	direction     string // utilDirIn, utilDirOut or utilDirBoth
	pct           int    // the busier direction's percentage
	bps           uint64 // the busier direction's rate
	severity      string
}

// pctOf is floor(bps * 100 / speed), without overflowing for any bps.
func pctOf(bps, speed uint64) int {
	if speed == 0 {
		return 0
	}
	return int(bps/speed*100 + bps%speed*100/speed)
}

// judgeUtilization judges an interface on the busier of its two
// directions: it fires when that direction's percentage of speedBps is
// at least warnAt, critical when it is at least critAt (critAt 0: never
// critical). A speed of 0 (unknown) never fires.
func judgeUtilization(inBps, outBps, speedBps uint64, warnAt, critAt int) (utilReading, bool) {
	if speedBps == 0 {
		return utilReading{}, false
	}
	u := utilReading{
		speedBps: speedBps,
		inBps:    inBps,
		outBps:   outBps,
		inPct:    pctOf(inBps, speedBps),
		outPct:   pctOf(outBps, speedBps),
	}
	switch {
	case u.inPct > u.outPct:
		u.direction, u.pct, u.bps = utilDirIn, u.inPct, inBps
	case u.outPct > u.inPct:
		u.direction, u.pct, u.bps = utilDirOut, u.outPct, outBps
	default:
		u.direction, u.pct, u.bps = utilDirBoth, u.inPct, max(inBps, outBps)
	}
	if u.pct < warnAt {
		return u, false
	}
	u.severity = SeverityWarning
	if critAt > 0 && u.pct >= critAt {
		u.severity = SeverityCritical
	}
	return u, true
}

// utilDirectionText is how the title names the busier direction.
func utilDirectionText(d string) string {
	switch d {
	case utilDirIn:
		return "inbound"
	case utilDirOut:
		return "outbound"
	}
	return "in both directions"
}

// buildUtilizationViolation formats a firing utilReading. warnAt and
// critAt are the thresholds (critAt 0: never critical). The group key is
// the one the rule has always used, so an alert opened before the rule
// judged directions apart stays the same alert.
func buildUtilizationViolation(exporter string, ifindex uint32, ifDescr string, u utilReading, warnAt, critAt int) Violation {
	label := ifDescr
	if label == "" {
		label = fmt.Sprintf("ifindex %d", ifindex)
	}
	scope := fmt.Sprintf("%s · %s", exporter, label)
	thresholds := fmt.Sprintf("%d%% warning / %d%% critical", warnAt, critAt)
	if critAt <= 0 {
		thresholds = fmt.Sprintf("%d%% warning, never critical", warnAt)
	}
	return Violation{
		Scope:    scope,
		GroupKey: fmt.Sprintf("util_%s_%d", exporter, ifindex),
		Title: fmt.Sprintf(
			"Interface %s on %s at %d%% utilization %s (%s of %s)",
			label, exporter, u.pct, utilDirectionText(u.direction), fmtBitsPerSec(u.bps), fmtBitsPerSec(u.speedBps),
		),
		Body: fmt.Sprintf(
			"Trailing utilization is %d%% inbound (%s) and %d%% outbound (%s) on a link rated at %s, "+
				"each direction judged against the full speed. The busier one exceeds the threshold (%s). "+
				"Investigate top talkers or check for unexpected traffic.",
			u.inPct, fmtBitsPerSec(u.inBps), u.outPct, fmtBitsPerSec(u.outBps), fmtBitsPerSec(u.speedBps), thresholds,
		),
		Severity: u.severity,
		Labels: map[string]string{
			"exporter":     exporter,
			"ifindex":      fmt.Sprintf("%d", ifindex),
			"if_descr":     ifDescr,
			"direction":    u.direction,
			"bps":          fmt.Sprintf("%d", u.bps),
			"pct":          fmt.Sprintf("%d", u.pct),
			"in_bps":       fmt.Sprintf("%d", u.inBps),
			"out_bps":      fmt.Sprintf("%d", u.outBps),
			"in_pct":       fmt.Sprintf("%d", u.inPct),
			"out_pct":      fmt.Sprintf("%d", u.outPct),
			"if_speed_bps": fmt.Sprintf("%d", u.speedBps),
		},
	}
}

/* ----------------------------- InterfaceErrorsRate ----------------------------- */

// InterfaceErrorsRate fires when the per-minute rate of
// in_errors+out_errors+in_discards+out_discards over the trailing
// WindowSeconds exceeds ErrorsPerMin. Counter-sample driven; a noisy
// interface generates a single sustained alert that auto-closes when
// the rate drops.
//
// The counters are read as InterfaceUtilizationHigh reads them
// (store.CounterWindowSQL, store.TrailingCounterWindow: the rollup for a
// window of 5 minutes or more once the backfill covers it, else the
// samples): the step from the first to the last sample, per minute of
// the longer of the window and the time between the two. Any of the
// four counters going back (a reset or a wrap) skips the interface.
// Hidden senders (store.SQLHiddenExporters) are left out.
type InterfaceErrorsRate struct {
	WindowSeconds int
	ErrorsPerMin  int
}

func (InterfaceErrorsRate) ID() string              { return "interface_errors_rate" }
func (InterfaceErrorsRate) Severity() string        { return SeverityWarning }
func (InterfaceErrorsRate) DefaultSeverity() string { return SeverityWarning }

// DefaultClass: see alertclass for which templates are anomalies.
func (r InterfaceErrorsRate) DefaultClass() string { return alertclass.Default(r.ID()) }

func (InterfaceErrorsRate) Runbook() string {
	return "Fires when an interface's combined error+discard rate exceeds the threshold. " +
		"Common causes: duplex mismatch, faulty optic, oversubscribed buffer, or a misconfigured " +
		"QoS policy dropping legitimate traffic. Cross-check if_in_errors / if_out_errors trend " +
		"in the Devices view."
}
func (r InterfaceErrorsRate) DefaultParams() map[string]any {
	return map[string]any{"window_seconds": r.WindowSeconds, "errors_per_min": r.ErrorsPerMin}
}

func (r InterfaceErrorsRate) Evaluate(ctx context.Context, conn driver.Conn) ([]Violation, error) {
	return r.EvaluateScoped(ctx, conn, ScopeSelector{}, r.DefaultParams())
}

func (r InterfaceErrorsRate) EvaluateScoped(ctx context.Context, conn driver.Conn, scope ScopeSelector, params map[string]any) ([]Violation, error) {
	return r.evaluateAt(ctx, conn, scope, params, time.Now())
}

// evaluateAt is EvaluateScoped with the window ending at now.
func (r InterfaceErrorsRate) evaluateAt(ctx context.Context, conn driver.Conn, scope ScopeSelector, params map[string]any, now time.Time) ([]Violation, error) {
	window := windowParam(params, r.WindowSeconds)
	cw, err := store.TrailingCounterWindow(ctx, conn, now, time.Duration(window)*time.Second)
	if err != nil {
		return nil, fmt.Errorf("interface_errors_rate: %w", err)
	}
	return r.evaluateWindow(ctx, conn, scope, params, cw)
}

// errorsRateQuery is the rule's query over the counter window cw. It
// binds the window in milliseconds, cw's own argument, the scope
// arguments twice (counters, then the name) and errors_per_min.
func errorsRateQuery(cw store.CounterWindow, scopeFrag string) string {
	return `
SELECT
    IPv6NumToString(c.exporter) AS exporter_ip,
    c.ifindex,
    iface.if_descr,
    c.errs,
    c.span_ms,
    intDiv(c.errs * 60000, c.span_ms) AS per_min
FROM (
    SELECT
        exporter,
        ifindex,
        greatest(toInt64(?), date_diff('millisecond', f_ts, l_ts)) AS span_ms,
        toInt64(l_in_errors - f_in_errors)
          + toInt64(l_out_errors - f_out_errors)
          + toInt64(l_in_discards - f_in_discards)
          + toInt64(l_out_discards - f_out_discards) AS errs
    FROM (` + store.CounterWindowSQL(cw, `
      AND exporter NOT IN (`+store.SQLHiddenExporters+`)`+scopeFrag) + `
    )
    -- Any counter that went back (a reset or a wrap): skip the interface.
    WHERE l_in_errors >= f_in_errors
      AND l_out_errors >= f_out_errors
      AND l_in_discards >= f_in_discards
      AND l_out_discards >= f_out_discards
) AS c
LEFT JOIN (
    SELECT
        exporter,
        ifindex,
        argMax(if_descr, polled_at) AS if_descr
    FROM device_snmp_interfaces_latest
    WHERE polled_at >= now() - INTERVAL 7 DAY` + scopeFrag + `
    GROUP BY exporter, ifindex
) AS iface USING (exporter, ifindex)
WHERE c.errs > 0
  AND intDiv(c.errs * 60000, c.span_ms) >= toInt64(?)`
}

// evaluateWindow is the rule over the counter window cw.
func (r InterfaceErrorsRate) evaluateWindow(ctx context.Context, conn driver.Conn, scope ScopeSelector, params map[string]any, cw store.CounterWindow) ([]Violation, error) {
	window := windowParam(params, r.WindowSeconds)
	threshold := paramInt(params, "errors_per_min", r.ErrorsPerMin)
	if threshold <= 0 {
		threshold = 10
	}
	scopeFrag, scopeArgs := scopeWhere("exporter", "ifindex", scope)
	args := []any{int64(window) * 1000}
	args = append(args, store.CounterWindowArgs(cw)...)
	args = append(args, scopeArgs...)
	args = append(args, scopeArgs...)
	args = append(args, int64(threshold))
	rows, err := conn.Query(ctx, errorsRateQuery(cw, scopeFrag), args...)
	if err != nil {
		return nil, fmt.Errorf("interface_errors_rate: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Violation
	for rows.Next() {
		var (
			rawExporter, ifDescr string
			ifindex              uint32
			errs, spanMs, perMin int64
		)
		if err := rows.Scan(&rawExporter, &ifindex, &ifDescr, &errs, &spanMs, &perMin); err != nil {
			return nil, err
		}
		out = append(out, buildErrorsRateViolation(
			unmap4in6(rawExporter), ifindex, ifDescr, nonNegative(errs), nonNegative(perMin),
			int(spanMs/1000), threshold,
		))
	}
	return out, rows.Err()
}

// buildErrorsRateViolation formats a violation. seconds is how long the
// count is over: the window, or the time between the two samples when
// that is longer (a window that starts on a minute).
func buildErrorsRateViolation(
	exporter string, ifindex uint32, ifDescr string,
	totalErrs, perMin uint64, seconds, thresholdPerMin int,
) Violation {
	label := ifDescr
	if label == "" {
		label = fmt.Sprintf("ifindex %d", ifindex)
	}
	scope := fmt.Sprintf("%s · %s", exporter, label)
	return Violation{
		Scope:    scope,
		GroupKey: fmt.Sprintf("errs_%s_%d", exporter, ifindex),
		Title: fmt.Sprintf(
			"Interface %s on %s: %d errors+discards/min (%d total in last %ds)",
			label, exporter, perMin, totalErrs, seconds,
		),
		Body: fmt.Sprintf(
			"Combined errors+discards rate (%d/min) on %s ifindex %d exceeds the configured "+
				"threshold of %d/min over the last %d seconds. Likely physical-layer or "+
				"congestion issue.",
			perMin, exporter, ifindex, thresholdPerMin, seconds,
		),
		Severity: SeverityWarning,
		Labels: map[string]string{
			"exporter": exporter,
			"ifindex":  fmt.Sprintf("%d", ifindex),
			"if_descr": ifDescr,
			"errors":   fmt.Sprintf("%d", totalErrs),
			"per_min":  fmt.Sprintf("%d", perMin),
		},
	}
}

/* --------------------------- TopTalkerBaselineAnomaly --------------------------- */

// TopTalkerBaselineAnomaly fires when a (src, dst) pair's bytes in the
// current hour exceed Multiplier × its baseline: the average of the
// same hour on the previous days of the same type. A weekday hour is
// compared with that hour on the previous weekdays (Monday to Friday)
// and a weekend hour with that hour on the previous weekend days, so a
// Monday morning is not judged against a baseline that Saturday and
// Sunday dragged down, nor a Sunday against working days. Days and
// hours are the site's (Settings → General → timezone, see
// readBaselineSite); baselineWindows picks the hours, and only those
// wholly inside flow retention are read (retainedBaselineWindows).
//
// The baseline looks back 7 calendar days, which always holds exactly 5
// weekdays and 2 weekend days. A pair is judged only once it was seen
// at this hour on MinBaselineWeekdays of the 5 (default 5: one working
// week) or MinBaselineWeekendDays of the 2 (default 2), each capped to
// the hours inside flow retention: at the default 7 days the week-old
// hour is out of reach, so it is 4 weekdays or 1 weekend day. Until then it
// has no baseline, however large it is: a pair seen on one earlier day
// would alert whenever it moved more the next time. MinBaselineBytes
// guards against the "everything looks anomalous because the baseline
// is near zero" failure mode on quiet exporters.
//
// Pairs are judged across every exporter. Each violation is then given
// the exporter that reported most of the pair in the current hour, as
// its "exporter" label (see baselineTopExporters), so an anomaly can be
// found from a device. The label can name another exporter on a later
// evaluation; scope and group key never include it.
type TopTalkerBaselineAnomaly struct {
	Multiplier             float64
	MinBaselineBytes       uint64
	MinBaselineWeekdays    int
	MinBaselineWeekendDays int
}

// The minimums used when a parameter is unset (zero), which includes
// every rule instance saved before the parameters existed. Each is also
// the most the 7-day lookback can hold of its day type, and the bound
// a larger value is held to.
//
// min_baseline_days, the parameter these replaced, counted days of
// either type out of the previous 7. It is still accepted, so an
// instance or a client that carries it is not refused, but it is not
// read: a count of mixed days has no meaning once weekdays and weekend
// days are judged apart, and the value instances carry is the old
// default 3 (written into every instance created while it was the
// template default), which would hold them below a working week without
// anyone having chosen that. Its only other effect was to let an
// operator judge a pair on fewer days; min_baseline_weekdays and
// min_baseline_weekend_days do that now.
const (
	defaultMinBaselineWeekdays    = 5
	defaultMinBaselineWeekendDays = 2
)

func (TopTalkerBaselineAnomaly) ID() string              { return "top_talker_baseline_anomaly" }
func (TopTalkerBaselineAnomaly) Severity() string        { return SeverityWarning }
func (TopTalkerBaselineAnomaly) DefaultSeverity() string { return SeverityWarning }

// DefaultClass: see alertclass for which templates are anomalies.
func (r TopTalkerBaselineAnomaly) DefaultClass() string { return alertclass.Default(r.ID()) }

// MinInterval: the query reads raw flows from up to 6 hours spread over
// the last 7 days and its baseline has hour granularity, so evaluating
// it every 10 s tick kept ClickHouse busy for no extra signal. 10
// minutes bounds detection latency well inside the hour it measures.
func (TopTalkerBaselineAnomaly) MinInterval() time.Duration { return 10 * time.Minute }
func (TopTalkerBaselineAnomaly) Runbook() string {
	return "Fires when a (src,dst) pair's bytes in the current hour are more than the configured " +
		"multiplier of its baseline: the average of the same hour on the previous days of the same " +
		"type in the last 7 days, weekdays (Mon–Fri) for a weekday hour and Saturday and Sunday for " +
		"a weekend hour, in the site timezone (Settings → General). A pair is judged only once it " +
		"was seen at this hour on min_baseline_weekdays of the 5 previous weekdays (default 5, one " +
		"working week) or min_baseline_weekend_days of the 2 previous weekend days (default 2). " +
		"Only hours wholly inside flow retention count, and the minimums are capped to them: a " +
		"full working week needs flow retention of 8 days or more; at 7 days the oldest weekday " +
		"is out of reach and the rule judges on 4 (and on 1 weekend day). " +
		"Investigate the destination — could be a backup window shifting, replication topology " +
		"change, or data exfiltration. Tune min_baseline_bytes upward if quiet exporters dominate " +
		"the anomaly list."
}
func (r TopTalkerBaselineAnomaly) DefaultParams() map[string]any {
	return map[string]any{
		"multiplier":                r.Multiplier,
		"min_baseline_bytes":        r.MinBaselineBytes,
		"min_baseline_weekdays":     clampBaselineMin(r.MinBaselineWeekdays, defaultMinBaselineWeekdays),
		"min_baseline_weekend_days": clampBaselineMin(r.MinBaselineWeekendDays, defaultMinBaselineWeekendDays),
	}
}

// clampBaselineMin holds a minimum to 1..most, with most (every day of
// that type in the lookback) for an unset or out-of-range value.
func clampBaselineMin(n, most int) int {
	if n <= 0 || n > most {
		return most
	}
	return n
}

func (r TopTalkerBaselineAnomaly) Evaluate(ctx context.Context, conn driver.Conn) ([]Violation, error) {
	return r.EvaluateScoped(ctx, conn, ScopeSelector{}, r.DefaultParams())
}

func (r TopTalkerBaselineAnomaly) EvaluateScoped(ctx context.Context, conn driver.Conn, _ ScopeSelector, params map[string]any) ([]Violation, error) {
	return r.evaluateAt(ctx, conn, params, time.Now())
}

// evaluateAt is EvaluateScoped at the instant now, which picks the
// current hour and the baseline hours. Tests pass a fixed instant so
// the day of the week is theirs to choose.
func (r TopTalkerBaselineAnomaly) evaluateAt(ctx context.Context, conn driver.Conn, params map[string]any, now time.Time) ([]Violation, error) {
	mult := paramFloat64(params, "multiplier", r.Multiplier)
	if mult < 1.0 {
		mult = 3.0
	}
	minBaseline := paramUint64(params, "min_baseline_bytes", r.MinBaselineBytes)
	if minBaseline == 0 {
		minBaseline = 1_000_000_000 // 1 GB
	}
	site, err := readBaselineSite(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("top_talker_baseline_anomaly: %w", err)
	}
	current, baseline, weekend := baselineWindows(now, site.loc)
	baseline = retainedBaselineWindows(baseline, now, site.retentionDays)
	minDays := clampBaselineMin(paramInt(params, "min_baseline_weekdays", r.MinBaselineWeekdays), defaultMinBaselineWeekdays)
	if weekend {
		minDays = clampBaselineMin(paramInt(params, "min_baseline_weekend_days", r.MinBaselineWeekendDays), defaultMinBaselineWeekendDays)
	}
	if len(baseline) == 0 {
		// No baseline hour is inside flow retention (retention of a day
		// or two) or existed (a daylight-saving gap): nothing to judge.
		return nil, nil
	}
	// The minimum is capped to the hours there are: at the default
	// 7-day retention the week-old hour is out of reach, and a weekday
	// is judged on its 4 previous weekdays, all of them required.
	minDays = capBaselineMin(minDays, len(baseline))
	// Compare the current hour's per-pair bytes with the average bytes
	// per (src,dst) in the baseline hours. Restricting to the same hour
	// captures diurnal patterns (e.g. nightly backups) and to the same
	// day type the weekly one. We deliberately keep this expression
	// simple — a more sophisticated baseline (median, stddev,
	// exporter-scoped) is a follow-up.
	//
	// Implementation: the inner query sums bytes per (src, dst, slot),
	// where slot is how many days back the hour is (0 for the current
	// hour); the outer one splits the slots into "this hour" and
	// "baseline". avg() over baseline rows yields one number per pair
	// however many of its days are present, and count() is how many.
	//
	// Only the current hour and the baseline hours can change the
	// result, so the inner WHERE reads just those, as ranges on
	// observed itself so the primary key and the daily partitions skip
	// the rest (reading the whole week instead was 650M rows in 41 s
	// against 29M in 2.6 s on the test box, for 8 hours). The hours
	// are site-local hours computed here, each one hour long, bound as
	// UTC instants.
	//
	// sFlow rows written before migration 000026 hold one sampled
	// packet each, not the traffic it stood for (sampling_rate = 0).
	// Against a baseline built from them, correctly scaled traffic
	// looks like a spike of the sampling rate. Any hour of a pair that
	// holds such a row is left out whole — the baseline hours, and the
	// current hour too while it still spans the upgrade — so a partly
	// scaled hour is never compared with a fully scaled one. The rows
	// age out of flows with its TTL.
	windows := append([]baselineWindow{current}, baseline...)
	rows, err := conn.Query(ctx, baselineAnomalyQuery(windows), baselineAnomalyArgs(windows, minDays, minBaseline, mult)...)
	if err != nil {
		return nil, fmt.Errorf("top_talker_baseline_anomaly: %w", err)
	}
	var (
		out   []Violation
		pairs []flowPair
	)
	for rows.Next() {
		var (
			rawSrc, rawDst string
			bytesNow       uint64
			baselineAvg    float64
		)
		if err := rows.Scan(&rawSrc, &rawDst, &bytesNow, &baselineAvg); err != nil {
			_ = rows.Close()
			return nil, err
		}
		src := unmap4in6(rawSrc)
		dst := unmap4in6(rawDst)
		pairs = append(pairs, flowPair{src: rawSrc, dst: rawDst})
		out = append(out, buildBaselineAnomalyViolation(src, dst, bytesNow, uint64(baselineAvg), mult))
	}
	err = rows.Err()
	// Closed before the next query rather than deferred, so the two do
	// not hold a connection each.
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	// The pairs are judged across every exporter, so nothing above says
	// where one was seen. Name the device that reported most of it, so
	// the anomaly can be found from that device and counted per device
	// (anomaly_burst). A pair nobody can be named for is still an
	// anomaly: a failed lookup is counted and the violations go out
	// without a device, rather than the whole evaluation failing and
	// the open anomalies being held.
	top, err := baselineTopExporters(ctx, conn, current.start, pairs)
	if err != nil {
		slog.Warn("alerteng: baseline anomaly device lookup failed; anomalies are recorded without a device",
			"rule", r.ID(), "err", err)
		obs.AlertRuleEvalFailuresTotal.WithLabelValues(r.ID()).Inc()
		return out, nil
	}
	labelTopExporters(out, top)
	return out, nil
}

// baselineAnomalyQuery is the rule's query for these windows, the
// current hour first. It binds each window's start and end (Unix
// milliseconds) twice over, once for the slot and once for the WHERE
// (baselineAnomalyArgs), then the minimum day count, the minimum
// baseline bytes and the multiplier.
func baselineAnomalyQuery(windows []baselineWindow) string {
	const (
		from = "fromUnixTimestamp64Milli(toInt64(?), 'UTC')"
		in   = "(observed >= " + from + " AND observed < " + from + ")"
	)
	var where, slot strings.Builder
	for i, w := range windows {
		if i > 0 {
			where.WriteString("\n       OR ")
			slot.WriteString(",\n            ")
		}
		where.WriteString(in)
		fmt.Fprintf(&slot, "%s, %d", in, w.daysBack)
	}
	return `
SELECT
    IPv6NumToString(src_addr) AS src,
    IPv6NumToString(dst_addr) AS dst,
    sumIf(slot_bytes, slot = 0) AS bytes_now,
    avgIf(slot_bytes, slot > 0) AS baseline_avg
FROM (
    SELECT
        src_addr,
        dst_addr,
        toUInt8(multiIf(` + slot.String() + `,
            255)) AS slot,
        sum(bytes) AS slot_bytes
    FROM flows
    WHERE ` + where.String() + `
    GROUP BY src_addr, dst_addr, slot
    HAVING countIf(source = 'sflow.v5' AND sampling_rate = 0) = 0
)
GROUP BY src_addr, dst_addr
HAVING bytes_now > 0
   AND countIf(slot > 0) >= ?
   AND baseline_avg >= ?
   AND toFloat64(bytes_now) >= toFloat64(baseline_avg) * ?
ORDER BY bytes_now DESC
LIMIT 25`
}

// baselineAnomalyArgs binds baselineAnomalyQuery(windows).
func baselineAnomalyArgs(windows []baselineWindow, minDays int, minBaseline uint64, mult float64) []any {
	bounds := make([]any, 0, 2*len(windows))
	for _, w := range windows {
		bounds = append(bounds, w.start.UnixMilli(), w.start.Add(time.Hour).UnixMilli())
	}
	args := make([]any, 0, 2*len(bounds)+3)
	args = append(args, bounds...) // the slot
	args = append(args, bounds...) // the WHERE
	return append(args, uint64(minDays), minBaseline, mult)
}

// flowPair is a source and destination address. Which text form the
// two are in is up to the code that fills it.
type flowPair struct{ src, dst string }

// baselineTopExporters returns, for each of pairs (addresses as
// IPv6NumToString prints them), the exporter that reported the most
// bytes for it in the hour that starts at hourStart, the hour the rule
// judged. The map is keyed by the pair with IPv4-mapped addresses
// written as plain IPv4, like the violations' labels, and holds the
// exporter the same way. A pair with no rows in the hour is not in it.
//
// Only senders that are devices right now are candidates
// (store.SQLHiddenExporters): a pending or ignored sender's flows are
// stored, or were until it was ignored, and it could otherwise be
// named, an address with no device page that the burst rule and the
// device filter leave out. The top reporter among the listed devices
// is named instead; a pair only hidden senders reported is not in the
// map.
//
// The pairs are matched one by one with OR, at most the 25 the rule
// keeps, and only the hour is read.
func baselineTopExporters(ctx context.Context, conn driver.Conn, hourStart time.Time, pairs []flowPair) (map[flowPair]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	args := make([]any, 0, 2+2*len(pairs))
	args = append(args, hourStart.UnixMilli(), hourStart.Add(time.Hour).UnixMilli())
	for _, p := range pairs {
		args = append(args, p.src, p.dst)
	}
	q := `
SELECT
    IPv6NumToString(src_addr) AS src,
    IPv6NumToString(dst_addr) AS dst,
    IPv6NumToString(argMax(exporter, pair_bytes)) AS top_exporter
FROM (
    SELECT src_addr, dst_addr, exporter, sum(bytes) AS pair_bytes
    FROM flows
    WHERE observed >= fromUnixTimestamp64Milli(toInt64(?), 'UTC')
      AND observed <  fromUnixTimestamp64Milli(toInt64(?), 'UTC')
      AND exporter NOT IN (` + store.SQLHiddenExporters + `)
      AND (` + pairsWhere(len(pairs)) + `)
    GROUP BY src_addr, dst_addr, exporter
)
GROUP BY src_addr, dst_addr`
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[flowPair]string, len(pairs))
	for rows.Next() {
		var rawSrc, rawDst, rawExporter string
		if err := rows.Scan(&rawSrc, &rawDst, &rawExporter); err != nil {
			return nil, err
		}
		out[flowPair{src: unmap4in6(rawSrc), dst: unmap4in6(rawDst)}] = unmap4in6(rawExporter)
	}
	return out, rows.Err()
}

// pairsWhere is the condition that matches n (src, dst) pairs, each
// taking two bound addresses in that order.
func pairsWhere(n int) string {
	const one = "(src_addr = toIPv6(?) AND dst_addr = toIPv6(?))"
	return strings.TrimSuffix(strings.Repeat(one+" OR ", n), " OR ")
}

// labelTopExporters writes each violation's device into its "exporter"
// label, the label every per-device rule uses, from top (see
// baselineTopExporters). A violation whose pair is not in top, or is
// there with an empty exporter, is left without the label: such an
// anomaly belongs to no device. Scope and group key are not touched,
// so an anomaly keeps its identity whichever device is named.
func labelTopExporters(violations []Violation, top map[flowPair]string) {
	for i := range violations {
		labels := violations[i].Labels
		exporter := top[flowPair{src: labels["src_addr"], dst: labels["dst_addr"]}]
		if exporter == "" {
			continue
		}
		labels["exporter"] = exporter
	}
}

func buildBaselineAnomalyViolation(src, dst string, bytesNow, baselineBytes uint64, multiplier float64) Violation {
	scope := src + " → " + dst
	ratio := 0.0
	if baselineBytes > 0 {
		ratio = float64(bytesNow) / float64(baselineBytes)
	}
	return Violation{
		Scope:    scope,
		GroupKey: "baseline_" + src + "_" + dst,
		Title: fmt.Sprintf(
			"Baseline anomaly · %s moved %s this hour (%.1f× its same-hour baseline)",
			scope, fmtBytes(bytesNow), ratio,
		),
		Body: fmt.Sprintf(
			"This src→dst pair moved %s in the current hour. Its baseline, the average of the "+
				"same hour on the previous weekdays (or, for a weekend hour, weekend days) of the "+
				"last 7 days, is %s — current traffic is %.1f× that baseline (threshold %.1f×). "+
				"Investigate before treating as malicious.",
			fmtBytes(bytesNow), fmtBytes(baselineBytes), ratio, multiplier,
		),
		Severity: SeverityWarning,
		Labels: map[string]string{
			"src_addr":       src,
			"dst_addr":       dst,
			"bytes_now":      fmt.Sprintf("%d", bytesNow),
			"baseline_bytes": fmt.Sprintf("%d", baselineBytes),
			"ratio":          fmt.Sprintf("%.2f", ratio),
		},
	}
}

/* ----------------------------- helpers ----------------------------- */

// fmtBitsPerSec formats a bits-per-second value using SI multiples
// (Mbps, Gbps, …). Local helper paired with fmtBytes from rules.go.
func fmtBitsPerSec(bps uint64) string {
	const unit = 1000
	if bps < unit {
		return fmt.Sprintf("%d bps", bps)
	}
	div, exp := uint64(unit), 0
	for x := bps / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cbps", float64(bps)/float64(div), "kMGTPE"[exp])
}
