package alerteng

// rules_device.go — chassis-level alert rules driven by SNMP.
//
// These four rules complement the interface-level SNMP rules in
// rules_extra.go. Where those fire on link events (oper-status
// transitions, errors, link saturation), these fire on device events
// (CPU saturation, memory exhaustion, full filesystem, SNMP polling
// failure). All read the snmp service's tables — no new ingest path,
// no new schema.
//
// Source tables:
//   - device_resource_samples (kind = cpu / memory / storage / …)
//   - device_inventory        (poll_status = ok | partial | error)
//
// Shape, mirroring rules_extra.go:
//   - argMax(<col>, polled_at) for the latest per-(exporter, component)
//     reading
//   - WHERE polled_at >= now() - INTERVAL <lookback> SECOND so a long
//     dead device cannot keep firing
//   - HAVING <pct or unreachable predicate>
//
// Severity escalates from warning to critical at ThresholdPct +
// CriticalBumpPct, same single-knob pattern InterfaceUtilizationHigh
// uses. critical_bump_pct 0 keeps them at warning (paramCriticalBump).

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/alertclass"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

/* ----------------------------- DeviceCPUHigh ----------------------------- */

// DeviceCPUHigh fires when the most recent value_percent on a
// (exporter, cpu component) row within LookbackSeconds is at or above
// ThresholdPct. The CPU metric is overloaded across MIBs (cisco-process
// reports a 5-min average, hrmib a 1-min average) — the rule does not
// try to normalize across sources, it just reads what the device gave
// us. The `source` label on the violation lets operators tell which
// MIB drove the alert.
type DeviceCPUHigh struct {
	ThresholdPct    int
	CriticalBumpPct int
	LookbackSeconds int
}

func (DeviceCPUHigh) ID() string              { return "device_cpu_high" }
func (DeviceCPUHigh) Severity() string        { return SeverityWarning }
func (DeviceCPUHigh) DefaultSeverity() string { return SeverityWarning }

// DefaultClass: see alertclass for which templates are anomalies.
func (r DeviceCPUHigh) DefaultClass() string { return alertclass.Default(r.ID()) }

func (DeviceCPUHigh) Runbook() string {
	return "Fires when an SNMP-polled CPU is at or above the configured percentage of its " +
		"capacity. Common causes: runaway management process, hot path through the data " +
		"plane, control-plane policer event. Cross-check the Devices summary for the CPU " +
		"sparkline and inspect the `source` label to see which MIB drove the reading. " +
		"It is critical at threshold_pct + critical_bump_pct; critical_bump_pct 0 keeps it at warning."
}
func (r DeviceCPUHigh) DefaultParams() map[string]any {
	return map[string]any{
		"threshold_pct":     r.ThresholdPct,
		"critical_bump_pct": r.CriticalBumpPct,
		"lookback_seconds":  r.LookbackSeconds,
	}
}

func (r DeviceCPUHigh) Evaluate(ctx context.Context, conn driver.Conn) ([]Violation, error) {
	return r.EvaluateScoped(ctx, conn, ScopeSelector{}, r.DefaultParams())
}

func (r DeviceCPUHigh) EvaluateScoped(ctx context.Context, conn driver.Conn, scope ScopeSelector, params map[string]any) ([]Violation, error) {
	threshold := paramInt(params, "threshold_pct", r.ThresholdPct)
	if threshold <= 0 {
		threshold = 80
	}
	critAt := criticalAt(params, threshold, r.CriticalBumpPct, 15)
	lookback := paramInt(params, "lookback_seconds", r.LookbackSeconds)
	if lookback <= 0 {
		lookback = 1800
	}
	rows, err := queryResourcePct(ctx, conn, "cpu", lookback, threshold, scope)
	if err != nil {
		return nil, fmt.Errorf("device_cpu_high: %w", err)
	}
	out := make([]Violation, 0, len(rows))
	for _, row := range rows {
		out = append(out, buildResourceHighViolation(
			"CPU", "cpu_", row, threshold, critAt,
		))
	}
	return out, nil
}

/* ----------------------------- DeviceMemoryHigh ----------------------------- */

// DeviceMemoryHigh fires when a memory pool's used/total ratio (or
// reported value_percent when the bytes columns are zero) crosses
// ThresholdPct on its latest reading. Pool granularity is the device's
// — Cisco gear typically exposes "Processor" / "I/O" pools separately,
// hrmib lumps everything as one "Physical memory" row. Either way we
// alert per-component so a tight I/O pool doesn't bury a healthy
// Processor pool.
type DeviceMemoryHigh struct {
	ThresholdPct    int
	CriticalBumpPct int
	LookbackSeconds int
}

