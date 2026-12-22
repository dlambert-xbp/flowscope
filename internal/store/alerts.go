package store

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/alertclass"
)

// ErrAlertNotOpen is returned by AckAlert and CloseAlert when the alert
// is not in a state the transition applies to: only an opened alert can
// be acknowledged, and only an opened or acknowledged one closed. The
// api maps it to 409 Conflict.
var ErrAlertNotOpen = errors.New("store: alert is not open")

// AlertStateCTE defines alert_state, the current state of every alert
// in the alert_events ledger: one row per alert. It does not read the
// ledger itself: it merges alert_state_agg (migration 000031), which a
// materialized view keeps from every row inserted into alert_events
// and which holds, per alert, the aggregates the description below is
// written in terms of. So a read costs by the number of alerts, not by
// the number of heartbeats. A row that reaches alert_events any other
// way than an INSERT, or leaves it other than by its TTL, is not
// reflected here. It is the one
// definition of alert state: the alert list, summary, detail, the
// ack/close lookup and the alert engine's bootstrap (internal/alerteng)
// all read it, so they cannot disagree. Use it as
//
//	"WITH " + AlertStateCTE + " SELECT … FROM alert_state …"
//
// An alert is keyed by (owner, scope, group_key). owner is the instance
// that fired it (instance_id); rows written before instances existed,
// and by the pre-instance api, carry an empty instance_id and belong to the
// seed instance of their rule (seed_<rule_id>) — the same bridge the
// engine applies. Two instances of one template that fire for the same
// scope and group_key are two alerts.
//
// Columns:
//
//   - id: cityHash64(owner|scope|group_key); the api renders it as
//     16-char hex (%016x) and looks it up with
//     reinterpretAsUInt64(reverse(unhex(?))).
//   - rule_id: the template, from the newest row that names one (the
//     pre-fix engine wrote close rows for inst_ owners with an empty
//     rule_id).
//   - state: opened | acknowledged | closed. The episode's state comes
//     from the newest opened or closed row; it reads acknowledged when
//     that row is an opened one and an acknowledged row is newer than
//     it. An ack that lands after the episode closed (a race with the
//     engine's close, or a clock running ahead) is ignored rather than
//     bringing the closed episode back. Heartbeats are evidence the
//     condition still holds, not transitions, so they never overwrite
//     an ack or a close. A key with heartbeats only (its opened row aged
//     out under the TTL) reads as opened, or acknowledged when an ack
//     row is left.
//   - actor: who made that transition ('engine' or the operator).
//   - severity, title, body, runbook, labels: from the newest row the
//     engine wrote while the condition held (opened or heartbeat), so a
//     closed alert still reads as what fired; the newest row of any
//     kind when there is none.
//   - opened_at: the newest opened row (the current or last episode),
//     or the oldest row when no opened row is left.
//   - first_opened_at: the oldest opened row since the alert was last
//     closed, by the engine or by an operator. The engine opens an
//     operator-closed alert again only after its condition has cleared,
//     and writes no row for that clear, so either close ends the
//     episode. It is earlier than opened_at when there are several
//     opened rows with no close in between. Equal to opened_at when
//     there is no such row.
//   - last_active_at: the newest row of any kind.
//   - last_transition_at: the row state was read from (1970 when none).
//
// Only keys the engine has written a row for are alerts. The pre-instance
// api wrote its acks and closes with an empty instance_id and the
// template as rule_id, also for alerts an operator-created instance
// (inst_…) fired, so those rows bridge to seed_<rule_id>; when the seed
// instance never fired for that scope and group_key, they would
// otherwise form a phantom alert made of operator rows only.
//
// There is no time window: an alert stays visible, acknowledged or not,
// until 90 days after its newest ledger row (the TTL of
// alert_state_agg, the same length as the ledger's). An alert that
// stays active longer than that usually keeps its opened row and its
// ack or manual close, because the merged state row carries them
// forward after the ledger has dropped the rows themselves. Usually,
// not always: a part of alert_state_agg that has not merged for 90 days
// expires by itself, and an ack or close held only there is lost. The
// alert then reads as opened again (an expired manual close: until the
// engine's suppression, held in memory, ends or a new leadership term
// reloads it as open).
//
// Aliases in a ClickHouse SELECT are global to it, so an aggregate must
// never be aliased with a column name the same SELECT reads (rule_id,
// state, …): alert_state_agg names its stored states s_*, the inner
// query names what it merges from them a_*, and the outer one renames
// them.
const AlertStateCTE = `alert_state AS (
    SELECT
        cityHash64(concat(owner, '|', scope, '|', group_key))       AS id,
        owner,
        scope,
        group_key,
        a_rule_id                                                   AS rule_id,
        multiIf(a_acked, 'acknowledged', a_base_rows = 0, 'opened', a_base_state) AS state,
        multiIf(a_acked, a_ack_actor, a_base_rows = 0, 'engine', a_base_actor)    AS actor,
        if(a_engine_rows > 0, a_engine_severity, a_latest_severity) AS severity,
        if(a_engine_rows > 0, a_engine_title, a_latest_title)       AS title,
        if(a_engine_rows > 0, a_engine_body, a_latest_body)         AS body,
        if(a_engine_rows > 0, a_engine_runbook, a_latest_runbook)   AS runbook,
        if(a_engine_rows > 0, a_engine_labels, a_latest_labels)     AS labels,
        if(a_opens > 0, a_opened_at, a_first_ts)                    AS opened_at,
        if(a_run_opened_at > toDateTime64(0, 3, 'UTC'), a_run_opened_at,
           if(a_opens > 0, a_opened_at, a_first_ts))                AS first_opened_at,
        a_last_ts                                                   AS last_active_at,
        if(a_acked, a_ack_ts, a_base_ts)                            AS last_transition_at
    FROM (
        SELECT
            *,
            a_acks > 0 AND (a_base_rows = 0 OR (a_base_state = 'opened' AND a_ack_ts > a_base_ts)) AS a_acked,
            arraySort(arrayFilter(x -> x > a_close_ts, a_open_tss))[1] AS a_run_opened_at
        FROM (
            SELECT
                owner,
                scope,
                group_key,
                argMaxIfMerge(s_rule_id)            AS a_rule_id,
                countIfMerge(s_base_rows)           AS a_base_rows,
                argMaxIfMerge(s_base_state)         AS a_base_state,
                argMaxIfMerge(s_base_actor)         AS a_base_actor,
                maxIfMerge(s_base_ts)               AS a_base_ts,
                countIfMerge(s_acks)                AS a_acks,
                argMaxIfMerge(s_ack_actor)          AS a_ack_actor,
                maxIfMerge(s_ack_ts)                AS a_ack_ts,
                countIfMerge(s_opens)               AS a_opens,
                maxIfMerge(s_opened_at)             AS a_opened_at,
                groupArrayIfMerge(s_open_tss)       AS a_open_tss,
                maxIfMerge(s_close_ts)              AS a_close_ts,
                countIfMerge(s_engine_rows)         AS a_engine_rows,
                argMaxIfMerge(s_engine_severity)    AS a_engine_severity,
                argMaxIfMerge(s_engine_title)       AS a_engine_title,
                argMaxIfMerge(s_engine_body)        AS a_engine_body,
                argMaxIfMerge(s_engine_runbook)     AS a_engine_runbook,
                argMaxIfMerge(s_engine_labels)      AS a_engine_labels,
                argMaxMerge(s_latest_severity)      AS a_latest_severity,
                argMaxMerge(s_latest_title)         AS a_latest_title,
                argMaxMerge(s_latest_body)          AS a_latest_body,
                argMaxMerge(s_latest_runbook)       AS a_latest_runbook,
                argMaxMerge(s_latest_labels)        AS a_latest_labels,
                min(s_first_ts)                     AS a_first_ts,
                max(s_last_ts)                      AS a_last_ts
            FROM alert_state_agg
            GROUP BY owner, scope, group_key
            HAVING countIfMerge(s_engine_any) > 0
        )
    )
)`

