package store

import (
	"context"
	"fmt"
	"math"
	"net/netip"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// TimeRange represents either a trailing window (From.IsZero(), To.IsZero(),
// Window > 0) or an absolute range (both From and To set). Queries use
// Predicate() to get the SQL fragment and bound args.
type TimeRange struct {
	Window time.Duration // trailing window; used when From/To are zero
	From   time.Time     // absolute start (inclusive)
	To     time.Time     // absolute end (exclusive)
}

// TrailingWindow returns a TimeRange for a trailing window of the given
// duration. This is the backwards-compatible default.
func TrailingWindow(d time.Duration) TimeRange {
	if d <= 0 {
		d = 5 * time.Minute
	}
	return TimeRange{Window: d}
}

// AbsoluteRange returns a TimeRange for an absolute [from, to) interval.
// The span is clamped to 168h (7 days) to keep ClickHouse queries bounded.
func AbsoluteRange(from, to time.Time) TimeRange {
	if to.Before(from) {
		from, to = to, from
	}
	const maxSpan = 168 * time.Hour
	if to.Sub(from) > maxSpan {
		from = to.Add(-maxSpan)
	}
	return TimeRange{From: from, To: to}
}

// IsAbsolute returns true when From and To are both set.
func (tr TimeRange) IsAbsolute() bool {
	return !tr.From.IsZero() && !tr.To.IsZero()
}

// Seconds returns the span in seconds — either the window duration or
// the absolute range span.
func (tr TimeRange) Seconds() float64 {
	if tr.IsAbsolute() {
		return tr.To.Sub(tr.From).Seconds()
	}
	return tr.Window.Seconds()
}

// WindowDuration returns the effective window for display purposes.
func (tr TimeRange) WindowDuration() time.Duration {
	if tr.IsAbsolute() {
		return tr.To.Sub(tr.From)
	}
	return tr.Window
}

// Predicate returns the SQL WHERE fragment and bound args for the time
// column named col (e.g. "observed" or "ts").
func (tr TimeRange) Predicate(col string) (string, []any) {
	if tr.IsAbsolute() {
		return col + " >= ? AND " + col + " < ?", []any{tr.From, tr.To}
	}
	w := tr.Window
	if w <= 0 {
		w = 5 * time.Minute
	}
	return col + " >= now() - INTERVAL ? SECOND", []any{uint64(w.Seconds())}
}

// SQL fragments that compute the latest SNMP enrichment per
// (exporter) and per (exporter, ifindex). Inlined into per-query
// CTEs so we don't depend on a SELECT FINAL on the underlying
// MergeTrees (which are append-only by design — see VISION.md §4.2
// and migration 000003_snmp.sql).
const sqlLatestInventory = `
SELECT exporter,
       argMax(sys_name, polled_at)     AS sys_name,
       argMax(sys_location, polled_at) AS sys_location
FROM device_inventory
WHERE polled_at >= now() - INTERVAL 7 DAY
GROUP BY exporter`

// sqlLatestSNMPInterfaces reads each interface's newest walked name and
// alias from device_snmp_interfaces_latest (migration 000021), over the
// 7 days every reader of that table uses. It used to take them from
// device_snmp_interfaces, which holds a row per interface per walk:
// the interface list re-read 7 days of walks of every interface on
// every request, twice. The latest table holds the row with the
// highest polled_at per interface (a few until parts merge, hence the
// argMax), and that row is inside the 7 days exactly when any of the
// interface's walks is, so the answer is the same.
const sqlLatestSNMPInterfaces = `
SELECT exporter, ifindex,
       argMax(if_descr, polled_at) AS if_descr,
       argMax(if_alias, polled_at) AS if_alias
FROM device_snmp_interfaces_latest
WHERE polled_at >= now() - INTERVAL 7 DAY
GROUP BY exporter, ifindex`

// sqlKnownInterfaces selects the (exporter, ifindex) pairs known for a
// device from either source, for the interface count on the Devices
// list and detail:
//
//   - interfaces with at least one counter sample in the range, read
//     from ctrTable with ctrPred (counterRangeSource: the per-minute
//     rollup over the range widened to whole minutes, or the samples
//     while the backfill has not reached the range), as the interface
//     list reads them; only sFlow exporters send these, and
//   - interfaces in the SNMP interface table: device_snmp_interfaces_latest,
//     over the 7 days every reader of that table uses.
//
// It is a UNION ALL: an interface both sources know appears twice, and
// the SNMP table can hold several rows for one until its parts merge,
// so callers count uniqExact(ifindex), never rows. Both exporter
// columns are IPv6 written in the same mapped form (toIPv6), so they
// compare as they are.
//
// exporterPred is "" or a predicate starting with " AND ", applied to
// both halves: its placeholders bind after ctrPred's, and once more for
// the second half.
func sqlKnownInterfaces(ctrTable, ctrPred, exporterPred string) string {
	return `
    SELECT exporter, ifindex
    FROM ` + ctrTable + `
    WHERE ` + ctrPred + exporterPred + `
    UNION ALL
    SELECT exporter, ifindex
    FROM device_snmp_interfaces_latest
    WHERE polled_at >= now() - INTERVAL 7 DAY` + exporterPred
}

// Summary captures the aggregate view used by /api/summary and the
// Overview tab. All counts are computed over the trailing window
// passed to QuerySummary.
type Summary struct {
	Window     time.Duration `json:"window"`
	Flows      uint64        `json:"flows"`
	Bytes      uint64        `json:"bytes"`
	Packets    uint64        `json:"packets"`
	Exporters  uint64        `json:"exporters"`
	Newest     time.Time     `json:"newest"`
	Oldest     time.Time     `json:"oldest"`
}

// InterfaceRow is the row shape returned by /api/interfaces. It
// summarises one (exporter, ifindex) pair over the requested window:
// the newest rate and the highest rate in the window. From counters
// (Source "counters") each is an average over about a minute, a span of
// the per-minute rollup (counter_rollup.go); from flow records, over
// one flow bucket (flowRateStep).
type InterfaceRow struct {
	Exporter      string    `json:"exporter"`
	SysName       string    `json:"sys_name"` // populated when SNMP has walked the exporter
	IfIndex       uint32    `json:"ifindex"`
	IfDescr       string    `json:"if_descr"` // e.g. Te1/0/47, populated when SNMP has walked
	IfAlias       string    `json:"if_alias"` // operator description, optional
	LastSeen      time.Time `json:"last_seen"`
	InBpsLatest   uint64    `json:"in_bps_latest"`
	OutBpsLatest  uint64    `json:"out_bps_latest"`
	InBpsPeak     uint64    `json:"in_bps_peak"`
	OutBpsPeak    uint64    `json:"out_bps_peak"`
	Source        string    `json:"source"`
}

// InterfaceTimeseries is the JSON-friendly response for
// /api/interfaces/{exp}/{ifindex}/timeseries. Source is "counters"
// when the points are counter-sample diffs, and "flows" when the
// interface had no counter samples in the range and the points are
// estimated from flow records (interfaces_flows.go, VISION.md §3.3).
// With no points at all it reads "counters".
type InterfaceTimeseries struct {
	Exporter      string                  `json:"exporter"`
	SysName       string                  `json:"sys_name"`
	IfIndex       uint32                  `json:"ifindex"`
	IfDescr       string                  `json:"if_descr"`
	IfAlias       string                  `json:"if_alias"`
	WindowSeconds int                     `json:"window_seconds"`
	Source        string                  `json:"source"`
	// StepSeconds is what one point averages over: 0 when each point is
	// one counter-sample step (ranges up to an hour), 60 when each is
	// the ~1-minute span of the counter rollup (longer ranges), and the
	// flow bucket when Source is "flows".
	StepSeconds   int                     `json:"step_seconds"`
	Points        []InterfaceTimeseriesPt `json:"points"`
}

type InterfaceTimeseriesPt struct {
	Ts     time.Time `json:"ts"`
	InBps  uint64    `json:"in_bps"`
	OutBps uint64    `json:"out_bps"`
}

// RecentFlow is the row shape returned by /api/flows/recent. It mirrors
// the canonical record.Flow but with JSON-friendly types. TCPFlags is
// the OR of flags observed across the flow's lifetime — useful for
// the drawer raw-record view's flag-decode badge. 0 for non-TCP
// records.
type RecentFlow struct {
	Observed       time.Time `json:"observed"`
	Exporter       string    `json:"exporter"`
	ExporterName   string    `json:"exporter_name"` // sys_name when SNMP has walked
	SrcAddr        string    `json:"src_addr"`
	DstAddr        string    `json:"dst_addr"`
	SrcPort        uint16    `json:"src_port"`
	DstPort        uint16    `json:"dst_port"`
	Proto          uint8     `json:"proto"`
	Bytes          uint64    `json:"bytes"`
	Packets        uint64    `json:"packets"`
	InputIfIndex   uint32    `json:"input_ifindex"`
	OutputIfIndex  uint32    `json:"output_ifindex"`
	SrcAS          uint32    `json:"src_as"`
	DstAS          uint32    `json:"dst_as"`
	TCPFlags       uint8     `json:"tcp_flags"`
	Source         string    `json:"source"`
	// SamplingRate is the 1-in-N rate Bytes and Packets were already
	// multiplied by at ingest. Above 1 the row is an estimate built
	// from one sampled packet; 0 means no rate was applied.
	SamplingRate uint32 `json:"sampling_rate"`
}

// StorageHealth captures ClickHouse-side write health for the
// Overview Storage panel. Insert lag is the gap between now and the
// most recent flow row's observed timestamp — under healthy ingest
// it stays under a second. Recent rate is rows/sec computed over
// the last 60s.
type StorageHealth struct {
	InsertLagSeconds   float64   `json:"insert_lag_seconds"`
	RowsPerSecRecent   float64   `json:"rows_per_sec_recent"`
	RowsLast60s        uint64    `json:"rows_last_60s"`
	NewestObserved     time.Time `json:"newest_observed"`
	OldestObserved     time.Time `json:"oldest_observed"`
	FlowsRows          uint64    `json:"flows_rows_estimate"`
	IfaceCounterRows   uint64    `json:"iface_counter_samples_rows_estimate"`
	DeviceInventoryRows uint64   `json:"device_inventory_rows_estimate"`
	// ServerTime is ClickHouse's clock when the figures were read, so a
	// reader can age NewestObserved / OldestObserved without its own.
	ServerTime time.Time `json:"server_time"`
	// FlowsTTLDays is the flows table's configured TTL in days; 0
	// (omitted) when its TTL expression could not be read.
	FlowsTTLDays int `json:"flows_ttl_days,omitempty"`
}

// QueryStorageHealth returns first-class write/lag indicators read
// from ClickHouse system tables and the flows table directly.
// Cheap — part metadata from system tables and an aggregate over the
// trailing minute on flows, so its cost tracks one minute of ingest
// however much history is retained.
func QueryStorageHealth(ctx context.Context, conn driver.Conn) (StorageHealth, error) {
	var h StorageHealth
	// The trailing minute gives the rate and, whenever it holds a row,
	// the newest timestamp as well: a row newer than every row in the
	// window would itself fall inside it. Reading only that minute is
	// what keeps this endpoint cheap, since the sort key starts with
	// toStartOfMinute(observed). The previous trailing-24h aggregate
	// read ~100M rows (~800 MiB) per call at ~1.4k flows/s.
	var serverNow, newestRecent time.Time
	if err := conn.QueryRow(ctx, `
SELECT now64(3) AS server_now, count() AS rows_60s, max(observed) AS newest
FROM flows
WHERE observed >= now() - INTERVAL 60 SECOND`).Scan(
		&serverNow,
		&h.RowsLast60s,
		&newestRecent,
	); err != nil {
		return h, fmt.Errorf("store: query storage health flows: %w", err)
	}
	h.ServerTime = serverNow
	h.RowsPerSecRecent = float64(h.RowsLast60s) / 60
	// Part metadata: the retention floor, and the newest timestamp when
	// nothing arrived in the last minute. Every active part records the
	// min/max of the partition column (PARTITION BY toYYYYMMDD(observed)),
	// so both cost nothing to read and cover all retained history: a
	// feed that stopped three days ago reads as three days of lag, not
	// as an empty table. The floor is approximate: a part keeps the
	// minimum it was written with until it is rewritten, so once the
	// TTL has removed the start of the oldest day, min_time can be up
	// to a day earlier than the oldest row left. Active parts only, so
	// detached / merged-away parts don't skew the answer.
	var partsNewest time.Time
	partsErr := conn.QueryRow(ctx, `
SELECT coalesce(min(min_time), toDateTime(0)), coalesce(max(max_time), toDateTime(0))
FROM system.parts
WHERE database = currentDatabase()
  AND table = 'flows'
  AND active = 1`).Scan(&h.OldestObserved, &partsNewest)
	switch {
	case h.RowsLast60s > 0:
		h.NewestObserved = newestRecent
	case partsErr != nil:
		return h, fmt.Errorf("store: query storage health parts: %w", partsErr)
	default:
		// The epoch when the table is empty, which the panel reads as
		// "no flows" rather than as a lag.
		h.NewestObserved = partsNewest
	}
	if partsErr != nil {
		// Only the retention floor is missing: the panel shows "—"
		// for oldest when it is zero.
		h.OldestObserved = time.Time{}
	}
	h.InsertLagSeconds = serverNow.Sub(h.NewestObserved).Seconds()
	// Per-table row count estimates. system.tables.total_rows is an
	// estimate (replicated/sharded clusters report partial values),
	// fine for the Storage panel. engine_full carries the table's TTL
	// expression, read for flows only.
	rows, err := conn.Query(ctx, `
SELECT name, ifNull(total_rows, 0) AS total_rows, engine_full
FROM system.tables
WHERE database = currentDatabase()
  AND name IN ('flows', 'iface_counter_samples', 'device_inventory')`)
	if err != nil {
		return h, fmt.Errorf("store: query storage tables: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, engineFull string
		var total uint64
		if err := rows.Scan(&name, &total, &engineFull); err != nil {
			return h, fmt.Errorf("store: scan storage table: %w", err)
		}
		switch name {
		case "flows":
			h.FlowsRows = total
			h.FlowsTTLDays, _ = ttlDays(engineFull)
		case "iface_counter_samples":
			h.IfaceCounterRows = total
		case "device_inventory":
			h.DeviceInventoryRows = total
		}
	}
	return h, rows.Err()
}

// ExporterHealthRow is one (exporter, source) aggregate over the
// trailing window. LossPct = seq_gaps / (seq_gaps + datagrams) when
// datagrams > 0; 0 when there's been no traffic.
type ExporterHealthRow struct {
	Exporter   string  `json:"exporter"`
	SysName    string  `json:"sys_name"`
	Source     string  `json:"source"`
	Datagrams  uint64  `json:"datagrams"`
	SeqGaps    uint64  `json:"seq_gaps"`
	LossPct    float64 `json:"loss_pct"`
	LastSeen   time.Time `json:"last_seen"`
}

// QueryExporterHealth aggregates per-(exporter, source) datagram +
// gap counts from the exporter_health table over the time range.
// LEFT JOINs SNMP inventory for the human sys_name.
//
// Hidden senders are left out (SQLHiddenExporters), so the Overview
// loss panel and its "gaps on N exporters" count cover the same
// devices as the device counts beside them. The last-seen column is
// named a_h_last_seen because the hidden-exporters subquery reads
// exporter_last_seen.last_seen.
func QueryExporterHealth(ctx context.Context, conn driver.Conn, tr TimeRange) ([]ExporterHealthRow, error) {
	pred, args := tr.Predicate("ts")
	q := `
WITH inv AS (` + sqlLatestInventory + `)
SELECT
    e.exporter,
    ifNull(inv.sys_name, '') AS sys_name,
    e.source,
    sum(e.datagrams) AS datagrams,
    sum(e.seq_gaps)  AS seq_gaps,
    max(e.ts)        AS a_h_last_seen
FROM exporter_health AS e
LEFT JOIN inv ON e.exporter = inv.exporter
WHERE (` + pred + `)
  AND e.exporter NOT IN (` + SQLHiddenExporters + `)
GROUP BY e.exporter, sys_name, e.source
ORDER BY seq_gaps DESC, datagrams DESC`
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query exporter health: %w", err)
	}
	defer rows.Close()
	out := make([]ExporterHealthRow, 0, 16)
	for rows.Next() {
		var r ExporterHealthRow
		var exp netip.Addr
		if err := rows.Scan(&exp, &r.SysName, &r.Source, &r.Datagrams, &r.SeqGaps, &r.LastSeen); err != nil {
			return nil, fmt.Errorf("store: scan exporter health row: %w", err)
		}
		r.Exporter = exp.Unmap().String()
		denom := r.Datagrams + r.SeqGaps
		if denom > 0 {
			r.LossPct = float64(r.SeqGaps) / float64(denom) * 100
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SourceBreakdown is one row per ingest source label observed in the
// flows table over the window — typically "netflow_v5", "netflow_v9",
// "ipfix", "sflow", "gnmi". The Overview tab uses this to show stream
// health per protocol family.
type SourceBreakdown struct {
	Source    string `json:"source"`
	Flows     uint64 `json:"flows"`
	Bytes     uint64 `json:"bytes"`
	Packets   uint64 `json:"packets"`
	Exporters uint64 `json:"exporters"`
}

// QuerySourceBreakdown returns one row per ingest source observed
// over the supplied time range, ordered by flow count desc. Hidden
// senders' flows are left out (sqlNotHidden), so a source's exporter
// count stays within the number of devices listed.
func QuerySourceBreakdown(ctx context.Context, conn driver.Conn, tr TimeRange) ([]SourceBreakdown, error) {
	pred, args := tr.Predicate("observed")
	q := `
SELECT source,
       count()        AS flows,
       sum(bytes)     AS bytes,
       sum(packets)   AS packets,
       uniq(exporter) AS exporters
FROM flows
WHERE ` + pred + `
  AND ` + sqlNotHidden("") + `
GROUP BY source
ORDER BY flows DESC`
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query source breakdown: %w", err)
	}
	defer rows.Close()
	out := make([]SourceBreakdown, 0, 4)
	for rows.Next() {
		var s SourceBreakdown
		if err := rows.Scan(&s.Source, &s.Flows, &s.Bytes, &s.Packets, &s.Exporters); err != nil {
			return nil, fmt.Errorf("store: scan source breakdown: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// QuerySummary returns aggregate stats over the supplied time range.
// Hidden senders' flows are left out (sqlNotHidden).
func QuerySummary(ctx context.Context, conn driver.Conn, tr TimeRange) (Summary, error) {
	pred, args := tr.Predicate("observed")
	q := `
SELECT
    count() AS flows,
    sum(bytes) AS bytes,
    sum(packets) AS packets,
    uniq(exporter) AS exporters,
    max(observed) AS newest,
    min(observed) AS oldest
FROM flows
WHERE ` + pred + `
  AND ` + sqlNotHidden("")
	row := conn.QueryRow(ctx, q, args...)
	var s Summary
	s.Window = tr.WindowDuration()
	if err := row.Scan(&s.Flows, &s.Bytes, &s.Packets, &s.Exporters, &s.Newest, &s.Oldest); err != nil {
		return s, fmt.Errorf("store: query summary: %w", err)
	}
	return s, nil
}

// queryCounterInterfaces is the counter-sample half of QueryInterfaces
// (interfaces_flows.go): the pairs that produced at least one counter
// sample in the range, by peak in_bps + out_bps.
//
// It reads the per-minute rollup (counter_rollup.go), not the samples,
// so its cost grows with interfaces x minutes, not with samples. Every
// minute that overlaps the range counts whole (rollupBucketPredicate).
// Rates are those of the rollup's spans: peak is the highest span rate,
// about a 1-minute average, and latest is the rate of the newest span,
// the one ending at the interface's newest sample. An interface whose
// only sample in the range is one is listed with no rate.
//
// With rollup false (counterRollupCovers: the backfill has not reached
// the start of the range yet), it reads the samples instead, one rate
// per sample step, as it did before the rollup
// (counterInterfacesSamplesSQL).
func queryCounterInterfaces(ctx context.Context, conn driver.Conn, tr TimeRange, exporter string, rollup bool) (rows []InterfaceRow, total uint64, err error) {
	_, rangePred, args := counterRangeSource(tr, rollup)
	exporterPredicate := ""
	if exporter != "" {
		addr, err := netip.ParseAddr(exporter)
		if err != nil {
			return nil, 0, fmt.Errorf("store: invalid exporter address: %w", err)
		}
		exporterPredicate = " AND exporter = ?"
		args = append(args, toIPv6(addr))
	}
	limit := ""
	if exporter == "" {
		limit = fmt.Sprintf("\nLIMIT %d", interfacesListLimit)
	}
	where := rangePred + exporterPredicate + `
      AND ` + sqlNotHidden("")
	aggSQL := counterInterfacesRollupSQL(where)
	if !rollup {
		aggSQL = counterInterfacesSamplesSQL(where)
	}
	q := `
WITH
` + aggSQL + `,
inv AS (` + sqlLatestInventory + `),
sif AS (` + sqlLatestSNMPInterfaces + `)
SELECT
    a.exporter,
    ifNull(inv.sys_name, '') AS sys_name,
    a.ifindex,
    ifNull(sif.if_descr, '') AS if_descr,
    ifNull(sif.if_alias, '') AS if_alias,
    a.last_seen, a.in_latest, a.out_latest, a.in_peak, a.out_peak,
    count() OVER () AS a_total
FROM agg AS a
LEFT JOIN inv ON a.exporter = inv.exporter
LEFT JOIN sif ON a.exporter = sif.exporter AND a.ifindex = sif.ifindex
ORDER BY (a.in_peak + a.out_peak) DESC` + limit
	res, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("store: query interfaces: %w", err)
	}
	defer func() { _ = res.Close() }()
	out := make([]InterfaceRow, 0, 16)
	for res.Next() {
		var (
			r        InterfaceRow
			exporter netip.Addr
		)
		if err := res.Scan(
			&exporter, &r.SysName, &r.IfIndex, &r.IfDescr, &r.IfAlias,
			&r.LastSeen, &r.InBpsLatest, &r.OutBpsLatest, &r.InBpsPeak, &r.OutBpsPeak,
			&total,
		); err != nil {
			return nil, 0, fmt.Errorf("store: scan interface: %w", err)
		}
		r.Exporter = exporter.Unmap().String()
		r.Source = "counters"
		out = append(out, r)
	}
	if err := res.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// interfacesListLimit caps /api/interfaces across all exporters. With
// one exporter named, all of its interfaces are listed.
const interfacesListLimit = 50

// QueryExportersHeard counts the exporters heard from in the last
// `within`: any flow record, sFlow counter sample, or NetFlow v9 / IPFIX
// datagram, per exporter_last_seen (migration 000022). An sFlow agent on
// a quiet link can go minutes without a flow sample while sending
// counter samples every few seconds, so counting flows alone undercounts
// what is reporting. The table holds only each exporter's newest time,
// so the window always ends now. Hidden senders (SQLHiddenExporters:
// ignored, or pending approval) are not counted, so the count stays
// within the number of devices listed.
func QueryExportersHeard(ctx context.Context, conn driver.Conn, within time.Duration) (uint64, error) {
	var n uint64
	err := conn.QueryRow(ctx, `
SELECT uniqExact(exporter)
FROM exporter_last_seen
WHERE last_seen >= now64(3, 'UTC') - toIntervalMillisecond(?)
  AND exporter NOT IN (`+SQLHiddenExporters+`)`, uint64(within.Milliseconds())).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: query exporters heard: %w", err)
	}
	return n, nil
}

// QueryInterfaceTimeseries returns one interface's in/out bits per
// second over the range, from its counter samples. Counter samples
// carry ABSOLUTE octets; a rate is the difference of two samples over
// the time between them. A counter that went back (rollover, device
// reboot) reads as 0.
//
// Up to counterSeriesRawMaxSeconds of range, there is a point per
// sample step (StepSeconds 0), read from the samples; also over a
// longer range the rollup's backfill has not reached yet
// (counterRollupCovers). Over longer ranges there is a point per minute, the rollup's spans
// (counter_rollup.go), each an average over about a minute
// (StepSeconds 60), so a day is 1 440 points rather than 43 200 and a
// week of range does not read a week of samples.
//
// With no counter samples in the range, the points are estimated from
// flow records (Source "flows", StepSeconds the flow bucket).
func QueryInterfaceTimeseries(ctx context.Context, conn driver.Conn, exporter netip.Addr, ifindex uint32, tr TimeRange) (*InterfaceTimeseries, error) {
	var (
		q    string
		args []any
		step int
	)
	useRollup := false
	if tr.Seconds() > counterSeriesRawMaxSeconds {
		// Until the backfill reaches the start of the range, per sample,
		// as before the rollup.
		covers, err := counterRollupCovers(ctx, conn, tr)
		if err != nil {
			return nil, err
		}
		useRollup = covers
	}
	if useRollup {
		bucketPred, bucketArgs := rollupBucketPredicate(tr)
		step = int(counterRollupStep.Seconds())
		q = `
SELECT l_ts AS ts, toUInt64(in_bps), toUInt64(out_bps), dt_ms > 0 AS valid
FROM (` + counterSpansSQL(bucketPred+" AND exporter = ? AND ifindex = ?") + `)
ORDER BY ts`
		args = append(append(args, bucketArgs...), toIPv6(exporter), ifindex)
	} else {
		// The first sample in the range has no sample before it: no point.
		// (lagInFrame gives it the epoch and 0, which read as a small,
		// false rate.)
		tsPred, tsArgs := tr.Predicate("ts")
		q = `
WITH diffed AS (
    SELECT
        ts,
        row_number() OVER w AS rn,
        toFloat64(in_octets - lagInFrame(in_octets) OVER w) AS d_in,
        toFloat64(out_octets - lagInFrame(out_octets) OVER w) AS d_out,
        date_diff('millisecond', lagInFrame(ts) OVER w, ts) AS dt_ms
    FROM iface_counter_samples
    WHERE exporter = ? AND ifindex = ?
      AND ` + tsPred + `
    WINDOW w AS (ORDER BY ts ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)
)
SELECT
    ts,
    toUInt64(if(d_in  >= 0 AND dt_ms > 0, d_in  * 8000 / dt_ms, 0)) AS in_bps,
    toUInt64(if(d_out >= 0 AND dt_ms > 0, d_out * 8000 / dt_ms, 0)) AS out_bps,
    rn > 1 AND dt_ms > 0 AS valid
FROM diffed
ORDER BY ts`
		args = append([]any{toIPv6(exporter), ifindex}, tsArgs...)
	}
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query interface timeseries: %w", err)
	}
	defer rows.Close()
	out := &InterfaceTimeseries{
		Exporter:      exporter.Unmap().String(),
		IfIndex:       ifindex,
		WindowSeconds: int(tr.Seconds()),
		Source:        "counters",
		StepSeconds:   step,
		Points:        make([]InterfaceTimeseriesPt, 0, 64),
	}
	// A row with valid 0 is a sample (or minute) with nothing before it
	// in the range: no rate, but the interface has counter samples here.
	hasCounters := false
	for rows.Next() {
		var (
			p     InterfaceTimeseriesPt
			valid uint8
		)
		if err := rows.Scan(&p.Ts, &p.InBps, &p.OutBps, &valid); err != nil {
			return nil, fmt.Errorf("store: scan ts point: %w", err)
		}
		hasCounters = true
		if valid == 1 {
			out.Points = append(out.Points, p)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !hasCounters {
		// No counter samples for this interface in the range: estimate
		// from flow records and say so.
		pts, err := queryFlowInterfaceTimeseries(ctx, conn, exporter, ifindex, tr)
		if err != nil {
			return nil, err
		}
		if len(pts) > 0 {
			out.Points = pts
			out.Source = "flows"
			out.StepSeconds = flowRateStep(tr)
		}
	}

	// SNMP enrichment — non-fatal if missing.
	const qm = `
SELECT
    argMax(sys_name, polled_at)
FROM device_inventory
WHERE polled_at >= now() - INTERVAL 7 DAY AND exporter = ?
GROUP BY exporter`
	_ = conn.QueryRow(ctx, qm, toIPv6(exporter)).Scan(&out.SysName)

	const qif = `
SELECT
    argMax(if_descr, polled_at),
    argMax(if_alias, polled_at)
FROM device_snmp_interfaces
WHERE polled_at >= now() - INTERVAL 7 DAY AND exporter = ? AND ifindex = ?
GROUP BY exporter, ifindex`
	_ = conn.QueryRow(ctx, qif, toIPv6(exporter), ifindex).Scan(&out.IfDescr, &out.IfAlias)
	return out, nil
}

// Device is one exporter's traffic summary over a window. Returned by
// /api/devices. The platform infers exporters from observed flows;
// SNMP-driven inventory enrichment (model, OS, uptime, location)
// arrives in a later slice.
type Device struct {
	Exporter    string    `json:"exporter"`
	SysName     string    `json:"sys_name"`     // populated from device_inventory when SNMP has walked
	SysLocation string    `json:"sys_location"` // populated from device_inventory when SNMP has walked; left-rail uses it to group exporters by site
	// SysObjectID and SysDescr are the latest walked sysObjectID and
	// sysDescr from device_inventory: what the device list names the
	// vendor and model from. Empty when SNMP has not walked the device.
	SysObjectID string `json:"sys_object_id"`
	SysDescr    string `json:"sys_descr"`
	Flows       uint64    `json:"flows"`
	Bytes       uint64    `json:"bytes"`
	Packets     uint64    `json:"packets"`
	FirstSeen   time.Time `json:"first_seen"`
	LastSeen    time.Time `json:"last_seen"`   // epoch when SNMP knows the device but no flow records in window
	// IfaceCount is the number of distinct interfaces known for the
	// device: with a counter sample in the range, or in the SNMP
	// interface table (walked in the last 7 days). One in both counts once.
	IfaceCount  uint64    `json:"iface_count"`
	LastWalked  time.Time `json:"last_walked"` // latest polled_at from device_inventory; epoch when never walked
	// SNMPIntervalSec is the walk interval of the SNMP credential bound
	// to the device, 0 when none is bound (the snmp service then uses
	// its own default). It says how old last_walked may be before SNMP
	// has stopped answering.
	SNMPIntervalSec uint32 `json:"snmp_interval_sec"`
	// LastHeard is when anything was last received from the exporter
	// (flow records, counter samples, NetFlow v9 / IPFIX datagrams), per
	// exporter_last_seen. Unlike LastSeen it does not depend on the
	// query's time range, with one fallback: an exporter that has no row
	// in that table (30-day TTL) but has flow records in the range gets
	// the newest of those, capped at ClickHouse's clock. Nil (omitted)
	// when never heard from.
	LastHeard *time.Time `json:"last_heard,omitempty"`
}

// ServerNow is the ClickHouse server's clock: the clock that stamps
// exporter_last_seen, so the one to age a device's last_heard against.
func ServerNow(ctx context.Context, conn driver.Conn) (time.Time, error) {
	var now time.Time
	if err := conn.QueryRow(ctx, `SELECT now64(3, 'UTC')`).Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("store: server now: %w", err)
	}
	return now, nil
}

// QueryDevices lists every exporter known to FlowScope, ranked by
// total flow bytes in the window. The list is the union of:
//
//   - exporters that produced flow records in the trailing window
//   - exporters present in device_inventory (SNMP has walked them
//     within the 7-day retention) regardless of recent flow activity
//   - exporters in exporter_last_seen (anything was heard from them
//     within its 30-day TTL), so which devices are listed does not
//     depend on the window
//
// Rows without flow records in the window have flow stats of zero and
// last_seen at epoch. last_heard is the newest exporter_last_seen time
// over all sources, nil when there is none: whether a device is
// reporting is judged from it, not from last_seen.
//
// iface_count is the number of distinct interfaces known for the
// device (sqlKnownInterfaces): those with a counter sample in the same
// window, and those in the SNMP interface table. An interface in both
// counts once, so a device that sends no counter samples (NetFlow,
// IPFIX) still shows what SNMP walked.
// last_walked is the latest polled_at from device_inventory; epoch
// when SNMP has not walked this exporter yet.
//
// Hidden senders are left out (SQLHiddenExporters): devices an operator
// has forgotten, and that have not been heard from or re-bound since;
// ignored senders; and, in approval mode, senders still pending.
func QueryDevices(ctx context.Context, conn driver.Conn, tr TimeRange) ([]Device, error) {
	obsPred, obsArgs := tr.Predicate("observed")
	rollup, err := counterRollupCovers(ctx, conn, tr)
	if err != nil {
		return nil, err
	}
	ctrTable, tsPred, tsArgs := counterRangeSource(tr, rollup)
	q := `
WITH
  inv AS (
    SELECT exporter,
           argMax(sys_name, polled_at)     AS sys_name,
           argMax(sys_location, polled_at) AS sys_location,
           toString(argMax(sys_object_id, polled_at)) AS a_sys_object_id,
           argMax(sys_descr, polled_at)     AS a_sys_descr,
           max(polled_at)                  AS last_polled
    FROM device_inventory
    WHERE polled_at >= now() - INTERVAL 7 DAY
    GROUP BY exporter
  ),
  flow_agg AS (
    SELECT
        exporter,
        count() AS flows,
        sum(bytes)   AS bytes,
        sum(packets) AS packets,
        min(observed) AS first_seen,
        max(observed) AS last_seen
    FROM flows
    WHERE ` + obsPred + `
    GROUP BY exporter
  ),
  iface_agg AS (
    SELECT exporter, uniqExact(ifindex) AS iface_count
    FROM (` + sqlKnownInterfaces(ctrTable, tsPred, "") + `)
    GROUP BY exporter
  ),
  heard AS (
    SELECT exporter, max(last_seen) AS a_last_heard
    FROM exporter_last_seen
    GROUP BY exporter
  ),
  cred AS (
    SELECT exporter, argMax(interval_sec, updated_at) AS a_interval_sec
    FROM snmp_credentials
    GROUP BY exporter
  ),
  all_exporters AS (
    SELECT exporter FROM (
        SELECT exporter FROM flow_agg
        UNION ALL
        SELECT exporter FROM inv
        UNION ALL
        SELECT exporter FROM heard
    )
    WHERE exporter NOT IN (` + SQLHiddenExporters + `)
    GROUP BY exporter
  )
SELECT
    a.exporter,
    ifNull(inv.sys_name, '')     AS sys_name,
    ifNull(inv.sys_location, '') AS sys_location,
    ifNull(inv.a_sys_object_id, '') AS a_dev_object_id,
    ifNull(inv.a_sys_descr, '')     AS a_dev_descr,
    ifNull(f.flows,   toUInt64(0)) AS flows,
    ifNull(f.bytes,   toUInt64(0)) AS bytes,
    ifNull(f.packets, toUInt64(0)) AS packets,
    ifNull(f.first_seen, toDateTime64('1970-01-01 00:00:00', 3, 'UTC')) AS first_seen,
    ifNull(f.last_seen,  toDateTime64('1970-01-01 00:00:00', 3, 'UTC')) AS last_seen,
    ifNull(i.iface_count, toUInt64(0)) AS iface_count,
    ifNull(inv.last_polled, toDateTime64('1970-01-01 00:00:00', 3, 'UTC')) AS last_walked,
    ifNull(c.a_interval_sec, toUInt32(0)) AS a_snmp_interval_sec,
    if(h.a_last_heard > toDateTime64(0, 3, 'UTC'), h.a_last_heard,
       least(ifNull(f.last_seen, toDateTime64(0, 3, 'UTC')), now64(3, 'UTC'))) AS last_heard
FROM all_exporters AS a
LEFT JOIN flow_agg  AS f ON a.exporter = f.exporter
LEFT JOIN iface_agg AS i ON a.exporter = i.exporter
LEFT JOIN inv             ON a.exporter = inv.exporter
LEFT JOIN heard     AS h ON a.exporter = h.exporter
LEFT JOIN cred      AS c ON a.exporter = c.exporter
ORDER BY bytes DESC, sys_name, a.exporter`
	args := append([]any{}, obsArgs...)
	args = append(args, tsArgs...)
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query devices: %w", err)
	}
	defer rows.Close()
	out := make([]Device, 0, 16)
	for rows.Next() {
		var (
			d         Device
			exporter  netip.Addr
			lastHeard time.Time
		)
		if err := rows.Scan(
			&exporter,
			&d.SysName, &d.SysLocation,
			&d.SysObjectID, &d.SysDescr,
			&d.Flows, &d.Bytes, &d.Packets,
			&d.FirstSeen, &d.LastSeen,
			&d.IfaceCount,
			&d.LastWalked,
			&d.SNMPIntervalSec,
			&lastHeard,
		); err != nil {
			return nil, fmt.Errorf("store: scan device: %w", err)
		}
		// The epoch: no exporter_last_seen row and no flows in the range.
		if lastHeard.Unix() > 0 {
			d.LastHeard = &lastHeard
		}
		d.Exporter = exporter.Unmap().String()
		out = append(out, d)
	}
	return out, rows.Err()
}

// QueryDevice returns the same shape as one row of QueryDevices,
// scoped to the supplied exporter address. Returns ErrNotFound only
// when the flows table, device_inventory AND exporter_last_seen have
// no record of the exporter within retention. A device without flows
// in the range returns a row with zeroed flow stats — the api maps
// this to 200 so the UI can render the device detail without a hard 404.
func QueryDevice(ctx context.Context, conn driver.Conn, exporter netip.Addr, tr TimeRange) (*Device, error) {
	// A hidden sender (forgotten, ignored, or pending approval) is not
	// listed, so its detail is not found either, even while its flows
	// are inside the window.
	hidden, err := IsDeviceHidden(ctx, conn, exporter)
	if err != nil {
		return nil, err
	}
	if hidden {
		return nil, ErrNotFound
	}
	obsPred, obsArgs := tr.Predicate("observed")
	q := `
SELECT
    count() AS flows,
    sum(bytes)   AS bytes,
    sum(packets) AS packets,
    min(observed) AS first_seen,
    max(observed) AS last_seen,
    least(max(observed), now64(3, 'UTC')) AS a_flow_heard
FROM flows
WHERE ` + obsPred + ` AND exporter = ?
GROUP BY exporter`
	expIP := toIPv6(exporter)
	args := append([]any{}, obsArgs...)
	args = append(args, expIP)
	row := conn.QueryRow(ctx, q, args...)
	var (
		d           Device
		hasFlowRow  bool
		flowHeard   time.Time
	)
	if err := row.Scan(&d.Flows, &d.Bytes, &d.Packets, &d.FirstSeen, &d.LastSeen, &flowHeard); err != nil {
		if !isNoRows(err) {
			return nil, fmt.Errorf("store: query device: %w", err)
		}
	} else {
		hasFlowRow = true
	}
	d.Exporter = exporter.Unmap().String()

	// Latest SNMP sys_name, sys_location, sysObjectID, sysDescr and
	// polled_at for this exporter.
	// Non-fatal if SNMP has not yet walked.
	const qn = `
SELECT
    argMax(sys_name, polled_at)     AS sys_name,
    argMax(sys_location, polled_at) AS sys_location,
    toString(argMax(sys_object_id, polled_at)) AS a_sys_object_id,
    argMax(sys_descr, polled_at)     AS a_sys_descr,
    max(polled_at)                  AS last_polled
FROM device_inventory
WHERE polled_at >= now() - INTERVAL 7 DAY AND exporter = ?
GROUP BY exporter`
	hasInvRow := true
	if err := conn.QueryRow(ctx, qn, expIP).Scan(&d.SysName, &d.SysLocation, &d.SysObjectID, &d.SysDescr, &d.LastWalked); err != nil {
		if !isNoRows(err) {
			return nil, fmt.Errorf("store: query device inventory: %w", err)
		}
		hasInvRow = false
		d.SysName = ""
		d.SysLocation = ""
		d.SysObjectID = ""
		d.SysDescr = ""
	}

	heard, hasHeardRow, err := ExporterLastHeard(ctx, conn, exporter)
	if err != nil {
		return nil, err
	}
	if hasHeardRow {
		d.LastHeard = &heard
	} else if hasFlowRow {
		// The same fallback as QueryDevices: the newest flow in the range.
		d.LastHeard = &flowHeard
	}

	// Flows, inventory and exporter_last_seen all have no record of
	// this exporter — 404.
	if !hasFlowRow && !hasInvRow && !hasHeardRow {
		return nil, ErrNotFound
	}

	// The bound SNMP credential's walk interval; none bound leaves 0.
	if err := conn.QueryRow(ctx,
		`SELECT argMax(interval_sec, updated_at) FROM snmp_credentials WHERE exporter = ? GROUP BY exporter`,
		expIP).Scan(&d.SNMPIntervalSec); err != nil && !isNoRows(err) {
		return nil, fmt.Errorf("store: query device snmp interval: %w", err)
	}

	// Interface count for this exporter: the same rule as QueryDevices.
	// The count always answers one row (zero when neither source knows
	// the device), so an error here is a failed query, not a device
	// without interfaces.
	rollup, err := counterRollupCovers(ctx, conn, tr)
	if err != nil {
		return nil, err
	}
	ctrTable, tsPred, tsArgs := counterRangeSource(tr, rollup)
	qi := `SELECT uniqExact(ifindex) FROM (` + sqlKnownInterfaces(ctrTable, tsPred, " AND exporter = ?") + `)`
	ifaceArgs := append([]any{}, tsArgs...)
	ifaceArgs = append(ifaceArgs, expIP, expIP)
	if err := conn.QueryRow(ctx, qi, ifaceArgs...).Scan(&d.IfaceCount); err != nil {
		return nil, fmt.Errorf("store: query device interface count: %w", err)
	}
	return &d, nil
}

// ErrNotFound is returned by single-row queries when the row does not
// exist. The api layer maps this to HTTP 404.
var ErrNotFound = fmt.Errorf("not found")

func isNoRows(err error) bool {
	if err == nil {
		return false
	}
	// clickhouse-go scans return "sql: no rows in result set" via the
	// stdlib database/sql sentinel; matching by string keeps us free
	// of a database/sql import here.
	return err.Error() == "sql: no rows in result set"
}

// DeviceInventory is the latest SNMP-derived snapshot for one
// exporter, joined with the per-interface SNMP attributes. Returned
// by /api/devices/{exporter}/inventory and rendered on the Devices
// tab Summary sub-tab.
type DeviceInventory struct {
	PolledAt       time.Time         `json:"polled_at"`
	Exporter       string            `json:"exporter"`
	SysDescr       string            `json:"sys_descr"`
	SysObjectID    string            `json:"sys_object_id"`
	SysUptimeMs    uint64            `json:"sys_uptime_ms"`
	SysName        string            `json:"sys_name"`
	SysLocation    string            `json:"sys_location"`
	SysContact     string            `json:"sys_contact"`
	IfaceCount     uint32            `json:"iface_count"`
	PollDurationMs uint32            `json:"poll_duration_ms"`
	PollStatus     string            `json:"poll_status"`
	// SNMPVersion is the wire version used to walk this device on the
	// latest poll ('v2c' | 'v3'). Empty string for rows written before
	// migration 000016 added the column.
	SNMPVersion    string            `json:"snmp_version"`
	Interfaces     []SNMPInterface   `json:"interfaces"`
}

// SNMPInterface mirrors a row from device_snmp_interfaces.
type SNMPInterface struct {
	IfIndex     uint32 `json:"ifindex"`
	IfDescr     string `json:"if_descr"`
	IfAlias     string `json:"if_alias"`
	IfType      uint32 `json:"if_type"`
	IfSpeedBps  uint64 `json:"if_speed_bps"`
	IfMtu       uint32 `json:"if_mtu"`
	AdminStatus string `json:"admin_status"`
	OperStatus  string `json:"oper_status"`
	InErrors    uint64 `json:"in_errors"`
	OutErrors   uint64 `json:"out_errors"`
	InDiscards  uint64 `json:"in_discards"`
	OutDiscards uint64 `json:"out_discards"`
	// LagIfIndex is the ifIndex of the port-channel this interface is a
	// member of, as the SNMP walk read it. 0 when it is a member of
	// none or the device did not say. A device usually reports a
	// member's flows under the port-channel.
	LagIfIndex uint32 `json:"lag_ifindex"`
	// LagName is that port-channel's if_descr. Empty when LagIfIndex is
	// 0 or the port-channel is not among the walk's interfaces.
	LagName string `json:"lag_name"`
	// LagMembers lists, for a port-channel, the ifIndexes of its
	// members in ascending order. Absent for any other interface.
	LagMembers []uint32 `json:"lag_members,omitempty"`
}

// linkLagMembers fills LagName on each member and LagMembers on each
// port-channel from the LagIfIndex values of one walk's interfaces,
// which must be in ascending ifIndex order.
func linkLagMembers(ifaces []SNMPInterface) {
	at := make(map[uint32]int, len(ifaces))
	for n := range ifaces {
		at[ifaces[n].IfIndex] = n
	}
	for n := range ifaces {
		m := &ifaces[n]
		if m.LagIfIndex == 0 {
			continue
		}
		if agg, ok := at[m.LagIfIndex]; ok {
			m.LagName = ifaces[agg].IfDescr
			ifaces[agg].LagMembers = append(ifaces[agg].LagMembers, m.IfIndex)
		}
	}
}

// QueryDeviceInventory returns the freshest SNMP snapshot for an
// exporter, with the interfaces of its newest complete walk: the newest
// poll whose status is "ok". A walk that cannot finish the interface
// table now writes no interface rows (and before that it wrote
// incomplete ones), so the freshest poll is not always the one to take
// them from. IfaceCount counts the interfaces returned. Returns
// ErrNotFound when SNMP has never walked this device.
func QueryDeviceInventory(ctx context.Context, conn driver.Conn, exporter netip.Addr) (*DeviceInventory, error) {
	expIP := toIPv6(exporter)

	const q = `
SELECT
    polled_at, sys_descr, sys_object_id, sys_uptime_ms,
    sys_name, sys_location, sys_contact, iface_count,
    poll_duration_ms, poll_status,
    ifNull(snmp_version, '') AS snmp_version
FROM device_inventory
WHERE exporter = ?
ORDER BY polled_at DESC
LIMIT 1`
	row := conn.QueryRow(ctx, q, expIP)
	var inv DeviceInventory
	if err := row.Scan(
		&inv.PolledAt, &inv.SysDescr, &inv.SysObjectID, &inv.SysUptimeMs,
		&inv.SysName, &inv.SysLocation, &inv.SysContact, &inv.IfaceCount,
		&inv.PollDurationMs, &inv.PollStatus,
		&inv.SNMPVersion,
	); err != nil {
		if isNoRows(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: query inventory: %w", err)
	}
	inv.Exporter = exporter.Unmap().String()

	// The two tables hold the same walk's time at different precision.
	// The snmp scheduler inserts the device_inventory row with the time
	// as a bound parameter, which clickhouse-go writes as whole seconds,
	// and the interface rows as a batch, which keeps milliseconds. So the
	// interface rows of a walk are those in the second its inventory row
	// names, not those at exactly that time. LIMIT 1 BY keeps one row per
	// interface should two walks of a device ever start in one second.
	const qi = `
WITH (
    SELECT max(polled_at) FROM device_inventory
    WHERE exporter = ? AND poll_status = 'ok'
) AS ok_at
SELECT
    ifindex, if_descr, if_alias, if_type, if_speed_bps, if_mtu,
    if_admin_status, if_oper_status,
    if_in_errors, if_out_errors, if_in_discards, if_out_discards,
    lag_ifindex
FROM device_snmp_interfaces
WHERE exporter = ?
  AND polled_at >= ok_at AND polled_at < ok_at + INTERVAL 1 SECOND
ORDER BY ifindex, polled_at DESC
LIMIT 1 BY ifindex`
	rows, err := conn.Query(ctx, qi, expIP, expIP)
	if err != nil {
		return nil, fmt.Errorf("store: query inventory interfaces: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var i SNMPInterface
		if err := rows.Scan(
			&i.IfIndex, &i.IfDescr, &i.IfAlias, &i.IfType, &i.IfSpeedBps, &i.IfMtu,
			&i.AdminStatus, &i.OperStatus,
			&i.InErrors, &i.OutErrors, &i.InDiscards, &i.OutDiscards,
			&i.LagIfIndex,
		); err != nil {
			return nil, fmt.Errorf("store: scan inventory interface: %w", err)
		}
		inv.Interfaces = append(inv.Interfaces, i)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read inventory interfaces: %w", err)
	}
	linkLagMembers(inv.Interfaces)
	inv.IfaceCount = uint32(len(inv.Interfaces))
	return &inv, nil
}

// DeviceResource is one row of the /api/devices/{exporter}/resources
// response — a SNMP-derived health metric (CPU / memory / storage)
// for one component on the exporter, with the most recent reading
// and a trailing-window sparkline of percent values. The UI renders
// LatestPercent / LatestBytes / MaxBytes in the tile and Points in
// a small inline chart.
type DeviceResource struct {
	Kind           string                `json:"kind"`
	Component      string                `json:"component"`
	Source         string                `json:"source"`
	LatestTs       time.Time             `json:"latest_ts"`
	LatestPercent  float32               `json:"latest_percent"`
	LatestBytes    uint64                `json:"latest_bytes"`
	MaxBytes       uint64                `json:"max_bytes"`
	LatestNumeric  float64               `json:"latest_numeric"`
	Unit           string                `json:"unit"`
	Points         []DeviceResourcePoint `json:"points"`
}

// DeviceResourcePoint is one (ts, percent, numeric) data point on
// the per-component sparkline. Utilization kinds (cpu / memory /
// storage) drive the chart from ValuePercent; sensor kinds
// (temperature / fan / voltage / current / power) drive it from
// ValueNumeric and the corresponding `unit`. The UI picks based on
// the row's Unit field.
type DeviceResourcePoint struct {
	Ts           time.Time `json:"ts"`
	ValuePercent float32   `json:"value_percent"`
	ValueNumeric float64   `json:"value_numeric"`
}

// QueryDeviceResources returns the per-component health timeseries
// for an exporter over the trailing window. One row per
// (kind, component, source); points are ordered by ts ASC so the UI
// can feed them straight into a sparkline. The query argMax-picks the
// latest reading server-side so the response carries the freshness
// signal the tiles need.
//
// Empty result (no rows) is fine — devices that haven't been walked
// or that don't implement the relevant MIBs simply contribute nothing.
func QueryDeviceResources(ctx context.Context, conn driver.Conn, exporter netip.Addr, tr TimeRange) ([]DeviceResource, error) {
	tsPred, args := tr.Predicate("polled_at")
	args = append([]any{toIPv6(exporter)}, args...)
	// Parallel arrays (ts_points + pct_points) keep the Go scan
	// trivial — no nested-tuple driver dance. The inner subquery's
	// ORDER BY is preserved by groupArray, so the two arrays land
	// aligned and pre-sorted for the UI.
	q := `
SELECT
    kind,
    component,
    argMax(source,        polled_at) AS source,
    max(polled_at)                    AS latest_ts,
    argMax(value_percent, polled_at) AS latest_percent,
    argMax(value_bytes,   polled_at) AS latest_bytes,
    argMax(max_bytes,     polled_at) AS max_bytes,
    argMax(value_numeric, polled_at) AS latest_numeric,
    argMax(unit,          polled_at) AS unit,
    groupArray(polled_at)             AS ts_points,
    groupArray(value_percent)         AS pct_points,
    groupArray(value_numeric)         AS num_points
FROM (
    SELECT *
    FROM device_resource_samples
    WHERE exporter = ? AND ` + tsPred + `
    ORDER BY polled_at
) AS ordered
GROUP BY kind, component
ORDER BY kind, component`
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query device resources: %w", err)
	}
	defer rows.Close()
	out := make([]DeviceResource, 0, 6)
	for rows.Next() {
		var (
			r         DeviceResource
			tsPoints  []time.Time
			pctPoints []float32
			numPoints []float64
		)
		if err := rows.Scan(
			&r.Kind, &r.Component, &r.Source, &r.LatestTs,
			&r.LatestPercent, &r.LatestBytes, &r.MaxBytes,
			&r.LatestNumeric, &r.Unit,
			&tsPoints, &pctPoints, &numPoints,
		); err != nil {
			return nil, fmt.Errorf("store: scan device resource: %w", err)
		}
		n := len(tsPoints)
		if len(pctPoints) < n {
			n = len(pctPoints)
		}
		if len(numPoints) < n {
			n = len(numPoints)
		}
		r.Points = make([]DeviceResourcePoint, 0, n)
		for i := 0; i < n; i++ {
			r.Points = append(r.Points, DeviceResourcePoint{
				Ts:           tsPoints[i],
				ValuePercent: pctPoints[i],
				ValueNumeric: numPoints[i],
			})
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// FlowFilter narrows top-N queries by exporter, 5-tuple, or protocol.
// Empty / zero fields mean "no filter on this dimension". Parameters
// are bound through the driver — never interpolated into SQL — so
// untrusted user input cannot escape into the WHERE clause.
type FlowFilter struct {
	Exporter      string // IP string ("10.2.0.11" or "2001:db8::1"); validated as netip.Addr
	SrcAddr       string
	DstAddr       string
	SrcPort       uint16 // 0 = unset
	DstPort       uint16
	Proto         uint16 // 16-bit so 0 can mean "unset"; valid values fit in 8 bits
	InputIfIndex  uint32 // 0 = unset; observation interface on the exporter
	OutputIfIndex uint32 // 0 = unset
	SrcAS         uint32 // 0 = unset; per the convention used by the flows table default
	DstAS         uint32
}

// sqlNotHidden is the WHERE term that leaves out hidden senders
// (SQLHiddenExporters: forgotten, ignored, or pending approval) from a
// query over flows or counter samples, so the flow screens show the
// same set of devices as the Devices list. qualifier prefixes the
// exporter column as in filterTerms. The subquery does not refer to
// the host query, so the server runs it once per query, not per row;
// it binds no args.
//
// Hidden is judged as of now, not as of each flow's time, and a forget
// counts again once the proof the device came back is gone:
// exporter_last_seen keeps 30 days (migration 000022) and
// device_forgotten has no TTL. A device that was forgotten, came back
// and then went silent for 30 days is forgotten again, here as on the
// Devices list, so with flow retention above 30 days its older flows
// drop off the flow screens while still stored.
//
// ClickHouse aliases are global within a SELECT, and the subquery reads
// exporter_last_seen.last_seen: a SELECT that carries this term must
// not alias anything as last_seen (see QueryExporterHealth), nor as any
// other column SQLHiddenExporters reads.
func sqlNotHidden(qualifier string) string {
	return qualifier + `exporter NOT IN (` + SQLHiddenExporters + `)`
}

// buildWhere returns SQL fragments and bound args for the WHERE clause
// produced by a FlowFilter. The first fragment is always the time-range
// predicate; then come filter terms, appended only for fields the
// operator actually set; the last is always sqlNotHidden, so every
// query built on it leaves out hidden senders' flows, a filter that
// names a hidden exporter included.
func buildWhere(tr TimeRange, f FlowFilter) (string, []any, error) {
	return buildWhereQualified("", tr, f)
}

// buildWhereQualified is buildWhere with every column prefixed with
// qualifier, for a query that joins flows to a table carrying the same
// column names (see filterTerms).
func buildWhereQualified(qualifier string, tr TimeRange, f FlowFilter) (string, []any, error) {
	where, args, err := buildWhereAllSenders(qualifier, tr, f)
	if err != nil {
		return "", nil, err
	}
	return where + " AND " + sqlNotHidden(qualifier), args, nil
}

// buildWhereAllSenders is buildWhereQualified without the
// hidden-senders term: the time range and the filter only. It is for a
// reader that must see what the alert rules see, which read every
// sender (queryAlertLinkedFlows); the flow screens use buildWhere or
// buildWhereQualified.
func buildWhereAllSenders(qualifier string, tr TimeRange, f FlowFilter) (string, []any, error) {
	pred, args := tr.Predicate(qualifier + "observed")
	terms, fargs, err := filterTerms(qualifier, f)
	if err != nil {
		return "", nil, err
	}
	where := append([]string{pred}, terms...)
	return strings.Join(where, " AND "), append(args, fargs...), nil
}

// filterTerms returns one "column = ?" predicate per field set on f,
// with the matching bound args in the same order, and no time-range
// predicate. Each column is prefixed with qualifier (a table alias and
// its dot, e.g. "f."; "" for a query that reads flows alone): a query
// that joins flows to another table carrying the same column names
// (inventory has exporter too) must pass one.
//
// An address that does not parse is an error naming the filter key, so
// the handler can answer 400 rather than run a query that would fail.
func filterTerms(qualifier string, f FlowFilter) ([]string, []any, error) {
	var (
		terms []string
		args  []any
	)
	add := func(name string, arg any) {
		terms = append(terms, qualifier+name+" = ?")
		args = append(args, arg)
	}
	addAddr := func(name, raw string) error {
		if raw == "" {
			return nil
		}
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			return fmt.Errorf("filter.%s: %w", name, err)
		}
		add(name, toIPv6(addr))
		return nil
	}
	if err := addAddr("exporter", f.Exporter); err != nil {
		return nil, nil, err
	}
	if err := addAddr("src_addr", f.SrcAddr); err != nil {
		return nil, nil, err
	}
	if err := addAddr("dst_addr", f.DstAddr); err != nil {
		return nil, nil, err
	}
	if f.SrcPort != 0 {
		add("src_port", f.SrcPort)
	}
	if f.DstPort != 0 {
		add("dst_port", f.DstPort)
	}
	// An IP protocol number is 8 bits. A wider value is ignored like an
	// unset one: narrowing it would filter on a different protocol.
	if f.Proto != 0 && f.Proto <= math.MaxUint8 {
		add("proto", uint8(f.Proto))
	}
	if f.InputIfIndex != 0 {
		add("input_ifindex", f.InputIfIndex)
	}
	if f.OutputIfIndex != 0 {
		add("output_ifindex", f.OutputIfIndex)
	}
	if f.SrcAS != 0 {
		add("src_as", f.SrcAS)
	}
	if f.DstAS != 0 {
		add("dst_as", f.DstAS)
	}
	return terms, args, nil
}

// TopTalker is a (src, dst) pair aggregated over a window. Returned by
// /api/top/talkers.
type TopTalker struct {
	SrcAddr string `json:"src_addr"`
	DstAddr string `json:"dst_addr"`
	Bytes   uint64 `json:"bytes"`
	Packets uint64 `json:"packets"`
	Flows   uint64 `json:"flows"`
}

// TopService is a (dst_port, proto) aggregate. Returned by /api/top/services.
type TopService struct {
	DstPort uint16 `json:"dst_port"`
	Proto   uint8  `json:"proto"`
	Bytes   uint64 `json:"bytes"`
	Packets uint64 `json:"packets"`
	Flows   uint64 `json:"flows"`
}

// TopNSort is the sort dimension for top-N panels: bytes (default),
// packets, or flows. Whitelisted server-side so the column can be
// inlined into the SQL ORDER BY safely.
type TopNSort string

const (
	TopNSortBytes   TopNSort = "bytes"
	TopNSortPackets TopNSort = "packets"
	TopNSortFlows   TopNSort = "flows"
)

// ParseTopNSort accepts the raw query-string value and returns a
// whitelisted TopNSort. Empty or unknown values fall back to bytes.
func ParseTopNSort(s string) TopNSort {
	switch s {
	case string(TopNSortPackets):
		return TopNSortPackets
	case string(TopNSortFlows):
		return TopNSortFlows
	default:
		return TopNSortBytes
	}
}

// orderColumn turns a whitelisted sort enum into the SQL aggregate
// expression. Always returns a safe column name — never user input.
func (s TopNSort) orderColumn() string {
	switch s {
	case TopNSortPackets:
		return "packets"
	case TopNSortFlows:
		return "flows"
	default:
		return "bytes"
	}
}

// TopProtocol is one row per IP protocol number with share-of-total.
// Returned by /api/top/protocols.
type TopProtocol struct {
	Proto   uint8  `json:"proto"`
	Bytes   uint64 `json:"bytes"`
	Packets uint64 `json:"packets"`
	Flows   uint64 `json:"flows"`
}

// TopASN is a (src_as, dst_as) pair aggregated over a window.
// Returned by /api/top/asn. Either side may be 0 — common when
// the exporter doesn't have a BGP table covering the address (the
// IP is in a default route or the exporter wasn't configured
// with NetFlow ASN export).
type TopASN struct {
	SrcAS   uint32 `json:"src_as"`
	DstAS   uint32 `json:"dst_as"`
	Bytes   uint64 `json:"bytes"`
	Packets uint64 `json:"packets"`
	Flows   uint64 `json:"flows"`
}

// QueryTopASN returns the N largest (src_as, dst_as) aggregates
// over the trailing window, narrowed by the FlowFilter. The sort
// dimension (bytes / packets / flows) is whitelisted by the caller.
func QueryTopASN(ctx context.Context, conn driver.Conn, tr TimeRange, limit int, sort TopNSort, f FlowFilter) ([]TopASN, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	whereSQL, args, err := buildWhere(tr, f)
	if err != nil {
		return nil, err
	}
	q := `
SELECT src_as, dst_as,
       sum(bytes)   AS bytes,
       sum(packets) AS packets,
       count()      AS flows
FROM flows
WHERE ` + whereSQL + `
GROUP BY src_as, dst_as
ORDER BY ` + sort.orderColumn() + ` DESC
LIMIT ?`
	args = append(args, uint64(limit))
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query top asn: %w", err)
	}
	defer rows.Close()
	out := make([]TopASN, 0, limit)
	for rows.Next() {
		var a TopASN
		if err := rows.Scan(&a.SrcAS, &a.DstAS, &a.Bytes, &a.Packets, &a.Flows); err != nil {
			return nil, fmt.Errorf("store: scan top asn: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// TopConversation is a full 5-tuple aggregate. Returned by
// /api/top/conversations.
type TopConversation struct {
	SrcAddr  string    `json:"src_addr"`
	DstAddr  string    `json:"dst_addr"`
	SrcPort  uint16    `json:"src_port"`
	DstPort  uint16    `json:"dst_port"`
	Proto    uint8     `json:"proto"`
	Bytes    uint64    `json:"bytes"`
	Packets  uint64    `json:"packets"`
	Flows    uint64    `json:"flows"`
	LastSeen time.Time `json:"last_seen"`
}

// QueryTopTalkers returns the N largest src→dst aggregates over the
// trailing window, narrowed by the supplied FlowFilter. The sort
// dimension (bytes / packets / flows) is whitelisted by the caller.
func QueryTopTalkers(ctx context.Context, conn driver.Conn, tr TimeRange, limit int, sort TopNSort, f FlowFilter) ([]TopTalker, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	whereSQL, args, err := buildWhere(tr, f)
	if err != nil {
		return nil, err
	}
	q := `
SELECT src_addr, dst_addr,
       sum(bytes)   AS bytes,
       sum(packets) AS packets,
       count()      AS flows
FROM flows
WHERE ` + whereSQL + `
GROUP BY src_addr, dst_addr
ORDER BY ` + sort.orderColumn() + ` DESC
LIMIT ?`
	args = append(args, uint64(limit))
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query top talkers: %w", err)
	}
	defer rows.Close()
	out := make([]TopTalker, 0, limit)
	for rows.Next() {
		var (
			t   TopTalker
			src netip.Addr
			dst netip.Addr
		)
		if err := rows.Scan(&src, &dst, &t.Bytes, &t.Packets, &t.Flows); err != nil {
			return nil, fmt.Errorf("store: scan top talker: %w", err)
		}
		t.SrcAddr = src.Unmap().String()
		t.DstAddr = dst.Unmap().String()
		out = append(out, t)
	}
	return out, rows.Err()
}

// QueryTopServices returns the N largest (dst_port, proto) aggregates
// over the trailing window, narrowed by the FlowFilter. The sort
// dimension (bytes / packets / flows) is whitelisted by the caller.
func QueryTopServices(ctx context.Context, conn driver.Conn, tr TimeRange, limit int, sort TopNSort, f FlowFilter) ([]TopService, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	whereSQL, args, err := buildWhere(tr, f)
	if err != nil {
		return nil, err
	}
	q := `
SELECT dst_port, proto,
       sum(bytes)   AS bytes,
       sum(packets) AS packets,
       count()      AS flows
FROM flows
WHERE ` + whereSQL + `
GROUP BY dst_port, proto
ORDER BY ` + sort.orderColumn() + ` DESC
LIMIT ?`
	args = append(args, uint64(limit))
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query top services: %w", err)
	}
	defer rows.Close()
	out := make([]TopService, 0, limit)
	for rows.Next() {
		var s TopService
		if err := rows.Scan(&s.DstPort, &s.Proto, &s.Bytes, &s.Packets, &s.Flows); err != nil {
			return nil, fmt.Errorf("store: scan top service: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// QueryTopProtocols returns one row per IP protocol number, ordered by
// the chosen sort dimension desc, narrowed by the FlowFilter.
func QueryTopProtocols(ctx context.Context, conn driver.Conn, tr TimeRange, sort TopNSort, f FlowFilter) ([]TopProtocol, error) {
	whereSQL, args, err := buildWhere(tr, f)
	if err != nil {
		return nil, err
	}
	q := `
SELECT proto,
       sum(bytes)   AS bytes,
       sum(packets) AS packets,
       count()      AS flows
FROM flows
WHERE ` + whereSQL + `
GROUP BY proto
ORDER BY ` + sort.orderColumn() + ` DESC`
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query top protocols: %w", err)
	}
	defer rows.Close()
	out := make([]TopProtocol, 0, 16)
	for rows.Next() {
		var p TopProtocol
		if err := rows.Scan(&p.Proto, &p.Bytes, &p.Packets, &p.Flows); err != nil {
			return nil, fmt.Errorf("store: scan top protocol: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// QueryTopConversations returns the N largest 5-tuple aggregates over
// the trailing window, narrowed by the FlowFilter. The sort dimension
// (bytes / packets / flows) is whitelisted by the caller. The newest
// time is named a_c_last_seen because the hidden-exporters subquery in
// the WHERE clause reads exporter_last_seen.last_seen.
func QueryTopConversations(ctx context.Context, conn driver.Conn, tr TimeRange, limit int, sort TopNSort, f FlowFilter) ([]TopConversation, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	whereSQL, args, err := buildWhere(tr, f)
	if err != nil {
		return nil, err
	}
	q := `
SELECT src_addr, dst_addr, src_port, dst_port, proto,
       sum(bytes)   AS bytes,
       sum(packets) AS packets,
       count()      AS flows,
       max(observed) AS a_c_last_seen
FROM flows
WHERE ` + whereSQL + `
GROUP BY src_addr, dst_addr, src_port, dst_port, proto
ORDER BY ` + sort.orderColumn() + ` DESC
LIMIT ?`
	args = append(args, uint64(limit))
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query top conversations: %w", err)
	}
	defer rows.Close()
	out := make([]TopConversation, 0, limit)
	for rows.Next() {
		var (
			c   TopConversation
			src netip.Addr
			dst netip.Addr
		)
		if err := rows.Scan(&src, &dst, &c.SrcPort, &c.DstPort, &c.Proto, &c.Bytes, &c.Packets, &c.Flows, &c.LastSeen); err != nil {
			return nil, fmt.Errorf("store: scan top conversation: %w", err)
		}
		c.SrcAddr = src.Unmap().String()
		c.DstAddr = dst.Unmap().String()
		out = append(out, c)
	}
	return out, rows.Err()
}

// TopInterface is a per-interface aggregate over the trailing window.
// Each flow contributes to both its input and output interface, so
// the response carries separate in_/out_ totals plus combined totals
// used for sorting. SNMP enrichment (sys_name, if_descr, if_alias) is
// joined in when available — empty strings when SNMP has not yet
// walked the device. Returned by /api/top/interfaces.
type TopInterface struct {
	Exporter   string `json:"exporter"`
	SysName    string `json:"sys_name"`
	IfIndex    uint32 `json:"ifindex"`
	IfDescr    string `json:"if_descr"`
	IfAlias    string `json:"if_alias"`
	InBytes    uint64 `json:"in_bytes"`
	OutBytes   uint64 `json:"out_bytes"`
	InPackets  uint64 `json:"in_packets"`
	OutPackets uint64 `json:"out_packets"`
	InFlows    uint64 `json:"in_flows"`
	OutFlows   uint64 `json:"out_flows"`
	Bytes      uint64 `json:"bytes"`
	Packets    uint64 `json:"packets"`
	Flows      uint64 `json:"flows"`
}

// QueryTopInterfaces returns the N busiest interfaces seen in the
// trailing window, narrowed by the FlowFilter. Each flow record is
// fanned out via ARRAY JOIN into one row for its input_ifindex and
// one for its output_ifindex (direction=1/2), so the table is scanned
// once. ifindex=0 rows (unset on this side of the flow) are dropped.
// SNMP inventory + ifTable are LEFT JOINed so the UI can show
// sys_name / if_descr / if_alias when available.
func QueryTopInterfaces(ctx context.Context, conn driver.Conn, tr TimeRange, limit int, sort TopNSort, f FlowFilter) ([]TopInterface, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	whereSQL, args, err := buildWhere(tr, f)
	if err != nil {
		return nil, err
	}
	q := `
WITH
per_iface AS (
    SELECT
        exporter,
        iface_tuple.1 AS ifindex,
        iface_tuple.2 AS direction,
        bytes,
        packets
    FROM flows
    ARRAY JOIN [tuple(input_ifindex, toUInt8(1)), tuple(output_ifindex, toUInt8(2))] AS iface_tuple
    WHERE ` + whereSQL + ` AND iface_tuple.1 != 0
),
agg AS (
    SELECT
        exporter,
        ifindex,
        sumIf(bytes,   direction = 1) AS in_bytes,
        sumIf(bytes,   direction = 2) AS out_bytes,
        sumIf(packets, direction = 1) AS in_packets,
        sumIf(packets, direction = 2) AS out_packets,
        countIf(direction = 1)        AS in_flows,
        countIf(direction = 2)        AS out_flows
    FROM per_iface
    GROUP BY exporter, ifindex
),
totals AS (
    SELECT
        exporter,
        ifindex,
        in_bytes,
        out_bytes,
        in_packets,
        out_packets,
        in_flows,
        out_flows,
        in_bytes + out_bytes     AS bytes,
        in_packets + out_packets AS packets,
        in_flows + out_flows     AS flows
    FROM agg
),
inv AS (` + sqlLatestInventory + `),
sif AS (` + sqlLatestSNMPInterfaces + `)
SELECT
    a.exporter,
    ifNull(inv.sys_name, '') AS sys_name,
    a.ifindex,
    ifNull(sif.if_descr, '') AS if_descr,
    ifNull(sif.if_alias, '') AS if_alias,
    a.in_bytes, a.out_bytes,
    a.in_packets, a.out_packets,
    a.in_flows, a.out_flows,
    a.bytes, a.packets, a.flows
FROM totals AS a
LEFT JOIN inv ON a.exporter = inv.exporter
LEFT JOIN sif ON a.exporter = sif.exporter AND a.ifindex = sif.ifindex
ORDER BY ` + sort.orderColumn() + ` DESC
LIMIT ?`
	args = append(args, uint64(limit))
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query top interfaces: %w", err)
	}
	defer rows.Close()
	out := make([]TopInterface, 0, limit)
	for rows.Next() {
		var (
			t        TopInterface
			exporter netip.Addr
		)
		if err := rows.Scan(
			&exporter, &t.SysName, &t.IfIndex, &t.IfDescr, &t.IfAlias,
			&t.InBytes, &t.OutBytes,
			&t.InPackets, &t.OutPackets,
			&t.InFlows, &t.OutFlows,
			&t.Bytes, &t.Packets, &t.Flows,
		); err != nil {
			return nil, fmt.Errorf("store: scan top interface: %w", err)
		}
		t.Exporter = exporter.Unmap().String()
		out = append(out, t)
	}
	return out, rows.Err()
}

// FlowsListSort is the sort dimension for the paginated flows-list
// endpoint that powers the Flows-tab Investigate panel, one per column
// of its table. Whitelisted server-side; flowsListOrderBy turns each
// into fixed ORDER BY keys, so nothing from the request reaches the SQL.
type FlowsListSort string

const (
	FlowsListSortObserved FlowsListSort = "observed"
	FlowsListSortBytes    FlowsListSort = "bytes"
	FlowsListSortPackets  FlowsListSort = "packets"
	// FlowsListSortExporter orders by the exporter's SNMP name, then its
	// address. An exporter SNMP has not named sorts as an empty name:
	// first ascending, last descending.
	FlowsListSortExporter FlowsListSort = "exporter"
	// FlowsListSortSrc and FlowsListSortDst order by address, then port.
	FlowsListSortSrc   FlowsListSort = "src"
	FlowsListSortDst   FlowsListSort = "dst"
	FlowsListSortProto FlowsListSort = "proto"
	// FlowsListSortService orders by protocol, then destination port:
	// the pair the Investigate table names the service from.
	FlowsListSortService FlowsListSort = "service"
)

func ParseFlowsListSort(s string) FlowsListSort {
	switch v := FlowsListSort(s); v {
	case FlowsListSortBytes, FlowsListSortPackets, FlowsListSortExporter,
		FlowsListSortSrc, FlowsListSortDst, FlowsListSortProto, FlowsListSortService:
		return v
	default:
		return FlowsListSortObserved
	}
}

// flowsListOrderBy returns the ORDER BY keys for a sort and direction.
// Every sort but observed ends with the newest row first, so rows that
// tie on the sorted column keep one order from page to page.
func flowsListOrderBy(sort FlowsListSort, dir FlowsListDir) string {
	d := " ASC"
	if dir != FlowsListDirAsc {
		d = " DESC"
	}
	var keys string
	switch sort {
	case FlowsListSortBytes:
		keys = "f.bytes" + d
	case FlowsListSortPackets:
		keys = "f.packets" + d
	case FlowsListSortExporter:
		keys = "exporter_name" + d + ", f.exporter" + d
	case FlowsListSortSrc:
		keys = "f.src_addr" + d + ", f.src_port" + d
	case FlowsListSortDst:
		keys = "f.dst_addr" + d + ", f.dst_port" + d
	case FlowsListSortProto:
		keys = "f.proto" + d
	case FlowsListSortService:
		keys = "f.proto" + d + ", f.dst_port" + d
	default:
		return "f.observed" + d
	}
	return keys + ", f.observed DESC"
}

// FlowsListDir is the sort direction for QueryFlowsList. Whitelisted
// like FlowsListSort.
type FlowsListDir string

const (
	FlowsListDirAsc  FlowsListDir = "asc"
	FlowsListDirDesc FlowsListDir = "desc"
)

func ParseFlowsListDir(s string) FlowsListDir {
	if s == string(FlowsListDirAsc) {
		return FlowsListDirAsc
	}
	return FlowsListDirDesc
}

// QueryFlowsList returns a paginated, filterable, sortable view of
// rows from the flows table. Powers the Investigate panel on the
// Flows tab — distinct from the live tail (QueryRecentFlows) which
// is fixed-size, time-only, and tail-only.
//
// limit is clamped to [1, 500]; offset to [0, 100000]. The caller is
// responsible for tracking pagination state — this function returns
// raw rows without a total count (the cost of computing a total over
// large windows is high on ClickHouse and the caller can infer
// "more pages exist" from len(rows) == limit).
func QueryFlowsList(
	ctx context.Context,
	conn driver.Conn,
	tr TimeRange,
	limit, offset int,
	sort FlowsListSort,
	dir FlowsListDir,
	f FlowFilter,
) ([]RecentFlow, error) {
	return queryFlowsList(ctx, conn, tr, limit, offset, sort, dir, f, buildWhereQualified)
}

// queryFlowsList is QueryFlowsList with the WHERE builder chosen by the
// caller: buildWhereQualified for the flow screens, which leave hidden
// senders out, or buildWhereAllSenders for an alert's linked flows.
func queryFlowsList(
	ctx context.Context,
	conn driver.Conn,
	tr TimeRange,
	limit, offset int,
	sort FlowsListSort,
	dir FlowsListDir,
	f FlowFilter,
	where func(qualifier string, tr TimeRange, f FlowFilter) (string, []any, error),
) ([]RecentFlow, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	if offset < 0 {
		offset = 0
	}
	if offset > 100_000 {
		offset = 100_000
	}
	whereSQL, args, err := where("f.", tr, f)
	if err != nil {
		return nil, err
	}
	q := flowsListSQL(whereSQL, sort, dir) + `
LIMIT ? OFFSET ?`
	args = append(args, uint64(limit), uint64(offset))
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query flows list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]RecentFlow, 0, limit)
	for rows.Next() {
		rf, err := scanFlowsListRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rf)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// flowsListSQL is the Investigate query without its LIMIT: one row per
// flow with its exporter's SNMP name, filtered by whereSQL (from
// buildWhereQualified with the flows alias "f.": inventory carries an
// exporter column too) and ordered by sort and dir.
func flowsListSQL(whereSQL string, sort FlowsListSort, dir FlowsListDir) string {
	return `
WITH inv AS (` + sqlLatestInventory + `)
SELECT
    f.observed, f.exporter, ifNull(inv.sys_name, '') AS exporter_name,
    f.src_addr, f.dst_addr,
    f.src_port, f.dst_port, f.proto, f.bytes, f.packets,
    f.input_ifindex, f.output_ifindex, f.src_as, f.dst_as, f.tcp_flags, f.source,
    f.sampling_rate
FROM flows AS f
LEFT JOIN inv ON f.exporter = inv.exporter
WHERE ` + whereSQL + `
ORDER BY ` + flowsListOrderBy(sort, dir)
}

// scanFlowsListRow reads one row of flowsListSQL.
func scanFlowsListRow(rows driver.Rows) (RecentFlow, error) {
	var (
		rf       RecentFlow
		exporter netip.Addr
		src      netip.Addr
		dst      netip.Addr
	)
	if err := rows.Scan(
		&rf.Observed, &exporter, &rf.ExporterName, &src, &dst,
		&rf.SrcPort, &rf.DstPort, &rf.Proto,
		&rf.Bytes, &rf.Packets,
		&rf.InputIfIndex, &rf.OutputIfIndex,
		&rf.SrcAS, &rf.DstAS,
		&rf.TCPFlags,
		&rf.Source,
		&rf.SamplingRate,
	); err != nil {
		return RecentFlow{}, fmt.Errorf("store: scan flows list row: %w", err)
	}
	rf.Exporter = exporter.Unmap().String()
	rf.SrcAddr = src.Unmap().String()
	rf.DstAddr = dst.Unmap().String()
	return rf, nil
}

// FlowsExportMaxDuration is how long one export query may run, the time
// its client takes to download the rows included. It is not a row
// limit: it is the ceiling a query needs so that one nobody is reading
// any more cannot run for ever. It also replaces two shorter limits
// that would otherwise cut a long export off: the connection's
// max_execution_time (60 s, client.go) and the driver's read timeout
// (5 minutes for a whole result unless the context carries a deadline).
const FlowsExportMaxDuration = 24 * time.Hour

// FlowsExportMaxSpillBytes caps the temporary data one export query may
// hold on ClickHouse's disk while it sorts. ClickHouse keeps its
// temporary files on the data volume unless it is configured otherwise
// and by default sets no cap, so the sort of a very large export could
// otherwise fill the volume flows are stored on, and inserts and merges
// would fail until the export ended. A query that reaches the cap fails
// instead (an error status if that is within the api's wait for the
// first row, a failed download after it). It is not a row limit: sorted
// runs are compressed, and this much holds the sort of well over a
// hundred million flows. An api replica runs at most two exports at a
// time, so the most they hold together is twice this.
const FlowsExportMaxSpillBytes = 8 << 30

// flowsExportSettings are the ClickHouse settings of an export query.
var flowsExportSettings = clickhouse.Settings{
	// An export sorts every matching row, with no LIMIT to cut the sort
	// short. Past this much sort data ClickHouse writes sorted runs to
	// its temporary directory and merges them from disk, so a large
	// export is slower instead of failing at the memory limit. 512 MiB
	// holds a few million rows in memory, so ordinary exports never
	// touch the disk, and is small beside the memory of any host that
	// stores enough flows to exceed it.
	"max_bytes_before_external_sort": int64(512 << 20),
	// See FlowsExportMaxSpillBytes.
	"max_temporary_data_on_disk_size_for_query": int64(FlowsExportMaxSpillBytes),
	// The server gives up on a result the client has not read for
	// send_timeout (5 minutes by default). Rows are read from
	// ClickHouse only as fast as the browser takes the file, so a slow
	// download can leave a block waiting longer than that.
	"send_timeout": int64(3600),
}

// FlowsExport is an open export query. Rows arrive as ClickHouse sends
// them, a block at a time, so memory stays bounded whatever the row
// count. It is not safe for concurrent use. Close it when done.
type FlowsExport struct {
	rows   driver.Rows
	cancel context.CancelFunc
}

// OpenFlowsExport starts the Investigate query (same columns, filters
// and order as QueryFlowsList, hidden senders left out) without paging.
// limit caps the rows when it is 1 or more; 0 or less means every
// matching row. A filter that does not parse, or a query ClickHouse
// refuses, is an error here, before any row. Cancelling ctx stops the
// query.
func OpenFlowsExport(
	ctx context.Context,
	conn driver.Conn,
	tr TimeRange,
	sort FlowsListSort,
	dir FlowsListDir,
	f FlowFilter,
	limit int,
) (*FlowsExport, error) {
	whereSQL, args, err := buildWhereQualified("f.", tr, f)
	if err != nil {
		return nil, err
	}
	q := flowsListSQL(whereSQL, sort, dir)
	if limit > 0 {
		q += `
LIMIT ?`
		args = append(args, uint64(limit))
	}
	// The deadline does three things in the driver: it becomes the
	// query's max_execution_time (overriding the connection's 60 s),
	// it replaces the read timeout on the socket, and reaching it
	// cancels the query.
	ctx, cancel := context.WithTimeout(ctx, FlowsExportMaxDuration)
	rows, err := conn.Query(clickhouse.Context(ctx, clickhouse.WithSettings(flowsExportSettings)), q, args...)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("store: query flows export: %w", err)
	}
	return &FlowsExport{rows: rows, cancel: cancel}, nil
}

// Next returns the next row. ok is false at the end of the result; a
// non-nil error means the export stopped early (the query failed, or
// its context was cancelled) and the rows so far are not the whole
// result.
func (e *FlowsExport) Next() (rf RecentFlow, ok bool, err error) {
	if !e.rows.Next() {
		if err := e.rows.Err(); err != nil {
			return RecentFlow{}, false, fmt.Errorf("store: read flows export: %w", err)
		}
		return RecentFlow{}, false, nil
	}
	rf, err = scanFlowsListRow(e.rows)
	if err != nil {
		return RecentFlow{}, false, err
	}
	return rf, true, nil
}

// Close stops the query if it is still running and releases its
// connection. The cancel comes first: closing the driver's rows alone
// reads the rest of the result to its end.
func (e *FlowsExport) Close() {
	e.cancel()
	_ = e.rows.Close()
}

// ExportFlows opens an export (OpenFlowsExport) and hands each row to
// fn in order. The first error from fn stops the export and is
// returned.
func ExportFlows(
	ctx context.Context,
	conn driver.Conn,
	tr TimeRange,
	sort FlowsListSort,
	dir FlowsListDir,
	f FlowFilter,
	limit int,
	fn func(RecentFlow) error,
) error {
	e, err := OpenFlowsExport(ctx, conn, tr, sort, dir, f, limit)
	if err != nil {
		return err
	}
	defer e.Close()
	for {
		rf, ok, err := e.Next()
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if err := fn(rf); err != nil {
			return err
		}
	}
}

// CountFlowsExport returns how many rows an export of the same time
// range and filter would hold: count() over the export's WHERE, hidden
// senders left out. The export's join adds and removes no rows (the
// inventory side has one row per exporter), so it is not repeated
// here. For a trailing window the answer is for the moment it was
// asked: flows keep arriving.
func CountFlowsExport(ctx context.Context, conn driver.Conn, tr TimeRange, f FlowFilter) (uint64, error) {
	whereSQL, args, err := buildWhereQualified("f.", tr, f)
	if err != nil {
		return 0, err
	}
	var n uint64
	if err := conn.QueryRow(ctx, `SELECT count() FROM flows AS f WHERE `+whereSQL, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count flows export: %w", err)
	}
	return n, nil
}

// FlowTimeseriesPoint is one bucket on the per-filter flow chart
// rendered in the drill-in drawer. Bytes and packets are the
// summed totals for the bucket window.
type FlowTimeseriesPoint struct {
	Ts      time.Time `json:"ts"`
	Bytes   uint64    `json:"bytes"`
	Packets uint64    `json:"packets"`
	Flows   uint64    `json:"flows"`
}

// QueryFlowsTimeseries returns bucketed bytes/packets/flow-count
// per bucketSeconds over the time range, narrowed by the filter.
// Buckets are aligned via toStartOfInterval so the same window over
// a stable input always returns the same bucket boundaries.
//
// bucketSeconds is clamped to [1, 3600] — narrower than 1s rounds
// down to bursts that aren't statistically interesting; wider than
// an hour produces too few points to read as a chart.
func QueryFlowsTimeseries(
	ctx context.Context,
	conn driver.Conn,
	tr TimeRange,
	bucketSeconds int,
	f FlowFilter,
) ([]FlowTimeseriesPoint, error) {
	if bucketSeconds < 1 {
		bucketSeconds = 1
	}
	if bucketSeconds > 3600 {
		bucketSeconds = 3600
	}
	whereSQL, args, err := buildWhere(tr, f)
	if err != nil {
		return nil, err
	}
	q := `
SELECT toStartOfInterval(observed, INTERVAL ? SECOND) AS ts,
       sum(bytes)   AS bytes,
       sum(packets) AS packets,
       count()      AS flows
FROM flows
WHERE ` + whereSQL + `
GROUP BY ts
ORDER BY ts ASC`
	args = append([]any{uint64(bucketSeconds)}, args...)
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query flows timeseries: %w", err)
	}
	defer rows.Close()
	out := make([]FlowTimeseriesPoint, 0, 64)
	for rows.Next() {
		var p FlowTimeseriesPoint
		if err := rows.Scan(&p.Ts, &p.Bytes, &p.Packets, &p.Flows); err != nil {
			return nil, fmt.Errorf("store: scan flows timeseries: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// FlagsBucket is one bucket on the per-conversation TCP-flag
// timeline rendered in the drawer's Connection state tab. Each
// counter is the number of flow records in this bucket whose
// ORed tcp_flags has the corresponding bit set.
//
// SYN+ACK is counted as a separate dimension (both bits set in
// the same record) because it's the marker for a successful
// handshake — distinct from a bare SYN (initiation, possibly
// unanswered) or a bare ACK (data flow / keepalive). All counts
// are over flow records, not packets — sFlow is sampled, NetFlow
// aggregates over the flow's lifetime.
type FlagsBucket struct {
	Ts      time.Time `json:"ts"`
	SYN     uint64    `json:"syn"`     // any record with SYN set
	SYNACK  uint64    `json:"syn_ack"` // SYN and ACK both set in the same record
	FIN     uint64    `json:"fin"`
	RST     uint64    `json:"rst"`
	ACKOnly uint64    `json:"ack_only"` // ACK set, SYN+FIN+RST clear — data flow
	PSH     uint64    `json:"psh"`
	URG     uint64    `json:"urg"`
	Total   uint64    `json:"total"` // total flow records in this bucket (all protos)
}

// QueryFlagsTimeseries returns bucketed TCP-flag counts over the
// time range, narrowed by the filter. Buckets align via
// toStartOfInterval so the same window over a stable input always
// returns the same boundaries.
//
// We deliberately don't filter to proto=6 server-side — non-TCP
// records have tcp_flags=0 by construction, so they contribute
// 0 to every flag count. The Total field still reflects all
// records so the UI can compute "X% of records carried flag Y"
// even on mixed-protocol filters.
func QueryFlagsTimeseries(
	ctx context.Context,
	conn driver.Conn,
	tr TimeRange,
	bucketSeconds int,
	f FlowFilter,
) ([]FlagsBucket, error) {
	if bucketSeconds < 1 {
		bucketSeconds = 1
	}
	if bucketSeconds > 3600 {
		bucketSeconds = 3600
	}
	whereSQL, args, err := buildWhere(tr, f)
	if err != nil {
		return nil, err
	}
	// TCP flag bits per RFC 793: FIN=0x01 SYN=0x02 RST=0x04
	// PSH=0x08 ACK=0x10 URG=0x20.
	q := `
SELECT
    toStartOfInterval(observed, INTERVAL ? SECOND) AS ts,
    countIf(bitAnd(tcp_flags, 2)  != 0)                                AS syn,
    countIf(bitAnd(tcp_flags, 18) = 18)                                AS syn_ack,
    countIf(bitAnd(tcp_flags, 1)  != 0)                                AS fin,
    countIf(bitAnd(tcp_flags, 4)  != 0)                                AS rst,
    countIf(bitAnd(tcp_flags, 16) != 0 AND bitAnd(tcp_flags, 7)  = 0)  AS ack_only,
    countIf(bitAnd(tcp_flags, 8)  != 0)                                AS psh,
    countIf(bitAnd(tcp_flags, 32) != 0)                                AS urg,
    count()                                                            AS total
FROM flows
WHERE ` + whereSQL + `
GROUP BY ts
ORDER BY ts ASC`
	args = append([]any{uint64(bucketSeconds)}, args...)
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query flags timeseries: %w", err)
	}
	defer rows.Close()
	out := make([]FlagsBucket, 0, 64)
	for rows.Next() {
		var b FlagsBucket
		if err := rows.Scan(
			&b.Ts, &b.SYN, &b.SYNACK, &b.FIN, &b.RST, &b.ACKOnly, &b.PSH, &b.URG, &b.Total,
		); err != nil {
			return nil, fmt.Errorf("store: scan flags timeseries: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// RecentFlowsWindowSeconds is how far back QueryRecentFlows looks. The
// API reports it as window_seconds so the UI can say what was searched.
const RecentFlowsWindowSeconds = 600

// QueryRecentFlows returns the most recent N rows from the flows table
// that match filter, newest first. A zero FlowFilter matches every
// flow, except that hidden senders' flows are always left out
// (sqlNotHidden). Limit is clamped to [1, 1000]. An address in filter
// that does not parse is an error (see filterTerms).
//
// We anchor the query to a trailing RecentFlowsWindowSeconds so the
// planner can use the partition (PARTITION BY toYYYYMMDD(observed)) and
// the primary-key prefix (toStartOfMinute(observed), …) to skip the
// rest of the 7-day retention. Without this bound, ClickHouse scans
// every partition just to find the top N by observed — which on a busy
// collector (tens of millions of rows per day) is too slow to fit
// under the front-door upstream timeout. A 10-minute window keeps the
// live tail responsive while still giving plenty of headroom for
// quiet periods.
//
// The window applies whatever the filter, so a narrow filter can
// return fewer than limit rows, or none, even though older matching
// flows exist: the query never reaches past the window to fill the
// page.
func QueryRecentFlows(ctx context.Context, conn driver.Conn, limit int, filter FlowFilter) ([]RecentFlow, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	// The join brings in inv.exporter, so every filter column is
	// qualified with the flows alias.
	terms, args, err := filterTerms("f.", filter)
	if err != nil {
		return nil, fmt.Errorf("store: recent flows: %w", err)
	}
	where := append([]string{
		fmt.Sprintf("f.observed >= now() - INTERVAL %d SECOND", RecentFlowsWindowSeconds),
	}, terms...)
	// Hidden senders' flows are left out of the tail as well.
	where = append(where, sqlNotHidden("f."))
	wherePred := " WHERE " + strings.Join(where, " AND ")
	q := `
WITH inv AS (` + sqlLatestInventory + `)
SELECT
    f.observed, f.exporter, ifNull(inv.sys_name, '') AS exporter_name,
    f.src_addr, f.dst_addr,
    f.src_port, f.dst_port, f.proto, f.bytes, f.packets,
    f.input_ifindex, f.output_ifindex, f.src_as, f.dst_as, f.tcp_flags, f.source,
    f.sampling_rate
FROM flows AS f
LEFT JOIN inv ON f.exporter = inv.exporter` + wherePred + `
ORDER BY f.observed DESC
LIMIT ?`
	args = append(args, uint64(limit))
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query recent flows: %w", err)
	}
	defer rows.Close()
	out := make([]RecentFlow, 0, limit)
	for rows.Next() {
		var (
			rf       RecentFlow
			exporter netip.Addr
			src      netip.Addr
			dst      netip.Addr
		)
		if err := rows.Scan(
			&rf.Observed, &exporter, &rf.ExporterName, &src, &dst,
			&rf.SrcPort, &rf.DstPort, &rf.Proto,
			&rf.Bytes, &rf.Packets,
			&rf.InputIfIndex, &rf.OutputIfIndex,
			&rf.SrcAS, &rf.DstAS,
			&rf.TCPFlags,
			&rf.Source,
			&rf.SamplingRate,
		); err != nil {
			return nil, fmt.Errorf("store: scan recent flow: %w", err)
		}
		rf.Exporter = exporter.Unmap().String()
		rf.SrcAddr = src.Unmap().String()
		rf.DstAddr = dst.Unmap().String()
		out = append(out, rf)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

/* ------------------------------- BGP peers ------------------------------- */

// BGPPeerRow is one entry on /api/devices/{exporter}/bgp. Mirrors
// argMax(*, polled_at) per (exporter, vrf, peer_addr) so the response
// shows the most recent observed state for each peer.
type BGPPeerRow struct {
	VRF             string    `json:"vrf"`
	PeerAddr        string    `json:"peer_addr"`
	PeerASN         uint32    `json:"peer_asn"`
	LocalASN        uint32    `json:"local_asn"`
	State           string    `json:"state"`
	AdminStatus     string    `json:"admin_status"`
	EstablishedAt   time.Time `json:"established_at"`
	LastChangeAt    time.Time `json:"last_change_at"`
	AFI             string    `json:"afi"`
	SAFI            string    `json:"safi"`
	PeerDescription string    `json:"peer_description"`
	Source          string    `json:"source"`
	PolledAt        time.Time `json:"polled_at"`
}

// BGPPeersByVRF groups peer rows under their VRF for the device
// detail page. Order is stable: 'default' VRF first (the common
// case), then alphabetical so customer / mgmt instances render
// predictably.
type BGPPeersByVRF struct {
	VRF       string       `json:"vrf"`
	PeerCount int          `json:"peer_count"`
	UpCount   int          `json:"up_count"`
	DownCount int          `json:"down_count"`
	Peers     []BGPPeerRow `json:"peers"`
}

// QueryDeviceBGP returns the latest peer state per (exporter, vrf,
// peer_addr), grouped by VRF. Looks back 24h so a peer we stopped
// seeing recently still surfaces with its last-known state — the UI
// can render a "stale poll" hint based on PolledAt.
func QueryDeviceBGP(ctx context.Context, conn driver.Conn, exporter netip.Addr) ([]BGPPeersByVRF, error) {
	const q = `
SELECT
    vrf,
    IPv6NumToString(peer_addr)            AS peer_ip,
    argMax(peer_asn, polled_at)           AS peer_asn,
    argMax(local_asn, polled_at)          AS local_asn,
    argMax(state, polled_at)              AS state,
    argMax(admin_status, polled_at)       AS admin_status,
    argMax(established_at, polled_at)     AS established_at,
    argMax(last_change_at, polled_at)     AS last_change_at,
    argMax(afi, polled_at)                AS afi,
    argMax(safi, polled_at)               AS safi,
    argMax(peer_description, polled_at)   AS peer_description,
    argMax(source, polled_at)             AS source,
    max(polled_at)                        AS latest
FROM bgp_peers
WHERE exporter = ? AND polled_at >= now() - INTERVAL 24 HOUR
GROUP BY vrf, peer_addr
ORDER BY vrf = 'default' DESC, vrf, peer_ip`
	expIP := toIPv6(exporter)
	rows, err := conn.Query(ctx, q, expIP)
	if err != nil {
		return nil, fmt.Errorf("store: query device bgp: %w", err)
	}
	defer rows.Close()
	groups := make(map[string]*BGPPeersByVRF)
	order := []string{}
	for rows.Next() {
		var r BGPPeerRow
		var rawPeer string
		if err := rows.Scan(
			&r.VRF, &rawPeer, &r.PeerASN, &r.LocalASN,
			&r.State, &r.AdminStatus,
			&r.EstablishedAt, &r.LastChangeAt,
			&r.AFI, &r.SAFI, &r.PeerDescription, &r.Source,
			&r.PolledAt,
		); err != nil {
			return nil, fmt.Errorf("store: scan bgp peer: %w", err)
		}
		// IPv6NumToString returns ::ffff:1.2.3.4 for v4-mapped
		// addresses; trim the prefix so the response carries clean
		// dotted-quad form that the UI can chip alongside the rest of
		// the addresses we render.
		if len(rawPeer) > 7 && rawPeer[:7] == "::ffff:" {
			rawPeer = rawPeer[7:]
		}
		r.PeerAddr = rawPeer
		g, ok := groups[r.VRF]
		if !ok {
			g = &BGPPeersByVRF{VRF: r.VRF}
			groups[r.VRF] = g
			order = append(order, r.VRF)
		}
		g.Peers = append(g.Peers, r)
		g.PeerCount++
		if r.State == "established" {
			g.UpCount++
		} else {
			g.DownCount++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]BGPPeersByVRF, 0, len(order))
	for _, v := range order {
		out = append(out, *groups[v])
	}
	return out, nil
}