func (DeviceMemoryHigh) ID() string              { return "device_memory_high" }
func (DeviceMemoryHigh) Severity() string        { return SeverityWarning }
func (DeviceMemoryHigh) DefaultSeverity() string { return SeverityWarning }

// DefaultClass: see alertclass for which templates are anomalies.
func (r DeviceMemoryHigh) DefaultClass() string { return alertclass.Default(r.ID()) }

func (DeviceMemoryHigh) Runbook() string {
	return "Fires when an SNMP-polled memory pool is at or above the configured percentage " +
		"of its capacity. Percent is computed from value_bytes / max_bytes when both are " +
		"present; otherwise the device's reported value_percent is used. A device that " +
		"reports \"RAM (Unavailable)\" (Arista EOS) is judged on that row alone: its plain " +
		"\"RAM\" row counts the page cache as used and is ignored, as are buffers and cache. " +
		"Common causes: memory leak in a daemon, stuck buffer queue, under-provisioned device. " +
		"It is critical at threshold_pct + critical_bump_pct; critical_bump_pct 0 keeps it at warning."
}
func (r DeviceMemoryHigh) DefaultParams() map[string]any {
	return map[string]any{
		"threshold_pct":     r.ThresholdPct,
		"critical_bump_pct": r.CriticalBumpPct,
		"lookback_seconds":  r.LookbackSeconds,
	}
}

func (r DeviceMemoryHigh) Evaluate(ctx context.Context, conn driver.Conn) ([]Violation, error) {
	return r.EvaluateScoped(ctx, conn, ScopeSelector{}, r.DefaultParams())
}

func (r DeviceMemoryHigh) EvaluateScoped(ctx context.Context, conn driver.Conn, scope ScopeSelector, params map[string]any) ([]Violation, error) {
	threshold := paramInt(params, "threshold_pct", r.ThresholdPct)
	if threshold <= 0 {
		threshold = 85
	}
	critAt := criticalAt(params, threshold, r.CriticalBumpPct, 10)
	lookback := paramInt(params, "lookback_seconds", r.LookbackSeconds)
	if lookback <= 0 {
		lookback = 1800
	}
	// Every memory row is read (threshold 0) because which rows count
	// depends on their siblings: see memoryPressureRows.
	rows, err := queryResourcePct(ctx, conn, "memory", lookback, 0, scope)
	if err != nil {
		return nil, fmt.Errorf("device_memory_high: %w", err)
	}
	rows = memoryPressureRows(rows)
	out := make([]Violation, 0, len(rows))
	for _, row := range rows {
		if row.pct < threshold {
			continue
		}
		out = append(out, buildResourceHighViolation(
			"Memory", "mem_", row, threshold, critAt,
		))
	}
	return out, nil
}

// Memory rows a Linux-based device (Arista EOS) reports beside its
// plain "RAM" row. "RAM" there counts the page cache and buffers as
// used, so it sits near 100% on a healthy switch; "RAM (Unavailable)"
// is the kernel's own figure for memory that cannot be handed out.
const (
	memComponentRAM         = "RAM"
	memComponentBuffers     = "RAM (Buffers)"
	memComponentCache       = "RAM (Cache)"
	memComponentUnavailable = "RAM (Unavailable)"
)

// memoryPressureRows keeps the memory rows that say how short of
// memory a device is. Buffers and cache are reclaimable and never
// count. "RAM" is dropped for a device that also reports
// "RAM (Unavailable)", which is then the row the rule judges. Devices
// that report neither (Cisco pools, a single "Physical memory" row)
// pass through unchanged.
func memoryPressureRows(rows []resourceRow) []resourceRow {
	hasUnavailable := map[string]bool{}
	for _, r := range rows {
		if r.component == memComponentUnavailable {
			hasUnavailable[r.exporter] = true
		}
	}
	out := make([]resourceRow, 0, len(rows))
	for _, r := range rows {
		switch r.component {
		case memComponentBuffers, memComponentCache:
			continue
		case memComponentRAM:
			if hasUnavailable[r.exporter] {
				continue
			}
		}
		out = append(out, r)
	}
	return out
}

/* ----------------------------- DeviceStorageHigh ----------------------------- */