// AlertOwnerExpr is the owner of an alert_events row, as AlertStateCTE
// computes it.
const AlertOwnerExpr = `if(instance_id = '', concat('seed_', rule_id), instance_id)`

// LabelNotifiedSeverities is the label an engine close row carries: the
// severities its episode was notified at (the opened row's and, if it
// escalated, the escalated row's), comma-separated. The close row's own
// severity is the episode's peak, which an endpoint may never have been
// notified at; the notifier routes the close by this label instead, so
// every endpoint that got the OPEN or the ESCALATED gets the RESOLVED,
// and no other. A close without it (an operator's, or one written before
// the label existed) is routed by its severity.
const LabelNotifiedSeverities = "notified_severities"

// Alert is the current state of one alert as AlertStateCTE derives it
// from the append-only alert_events ledger. Fields match the JSON the
// api returns to the React Alerts tab.
type Alert struct {
	ID           string            `json:"id"`          // hash of (instance_id, scope, group_key)
	InstanceID   string            `json:"instance_id"` // the instance that fired it (seed_<rule_id> for legacy rows)
	RuleID       string            `json:"rule_id"`
	Severity     string            `json:"severity"`
	State        string            `json:"state"`
	Scope        string            `json:"scope"`         // raw, stable identifier (IP, "src→dst", etc.)
	ScopeDisplay string            `json:"scope_display"` // human-friendly enrichment of Scope; falls back to Scope
	GroupKey     string            `json:"group_key"`
	Title        string            `json:"title"`
	Body         string            `json:"body"`
	Runbook      string            `json:"runbook"`
	Actor        string            `json:"actor"`
	OpenedAt     time.Time         `json:"opened_at"`
	LastActiveAt time.Time         `json:"last_active_at"`
	Labels       map[string]string `json:"labels"`

	// Exporter is the device the alert is about, written the way
	// /api/devices writes a device's address, so the two compare equal.
	// Empty when the alert is not about one device (see alertExporter).
	Exporter string `json:"exporter"`

	// FirstOpenedAt is when the alert first opened since it was last
	// closed, by the engine or an operator; OpenedAt is its newest
	// open, which is later only when it opened more than once with no
	// close in between.
	FirstOpenedAt time.Time `json:"first_opened_at"`
}

// AlertSummary is the four-bucket count over the open + recent
// closed sets, used by the Alerts tab summary stats.
type AlertSummary struct {
	OpenCritical  uint64 `json:"open_critical"`
	OpenWarning   uint64 `json:"open_warning"`
	OpenInfo      uint64 `json:"open_info"`
	Acknowledged  uint64 `json:"acknowledged"`
	ClosedLast24h uint64 `json:"closed_last_24h"`
}

// SQLAnomalyOwner is a SQL condition that holds when the alert owned by
// ownerExpr, fired by the template ruleExpr, is an anomaly right now
// rather than an alert (internal/alertclass). It is the single
// definition of that: the alert list and its summary leave out what it
// matches, the anomaly list is what it matches, and the notifier does
// not send what it matches, so none of them can disagree about which
// findings are anomalies. Anything new that lists, counts or sends
// alerts must use it too.
//
// The class is read from the newest version of the owner's rule
// instance: the class the operator chose there, or, when they chose
// none (an empty class), the default of the instance's template. A deleted
// instance still has its last version (a delete writes a tombstone
// that carries class along), so what it fired stays where it was
// listed. An owner with no instance row at all (a legacy
// seed_<rule_id> whose seed was never written, or rows older than the
// instance table) takes the default of the template in ruleExpr.
//
// "Right now" is meant: the class is resolved when the query runs, not
// stored on the alert, so moving a rule between the two classes moves
// everything it has fired, open or closed.
//
// The defaults come from alertclass, compiled into the fragment, so it
// takes no arguments and can be placed anywhere in a query. ownerExpr
// and ruleExpr are SQL expressions (column names, or AlertOwnerExpr
// over alert_events), never values.
func SQLAnomalyOwner(ownerExpr, ruleExpr string) string {
	return `(
    ` + ownerExpr + ` IN (
        SELECT instance_id
        FROM (` + sqlInstanceClass + `)
        WHERE i_class = '` + alertclass.Anomaly + `'
           OR (i_class NOT IN ('` + alertclass.Alert + `', '` + alertclass.Anomaly + `') AND ` + sqlAnomalyByDefault("i_template") + `)
    )
    OR (
        ` + sqlAnomalyByDefault(ruleExpr) + `
        AND ` + ownerExpr + ` NOT IN (SELECT instance_id FROM alert_rule_instances)
    )
)`
}

// sqlInstanceClass reads, per rule instance, the class and template of
// its newest version, tombstones included (see SQLAnomalyOwner).
//
// FINAL, not argMax over updated_at: the settings store writes
// updated_at to the whole second, so two edits in one second tie.
// FINAL then keeps the one written last, which is also the version
// Settings shows (it reads with FINAL too); argMax would pick either,
// and this fragment could disagree with the editor.
//
// The aliases must not be column names of alert_rule_instances: an
// alias in a ClickHouse SELECT hides the column of the same name.
const sqlInstanceClass = `
            SELECT
                instance_id,
                class       AS i_class,
                template_id AS i_template
            FROM alert_rule_instances FINAL`

