package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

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