// DeviceStorageHigh fires per-filesystem when used bytes cross the
// percentage threshold of total bytes. Storage moves slowly, so the
// default LookbackSeconds is longer than the CPU/memory rules — there
// is no need to react in the same window as a CPU spike.
type DeviceStorageHigh struct {
	ThresholdPct    int
	CriticalBumpPct int
	LookbackSeconds int
}

func (DeviceStorageHigh) ID() string              { return "device_storage_high" }
func (DeviceStorageHigh) Severity() string        { return SeverityWarning }
func (DeviceStorageHigh) DefaultSeverity() string { return SeverityWarning }

// DefaultClass: see alertclass for which templates are anomalies.
func (r DeviceStorageHigh) DefaultClass() string { return alertclass.Default(r.ID()) }

func (DeviceStorageHigh) Runbook() string {
	return "Fires when a filesystem on a polled device crosses the configured percentage " +
		"of its capacity. On network gear this is typically bootflash, flash, or harddisk; " +
		"on Linux/BSD targets it is each mounted filesystem from hrStorageTable. Common " +
		"causes: log directory growth, accumulated crashinfo, retained images from a " +
		"prior upgrade. " +
		"It is critical at threshold_pct + critical_bump_pct; critical_bump_pct 0 keeps it at warning."
}
func (r DeviceStorageHigh) DefaultParams() map[string]any {
	return map[string]any{
		"threshold_pct":     r.ThresholdPct,
		"critical_bump_pct": r.CriticalBumpPct,
		"lookback_seconds":  r.LookbackSeconds,
	}
}

func (r DeviceStorageHigh) Evaluate(ctx context.Context, conn driver.Conn) ([]Violation, error) {
	return r.EvaluateScoped(ctx, conn, ScopeSelector{}, r.DefaultParams())
}

func (r DeviceStorageHigh) EvaluateScoped(ctx context.Context, conn driver.Conn, scope ScopeSelector, params map[string]any) ([]Violation, error) {
	threshold := paramInt(params, "threshold_pct", r.ThresholdPct)
	if threshold <= 0 {
		threshold = 85
	}
	critAt := criticalAt(params, threshold, r.CriticalBumpPct, 10)
	lookback := paramInt(params, "lookback_seconds", r.LookbackSeconds)
	if lookback <= 0 {
		lookback = 3600
	}
	rows, err := queryResourcePct(ctx, conn, "storage", lookback, threshold, scope)
	if err != nil {
		return nil, fmt.Errorf("device_storage_high: %w", err)
	}
	out := make([]Violation, 0, len(rows))
	for _, row := range rows {
		out = append(out, buildResourceHighViolation(
			"Storage", "stor_", row, threshold, critAt,
		))
	}
	return out, nil
}

/* ----------------------------- DeviceUnreachable ----------------------------- */

// DeviceUnreachable fires for exporters that the snmp scheduler has
// either walked unsuccessfully (latest poll_status = "error") or has
// not walked at all within their staleness. LookbackHours bounds the
// universe: an exporter that has not been walked in the lookback
// window drops out entirely (we don't want to alert forever on a
// decommissioned device), and its alert closes. VISION.md §6 lists
// "device unreachable" alongside gNMI subscription drops; this rule is
// the SNMP-only slice and will pair with a gNMI signal once that ingest
// path exists.
//
// A device's staleness is max(StaleSeconds, 3 × its walk interval).
// The walk interval is its SNMP binding's interval_sec (the newest
// binding row, as the scheduler and store.QueryDevices read it), or,
// with no binding or an interval of 0, DefaultWalkInterval: the snmp
// service's FLOWSCOPE_SNMP_INTERVAL, which cmd/alert reads too. Three
// intervals leave room for the scheduler's dispatch tick (an interval
// / 6) and a queue behind it, so a device walked hourly is not called
// unreachable 45 minutes after its last walk. A device whose staleness
// reaches LookbackHours can never fire, since it leaves the lookback
// first.
type DeviceUnreachable struct {
	StaleSeconds  int
	LookbackHours int
	// DefaultWalkInterval is the snmp service's default walk interval;
	// zero means defaultSNMPWalkInterval. Not a parameter: it is the
	// deployment's, set with TemplateRegistry.WithSNMPWalkInterval.
	DefaultWalkInterval time.Duration
}

// defaultSNMPWalkInterval is FLOWSCOPE_SNMP_INTERVAL's default in
// cmd/snmp, used when DeviceUnreachable is not told the interval.
const defaultSNMPWalkInterval = 15 * time.Minute