// sqlAnomalyByDefault is a SQL condition that holds when templateExpr
// names a template that is an anomaly by default (alertclass). A
// template id is an identifier chosen in code; one that is not made of
// [a-z0-9_] is left out rather than quoted. With no such template the
// condition is a plain false, since ClickHouse takes no empty IN list.
func sqlAnomalyByDefault(templateExpr string) string {
	var quoted []string
	for _, id := range alertclass.AnomalyTemplates() {
		if id == "" || strings.Trim(id, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" {
			continue
		}
		quoted = append(quoted, "'"+id+"'")
	}
	if len(quoted) == 0 {
		return "0"
	}
	return templateExpr + " IN (" + strings.Join(quoted, ", ") + ")"
}

// sqlAlertIsAnomaly is SQLAnomalyOwner over the columns of alert_state.
func sqlAlertIsAnomaly() string { return SQLAnomalyOwner("owner", "rule_id") }

// alertColumns is what scanAlerts reads from alert_state.
const alertColumns = `
    id, owner, rule_id, severity, state, scope, group_key,
    title, body, runbook, actor, opened_at, first_opened_at, last_active_at, labels,
    last_transition_at`

// QueryAlerts returns the current alert set, optionally filtered by
// state: 'open' returns opened alerts, 'acknowledged' acknowledged
// ones, 'closed' those closed in the last 24 hours. Empty state returns
// opened and acknowledged alerts. Anomalies (SQLAnomalyOwner) are left
// out in every state: QueryAnomalies lists those.
func QueryAlerts(ctx context.Context, conn driver.Conn, state string) ([]Alert, error) {
	out, _, err := QueryAlertList(ctx, conn, AlertQuery{State: state})
	return out, err
}

// AlertStateAll is the AlertQuery state that keeps every state: opened,
// acknowledged and closed. It is only for a query with a window (see
// AlertQuery), where the window bounds what closed alerts it reads.
const AlertStateAll = "all"

// Bounds of an AlertQuery. 2160 hours is the 90 days the ledger and
// alert_state_agg keep.
const (
	AlertsMaxWindowHours = 2160
	// AlertsDefaultWindowLimit is the limit of a query with a window
	// that names none.
	AlertsDefaultWindowLimit = 500
	AlertsMaxLimit           = 1000
)

// AlertQuery says which alerts QueryAlertList returns. The zero value
// is the list /api/alerts has always returned: opened and acknowledged
// alerts, every device, no limit.
type AlertQuery struct {
	// State is open, acknowledged, closed, AlertStateAll, or anything
	// else for opened and acknowledged together. closed with no window
	// means closed in the last 24 hours.
	State string
	// From and To are a window, used when both are set (the caller
	// checks that To is after From and the span is at most
	// AlertsMaxWindowHours). An alert is in it when the time it spans,
	// from first_opened_at to last_active_at, overlaps it: an alert
	// still open has a recent heartbeat, so it is in every window
	// reaching back from now to after it opened. With a window, closed
	// is every closed alert that overlaps it, not the last 24 hours.
	//
	// alert_state holds each alert's current (or last) episode only, so
	// an earlier episode of an alert that has opened again since is not
	// found in a window that held only that earlier episode.
	From, To time.Time
	// Exporter keeps only the alerts about this device (their exporter
	// label, see alertExporter). The zero Addr keeps all; '::' matches
	// nothing, as an absent label or one that is not an address reads
	// as '::'.
	Exporter netip.Addr
	// Limit is the most alerts returned, newest opened first; 0 is no
	// limit. The caller keeps it within 1..AlertsMaxLimit.
	Limit int
}

func (q AlertQuery) windowed() bool { return !q.From.IsZero() && !q.To.IsZero() }

// QueryAlertList returns the alerts the query selects, newest opened
// first (id breaks ties), and whether Limit left any out. Anomalies
// (SQLAnomalyOwner) are left out in every state: QueryAnomalies lists
// those.
func QueryAlertList(ctx context.Context, conn driver.Conn, aq AlertQuery) ([]Alert, bool, error) {
	where, args := alertListWhere(aq)
	q := "WITH " + AlertStateCTE + `
SELECT` + alertColumns + `
FROM alert_state
WHERE ` + where + `
  AND NOT ` + sqlAlertIsAnomaly() + `
ORDER BY opened_at DESC, id DESC`
	if aq.Limit > 0 {
		// One more than asked for tells whether the limit cut the list.
		q += fmt.Sprintf(`
LIMIT %d`, aq.Limit+1)
	}
	recs, err := scanAlerts(ctx, conn, q, args...)
	if err != nil {
		return nil, false, fmt.Errorf("store: query alerts: %w", err)
	}
	truncated := false
	if aq.Limit > 0 && len(recs) > aq.Limit {
		recs, truncated = recs[:aq.Limit], true
	}
	out := make([]Alert, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.Alert)
	}
	return out, truncated, nil
}

// alertListWhere is QueryAlertList's WHERE over alert_state, anomalies
// aside, and the arguments it binds, in order.
func alertListWhere(aq AlertQuery) (string, []any) {
	if !aq.windowed() {
		cond, args := sqlExporterLabel(aq.Exporter)
		return alertStatePredicate(aq.State) + cond, args
	}
	var state string
	switch aq.State {
	case "open":
		state = "state = 'opened'"
	case "acknowledged":
		state = "state = 'acknowledged'"
	case "closed":
		state = "state = 'closed'"
	case AlertStateAll:
		state = "1"
	default:
		state = "state IN ('opened', 'acknowledged')"
	}
	// Bound as epoch milliseconds: clickhouse-go binds a time.Time to
	// whole seconds.
	cond := state + `
  AND first_opened_at <= fromUnixTimestamp64Milli(toInt64(?), 'UTC')
  AND last_active_at >= fromUnixTimestamp64Milli(toInt64(?), 'UTC')`
	args := []any{aq.To.UnixMilli(), aq.From.UnixMilli()}
	exp, expArgs := sqlExporterLabel(aq.Exporter)
	return cond + exp, append(args, expArgs...)
}

