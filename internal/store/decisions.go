package store

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// NewDevicesSettingKey is the app_settings name of the "new devices"
// site setting, and NewDevicesAuto / NewDevicesApproval its two values.
// In auto mode (the default, and what an install without the setting
// runs in) every sender is listed as a device as soon as it is heard
// from. In approval mode a sender is listed only once an operator has
// added it.
const (
	NewDevicesSettingKey = "new_devices"
	NewDevicesAuto       = "auto"
	NewDevicesApproval   = "approval"
)

// The decisions an operator can record about a sender (migration
// 000028). The newest row per exporter is its decision.
const (
	DecisionAdded   = "added"
	DecisionIgnored = "ignored"
	DecisionCleared = "cleared"
)

// sqlSenderRows is one row per fact about a sender: a forget, a time it
// was heard from, a decision. Grouped by exporter, the predicates below
// say which state it is in. One pass over the tables rather than
// joins, as in SQLForgottenExporters.
const sqlSenderRows = `
    SELECT exporter, forgotten_at AS a_p_forgot, toDateTime64(0, 3, 'UTC') AS a_p_heard,
           toDateTime64(0, 3, 'UTC') AS a_p_decided, '' AS a_p_decision, '' AS a_p_by, '' AS a_p_source
    FROM device_forgotten
    UNION ALL
    SELECT exporter, toDateTime64(0, 3, 'UTC') AS a_p_forgot, last_seen AS a_p_heard,
           toDateTime64(0, 3, 'UTC') AS a_p_decided, '' AS a_p_decision, '' AS a_p_by, toString(source) AS a_p_source
    FROM exporter_last_seen
    UNION ALL
    SELECT exporter, toDateTime64(0, 3, 'UTC') AS a_p_forgot, toDateTime64(0, 3, 'UTC') AS a_p_heard,
           decided_at AS a_p_decided, toString(decision) AS a_p_decision, toString(decided_by) AS a_p_by, '' AS a_p_source
    FROM device_decisions`

// sqlSenderIgnored holds for a sender whose newest decision is
// "ignored". A forget does not undo it: only a later decision does.
const sqlSenderIgnored = `argMax(a_p_decision, a_p_decided) = 'ignored'`

// sqlSenderUndecided holds for a sender that has been heard from and
// has no decision that lists or ignores it: no decision at all, a
// cleared one, or an "added" older than its newest forget. Heard from
// means since that forget, so a forgotten device that an operator
// re-binds a credential to, without it sending anything, is not
// undecided. In approval mode an undecided sender is pending.
const sqlSenderUndecided = `max(a_p_heard) > max(a_p_forgot)
    AND argMax(a_p_decision, a_p_decided) != 'ignored'
    AND NOT (` + sqlSenderAdded + `)`

// sqlSenderAdded holds for a sender whose newest decision is an
// "added" at least as new as its newest forget: the one decision that
// lists it in approval mode.
const sqlSenderAdded = `argMax(a_p_decision, a_p_decided) = 'added' AND max(a_p_decided) >= max(a_p_forgot)`

// sqlApprovalMode holds when the site is in approval mode. Read inside
// the query, so every reader of SQLHiddenExporters sees a mode change
// at once and none of them has to be told the mode.
const sqlApprovalMode = `(SELECT argMax(value_json, updated_at) FROM app_settings WHERE name = '` + NewDevicesSettingKey + `') = '"` + NewDevicesApproval + `"'`

// SQLHiddenExporters selects the exporters that are not devices right
// now:
//
//   - forgotten ones (SQLForgottenExporters, unchanged),
//   - ignored ones, in either mode,
//   - in approval mode, pending ones: heard from, with no decision.
//
// It is the single definition of "hidden": the Devices list and detail,
// the device counts, the exporter_silent and device_unreachable rules
// and the SNMP scheduler all read it, so they cannot disagree about
// which senders are devices. Use it as
// `exporter NOT IN (` + SQLHiddenExporters + `)`.
//
// The API's flow queries use it too (sqlNotHidden in queries.go): the
// summary, the source breakdown, the top-N lists, Investigate and its
// export, the flow and TCP-flag timeseries, the live tail and the
// interface list leave out a hidden sender's rows, so those screens
// cover the same devices as the Devices list. Its data is still stored
// (storage health counts it), the Discovered inbox still reads it, an
// alert's linked flows still show it (the rules read every sender), and
// a sender that stops being hidden is shown again with its history.
const SQLHiddenExporters = `
SELECT exporter FROM (` + SQLForgottenExporters + `)
UNION ALL
SELECT exporter
FROM (` + sqlSenderRows + `
)
GROUP BY exporter
HAVING ` + sqlSenderIgnored + `
    OR (` + sqlApprovalMode + ` AND ` + sqlSenderUndecided + `)`

