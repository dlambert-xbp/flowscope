package alerteng

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// baselineLookbackDays is how far back top_talker_baseline_anomaly
// looks for baseline hours. Seven calendar days always hold exactly 5
// weekdays and 2 weekend days before any day, so it is one working week
// and one weekend; the hour exactly 7 days back is always one of them.
//
// Flows are kept flow_retention_days (default 7, store.RetentionTargets),
// so on the default the hour a week back is the oldest data there is:
// its rows are deleted as they pass 7 days old, at ClickHouse's
// background TTL merges. That day's hour can then count with part of
// its traffic (a lower baseline, by at most that part of one day in
// five, or one in two at the weekend) or, once all of it is gone, not
// at all, and a pair whose minimum needs every day of its type is not
// judged until the hour comes round again. Retention of 8 days or more
// keeps it whole. Retention under 7 days leaves the minimums out of
// reach for the days it cuts off, and the rule silent for those pairs;
// the minimums can be lowered to match.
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

// siteTimezoneKey is the app_settings name of the site's timezone,
// chosen in Settings → General: the zone every time on screen is shown
// in (web/src/lib/time.ts), UTC when unset.
const siteTimezoneKey = "timezone"

// siteLocation returns the site's timezone from app_settings, UTC when
// it is unset. A name this binary does not know is logged and read as
// UTC, which is also what the SPA does with a name the browser does not
// know. cmd/alert embeds the zone database (time/tzdata), so what is
// known does not depend on the image.
func siteLocation(ctx context.Context, conn driver.Conn) (*time.Location, error) {
	rows, err := conn.Query(ctx, `SELECT value_json FROM app_settings FINAL WHERE name = ?`, siteTimezoneKey)
	if err != nil {
		return nil, fmt.Errorf("read site timezone: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var raw string
	if rows.Next() {
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("read site timezone: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read site timezone: %w", err)
	}
	name := raw
	var s string
	if json.Unmarshal([]byte(raw), &s) == nil {
		name = s
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		slog.Warn("alerteng: unknown site timezone; the baseline rule uses UTC", "timezone", name, "err", err)
		return time.UTC, nil
	}
	return loc, nil
}