// sqlExporterLabel is the condition, starting with AND, that keeps the
// rows of alert_state (or anomaly_episodes) about one device: their
// exporter label is the address. Empty when addr is the zero Addr. A label
// is text a rule wrote, parsed leniently: one that is not an address
// compares as '::' instead of failing the query, and parsing lets
// "192.0.2.1" match "::ffff:192.0.2.1". The label must be present too,
// and a filter of '::' itself matches nothing.
func sqlExporterLabel(addr netip.Addr) (string, []any) {
	if addr == netip.IPv6Unspecified() {
		return `
  AND 0`, nil
	}
	if !addr.IsValid() {
		return "", nil
	}
	return `
  AND labels['exporter'] != ''
  AND toIPv6OrDefault(labels['exporter']) = toIPv6(?)`, []any{filterAddrText(addr)}
}

// scanAlerts runs q, which must select alertColumns from alert_state,
// and returns its rows with the id rendered, the exporter derived and
// scope_display filled in.
func scanAlerts(ctx context.Context, conn driver.Conn, q string, args ...any) ([]alertRecord, error) {
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]alertRecord, 0, 32)
	for rows.Next() {
		var (
			a  alertRecord
			id uint64
		)
		if err := rows.Scan(
			&id, &a.InstanceID, &a.RuleID, &a.Severity, &a.State, &a.Scope, &a.GroupKey,
			&a.Title, &a.Body, &a.Runbook, &a.Actor,
			&a.OpenedAt, &a.FirstOpenedAt, &a.LastActiveAt, &a.Labels,
			&a.lastTransitionAt,
		); err != nil {
			return nil, fmt.Errorf("scan alert: %w", err)
		}
		// Render the id as 16-char hex for stable URLs and JSON.
		a.ID = fmt.Sprintf("%016x", id)
		a.Exporter = alertExporter(a.Labels)
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Enrich scope_display when an alert's labels carry an exporter
	// IP and SNMP has resolved a sys_name for it.
	// One lookup for the whole page: an anomaly list names a device on
	// every row, and a query per device would grow with the page.
	var labels []string
	for _, a := range out {
		if ip := a.Labels["exporter"]; ip != "" {
			labels = append(labels, ip)
		}
	}
	names := exporterSysNames(ctx, conn, labels)
	for i := range out {
		ip := out[i].Labels["exporter"]
		if n := names[ip]; n != "" {
			out[i].ScopeDisplay = scopeDisplay(out[i].Scope, ip, n)
		}
	}
	return out, nil
}

// Anomaly is one anomaly-class alert as the Flows → Anomalies list
// shows it: the alert, whether its condition still holds, and when it
// stopped holding.
type Anomaly struct {
	Alert
	// Active is true while the alert is opened or acknowledged.
	Active bool `json:"active"`
	// EndedAt is when a closed alert was closed; nil while it is active.
	EndedAt *time.Time `json:"ended_at"`
}

// Bounds of QueryAnomalies' arguments. 2160 hours is the 90 days the
// ledger keeps.
const (
	AnomaliesDefaultHours = 24
	AnomaliesMaxHours     = 2160
	AnomaliesDefaultLimit = 100
	AnomaliesMaxLimit     = 500
)

// AnomalyQuery says which anomalies QueryAnomalies returns. The zero
// value is the trailing 24 hours, first page, every device.
type AnomalyQuery struct {
	// Hours is the trailing window, 1..AnomaliesMaxHours. Read only
	// when From and To are not both set.
	Hours int
	// From and To are an explicit window, used when both are set. The
	// caller checks that To is after From.
	From, To time.Time
	// Exporter keeps only the anomalies about this device (their
	// "exporter" label, see alertExporter). The zero Addr keeps all.
	Exporter netip.Addr
	// Addr keeps only the anomalies whose src_addr or dst_addr label is
	// this address. The zero Addr keeps all.
	Addr netip.Addr
	// Limit and Offset page the result.
	Limit, Offset int
}

// explicit reports whether the query names its own window.
func (q AnomalyQuery) explicit() bool { return !q.From.IsZero() && !q.To.IsZero() }

// QueryAnomalies returns the anomalies (SQLAnomalyOwner) the query
// selects, newest opened first, open or closed alike, and how many
// there are in all for paging.
//
// An anomaly is in a window when the time it spans, from opened_at to
// last_active_at, overlaps it. For the trailing window that reads as
// "opened or last active in the trailing hours": an anomaly that is
// still open has a recent heartbeat, so it is listed however long ago
// it opened. Hours and Limit left at zero take their defaults; outside
// their bounds they, and Offset, are brought inside them.
//
// The trailing window reads alert_state, which holds each anomaly's
// newest occurrence, the one a trailing window wants. An explicit
// window may lie in the past, and a baseline anomaly keeps one
// identity per address pair however often the pair comes back, so its
// earlier occurrences are not in alert_state at all. An explicit
// window therefore reads the ledger (anomalyEpisodesCTE) and returns
// each anomaly as it was in that window: the times, state, text and
// labels (so the device, too) of its occurrence there, not of its
// newest one.
//
// Anomalies written before the baseline rule named a device carry no
// exporter label and match no Exporter filter.
func QueryAnomalies(ctx context.Context, conn driver.Conn, aq AnomalyQuery) ([]Anomaly, uint64, error) {
	limit := aq.Limit
	if limit == 0 {
		limit = AnomaliesDefaultLimit
	}
	limit = clampInt(limit, 1, AnomaliesMaxLimit)
	offset := aq.Offset
	if offset < 0 {
		offset = 0
	}
	cond, args := anomalyWhere(aq)
	// Where the rows come from, and what makes one an anomaly there:
	// the episodes are read from anomalies' ledger rows only.
	with, table, isAnomaly := "WITH "+AlertStateCTE, "alert_state", sqlAlertIsAnomaly()
	if aq.explicit() {
		with, table, isAnomaly = "WITH "+anomalyEpisodesCTE(aq.To), "anomaly_episodes", "1"
	}
	where := `
WHERE ` + isAnomaly + cond

	var total uint64
	if err := conn.QueryRow(ctx, with+`
SELECT count() FROM `+table+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("store: count anomalies: %w", err)
	}
	// id breaks ties so two pages never share or skip a row.
	recs, err := scanAlerts(ctx, conn, with+`
SELECT`+alertColumns+`
FROM `+table+where+fmt.Sprintf(`
ORDER BY opened_at DESC, id DESC
LIMIT %d OFFSET %d`, limit, offset), args...)
	if err != nil {
		return nil, 0, fmt.Errorf("store: query anomalies: %w", err)
	}
	out := make([]Anomaly, 0, len(recs))
	for _, r := range recs {
		out = append(out, newAnomaly(r))
	}
	return out, total, nil
}

