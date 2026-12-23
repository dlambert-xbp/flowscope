package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// RetentionTarget describes a TTL'd table FlowScope manages from
// settings. ts_column is the DateTime column the table TTLs against
// (e.g. "observed" for flows, "ts" for iface_counter_samples).
type RetentionTarget struct {
	Table    string
	TSColumn string
	// SettingKey is the app_settings.name that stores the desired
	// retention in days. The settings UI writes integers here.
	SettingKey string
	// DefaultDays is used when the setting is missing or unparseable
	// — keeps the init container working on a fresh database.
	DefaultDays int
}

// RetentionTargets is the closed set of TTL'd tables the init
// container manages. Adding a new TTL'd table to a migration means
// adding it here too — otherwise the operator-controlled retention
// knob will silently not apply.
var RetentionTargets = []RetentionTarget{
	{Table: "flows", TSColumn: "observed", SettingKey: "flow_retention_days", DefaultDays: 7},
	{Table: "iface_counter_samples", TSColumn: "ts", SettingKey: "counter_retention_days", DefaultDays: 30},
	// The per-minute rollup of the samples (000035) is kept as long as
	// they are: the interface list and long charts read it, and a range
	// the samples still cover must not come up empty there.
	{Table: "iface_counter_rollup_1m", TSColumn: "bucket", SettingKey: "counter_retention_days", DefaultDays: 30},
	// Device syslog. Short on purpose: it is event context beside the
	// flows, not a log archive.
	{Table: "device_logs", TSColumn: "received_at", SettingKey: "log_retention_days", DefaultDays: 14},
}

// BuildAlterTTLStatement renders the ALTER TABLE … MODIFY TTL
// statement for one target. Pure / no DB. Tested in isolation.
//
// The statement changes the table's TTL expression only
// (materialize_ttl_after_modify = 0): left to its default, ClickHouse
// rewrites every existing part before the ALTER returns, which on a
// flows table of tens of GiB outlasts the client's read timeout and
// fails cmd/init. Existing parts are brought to the new TTL by
// BuildMaterializeTTLStatement, queued without waiting.
//
// ClickHouse accepts integer-valued INTERVAL N DAY expressions; days
// is asserted positive by the caller. The generated SQL is whitespace-
// stable so tests can compare strings.
func BuildAlterTTLStatement(t RetentionTarget, days int) (string, error) {
	if t.Table == "" {
		return "", errors.New("retention: table required")
	}
	if t.TSColumn == "" {
		return "", errors.New("retention: ts column required")
	}
	if days <= 0 {
		return "", fmt.Errorf("retention: days must be > 0, got %d", days)
	}
	return fmt.Sprintf(
		"ALTER TABLE %s MODIFY TTL toDateTime(%s) + INTERVAL %d DAY SETTINGS materialize_ttl_after_modify = 0",
		t.Table, t.TSColumn, days,
	), nil
}

// BuildMaterializeTTLStatement renders the ALTER TABLE … MATERIALIZE
// TTL that brings a table's existing parts to its current TTL. It is a
// mutation, queued with mutations_sync = 0 so the statement returns as
// soon as ClickHouse has accepted it; the rewrite runs in the
// background (system.mutations shows its progress). Pure / no DB.
func BuildMaterializeTTLStatement(t RetentionTarget) (string, error) {
	if t.Table == "" {
		return "", errors.New("retention: table required")
	}
	return fmt.Sprintf("ALTER TABLE %s MATERIALIZE TTL SETTINGS mutations_sync = 0", t.Table), nil
}

// ttlIntervalRE pulls the day count out of a stored TTL expression
// like "TTL toDateTime(observed) + toIntervalDay(7)" or
// "TTL toDateTime(observed) + INTERVAL 7 DAY". ClickHouse normalises
// the engine_full string to the toIntervalDay form on read; we accept
// both so a fresh migration (INTERVAL N DAY in the SQL file) and a
// post-ALTER state both parse correctly.
var ttlIntervalRE = regexp.MustCompile(
	`(?i)TTL\s+toDateTime\([^)]+\)\s*\+\s*(?:toIntervalDay\(\s*(\d+)\s*\)|INTERVAL\s+(\d+)\s+DAY)`,
)