// unreachableIntervals is how many walk intervals a device may go
// without a walk before it is unreachable.
const unreachableIntervals = 3

func (DeviceUnreachable) ID() string              { return "device_unreachable" }
func (DeviceUnreachable) Severity() string        { return SeverityCritical }
func (DeviceUnreachable) DefaultSeverity() string { return SeverityCritical }

// DefaultClass: see alertclass for which templates are anomalies.
func (r DeviceUnreachable) DefaultClass() string { return alertclass.Default(r.ID()) }

func (DeviceUnreachable) Runbook() string {
	return "Fires when SNMP polling for a previously-seen device is failing or has gone " +
		"silent: no walk for stale_seconds (default 2700) or three of the device's walk " +
		"intervals, whichever is longer (the interval of its SNMP credential binding, else the " +
		"snmp service's default FLOWSCOPE_SNMP_INTERVAL). Common causes: device powered off, " +
		"ACL or firewall change blocking 161/udp, SNMP daemon crashed, or v3 credentials " +
		"rotated server-side without updating the FlowScope binding. A device not walked for " +
		"lookback_hours (default 24) is dropped and its alert closes. The Devices view shows " +
		"the most recent walk's timestamp and poll_status."
}
func (r DeviceUnreachable) DefaultParams() map[string]any {
	return map[string]any{"stale_seconds": r.StaleSeconds, "lookback_hours": r.LookbackHours}
}

// WithSNMPWalkInterval returns a copy of reg whose device_unreachable
// template knows the snmp service's default walk interval d
// (FLOWSCOPE_SNMP_INTERVAL). Other templates are unchanged.
func (reg TemplateRegistry) WithSNMPWalkInterval(d time.Duration) TemplateRegistry {
	out := make(TemplateRegistry, len(reg))
	for id, t := range reg {
		if du, ok := t.(DeviceUnreachable); ok {
			du.DefaultWalkInterval = d
			t = du
		}
		out[id] = t
	}
	return out
}

func (r DeviceUnreachable) Evaluate(ctx context.Context, conn driver.Conn) ([]Violation, error) {
	return r.EvaluateScoped(ctx, conn, ScopeSelector{}, r.DefaultParams())
}

// deviceUnreachableQuery is the rule's query. It binds lookback_hours,
// the scope arguments, stale_seconds and the default walk interval in
// seconds.
//
// A hidden sender (store.SQLHiddenExporters) is skipped: forgetting or
// ignoring it, or leaving it pending approval, is what stopped its
// walks, so its inventory going stale is the operator's doing, not an
// outage.
//
// cred reads only the exporter, interval_sec and updated_at columns of
// snmp_credentials: never a secret. An exporter with no binding gets
// a_interval_sec 0 (LEFT JOIN default; ifNull covers join_use_nulls).
func deviceUnreachableQuery(scopeFrag string) string {
	return `
SELECT
    inv.exporter_ip                     AS a_exporter_ip,
    inv.status                          AS a_status,
    inv.sys_name                        AS a_sys_name,
    inv.latest                          AS a_latest,
    greatest(toUInt64(?), ` + fmt.Sprint(unreachableIntervals) + ` * toUInt64(if(ifNull(cred.a_interval_sec, toUInt32(0)) > 0,
                                 ifNull(cred.a_interval_sec, toUInt32(0)), toUInt32(?)))) AS a_stale_sec,
    toInt64(dateDiff('second', inv.latest, now())) AS a_age_sec
FROM (
    SELECT exporter,
           IPv6NumToString(exporter)      AS exporter_ip,
           argMax(poll_status, polled_at) AS status,
           argMax(sys_name, polled_at)    AS sys_name,
           max(polled_at)                 AS latest
    FROM device_inventory
    WHERE polled_at >= now() - INTERVAL ? HOUR
      AND exporter NOT IN (` + store.SQLHiddenExporters + `)` + scopeFrag + `
    GROUP BY exporter
) AS inv
LEFT JOIN (
    SELECT exporter, argMax(interval_sec, updated_at) AS a_interval_sec
    FROM snmp_credentials
    GROUP BY exporter
) AS cred ON inv.exporter = cred.exporter
WHERE (a_status = 'error' AND a_age_sec <= a_stale_sec)
   OR a_age_sec > a_stale_sec`
}