// anomalyEpisodesCTE defines anomaly_episodes: for every anomaly
// (SQLAnomalyOwner) that had opened by the time to, one row describing
// the occurrence that was running at to, or the last one before it.
// It has the columns of alert_state (alertColumns), read from the
// ledger as of to instead of as of now:
//
//   - opened_at: the newest opened row at or before to.
//   - first_opened_at: the oldest opened row since the close before
//     that one, as in alert_state.
//   - last_transition_at: the first close at or after opened_at, which
//     ended the occurrence, also when it came after to; 1970 while the
//     occurrence has not been closed.
//   - last_active_at: that close, or the anomaly's newest row of any
//     kind while it has not been closed.
//   - state: closed once that close exists, else opened, or
//     acknowledged when an ack is newer than the newest open.
//   - severity, title, body, runbook, labels: from the newest row the
//     engine wrote while the condition held, at or before to. That row
//     belongs to the occurrence: the engine writes none between a close
//     and the next open.
//
// So "opened_at <= to" already holds for every row, and a caller that
// wants the occurrences overlapping a window from..to adds
// "last_active_at >= from". An older occurrence than the one described
// cannot overlap the window when this one does not: it ended earlier.
//
// An occurrence is the rows from an open to the next close; opens with
// no close between them are one occurrence. A close stamped with the
// very time of an open is taken to end it, the way alert_state does
// not count such an open as after the close. An anomaly whose opened
// rows have all aged out of the ledger is taken to have opened at its
// oldest row, as in alert_state.
//
// It reads the anomalies' rows of the whole ledger, heartbeats
// included (the condition's text at the time is in them), not the
// aggregate alert_state reads: that is one row every five minutes per
// open anomaly, kept 90 days, and only for the lists that ask about a
// past window.
//
// to is written into the text as epoch milliseconds, since it is used
// in several places and is a number this code made. Each step that
// needs the result of the one before is a subquery of its own, and the
// names follow AlertStateCTE's rule: a_* inside, the column names only
// in the outermost SELECT.
func anomalyEpisodesCTE(to time.Time) string {
	asOf := fmt.Sprintf("fromUnixTimestamp64Milli(toInt64(%d), 'UTC')", to.UnixMilli())
	const epoch = "toDateTime64(0, 3, 'UTC')"
	return `anomaly_episodes AS (
    SELECT
        cityHash64(concat(a_owner, '|', scope, '|', group_key))            AS id,
        a_owner                                                            AS owner,
        a_rule_id                                                          AS rule_id,
        if(a_engine_rows > 0, a_engine_severity, a_latest_severity)        AS severity,
        multiIf(a_end_ts > ` + epoch + `, 'closed',
                a_ack_ts > a_newest_open_ts, 'acknowledged', 'opened')     AS state,
        scope,
        group_key,
        if(a_engine_rows > 0, a_engine_title, a_latest_title)              AS title,
        if(a_engine_rows > 0, a_engine_body, a_latest_body)                AS body,
        if(a_engine_rows > 0, a_engine_runbook, a_latest_runbook)          AS runbook,
        multiIf(a_end_ts > ` + epoch + `, a_end_actor,
                a_ack_ts > a_newest_open_ts, a_ack_actor, 'engine')        AS actor,
        a_open_ts                                                          AS opened_at,
        arraySort(arrayFilter(x -> x > a_prev_close_ts, a_open_tss))[1]    AS first_opened_at,
        if(a_end_ts > ` + epoch + `, a_end_ts, a_last_ts)                  AS last_active_at,
        if(a_engine_rows > 0, a_engine_labels, a_latest_labels)            AS labels,
        a_end_ts                                                           AS last_transition_at
    FROM (
        SELECT
            *,
            tupleElement(a_end, 1) AS a_end_ts,
            tupleElement(a_end, 2) AS a_end_actor
        FROM (
            SELECT
                *,
                tupleElement(arrayReverseSort(arrayFilter(x -> tupleElement(x, 1) < a_open_ts, a_closes))[1], 1) AS a_prev_close_ts,
                arraySort(arrayFilter(x -> tupleElement(x, 1) >= a_open_ts, a_closes))[1]                        AS a_end
            FROM (
                SELECT
                    *,
                    arrayReverseSort(arrayFilter(x -> x <= ` + asOf + `, a_open_tss))[1] AS a_open_ts
                FROM (
                    SELECT
                        a_owner,
                        scope,
                        group_key,
                        argMaxIf(toString(rule_id), ts, rule_id != '')                          AS a_rule_id,
                        if(countIf(state = 'opened') > 0,
                           groupArrayIf(ts, state = 'opened'), [min(ts)])                       AS a_open_tss,
                        maxIf(ts, state = 'opened')                                             AS a_newest_open_ts,
                        groupArrayIf((ts, actor), state = 'closed')                             AS a_closes,
                        maxIf(ts, state = 'acknowledged')                                       AS a_ack_ts,
                        argMaxIf(actor, ts, state = 'acknowledged')                             AS a_ack_actor,
                        countIf(actor = 'engine' AND state != 'closed' AND ts <= ` + asOf + `)  AS a_engine_rows,
                        argMaxIf(toString(severity), ts,
                                 actor = 'engine' AND state != 'closed' AND ts <= ` + asOf + `) AS a_engine_severity,
                        argMaxIf(title, ts,
                                 actor = 'engine' AND state != 'closed' AND ts <= ` + asOf + `) AS a_engine_title,
                        argMaxIf(body, ts,
                                 actor = 'engine' AND state != 'closed' AND ts <= ` + asOf + `) AS a_engine_body,
                        argMaxIf(runbook, ts,
                                 actor = 'engine' AND state != 'closed' AND ts <= ` + asOf + `) AS a_engine_runbook,
                        argMaxIf(labels, ts,
                                 actor = 'engine' AND state != 'closed' AND ts <= ` + asOf + `) AS a_engine_labels,
                        argMax(toString(severity), ts)                                          AS a_latest_severity,
                        argMax(title, ts)                                                       AS a_latest_title,
                        argMax(body, ts)                                                        AS a_latest_body,
                        argMax(runbook, ts)                                                     AS a_latest_runbook,
                        argMax(labels, ts)                                                      AS a_latest_labels,
                        max(ts)                                                                 AS a_last_ts
                    FROM (
                        SELECT
                            ` + AlertOwnerExpr + ` AS a_owner,
                            scope, group_key, ts, rule_id, state, actor,
                            severity, title, body, runbook, labels
                        FROM alert_events
                        WHERE ` + SQLAnomalyOwner(AlertOwnerExpr, "rule_id") + `
                    )
                    GROUP BY a_owner, scope, group_key
                    HAVING countIf(actor = 'engine') > 0
                )
            )
            WHERE a_open_ts > ` + epoch + `
        )
    )
)`
}