// CurrentTTLDays inspects system.tables for the table's current TTL
// expression and parses out the day count. Returns (days, true, nil)
// on a successful parse; (0, false, nil) if the table exists but
// no TTL expression matches the canonical shape (someone hand-edited
// it — refuse to silently overwrite, the caller decides what to do);
// error if the lookup itself failed.
func CurrentTTLDays(ctx context.Context, conn driver.Conn, table string) (int, bool, error) {
	const q = `SELECT engine_full FROM system.tables WHERE database = currentDatabase() AND name = ?`
	var engineFull string
	if err := conn.QueryRow(ctx, q, table).Scan(&engineFull); err != nil {
		return 0, false, fmt.Errorf("retention: lookup %s: %w", table, err)
	}
	n, ok := ttlDays(engineFull)
	return n, ok, nil
}

// ttlDays parses the TTL day count out of a table's engine_full
// string. ok is false when no TTL expression of the canonical shape is
// in it.
func ttlDays(engineFull string) (days int, ok bool) {
	m := ttlIntervalRE.FindStringSubmatch(engineFull)
	if m == nil {
		return 0, false
	}
	// One of the two capture groups will be non-empty.
	raw := m[1]
	if raw == "" {
		raw = m[2]
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return n, true
}

// ReadRetentionDays pulls a numeric retention value from the
// app_settings table. Numbers may be stored as JSON numbers (the UI
// posts them this way) or as JSON strings (operator-edited rows);
// both are accepted. Missing rows return (default, nil) so the init
// container is a no-op on a fresh database.
func ReadRetentionDays(ctx context.Context, conn driver.Conn, key string, def int) (int, error) {
	const q = `SELECT value_json FROM app_settings FINAL WHERE name = ?`
	var raw string
	err := conn.QueryRow(ctx, q, key).Scan(&raw)
	if err != nil {
		// clickhouse-go returns this exact text for empty rowsets in
		// QueryRow.Scan. Mirror what internal/settings does.
		if err.Error() == "sql: no rows in result set" {
			return def, nil
		}
		return def, fmt.Errorf("retention: read %s: %w", key, err)
	}
	return parseDaysJSON(raw, def)
}

// parseDaysJSON decodes "30", "\"30\"", or "30.0" into a positive
// integer day count. Anything else falls back to the default — the
// init container should never wedge because someone hand-edited
// app_settings into junk.
func parseDaysJSON(raw string, def int) (int, error) {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "\"")
	if s == "" {
		return def, nil
	}
	// Truncate at decimal point so "30.0" → "30".
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		s = s[:dot]
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return def, nil
	}
	return n, nil
}

// ParseRetentionDaysJSON is a retention setting's value_json as a day
// count, def when it is missing or not a positive number: what
// ReadRetentionDays and so cmd/init apply as the table TTL. Readers that
// fetch the row themselves (the baseline anomaly rule reads it with
// the site timezone) use it so they agree with the TTL.
func ParseRetentionDaysJSON(raw string, def int) int {
	n, _ := parseDaysJSON(raw, def)
	return n
}

// RetentionMinDays and RetentionMaxDays bound a retention setting. The
// settings PUT refuses anything outside them; the Settings form uses
// the same range.
const (
	RetentionMinDays = 1
	RetentionMaxDays = 3650
)

// RetentionSettingKeys lists the retention settings, each once, in the
// order of RetentionTargets.
func RetentionSettingKeys() []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range RetentionTargets {
		if !seen[t.SettingKey] {
			seen[t.SettingKey] = true
			out = append(out, t.SettingKey)
		}
	}
	return out
}

// RetentionTargetsFor returns the tables whose TTL follows the setting
// key; none when it is not a retention setting.
func RetentionTargetsFor(settingKey string) []RetentionTarget {
	var out []RetentionTarget
	for _, t := range RetentionTargets {
		if t.SettingKey == settingKey {
			out = append(out, t)
		}
	}
	return out
}

// IsRetentionSetting reports whether key is one of the retention
// settings.
func IsRetentionSetting(key string) bool {
	return len(RetentionTargetsFor(key)) > 0
}

// RetentionDays checks a retention value as it arrives in a settings
// PUT body (decoded by encoding/json, so a number is a float64): a
// whole number of days from RetentionMinDays to RetentionMaxDays. A
// string is refused, so what is stored is always a JSON number.
func RetentionDays(v any) (int, error) {
	f, ok := v.(float64)
	if !ok {
		return 0, fmt.Errorf("retention must be a number of days from %d to %d", RetentionMinDays, RetentionMaxDays)
	}
	if f != float64(int64(f)) || f < RetentionMinDays || f > RetentionMaxDays {
		return 0, fmt.Errorf("retention must be a whole number of days from %d to %d, got %v", RetentionMinDays, RetentionMaxDays, f)
	}
	return int(f), nil
}