func (r DeviceUnreachable) EvaluateScoped(ctx context.Context, conn driver.Conn, scope ScopeSelector, params map[string]any) ([]Violation, error) {
	stale := paramInt(params, "stale_seconds", r.StaleSeconds)
	if stale <= 0 {
		stale = 2700
	}
	lookbackHours := paramInt(params, "lookback_hours", r.LookbackHours)
	if lookbackHours <= 0 {
		lookbackHours = 24
	}
	interval := r.DefaultWalkInterval
	if interval <= 0 {
		interval = defaultSNMPWalkInterval
	}
	intervalSec := uint64(interval / time.Second)
	if intervalSec == 0 {
		intervalSec = 1
	}
	scopeFrag, scopeArgs := scopeWhere("exporter", "", scope)
	// The bound order follows the text: stale_seconds and the default
	// interval in the outer SELECT, then the lookback and the scope.
	args := []any{uint64(stale), intervalSec, uint64(lookbackHours)}
	args = append(args, scopeArgs...)
	rows, err := conn.Query(ctx, deviceUnreachableQuery(scopeFrag), args...)
	if err != nil {
		return nil, fmt.Errorf("device_unreachable: %w", err)
	}
	defer rows.Close()
	var out []Violation
	for rows.Next() {
		var (
			rawExporter, status, sysName string
			latest                       time.Time // DateTime64; scanned to keep the column order
			staleSec                     uint64
			age                          int64
		)
		if err := rows.Scan(&rawExporter, &status, &sysName, &latest, &staleSec, &age); err != nil {
			return nil, err
		}
		exporter := unmap4in6(rawExporter)
		ageSec := uint64(0)
		if age > 0 {
			ageSec = uint64(age)
		}
		out = append(out, buildUnreachableViolation(exporter, sysName, status, ageSec, int(staleSec)))
	}
	return out, rows.Err()
}

/* ----------------------------- shared plumbing ----------------------------- */

// criticalAt is the percentage at which a percent rule escalates to
// critical: threshold plus critical_bump_pct (paramCriticalBump, with
// fallback the rule's own CriticalBumpPct and def the template
// default), or 0 when critical_bump_pct is an explicit 0 and the rule
// never escalates.
func criticalAt(params map[string]any, threshold, fallback, def int) int {
	bump, escalate := paramCriticalBump(params, fallback, def)
	if !escalate {
		return 0
	}
	return threshold + bump
}

// resourceRow bundles the columns the three percent-threshold rules
// share. Pulled out so the SQL lives in one place; the Evaluate methods
// only differ by kind / threshold / lookback / violation copy.
type resourceRow struct {
	exporter   string
	component  string
	source     string
	pct        int
	bytesUsed  uint64
	bytesTotal uint64
}

// queryResourcePct returns the latest argMax reading per (exporter,
// component) for `kind`, then filters down to rows whose normalized
// percent is at or above `thresholdPct`. Percent is bytes_used /
// bytes_total when both are non-zero (memory / storage), otherwise the
// device-reported value_percent (cpu, or the bytes-less subset of
// memory/storage rows).
//
// scope filters the inner aggregation by exporter when set. Component-
// level filtering (alerting on one specific filesystem on one device)
// is not yet exposed via the scope selector — components are
// device-specific strings and a label-based scope (phase 3) is the
// right place to expose that.
func queryResourcePct(
	ctx context.Context, conn driver.Conn,
	kind string, lookbackSeconds, thresholdPct int, scope ScopeSelector,
) ([]resourceRow, error) {
	scopeFrag, scopeArgs := scopeWhere("exporter", "", scope)
	q := `
SELECT
    exporter_ip, component, source, bytes_used, bytes_total, pct
FROM (
    SELECT
        IPv6NumToString(exporter)        AS exporter_ip,
        component,
        argMax(value_bytes, polled_at)   AS bytes_used,
        argMax(max_bytes, polled_at)     AS bytes_total,
        argMax(value_percent, polled_at) AS pct_raw,
        argMax(source, polled_at)        AS source,
        toUInt32(if(argMax(max_bytes, polled_at) > 0,
                    toFloat64(argMax(value_bytes, polled_at)) * 100
                        / toFloat64(argMax(max_bytes, polled_at)),
                    argMax(value_percent, polled_at))) AS pct
    FROM device_resource_samples
    WHERE kind = ? AND polled_at >= now() - INTERVAL ? SECOND` + scopeFrag + `
    GROUP BY exporter, component
) AS s
WHERE pct >= ?`
	args := []any{kind, uint64(lookbackSeconds)}
	args = append(args, scopeArgs...)
	args = append(args, uint64(thresholdPct))
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []resourceRow
	for rows.Next() {
		var (
			rawExporter, component, source string
			bytesUsed, bytesTotal          uint64
			pct                            uint32
		)
		if err := rows.Scan(&rawExporter, &component, &source, &bytesUsed, &bytesTotal, &pct); err != nil {
			return nil, err
		}
		out = append(out, resourceRow{
			exporter:   unmap4in6(rawExporter),
			component:  component,
			source:     source,
			pct:        int(pct),
			bytesUsed:  bytesUsed,
			bytesTotal: bytesTotal,
		})
	}
	return out, rows.Err()
}