// anomalyWhere is the part of QueryAnomalies' WHERE that the query
// chooses: the window and the two address filters, each starting with
// AND, and the arguments they bind, in order. For an explicit window
// it is written for anomaly_episodes (anomalyEpisodesCTE), which
// already holds only what had opened by the window's end, so the
// overlap is the one comparison with its start.
//
// A label is text a rule wrote. It is parsed leniently, so one that is
// not an address compares as '::' instead of failing the query, and
// parsing lets "192.0.2.1" match "::ffff:192.0.2.1". The filter value
// is an address already, so the strict parser takes it. The label must
// also be present, and a filter of '::' itself matches nothing: an
// absent label, or one that is not an address, parses to '::' too.
func anomalyWhere(aq AnomalyQuery) (string, []any) {
	var (
		cond string
		args []any
	)
	if aq.explicit() {
		// Bound as epoch milliseconds: clickhouse-go binds a time.Time
		// to whole seconds.
		cond += `
  AND last_active_at >= fromUnixTimestamp64Milli(toInt64(?), 'UTC')`
		args = append(args, aq.From.UnixMilli())
	} else {
		hours := aq.Hours
		if hours == 0 {
			hours = AnomaliesDefaultHours
		}
		// hours is a bounded integer, written into the text: an INTERVAL
		// takes no bound parameter. Nothing has opened after now, so the
		// overlap with [now - hours, now] is this one comparison.
		cond += fmt.Sprintf(`
  AND last_active_at >= now() - INTERVAL %d HOUR`, clampInt(hours, 1, AnomaliesMaxHours))
	}
	if aq.Exporter == netip.IPv6Unspecified() || aq.Addr == netip.IPv6Unspecified() {
		return cond + `
  AND 0`, args
	}
	if aq.Exporter.IsValid() {
		exp, expArgs := sqlExporterLabel(aq.Exporter)
		cond += exp
		args = append(args, expArgs...)
	}
	if aq.Addr.IsValid() {
		cond += `
  AND ((labels['src_addr'] != '' AND toIPv6OrDefault(labels['src_addr']) = toIPv6(?))
    OR (labels['dst_addr'] != '' AND toIPv6OrDefault(labels['dst_addr']) = toIPv6(?)))`
		text := filterAddrText(aq.Addr)
		args = append(args, text, text)
	}
	return cond, args
}

// filterAddrText is an address as the label filters bind it: without a
// zone, an IPv4-mapped one as plain IPv4.
func filterAddrText(a netip.Addr) string {
	return a.Unmap().WithZone("").String()
}

// newAnomaly derives the list's two extra fields from an alert's state.
func newAnomaly(r alertRecord) Anomaly {
	an := Anomaly{Alert: r.Alert, Active: r.State == "opened" || r.State == "acknowledged"}
	if !an.Active {
		ended := r.lastTransitionAt
		an.EndedAt = &ended
	}
	return an
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// exporterSysName returns the newest SNMP sys_name for an exporter IP,
// or "" when none is known (or the lookup fails: enrichment is
// best-effort).
func exporterSysName(ctx context.Context, conn driver.Conn, ip string) string {
	return exporterSysNames(ctx, conn, []string{ip})[ip]
}

// exporterSysNames returns the newest SNMP sys_name of each exporter
// in labels that has one, in a single query. labels are "exporter"
// labels as rules wrote them; the map is keyed by the label text, so
// two spellings of one address both find the name. A label that is not
// an address has no entry, and neither has any when the lookup fails:
// enrichment is best-effort.
func exporterSysNames(ctx context.Context, conn driver.Conn, labels []string) map[string]string {
	byAddr := sysNameLookup(labels)
	if len(byAddr) == 0 {
		return nil
	}
	args := make([]any, 0, len(byAddr))
	for addr := range byAddr {
		args = append(args, addr.String())
	}
	q := `
SELECT IPv6NumToString(exporter) AS name_exporter, argMax(sys_name, polled_at) AS name_newest
FROM device_inventory
WHERE polled_at >= now() - INTERVAL 7 DAY
  AND exporter IN (` + strings.TrimSuffix(strings.Repeat("toIPv6(?), ", len(args)), ", ") + `)
GROUP BY exporter`
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]string, len(labels))
	for rows.Next() {
		var raw, name string
		if err := rows.Scan(&raw, &name); err != nil {
			return out
		}
		addr, err := netip.ParseAddr(raw)
		if err != nil || name == "" {
			continue
		}
		for _, label := range byAddr[netip.AddrFrom16(addr.As16())] {
			out[label] = name
		}
	}
	return out
}

// sysNameLookup groups exporter labels by the address they name, in
// the form the exporter column holds (IPv4 mapped into IPv6, no zone),
// each label once. Labels that are not addresses are left out.
func sysNameLookup(labels []string) map[netip.Addr][]string {
	out := make(map[netip.Addr][]string, len(labels))
	seen := make(map[string]struct{}, len(labels))
	for _, label := range labels {
		if _, dup := seen[label]; dup {
			continue
		}
		seen[label] = struct{}{}
		addr, err := netip.ParseAddr(label)
		if err != nil {
			continue
		}
		key := netip.AddrFrom16(addr.As16())
		out[key] = append(out[key], label)
	}
	return out
}

// scopeDisplay replaces the IP in the scope text with "name · ip" when
// the scope is the IP literally; else it appends the name as a hint.
func scopeDisplay(scope, ip, name string) string {
	if scope == ip {
		return name + " · " + ip
	}
	return scope + " · " + name
}

// alertStatePredicate maps the api query parameter to a SQL WHERE over
// alert_state.
func alertStatePredicate(state string) string {
	switch state {
	case "open":
		return "state = 'opened'"
	case "acknowledged":
		return "state = 'acknowledged'"
	case "closed":
		return "state = 'closed' AND last_transition_at >= now() - INTERVAL 24 HOUR"
	default:
		return "state IN ('opened', 'acknowledged')"
	}
}