// RetentionApplied is what ApplyRetention did to one table.
type RetentionApplied struct {
	Table   string `json:"table"`
	Setting string `json:"setting"`
	Days    int    `json:"days"`
	// BeforeDays is the TTL in force before, in days; BeforeKnown is
	// false when it could not be parsed (BeforeDays is then 0).
	BeforeDays  int  `json:"before_days"`
	BeforeKnown bool `json:"before_known"`
	// Rewriting is true when the TTL changed and MATERIALIZE TTL was
	// queued: ClickHouse is bringing the existing parts to the new TTL
	// in the background.
	Rewriting bool `json:"rewriting"`
}

// Changed reports whether the TTL in force before differed from the
// one applied (or could not be read).
func (a RetentionApplied) Changed() bool {
	return !a.BeforeKnown || a.BeforeDays != a.Days
}

// ApplyRetention sets the table's TTL to days without rewriting any
// data: the ALTER changes the TTL expression only
// (BuildAlterTTLStatement), and when the TTL in force was different
// (or unreadable) it queues MATERIALIZE TTL without waiting for it
// (BuildMaterializeTTLStatement). Both statements return in seconds
// whatever the table's size. cmd/init and the api's settings PUT both
// apply retention through this.
//
// On an error the result says how far it got: an error after the ALTER
// leaves the new TTL in force (new parts and merges follow it) with
// the rewrite of the existing parts not queued.
func ApplyRetention(ctx context.Context, conn driver.Conn, t RetentionTarget, days int) (RetentionApplied, error) {
	res := RetentionApplied{Table: t.Table, Setting: t.SettingKey, Days: days}
	stmt, err := BuildAlterTTLStatement(t, days)
	if err != nil {
		return res, fmt.Errorf("build alter %s: %w", t.Table, err)
	}
	mat, err := BuildMaterializeTTLStatement(t)
	if err != nil {
		return res, fmt.Errorf("build materialize %s: %w", t.Table, err)
	}
	res.BeforeDays, res.BeforeKnown, err = CurrentTTLDays(ctx, conn, t.Table)
	if err != nil {
		return res, fmt.Errorf("inspect current TTL for %s: %w", t.Table, err)
	}
	// Always emit the ALTER. ClickHouse no-ops when the expression
	// matches, and the cost of a redundant ALTER is negligible next to
	// the cost of getting the comparison wrong.
	if err := conn.Exec(ctx, stmt); err != nil {
		return res, fmt.Errorf("ALTER %s: %w", t.Table, err)
	}
	if res.Changed() {
		if err := conn.Exec(ctx, mat); err != nil {
			return res, fmt.Errorf("MATERIALIZE TTL %s: %w", t.Table, err)
		}
		res.Rewriting = true
	}
	return res, nil
}

// RetentionTableState is one retention-driven table as ClickHouse has
// it now.
type RetentionTableState struct {
	Table string `json:"table"`
	// TTLDays is the TTL in force, in days; TTLKnown is false when the
	// table has no TTL of the shape FlowScope writes (TTLDays is 0).
	TTLDays  int  `json:"ttl_days"`
	TTLKnown bool `json:"ttl_known"`
	// Applying is true while a MATERIALIZE TTL mutation on the table
	// has not finished; ApplyingFailReason is ClickHouse's
	// latest_fail_reason for it, when it has failed and is retrying.
	Applying           bool   `json:"applying"`
	ApplyingFailReason string `json:"applying_fail_reason,omitempty"`
	// BytesOnDisk and Rows sum the table's active parts.
	BytesOnDisk uint64 `json:"bytes_on_disk"`
	Rows        uint64 `json:"rows"`
	// Oldest is the earliest time in the table's active parts (their
	// partition-column min, so up to a day earlier than the oldest row
	// once the TTL has trimmed the oldest day); nil when it holds none.
	Oldest *time.Time `json:"oldest,omitempty"`
}

// RetentionSettingState is one retention setting with the tables it
// drives.
type RetentionSettingState struct {
	Setting string `json:"setting"`
	// Days is the stored setting, or DefaultDays when none is stored
	// (Stored false): the value cmd/init and the api apply.
	Days        int                   `json:"days"`
	Stored      bool                  `json:"stored"`
	DefaultDays int                   `json:"default_days"`
	Tables      []RetentionTableState `json:"tables"`
}

// RetentionState is every retention setting and its tables, read live.
type RetentionState struct {
	Settings []RetentionSettingState `json:"settings"`
	MinDays  int                     `json:"min_days"`
	MaxDays  int                     `json:"max_days"`
	// ServerTime is ClickHouse's clock when this was read, to age
	// Oldest against.
	ServerTime time.Time `json:"server_time"`
}