// buildResourceHighViolation is the pure-function violation formatter
// the three percent rules share. groupKeyPrefix is the dedup-key
// namespace ("cpu_", "mem_", "stor_") so that simultaneous CPU + memory
// breaches on the same (exporter, component) become two distinct
// alerts rather than collapsing onto one. critAt is the percentage at
// which the violation is critical; 0 means it never is (criticalAt).
func buildResourceHighViolation(
	kindLabel, groupKeyPrefix string,
	row resourceRow, warnAt, critAt int,
) Violation {
	component := row.component
	if component == "" {
		component = "default"
	}
	severity := SeverityWarning
	if critAt > 0 && row.pct >= critAt {
		severity = SeverityCritical
	}
	scope := fmt.Sprintf("%s · %s", row.exporter, component)
	title := fmt.Sprintf("%s at %d%% on %s · %s", kindLabel, row.pct, row.exporter, component)
	limits := fmt.Sprintf("threshold %d%% warning / %d%% critical", warnAt, critAt)
	if critAt <= 0 {
		limits = fmt.Sprintf("threshold %d%% warning; no critical escalation", warnAt)
	}
	body := fmt.Sprintf(
		"%s utilization on %s component %q is %d%% (%s). ",
		kindLabel, row.exporter, component, row.pct, limits,
	)
	if row.bytesTotal > 0 {
		body += fmt.Sprintf("Bytes used: %s of %s. ", fmtBytes(row.bytesUsed), fmtBytes(row.bytesTotal))
	}
	if row.source != "" {
		body += fmt.Sprintf("Source: %s.", row.source)
	}
	labels := map[string]string{
		"exporter":  row.exporter,
		"component": row.component,
		"pct":       fmt.Sprintf("%d", row.pct),
		"source":    row.source,
	}
	if row.bytesTotal > 0 {
		labels["bytes_used"] = fmt.Sprintf("%d", row.bytesUsed)
		labels["bytes_total"] = fmt.Sprintf("%d", row.bytesTotal)
	}
	return Violation{
		Scope:    scope,
		GroupKey: groupKeyPrefix + row.exporter + "_" + row.component,
		Title:    title,
		Body:     body,
		Severity: severity,
		Labels:   labels,
	}
}

// buildUnreachableViolation formats the device_unreachable violation.
// The reason string distinguishes "poll has been failing" from "we
// haven't even attempted a recent walk" — operators investigate those
// two cases very differently.
func buildUnreachableViolation(exporter, sysName, status string, ageSec uint64, staleAt int) Violation {
	label := exporter
	if sysName != "" {
		label = fmt.Sprintf("%s (%s)", sysName, exporter)
	}
	reason := "SNMP poll failing"
	if status != "error" {
		reason = fmt.Sprintf("no successful walk in %ds", ageSec)
	}
	return Violation{
		Scope:    exporter,
		GroupKey: "unreachable_" + exporter,
		Title:    fmt.Sprintf("Device %s unreachable: %s", label, reason),
		Body: fmt.Sprintf(
			"FlowScope has not collected a successful SNMP walk from %s recently. Last "+
				"successful walk was %ds ago; its stale threshold is %ds (stale_seconds, or three of its walk intervals if longer). "+
				"Most recent poll_status: %q. Check the device's reachability, the SNMP "+
				"daemon, and the credential binding in Settings → SNMP.",
			label, ageSec, staleAt, status,
		),
		Severity: SeverityCritical,
		Labels: map[string]string{
			"exporter":  exporter,
			"sys_name":  sysName,
			"status":    status,
			"age_sec":   fmt.Sprintf("%d", ageSec),
			"stale_sec": fmt.Sprintf("%d", staleAt),
		},
	}
}