// QueryAlertSummary returns the bucket counts used by the Alerts tab
// summary stats, counted the same way QueryAlerts filters, anomalies
// left out included. Single round-trip over AlertStateCTE.
func QueryAlertSummary(ctx context.Context, conn driver.Conn) (*AlertSummary, error) {
	q := "WITH " + AlertStateCTE + `
SELECT
    countIf(state = 'opened' AND severity = 'critical'),
    countIf(state = 'opened' AND severity = 'warning'),
    countIf(state = 'opened' AND severity = 'info'),
    countIf(state = 'acknowledged'),
    countIf(state = 'closed' AND last_transition_at >= now() - INTERVAL 24 HOUR)
FROM alert_state
WHERE NOT ` + sqlAlertIsAnomaly()
	row := conn.QueryRow(ctx, q)
	var s AlertSummary
	if err := row.Scan(
		&s.OpenCritical, &s.OpenWarning, &s.OpenInfo, &s.Acknowledged, &s.ClosedLast24h,
	); err != nil {
		return nil, fmt.Errorf("store: query alert summary: %w", err)
	}
	return &s, nil
}

// AlertEvent is one row from alert_events — the audit trail behind a
// single alert. The detail modal renders a list of these as a timeline
// of "samples that triggered" (heartbeats) plus the state-transition
// events (opened, acknowledged, closed).
type AlertEvent struct {
	Ts       time.Time         `json:"ts"`
	State    string            `json:"state"`
	Severity string            `json:"severity"`
	Title    string            `json:"title"`
	Body     string            `json:"body"`
	Actor    string            `json:"actor"`
	Labels   map[string]string `json:"labels"`
}

// AlertDetail bundles everything the alert detail modal needs in one
// API response: the current alert summary (same shape as QueryAlerts),
// the event timeline of its current (or, once closed, last) episode,
// and a short list of linked flows derived from the labels the rule
// recorded.
type AlertDetail struct {
	Alert    Alert        `json:"alert"`
	Timeline []AlertEvent `json:"timeline"`
	Flows    []RecentFlow `json:"flows"`
	// FlowsSource explains how the linked-flow list was derived so the
	// UI can show a one-line provenance hint. Possible values:
	//   "labels"     — labels carried enough specificity to filter
	//   "exporter"   — only the exporter IP was usable
	//   "none"       — labels did not include any field we could filter on
	FlowsSource string `json:"flows_source"`
}

// alertTimelineCap bounds the detail timeline. Every transition row of
// the episode is kept; heartbeats fill the rest, newest first.
const alertTimelineCap = 200

// alertRecord is an Alert plus the ledger facts the write path needs.
type alertRecord struct {
	Alert
	lastTransitionAt time.Time
}

// lookupAlert resolves an alert id (the 16-char hex QueryAlerts
// returns) to its current state. ErrNotFound when no alert has it.
func lookupAlert(ctx context.Context, conn driver.Conn, id string) (alertRecord, error) {
	const q = "WITH " + AlertStateCTE + `
SELECT
    owner, rule_id, state, severity, scope, group_key,
    title, body, runbook, actor, labels,
    opened_at, first_opened_at, last_active_at, last_transition_at
FROM alert_state
WHERE id = reinterpretAsUInt64(reverse(unhex(?)))`
	r := alertRecord{Alert: Alert{ID: id}}
	if err := conn.QueryRow(ctx, q, id).Scan(
		&r.InstanceID, &r.RuleID, &r.State, &r.Severity, &r.Scope, &r.GroupKey,
		&r.Title, &r.Body, &r.Runbook, &r.Actor, &r.Labels,
		&r.OpenedAt, &r.FirstOpenedAt, &r.LastActiveAt, &r.lastTransitionAt,
	); err != nil {
		if isNoRows(err) {
			return alertRecord{}, ErrNotFound
		}
		return alertRecord{}, fmt.Errorf("store: lookup alert %s: %w", id, err)
	}
	if r.Labels == nil {
		r.Labels = map[string]string{}
	}
	r.Exporter = alertExporter(r.Labels)
	return r, nil
}

// alertExporter is the device an alert is about: the address in its
// "exporter" label, which every rule that fires per device or per
// interface sets. It is returned in the form Device.Exporter has (an
// IPv4-mapped IPv6 address as plain IPv4), whatever form the rule
// wrote. Empty when the label is missing or is not an address: an
// alert about a flow pair, say, belongs to no one device.
func alertExporter(labels map[string]string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(labels["exporter"]))
	if err != nil {
		return ""
	}
	return addr.Unmap().WithZone("").String()
}

// QueryAlertDetail returns the full detail bundle for one alert by id.
// id is the cityHash64-hex returned by QueryAlerts. ErrNotFound is
// returned when no alert has that id.
func QueryAlertDetail(ctx context.Context, conn driver.Conn, id string) (*AlertDetail, error) {
	r, err := lookupAlert(ctx, conn, id)
	if err != nil {
		return nil, err
	}
	a := r.Alert

	// Best-effort SNMP enrichment for scope_display, mirroring
	// QueryAlerts so the modal header reads the same as the row that
	// opened it.
	if ip := a.Labels["exporter"]; ip != "" {
		if n := exporterSysName(ctx, conn, ip); n != "" {
			a.ScopeDisplay = scopeDisplay(a.Scope, ip, n)
		}
	}

	timeline, err := queryAlertTimeline(ctx, conn, &a)
	if err != nil {
		return nil, err
	}

	// Linked flows: derive a FlowFilter from the labels recorded by
	// the rule. Today's two built-ins write:
	//   exporter_silent → labels{exporter}
	//   heavy_talker    → labels{src_addr, dst_addr, bytes}
	// The window is the alert's lifetime, clamped to [60s, 30m].
	flows, source, err := queryAlertLinkedFlows(ctx, conn, &a)
	if err != nil {
		// Don't fail the whole response just because the flow lookup
		// hiccupped — the timeline is still useful on its own.
		flows = nil
		source = "error: " + err.Error()
	}

	return &AlertDetail{
		Alert:       a,
		Timeline:    timeline,
		Flows:       flows,
		FlowsSource: source,
	}, nil
}