// QueryRetentionState reads, for each retention setting, the stored
// value and, for each table it drives, the TTL in force
// (system.tables), whether a MATERIALIZE TTL is still running
// (system.mutations), and the size and oldest time held
// (system.parts). Metadata only: no table data is read.
func QueryRetentionState(ctx context.Context, conn driver.Conn) (RetentionState, error) {
	out := RetentionState{MinDays: RetentionMinDays, MaxDays: RetentionMaxDays}
	tables := make([]string, 0, len(RetentionTargets))
	for _, t := range RetentionTargets {
		tables = append(tables, t.Table)
	}
	keys := RetentionSettingKeys()

	if err := conn.QueryRow(ctx, `SELECT now64(3)`).Scan(&out.ServerTime); err != nil {
		return out, fmt.Errorf("retention state: server time: %w", err)
	}

	stored := map[string]string{}
	rows, err := conn.Query(ctx, `SELECT name, value_json FROM app_settings FINAL WHERE name IN (?)`, keys)
	if err != nil {
		return out, fmt.Errorf("retention state: settings: %w", err)
	}
	for rows.Next() {
		var name, raw string
		if err := rows.Scan(&name, &raw); err != nil {
			_ = rows.Close()
			return out, fmt.Errorf("retention state: scan setting: %w", err)
		}
		stored[name] = raw
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("retention state: settings: %w", err)
	}

	state := map[string]*RetentionTableState{}
	for _, name := range tables {
		state[name] = &RetentionTableState{Table: name}
	}

	rows, err = conn.Query(ctx, `
SELECT name, engine_full
FROM system.tables
WHERE database = currentDatabase() AND name IN (?)`, tables)
	if err != nil {
		return out, fmt.Errorf("retention state: tables: %w", err)
	}
	for rows.Next() {
		var name, engineFull string
		if err := rows.Scan(&name, &engineFull); err != nil {
			_ = rows.Close()
			return out, fmt.Errorf("retention state: scan table: %w", err)
		}
		if s := state[name]; s != nil {
			s.TTLDays, s.TTLKnown = ttlDays(engineFull)
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("retention state: tables: %w", err)
	}

	rows, err = conn.Query(ctx, `
SELECT table, sum(bytes_on_disk), sum(rows), minIf(min_time, min_time > toDateTime(0))
FROM system.parts
WHERE database = currentDatabase() AND active AND table IN (?)
GROUP BY table`, tables)
	if err != nil {
		return out, fmt.Errorf("retention state: parts: %w", err)
	}
	for rows.Next() {
		var (
			name        string
			bytes, nrow uint64
			oldest      time.Time
		)
		if err := rows.Scan(&name, &bytes, &nrow, &oldest); err != nil {
			_ = rows.Close()
			return out, fmt.Errorf("retention state: scan parts: %w", err)
		}
		if s := state[name]; s != nil {
			s.BytesOnDisk, s.Rows = bytes, nrow
			if oldest.Unix() > 0 {
				o := oldest.UTC()
				s.Oldest = &o
			}
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("retention state: parts: %w", err)
	}

	rows, err = conn.Query(ctx, `
SELECT table, anyIf(latest_fail_reason, latest_fail_reason != '')
FROM system.mutations
WHERE database = currentDatabase() AND NOT is_done AND table IN (?)
  AND positionCaseInsensitive(command, 'MATERIALIZE TTL') > 0
GROUP BY table`, tables)
	if err != nil {
		return out, fmt.Errorf("retention state: mutations: %w", err)
	}
	for rows.Next() {
		var name, reason string
		if err := rows.Scan(&name, &reason); err != nil {
			_ = rows.Close()
			return out, fmt.Errorf("retention state: scan mutations: %w", err)
		}
		if s := state[name]; s != nil {
			s.Applying = true
			s.ApplyingFailReason = reason
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("retention state: mutations: %w", err)
	}

	for _, key := range keys {
		targets := RetentionTargetsFor(key)
		ss := RetentionSettingState{Setting: key, DefaultDays: targets[0].DefaultDays}
		raw, ok := stored[key]
		ss.Days = ParseRetentionDaysJSON(raw, ss.DefaultDays)
		ss.Stored = ok
		for _, t := range targets {
			ss.Tables = append(ss.Tables, *state[t.Table])
		}
		out.Settings = append(out.Settings, ss)
	}
	return out, nil
}
