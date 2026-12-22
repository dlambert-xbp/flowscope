package alerteng

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
)

// baselineLookbackDays is how far back top_talker_baseline_anomaly
// looks for baseline hours. Seven calendar days always hold exactly 5
// weekdays and 2 weekend days before any day, so it is one working week
// and one weekend; the hour exactly 7 days back is always one of them.
//
// Only hours wholly inside flow retention are read
// (retainedBaselineWindows): flows are kept flow_retention_days (default
// 7, store.RetentionTargets), and at 7 days the hour a week back is
// always partly past the TTL, so it is left out. A full working week (5
// weekdays) and both weekend days need retention of 8 days or more; at 7
// a weekday is judged on its 4 previous weekdays and a weekend day on
// the 1 previous weekend day, the minimums capped to what is there.
const baselineLookbackDays = 7

// baselineWindow is one hour the baseline rule reads: from start for
// one hour. daysBack is how many local days before the current hour it
// is (0 for the current hour).
type baselineWindow struct {
	start    time.Time
	daysBack int
}

// isWeekend reports whether d is a weekend day (Saturday or Sunday).
func isWeekend(d time.Weekday) bool { return d == time.Saturday || d == time.Sunday }

// baselineWindows returns, for the instant now in loc, the current
// local hour, the same local hour on each of the previous
// baselineLookbackDays days whose type (weekday or weekend) is the
// current day's, newest first, and whether the current day is a
// weekend day.
//
// Hours and days are loc's, so a daylight-saving change moves them
// with the site's clock: the baseline hour on each day is that day's
// HH:00 local, whatever its offset. A day on which that local hour did
// not exist (the hour a spring-forward change skips) has no baseline
// hour; on a day where it happened twice (fall-back) it is one of the
// two, as time.Date picks (Go does not say which), for one hour.
// The current hour starts at the local HH:00 before now, so it is
// right in zones whose offset is not a whole number of hours as well.
func baselineWindows(now time.Time, loc *time.Location) (current baselineWindow, baseline []baselineWindow, weekend bool) {
	local := now.In(loc)
	// Subtracted rather than rebuilt with time.Date, so that in the
	// second of two identical fall-back hours the current hour stays the
	// second one.
	start := local.Add(-(time.Duration(local.Minute())*time.Minute +
		time.Duration(local.Second())*time.Second +
		time.Duration(local.Nanosecond())))
	weekend = isWeekend(local.Weekday())
	y, m, d := local.Date()
	h := local.Hour()
	for k := 1; k <= baselineLookbackDays; k++ {
		at := time.Date(y, m, d-k, h, 0, 0, 0, loc)
		if at.Hour() != h {
			continue // the hour did not exist that day
		}
		if isWeekend(at.Weekday()) != weekend {
			continue
		}
		baseline = append(baseline, baselineWindow{start: at, daysBack: k})
	}
	return baselineWindow{start: start}, baseline, weekend
}

// retainedBaselineWindows is windows without those that are not wholly
// inside flow retention: a window starting before now − retentionDays
// days holds rows the flows TTL (toDateTime(observed) + INTERVAL n DAY,
// days of 24 hours in UTC) has expired, deleted or not yet, so its
// traffic would be part of an hour. At the default 7 days that is
// always the hour exactly a week back.
func retainedBaselineWindows(windows []baselineWindow, now time.Time, retentionDays int) []baselineWindow {
	cutoff := now.Add(-time.Duration(retentionDays) * 24 * time.Hour)
	out := windows[:0:0]
	for _, w := range windows {
		if !w.start.Before(cutoff) {
			out = append(out, w)
		}
	}
	return out
}

// siteTimezoneKey is the app_settings name of the site's timezone,
// chosen in Settings → General: the zone every time on screen is shown
// in (web/src/lib/time.ts), UTC when unset.
const siteTimezoneKey = "timezone"

// baselineSite is what the baseline rule reads from app_settings.
type baselineSite struct {
	loc           *time.Location
	retentionDays int
}

// flowsRetention is the flows entry of store.RetentionTargets: the
// setting that holds flow retention and its default.
func flowsRetention() store.RetentionTarget {
	for _, t := range store.RetentionTargets {
		if t.Table == "flows" {
			return t
		}
	}
	return store.RetentionTarget{Table: "flows", TSColumn: "observed", SettingKey: "flow_retention_days", DefaultDays: 7}
}

// readBaselineSite reads the site's timezone and flow retention from
// app_settings in one query.
//
// The timezone is UTC when unset. A name this binary does not know is
// logged and read as UTC, which is also what the SPA does with a name
// the browser does not know. cmd/alert embeds the zone database
// (time/tzdata), so what is known does not depend on the image.
//
// Retention is read as cmd/init reads it to set the flows TTL
// (store.ParseRetentionDaysJSON, the target's default when unset or
// unreadable), so the rule and the table agree once init has run.
func readBaselineSite(ctx context.Context, conn driver.Conn) (baselineSite, error) {
	ret := flowsRetention()
	site := baselineSite{loc: time.UTC, retentionDays: ret.DefaultDays}
	rows, err := conn.Query(ctx, `SELECT name, value_json FROM app_settings FINAL WHERE name IN (?, ?)`,
		siteTimezoneKey, ret.SettingKey)
	if err != nil {
		return site, fmt.Errorf("read site settings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var tzRaw string
	for rows.Next() {
		var name, raw string
		if err := rows.Scan(&name, &raw); err != nil {
			return site, fmt.Errorf("read site settings: %w", err)
		}
		switch name {
		case siteTimezoneKey:
			tzRaw = raw
		case ret.SettingKey:
			site.retentionDays = store.ParseRetentionDaysJSON(raw, ret.DefaultDays)
		}
	}
	if err := rows.Err(); err != nil {
		return site, fmt.Errorf("read site settings: %w", err)
	}
	name := tzRaw
	var s string
	if json.Unmarshal([]byte(tzRaw), &s) == nil {
		name = s
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return site, nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		slog.Warn("alerteng: unknown site timezone; the baseline rule uses UTC", "timezone", name, "err", err)
		return site, nil
	}
	site.loc = loc
	return site, nil
}

// capBaselineMin is a configured minimum held to the baseline hours
// actually available for this hour (after retention and DST), and never
// below 1. With none available the rule does not evaluate at all.
func capBaselineMin(configured, available int) int {
	return max(1, min(configured, available))
}