// queryAlertTimeline returns the alert's rows from its current episode
// (from opened_at on; for a closed alert, its last episode), oldest
// first. Every transition row is kept; heartbeats fill the rest of
// alertTimelineCap, the newest kept. opened_at is bound as epoch
// milliseconds: clickhouse-go binds a time.Time to whole seconds, which
// would pull in rows from the end of the previous episode.
func queryAlertTimeline(ctx context.Context, conn driver.Conn, a *Alert) ([]AlertEvent, error) {
	const where = `
WHERE ` + AlertOwnerExpr + ` = ?
  AND rule_id IN (?, '')
  AND scope = ?
  AND group_key = ?
  AND ts >= fromUnixTimestamp64Milli(toInt64(?), 'UTC')`
	const transitionsQ = `
SELECT ts, state, severity, title, body, actor, labels
FROM alert_events` + where + `
  AND state != 'heartbeat'
ORDER BY ts ASC`
	const heartbeatsQ = `
SELECT ts, state, severity, title, body, actor, labels
FROM alert_events` + where + `
  AND state = 'heartbeat'
ORDER BY ts DESC
LIMIT ?`
	from := a.OpenedAt.UnixMilli()
	timeline, err := scanAlertEvents(ctx, conn, transitionsQ, a.InstanceID, a.RuleID, a.Scope, a.GroupKey, from)
	if err != nil {
		return nil, err
	}
	if room := alertTimelineCap - len(timeline); room > 0 {
		beats, err := scanAlertEvents(ctx, conn, heartbeatsQ, a.InstanceID, a.RuleID, a.Scope, a.GroupKey, from, uint64(room))
		if err != nil {
			return nil, err
		}
		timeline = append(timeline, beats...)
		sort.SliceStable(timeline, func(i, j int) bool { return timeline[i].Ts.Before(timeline[j].Ts) })
	}
	return timeline, nil
}

func scanAlertEvents(ctx context.Context, conn driver.Conn, q string, args ...any) ([]AlertEvent, error) {
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: alert detail timeline: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]AlertEvent, 0, 32)
	for rows.Next() {
		var ev AlertEvent
		if err := rows.Scan(&ev.Ts, &ev.State, &ev.Severity, &ev.Title, &ev.Body, &ev.Actor, &ev.Labels); err != nil {
			return nil, fmt.Errorf("store: scan alert event: %w", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// queryAlertLinkedFlows turns alert labels into a flow filter and
// returns up to 50 recent flows that match. Returns ([], "none", nil)
// when no label is specific enough to filter on.
func queryAlertLinkedFlows(ctx context.Context, conn driver.Conn, a *Alert) ([]RecentFlow, string, error) {
	f := FlowFilter{
		Exporter: a.Labels["exporter"],
		SrcAddr:  a.Labels["src_addr"],
		DstAddr:  a.Labels["dst_addr"],
	}
	source := ""
	switch {
	case f.SrcAddr != "" || f.DstAddr != "":
		source = "labels"
	case f.Exporter != "":
		source = "exporter"
	default:
		return nil, "none", nil
	}

	// Window = alert lifetime, but clamp so a 7-day-old alert doesn't
	// scan a week of flows just to populate a modal.
	from := a.OpenedAt
	to := a.LastActiveAt
	if to.IsZero() {
		to = time.Now().UTC()
	}
	if to.Before(from) {
		from, to = to, from
	}
	span := to.Sub(from)
	const minSpan = 60 * time.Second
	const maxSpan = 30 * time.Minute
	if span < minSpan {
		// Pad symmetrically around openedAt so a brand-new alert still
		// shows the flows immediately surrounding the open event.
		half := (minSpan - span) / 2
		from = from.Add(-half)
		to = to.Add(half)
	}
	if to.Sub(from) > maxSpan {
		from = to.Add(-maxSpan)
	}
	tr := AbsoluteRange(from, to)

	// Use the existing list query so SNMP enrichment, IP unmap, and
	// the WHERE-builder edge cases are all reused. Sort newest first.
	// Hidden senders are not left out here, unlike on the flow screens:
	// the alert rules read every sender, so an alert about a pending or
	// since-forgotten device must still show the flows that opened it.
	flows, err := queryFlowsList(ctx, conn, tr, 50, 0, FlowsListSortObserved, FlowsListDirDesc, f, buildWhereAllSenders)
	if err != nil {
		return nil, "", err
	}
	return flows, source, nil
}

// AckAlert appends an acknowledged event for an alert. The alert id
// is the cityHash64-hex returned by QueryAlerts. Only an opened alert
// can be acknowledged; any other state returns ErrAlertNotOpen.
func AckAlert(ctx context.Context, conn driver.Conn, id string, actor string) error {
	return appendStateTransition(ctx, conn, id, "acknowledged", actor, "alert acknowledged by operator")
}

// CloseAlert appends a closed event. Operators may close an opened or
// acknowledged alert before the engine auto-closes it (e.g. a false
// positive); the engine then stays quiet about it until its condition
// clears and fires again. A closed alert returns ErrAlertNotOpen.
func CloseAlert(ctx context.Context, conn driver.Conn, id string, actor string) error {
	return appendStateTransition(ctx, conn, id, "closed", actor, "manually closed by operator")
}

func appendStateTransition(ctx context.Context, conn driver.Conn, id, state, actor, body string) error {
	r, err := lookupAlert(ctx, conn, id)
	if err != nil {
		return err
	}
	switch state {
	case "acknowledged":
		if r.State != "opened" {
			return fmt.Errorf("%w: it is %s", ErrAlertNotOpen, r.State)
		}
	case "closed":
		if r.State != "opened" && r.State != "acknowledged" {
			return fmt.Errorf("%w: it is %s", ErrAlertNotOpen, r.State)
		}
	}
	// State is read from the newest transition rows (AlertStateCTE), so
	// this row must sort after the one it answers even when the two
	// clocks disagree or land in the same millisecond. An ack that ends
	// up after an engine close it raced with is ignored by the CTE. A
	// batch keeps the milliseconds; a bound Exec would truncate ts to
	// the second and could put the ack before the opened row it
	// acknowledges.
	ts := time.Now().UTC().Truncate(time.Millisecond)
	if !ts.After(r.lastTransitionAt) {
		ts = r.lastTransitionAt.UTC().Truncate(time.Millisecond).Add(time.Millisecond)
	}
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO alert_events
		(ts, rule_id, instance_id, severity, state, scope, group_key, title, body, runbook, actor, labels)`)
	if err != nil {
		return fmt.Errorf("store: append %s: %w", state, err)
	}
	if err := batch.Append(
		ts, r.RuleID, r.InstanceID, r.Severity, state, r.Scope, r.GroupKey,
		r.Title, body, r.Runbook, actor, r.Labels,
	); err != nil {
		_ = batch.Abort()
		return fmt.Errorf("store: append %s: %w", state, err)
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("store: append %s: %w", state, err)
	}
	return nil
}