// IsDeviceHidden reports whether exporter is currently hidden
// (SQLHiddenExporters).
func IsDeviceHidden(ctx context.Context, conn driver.Conn, exporter netip.Addr) (bool, error) {
	var n uint64
	err := conn.QueryRow(ctx, `SELECT count() FROM (`+SQLHiddenExporters+`) WHERE exporter = ?`, toIPv6(exporter)).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("store: is device hidden: %w", err)
	}
	return n > 0, nil
}

// NewDevicesMode returns the site's "new devices" mode: NewDevicesAuto
// unless the setting is stored as approval.
func NewDevicesMode(ctx context.Context, conn driver.Conn) (string, error) {
	var approval uint8
	if err := conn.QueryRow(ctx, `SELECT `+sqlApprovalMode+` AS a_approval`).Scan(&approval); err != nil {
		return "", fmt.Errorf("store: new devices mode: %w", err)
	}
	if approval == 1 {
		return NewDevicesApproval, nil
	}
	return NewDevicesAuto, nil
}

// SetNewDevicesMode stores the "new devices" mode. Switching from auto
// to approval first records an "added" decision for every device that
// is listed now, so none of them disappears; only then is the setting
// written. Listed means what the Devices list can show: heard from
// (exporter_last_seen), walked by SNMP in the last 7 days, or bound to
// an SNMP credential, and not hidden. A device listed only for its
// walks or its binding has never been heard from, so it is not pending
// yet, but without the decision it would become pending with its first
// datagram. Decisions are kept when switching back to auto.
// grandfathered is how many senders got such a decision.
//
// The setting row goes in through a batch, which keeps the
// milliseconds of updated_at: a bound Exec would round it down to the
// second, and of two changes in the same second either could win.
func SetNewDevicesMode(ctx context.Context, conn driver.Conn, mode, actor string) (grandfathered int, err error) {
	if mode != NewDevicesAuto && mode != NewDevicesApproval {
		return 0, fmt.Errorf("store: new devices mode must be %q or %q", NewDevicesAuto, NewDevicesApproval)
	}
	if actor == "" {
		actor = "anonymous"
	}
	cur, err := NewDevicesMode(ctx, conn)
	if err != nil {
		return 0, err
	}
	if mode == NewDevicesApproval && cur != NewDevicesApproval {
		// The mode is still auto here, so SQLHiddenExporters is the
		// forgotten and the ignored senders.
		listed, err := queryExporterAddrs(ctx, conn, `
SELECT exporter
FROM (
    SELECT exporter FROM exporter_last_seen
    UNION ALL
    SELECT exporter FROM device_inventory WHERE polled_at >= now() - INTERVAL 7 DAY
    UNION ALL
    SELECT exporter FROM snmp_credentials
)
WHERE exporter NOT IN (`+SQLHiddenExporters+`)
  AND exporter NOT IN (
    SELECT exporter
    FROM (`+sqlSenderRows+`
    )
    GROUP BY exporter
    HAVING `+sqlSenderAdded+`
  )
GROUP BY exporter`)
		if err != nil {
			return 0, fmt.Errorf("store: set new devices mode: read listed senders: %w", err)
		}
		if err := RecordDeviceDecisions(ctx, conn, listed, DecisionAdded, time.Now().UTC(), actor); err != nil {
			return 0, err
		}
		grandfathered = len(listed)
	}
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO app_settings (name, value_json, updated_at, updated_by)`)
	if err != nil {
		return 0, fmt.Errorf("store: set new devices mode: %w", err)
	}
	if err := batch.Append(NewDevicesSettingKey, `"`+mode+`"`, time.Now().UTC(), actor); err != nil {
		_ = batch.Abort()
		return 0, fmt.Errorf("store: set new devices mode: %w", err)
	}
	if err := batch.Send(); err != nil {
		return 0, fmt.Errorf("store: set new devices mode: %w", err)
	}
	return grandfathered, nil
}

// RecordDeviceDecisions appends one decision row per exporter, all at
// time at. Rows go in through a batch, which keeps at's milliseconds
// and takes IPv6 addresses as they are.
func RecordDeviceDecisions(ctx context.Context, conn driver.Conn, exporters []netip.Addr, decision string, at time.Time, actor string) error {
	switch decision {
	case DecisionAdded, DecisionIgnored, DecisionCleared:
	default:
		return fmt.Errorf("store: record device decision: unknown decision %q", decision)
	}
	if len(exporters) == 0 {
		return nil
	}
	if actor == "" {
		actor = "anonymous"
	}
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO device_decisions (exporter, decision, decided_at, decided_by)`)
	if err != nil {
		return fmt.Errorf("store: record device decision: %w", err)
	}
	for _, e := range exporters {
		if err := batch.Append(toIPv6(e), decision, at.UTC(), actor); err != nil {
			_ = batch.Abort()
			return fmt.Errorf("store: record device decision: %w", err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("store: record device decision: %w", err)
	}
	return nil
}

// AddBoundDevice records an "added" decision for exporter when an
// operator binds an SNMP credential to it in approval mode. A device
// listed only for its binding has no decision, and would otherwise
// become pending, and stop being walked, with the first datagram it
// sends. Nothing is written in auto mode, for an ignored sender (the
// ignore stands until it is cleared), or for one that is already
// added. added says whether a row was written.
func AddBoundDevice(ctx context.Context, conn driver.Conn, exporter netip.Addr, at time.Time, actor string) (added bool, err error) {
	mode, err := NewDevicesMode(ctx, conn)
	if err != nil {
		return false, err
	}
	if mode != NewDevicesApproval {
		return false, nil
	}
	var decided uint64
	if err := conn.QueryRow(ctx, `
SELECT count()
FROM (
    SELECT exporter
    FROM (`+sqlSenderRows+`
    )
    WHERE exporter = ?
    GROUP BY exporter
    HAVING `+sqlSenderIgnored+` OR (`+sqlSenderAdded+`)
)`, toIPv6(exporter)).Scan(&decided); err != nil {
		return false, fmt.Errorf("store: add bound device: %w", err)
	}
	if decided > 0 {
		return false, nil
	}
	if err := RecordDeviceDecisions(ctx, conn, []netip.Addr{exporter}, DecisionAdded, at, actor); err != nil {
		return false, err
	}
	return true, nil
}

// IgnoredExporters returns every sender whose newest decision is
// "ignored". Ingest drops their datagrams; the list is a row per
// ignored sender, read on ingest's allowlist refresh.
func IgnoredExporters(ctx context.Context, conn driver.Conn) ([]netip.Addr, error) {
	out, err := queryExporterAddrs(ctx, conn, `
SELECT exporter
FROM (`+sqlSenderRows+`
)
GROUP BY exporter
HAVING `+sqlSenderIgnored)
	if err != nil {
		return nil, fmt.Errorf("store: ignored exporters: %w", err)
	}
	return out, nil
}

// queryExporterAddrs runs q, which must return one IPv6 column, and
// returns the addresses with IPv4-mapped ones unmapped.
func queryExporterAddrs(ctx context.Context, conn driver.Conn, q string) ([]netip.Addr, error) {
	rows, err := conn.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []netip.Addr
	for rows.Next() {
		var a netip.Addr
		if err := rows.Scan(&a); err != nil {
			return nil, err
		}
		out = append(out, a.Unmap())
	}
	return out, rows.Err()
}

// Discovered sender states.
const (
	DiscoveredPending = "pending"
	DiscoveredIgnored = "ignored"
)

// DiscoveredSender is one row of the Discovered inbox: a sender that
// is pending (approval mode only) or ignored.
type DiscoveredSender struct {
	Exporter string `json:"exporter"`
	State    string `json:"state"`
	// Sources is what it sends, from exporter_last_seen: "flows",
	// "counters" (sFlow interface counter samples) and "health"
	// (NetFlow v9 / IPFIX datagrams, templates included).
	Sources []string `json:"sources"`
	// LastHeard is nil for an ignored sender not heard from within
	// exporter_last_seen's 30 days.
	LastHeard *time.Time `json:"last_heard"`
	// Flows5m is the flow rows stored for it in the last 5 minutes.
	Flows5m uint64 `json:"flows_5m"`
	// DecidedBy and DecidedAt say who ignored it and when; unset for a
	// pending sender.
	DecidedBy string     `json:"decided_by,omitempty"`
	DecidedAt *time.Time `json:"decided_at,omitempty"`
}

// DiscoveredPage is one bounded page of the inbox, with the totals a
// caller needs to say how much it is not showing.
type DiscoveredPage struct {
	Mode         string             `json:"mode"`
	State        string             `json:"state"`
	Rows         []DiscoveredSender `json:"rows"`
	Total        uint64             `json:"total"`
	PendingTotal uint64             `json:"pending_total"`
	IgnoredTotal uint64             `json:"ignored_total"`
	Limit        int                `json:"limit"`
	Offset       int                `json:"offset"`
}

// sqlDiscoveredStates is one row per pending or ignored sender. In auto
// mode nothing is pending: undecided senders are listed as devices.
const sqlDiscoveredStates = `
SELECT exporter,
       multiIf(` + sqlSenderIgnored + `, 'ignored',
               ` + sqlApprovalMode + ` AND ` + sqlSenderUndecided + `, 'pending',
               '') AS a_d_state,
       max(a_p_heard) AS a_d_heard,
       arraySort(groupUniqArrayIf(a_p_source, a_p_source != '')) AS a_d_sources,
       max(a_p_decided) AS a_d_decided,
       argMax(a_p_by, a_p_decided) AS a_d_by
FROM (` + sqlSenderRows + `
)
GROUP BY exporter
HAVING a_d_state != ''`

// QueryDiscovered returns the senders in state (DiscoveredPending or
// DiscoveredIgnored) in address order, limit rows from offset, plus
// how many there are in each state. Address order keeps a page's
// contents still between calls: last-heard times change with every
// ingest flush, and paging by them would skip and repeat senders. The
// five-minute flow count reads only the page's exporters, so an empty
// page scans no flows.
func QueryDiscovered(ctx context.Context, conn driver.Conn, state string, limit, offset int) (*DiscoveredPage, error) {
	if state != DiscoveredPending && state != DiscoveredIgnored {
		return nil, fmt.Errorf("store: query discovered: unknown state %q", state)
	}
	mode, err := NewDevicesMode(ctx, conn)
	if err != nil {
		return nil, err
	}
	page := &DiscoveredPage{Mode: mode, State: state, Rows: []DiscoveredSender{}, Limit: limit, Offset: offset}
	if err := conn.QueryRow(ctx, `
SELECT countIf(a_d_state = 'pending'), countIf(a_d_state = 'ignored')
FROM (`+sqlDiscoveredStates+`)`).Scan(&page.PendingTotal, &page.IgnoredTotal); err != nil {
		return nil, fmt.Errorf("store: query discovered totals: %w", err)
	}
	page.Total = page.PendingTotal
	if state == DiscoveredIgnored {
		page.Total = page.IgnoredTotal
	}
	rows, err := conn.Query(ctx, `
WITH page AS (
    SELECT exporter, a_d_heard, a_d_sources, a_d_decided, a_d_by
    FROM (`+sqlDiscoveredStates+`)
    WHERE a_d_state = ?
    ORDER BY exporter
    LIMIT ? OFFSET ?
)
SELECT p.exporter, p.a_d_heard, p.a_d_sources, p.a_d_decided, p.a_d_by,
       ifNull(f.a_d_flows, toUInt64(0)) AS a_d_flows_5m
FROM page AS p
LEFT JOIN (
    SELECT exporter, count() AS a_d_flows
    FROM flows
    WHERE observed >= now() - INTERVAL 5 MINUTE
      AND exporter IN (SELECT exporter FROM page)
    GROUP BY exporter
) AS f ON p.exporter = f.exporter
ORDER BY p.exporter`, state, uint64(limit), uint64(offset))
	if err != nil {
		return nil, fmt.Errorf("store: query discovered: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			exporter netip.Addr
			heard    time.Time
			sources  []string
			decided  time.Time
			by       string
			s        DiscoveredSender
		)
		if err := rows.Scan(&exporter, &heard, &sources, &decided, &by, &s.Flows5m); err != nil {
			return nil, fmt.Errorf("store: scan discovered: %w", err)
		}
		s.Exporter = exporter.Unmap().String()
		s.State = state
		s.Sources = discoveredSources(sources)
		if heard.Unix() > 0 {
			s.LastHeard = &heard
		}
		if state == DiscoveredIgnored {
			s.DecidedBy = by
			s.DecidedAt = &decided
		}
		page.Rows = append(page.Rows, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: query discovered: %w", err)
	}
	return page, nil
}

// discoveredSources maps exporter_last_seen's sources to the three the
// inbox shows: netflow_v9 and ipfix are both exporter-health datagram
// counts.
func discoveredSources(raw []string) []string {
	var flows, counters, health bool
	for _, s := range raw {
		switch s {
		case "flows":
			flows = true
		case "counters":
			counters = true
		case "netflow_v9", "ipfix":
			health = true
		}
	}
	out := make([]string, 0, 3)
	if flows {
		out = append(out, "flows")
	}
	if counters {
		out = append(out, "counters")
	}
	if health {
		out = append(out, "health")
	}
	return out
}
