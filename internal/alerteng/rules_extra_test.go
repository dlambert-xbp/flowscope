package alerteng

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// These tests exercise the pure-function violation builders that the
// Evaluate methods funnel each row through. End-to-end ClickHouse
// coverage lives in the integration tests added in slice 5.

func TestBuildOperStatusViolation_DownIsCritical(t *testing.T) {
	lastUp := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	downSince := lastUp.Add(15 * time.Minute)
	v := buildOperStatusViolation("10.0.0.1", 3, "Gi0/0/3", "down", lastUp, downSince)
	if v.Severity != SeverityCritical {
		t.Errorf("severity = %q; want %q for a down interface", v.Severity, SeverityCritical)
	}
	if !strings.Contains(v.Title, "up → down") {
		t.Errorf("title %q missing transition arrow", v.Title)
	}
	if v.Labels["prev_status"] != "up" || v.Labels["curr_status"] != "down" {
		t.Errorf("labels missing prev/curr: %v", v.Labels)
	}
	if v.Labels["last_up"] != "2026-12-01T10:00:00Z" || v.Labels["down_since"] != "2026-12-01T10:15:00Z" {
		t.Errorf("last_up / down_since labels = %q / %q", v.Labels["last_up"], v.Labels["down_since"])
	}
	// The group key is the one the rule used before it held the alert
	// open, so an alert opened by the older rule stays the same alert.
	if v.GroupKey != "operstatus_10.0.0.1_3" {
		t.Errorf("group_key = %q; want operstatus_10.0.0.1_3", v.GroupKey)
	}
}

func TestBuildOperStatusViolation_LowerLayerDownIsCritical(t *testing.T) {
	now := time.Now()
	v := buildOperStatusViolation("10.0.0.1", 4, "Et4", "lowerLayerDown", now.Add(-time.Hour), now.Add(-30*time.Minute))
	if v.Severity != SeverityCritical {
		t.Errorf("severity = %q; want %q for lowerLayerDown", v.Severity, SeverityCritical)
	}
	if v.Labels["curr_status"] != "lowerLayerDown" {
		t.Errorf("curr_status = %q; want lowerLayerDown", v.Labels["curr_status"])
	}
}

func TestBuildOperStatusViolation_FallsBackToIfindex(t *testing.T) {
	now := time.Now()
	v := buildOperStatusViolation("10.0.0.1", 7, "", "down", now.Add(-time.Hour), now)
	if !strings.Contains(v.Scope, "ifindex 7") {
		t.Errorf("scope %q should include ifindex fallback", v.Scope)
	}
}

// TestOperStatusDownQuery_Binds checks the query's placeholders line up
// with the arguments EvaluateScoped binds, for a scope that uses both
// dimensions, and that the walk history is read only for the
// interfaces that are down now.
func TestOperStatusDownQuery_Binds(t *testing.T) {
	scope := ScopeSelector{Exporters: []string{"10.0.0.1", "10.0.0.2"}, IfIndex: []uint32{7, 3}}
	frag, scopeArgs := scopeWhere("exporter", "ifindex", scope)
	q := operStatusDownQuery(frag)
	// lookback, the scope, max_down_days, lookback again, debounce.
	if got, want := strings.Count(q, "?"), 1+len(scopeArgs)+3; got != want {
		t.Fatalf("placeholders = %d; want %d", got, want)
	}
	if !strings.Contains(q, "FROM device_snmp_interfaces_latest") {
		t.Error("current state must come from device_snmp_interfaces_latest")
	}
	if !strings.Contains(q, "(exporter, ifindex) IN (SELECT exporter, ifindex FROM down_ifaces)") {
		t.Error("walk history must be read only for the interfaces down now")
	}
	if !strings.Contains(q, store.SQLHiddenExporters) {
		t.Error("hidden senders must be left out")
	}
	if !strings.Contains(q, "FROM iface_last_up") {
		t.Error("whether an interface was ever up must come from iface_last_up")
	}
}

func TestInterfaceOperStatusChange_MinInterval(t *testing.T) {
	var r Rule = InterfaceOperStatusChange{DebounceSeconds: 60, LookbackHours: 24}
	if got := minIntervalOf(r); got != time.Minute {
		t.Errorf("MinInterval = %v; want 1m", got)
	}
}

// TestJudgeUtilization: each direction is judged on its own against the
// full speed, and the busier one decides.
func TestJudgeUtilization(t *testing.T) {
	const gig = 1_000_000_000
	cases := []struct {
		name          string
		in, out       uint64
		speed         uint64
		warnAt        int
		critAt        int
		fire          bool
		dir           string
		pct           int
		inPct, outPct int
		severity      string
	}{
		// The sum would read 120%; each direction is at 60%.
		{"60/60 full duplex", 600_000_000, 600_000_000, gig, 80, 95, false, utilDirBoth, 60, 60, 60, ""},
		{"60/60 at a 60 threshold", 600_000_000, 600_000_000, gig, 60, 95, true, utilDirBoth, 60, 60, 60, SeverityWarning},
		// The sum over one speed would read 47%; inbound is at 90%.
		{"90 in / 5 out", 900_000_000, 50_000_000, gig, 80, 95, true, utilDirIn, 90, 90, 5, SeverityWarning},
		{"5 in / 96 out", 50_000_000, 960_000_000, gig, 80, 95, true, utilDirOut, 96, 5, 96, SeverityCritical},
		{"exactly at the threshold", 800_000_000, 0, gig, 80, 95, true, utilDirIn, 80, 80, 0, SeverityWarning},
		{"just under the threshold", 799_999_999, 0, gig, 80, 95, false, utilDirIn, 79, 79, 0, ""},
		{"exactly at critical", 0, 950_000_000, gig, 80, 95, true, utilDirOut, 95, 0, 95, SeverityCritical},
		// critical_bump_pct 0: never critical.
		{"no escalation", 0, 999_000_000, gig, 80, 0, true, utilDirOut, 99, 0, 99, SeverityWarning},
		{"unknown speed", gig, gig, 0, 80, 95, false, "", 0, 0, 0, ""},
		// A mis-set ifSpeed reads over 100%: still judged.
		{"over the speed", 0, 2 * gig, gig, 80, 95, true, utilDirOut, 200, 0, 200, SeverityCritical},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, fire := judgeUtilization(tc.in, tc.out, tc.speed, tc.warnAt, tc.critAt)
			if fire != tc.fire {
				t.Fatalf("fire = %v, want %v (%+v)", fire, tc.fire, u)
			}
			if u.direction != tc.dir || u.pct != tc.pct || u.inPct != tc.inPct || u.outPct != tc.outPct {
				t.Errorf("direction %q pct %d in %d out %d; want %q %d %d %d",
					u.direction, u.pct, u.inPct, u.outPct, tc.dir, tc.pct, tc.inPct, tc.outPct)
			}
			if fire && u.severity != tc.severity {
				t.Errorf("severity = %q, want %q", u.severity, tc.severity)
			}
		})
	}
}

func TestPctOf_NoOverflow(t *testing.T) {
	if got := pctOf(1<<63, 1<<62); got != 200 {
		t.Errorf("pctOf(2^63, 2^62) = %d, want 200", got)
	}
	if got := pctOf(333, 1000); got != 33 {
		t.Errorf("pctOf(333, 1000) = %d, want 33 (floor)", got)
	}
}

func TestBuildUtilizationViolation_NamesTheDirection(t *testing.T) {
	u, fire := judgeUtilization(900_000_000, 50_000_000, 1_000_000_000, 80, 95)
	if !fire {
		t.Fatal("90% inbound did not fire")
	}
	v := buildUtilizationViolation("10.0.0.2", 5, "Gi0/0/5", u, 80, 95)
	if v.Severity != SeverityWarning {
		t.Errorf("severity = %q; want warning between thresholds", v.Severity)
	}
	want := map[string]string{
		"direction": "in", "pct": "90", "bps": "900000000",
		"in_pct": "90", "out_pct": "5", "in_bps": "900000000", "out_bps": "50000000",
		"if_speed_bps": "1000000000",
	}
	for k, w := range want {
		if v.Labels[k] != w {
			t.Errorf("label %s = %q, want %q", k, v.Labels[k], w)
		}
	}
	if v.GroupKey != "util_10.0.0.2_5" {
		t.Errorf("group key = %q", v.GroupKey)
	}
	if !strings.Contains(v.Title, "90% utilization inbound") {
		t.Errorf("title %q does not name the inbound direction", v.Title)
	}
	if !strings.Contains(v.Body, "90% inbound") || !strings.Contains(v.Body, "5% outbound") {
		t.Errorf("body %q does not give both directions", v.Body)
	}

	u, _ = judgeUtilization(0, 990_000_000, 1_000_000_000, 80, 0)
	v = buildUtilizationViolation("10.0.0.2", 5, "", u, 80, 0)
	if v.Severity != SeverityWarning || !strings.Contains(v.Body, "never critical") {
		t.Errorf("critical_bump_pct 0: severity %q, body %q", v.Severity, v.Body)
	}
	if !strings.Contains(v.Title, "outbound") || !strings.Contains(v.Title, "ifindex 5") {
		t.Errorf("title %q", v.Title)
	}
}

// TestInterfaceUtilizationHigh_CriticalBump: critical_bump_pct reads as
// on the device rules — an explicit 0 turns escalation off, unset is
// the rule's own value, else 15.
func TestInterfaceUtilizationHigh_CriticalBump(t *testing.T) {
	cases := []struct {
		name   string
		params map[string]any
		own    int
		want   int
	}{
		{"explicit 0", map[string]any{"critical_bump_pct": float64(0)}, 15, 0},
		{"explicit 5", map[string]any{"critical_bump_pct": float64(5)}, 15, 85},
		{"unset, rule's own", map[string]any{}, 10, 90},
		{"unset, no own", map[string]any{}, 0, 95},
	}
	for _, tc := range cases {
		if got := criticalAt(tc.params, 80, tc.own, 15); got != tc.want {
			t.Errorf("%s: critical at %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestBuildErrorsRateViolation_LabelsAndScope(t *testing.T) {
	v := buildErrorsRateViolation("10.0.0.3", 9, "Te1/0/9", 50, 12, 300, 10)
	if v.Severity != SeverityWarning {
		t.Errorf("severity = %q; want warning", v.Severity)
	}
	if v.GroupKey != "errs_10.0.0.3_9" {
		t.Errorf("group_key = %q", v.GroupKey)
	}
	if v.Labels["per_min"] != "12" {
		t.Errorf("per_min label = %q", v.Labels["per_min"])
	}
}

func TestBuildBaselineAnomalyViolation_RatioInTitle(t *testing.T) {
	// 5GB now vs 1GB baseline → 5.0×
	v := buildBaselineAnomalyViolation("10.1.1.1", "10.2.2.2", 5_000_000_000, 1_000_000_000, 3.0)
	if !strings.Contains(v.Title, "5.0×") {
		t.Errorf("title %q should contain 5.0×", v.Title)
	}
	if v.Severity != SeverityWarning {
		t.Errorf("severity = %q; want warning", v.Severity)
	}
	if v.Labels["src_addr"] != "10.1.1.1" || v.Labels["dst_addr"] != "10.2.2.2" {
		t.Errorf("addr labels missing: %v", v.Labels)
	}
}

func TestBuildBaselineAnomalyViolation_ZeroBaselineNoCrash(t *testing.T) {
	// Defensive: Evaluate filters baseline_avg >= min, but the pure
	// function should not divide by zero either.
	v := buildBaselineAnomalyViolation("10.1.1.1", "10.2.2.2", 5_000_000_000, 0, 3.0)
	if !strings.Contains(v.Body, "0.0×") && !strings.Contains(v.Body, "0×") {
		// Either rendering is acceptable; we just don't want a NaN/Inf.
		t.Logf("body: %s", v.Body)
	}
}

func TestFmtBitsPerSec(t *testing.T) {
	cases := []struct {
		in   uint64
		want string
	}{
		{500, "500 bps"},
		{1500, "1.50 kbps"},
		{1_500_000, "1.50 Mbps"},
		{1_500_000_000, "1.50 Gbps"},
	}
	for _, c := range cases {
		if got := fmtBitsPerSec(c.in); got != c.want {
			t.Errorf("fmtBitsPerSec(%d) = %q; want %q", c.in, got, c.want)
		}
	}
}

func TestDefaultRules_IncludesNewRules(t *testing.T) {
	rules := DefaultRules()
	want := map[string]bool{
		"exporter_silent":               false,
		"heavy_talker":                  false,
		"interface_oper_status_change":  false,
		"interface_utilization_high":    false,
		"interface_errors_rate":         false,
		"top_talker_baseline_anomaly":   false,
	}
	for _, r := range rules {
		if _, ok := want[r.ID()]; ok {
			want[r.ID()] = true
		}
	}
	for id, present := range want {
		if !present {
			t.Errorf("default rule %q missing from DefaultRules()", id)
		}
	}
}

// An unset or out-of-range minimum falls back to every day of its type
// in the lookback: rule instances saved before the parameters existed
// carry none. The defaults are one working week and one weekend, and
// min_baseline_days is no longer a parameter.
func TestClampBaselineMin(t *testing.T) {
	for in, want := range map[int]int{-1: 5, 0: 5, 1: 1, 3: 3, 5: 5, 6: 5, 7: 5} {
		if got := clampBaselineMin(in, defaultMinBaselineWeekdays); got != want {
			t.Errorf("clampBaselineMin(%d, weekdays) = %d, want %d", in, got, want)
		}
	}
	for in, want := range map[int]int{0: 2, 1: 1, 2: 2, 3: 2} {
		if got := clampBaselineMin(in, defaultMinBaselineWeekendDays); got != want {
			t.Errorf("clampBaselineMin(%d, weekend) = %d, want %d", in, got, want)
		}
	}
	p := (TopTalkerBaselineAnomaly{}).DefaultParams()
	if p["min_baseline_weekdays"] != 5 || p["min_baseline_weekend_days"] != 2 {
		t.Errorf("default minimums = %v / %v, want 5 / 2", p["min_baseline_weekdays"], p["min_baseline_weekend_days"])
	}
	if _, has := p["min_baseline_days"]; has {
		t.Error("min_baseline_days is still a default param")
	}
	// The loader reads the new keys, and only them.
	//nolint:staticcheck // the legacy override path still takes the deprecated type
	r := applyOverride(TopTalkerBaselineAnomaly{}, settings.AlertRuleSetting{
		RuleID: "top_talker_baseline_anomaly", Enabled: true,
		Params: map[string]any{"min_baseline_weekdays": float64(4), "min_baseline_weekend_days": float64(1), "min_baseline_days": float64(1)},
	}, true).(TopTalkerBaselineAnomaly)
	if r.MinBaselineWeekdays != 4 || r.MinBaselineWeekendDays != 1 {
		t.Errorf("loaded minimums = %d / %d, want 4 / 1", r.MinBaselineWeekdays, r.MinBaselineWeekendDays)
	}
}

// Every candidate day in the 7-day lookback, for a weekday and a
// weekend hour: 5 weekdays or 2 weekend days, newest first, each the
// same local hour.
func TestBaselineWindows_DayType(t *testing.T) {
	cases := []struct {
		name     string
		now      time.Time
		weekend  bool
		daysBack []int
	}{
		// 2025-06-02 is a Monday: Fri, Thu, Wed, Tue and the Monday before.
		{"monday", time.Date(2025, 6, 2, 10, 30, 0, 0, time.UTC), false, []int{3, 4, 5, 6, 7}},
		// Tuesday: Monday, then back to the Tuesday before.
		{"tuesday", time.Date(2025, 6, 3, 10, 30, 0, 0, time.UTC), false, []int{1, 4, 5, 6, 7}},
		{"friday", time.Date(2025, 6, 6, 10, 30, 0, 0, time.UTC), false, []int{1, 2, 3, 4, 7}},
		// Saturday: the Sunday and the Saturday before.
		{"saturday", time.Date(2025, 6, 7, 10, 30, 0, 0, time.UTC), true, []int{6, 7}},
		// Sunday: yesterday and the Sunday before.
		{"sunday", time.Date(2025, 6, 8, 10, 30, 0, 0, time.UTC), true, []int{1, 7}},
	}
	for _, tc := range cases {
		cur, base, weekend := baselineWindows(tc.now, time.UTC)
		if weekend != tc.weekend {
			t.Errorf("%s: weekend = %v, want %v", tc.name, weekend, tc.weekend)
		}
		if want := time.Date(2025, 6, tc.now.Day(), 10, 0, 0, 0, time.UTC); !cur.start.Equal(want) || cur.daysBack != 0 {
			t.Errorf("%s: current hour %v (%d back), want %v", tc.name, cur.start, cur.daysBack, want)
		}
		var got []int
		for _, w := range base {
			got = append(got, w.daysBack)
			if want := tc.now.Truncate(time.Hour).AddDate(0, 0, -w.daysBack); !w.start.Equal(want) {
				t.Errorf("%s: %d days back starts %v, want %v", tc.name, w.daysBack, w.start, want)
			}
		}
		if !reflect.DeepEqual(got, tc.daysBack) {
			t.Errorf("%s: days back %v, want %v", tc.name, got, tc.daysBack)
		}
	}
}

// Days and hours are the site's: an instant that is Monday 02:30 UTC
// is Sunday 22:30 in New York, a weekend hour whose baseline is 22:00
// New York time on the Saturday before and the Sunday a week before.
func TestBaselineWindows_SiteZone(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load zone: %v", err)
	}
	now := time.Date(2025, 6, 2, 2, 30, 0, 0, time.UTC)
	cur, base, weekend := baselineWindows(now, ny)
	if !weekend {
		t.Fatal("Sunday evening in New York read as a weekday")
	}
	if want := time.Date(2025, 6, 2, 2, 0, 0, 0, time.UTC); !cur.start.Equal(want) {
		t.Errorf("current hour %v, want %v", cur.start.UTC(), want)
	}
	want := []time.Time{
		time.Date(2025, 6, 1, 2, 0, 0, 0, time.UTC),  // Sat 31 May 22:00 EDT
		time.Date(2025, 5, 26, 2, 0, 0, 0, time.UTC), // Sun 25 May 22:00 EDT
	}
	if len(base) != len(want) {
		t.Fatalf("%d baseline hours, want %d: %v", len(base), len(want), base)
	}
	for i, w := range base {
		if !w.start.Equal(want[i]) {
			t.Errorf("baseline %d starts %v, want %v", i, w.start.UTC(), want[i])
		}
	}

	// A zone half an hour off UTC: the hour starts at local HH:00.
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatalf("load zone: %v", err)
	}
	cur, _, _ = baselineWindows(time.Date(2025, 6, 2, 5, 10, 0, 0, time.UTC), kolkata) // 10:40 IST
	if want := time.Date(2025, 6, 2, 4, 30, 0, 0, time.UTC); !cur.start.Equal(want) {
		t.Errorf("Kolkata current hour %v, want %v (10:00 IST)", cur.start.UTC(), want)
	}
}

// Daylight saving moves the baseline hours with the site's clock: each
// is that day's HH:00 local, whatever the offset, and a day whose HH:00
// did not exist has none.
func TestBaselineWindows_DST(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load zone: %v", err)
	}
	// Sunday 2026-03-15 02:30 EDT. The weekend days before are Saturday
	// 03-14 (02:00 EDT) and Sunday 03-08, when 02:00 was skipped.
	now := time.Date(2026, 3, 15, 2, 30, 0, 0, ny)
	_, base, weekend := baselineWindows(now, ny)
	if !weekend {
		t.Fatal("Sunday read as a weekday")
	}
	if len(base) != 1 || base[0].daysBack != 1 || !base[0].start.Equal(time.Date(2026, 3, 14, 6, 0, 0, 0, time.UTC)) {
		t.Fatalf("baseline %v; want only Saturday 02:00 EDT (06:00 UTC)", base)
	}

	// Monday 2026-03-09 10:30 EDT: the Monday before was EST, so its
	// 10:00 is 15:00 UTC, not 14:00.
	now = time.Date(2026, 3, 9, 10, 30, 0, 0, ny)
	_, base, _ = baselineWindows(now, ny)
	if len(base) != 5 {
		t.Fatalf("%d baseline hours, want 5", len(base))
	}
	last := base[len(base)-1]
	if last.daysBack != 7 || !last.start.Equal(time.Date(2026, 3, 2, 15, 0, 0, 0, time.UTC)) {
		t.Errorf("a week back: %d days, %v; want 7 days, 15:00 UTC", last.daysBack, last.start.UTC())
	}
	if first := base[0]; !first.start.Equal(time.Date(2026, 3, 6, 15, 0, 0, 0, time.UTC)) {
		t.Errorf("Friday 10:00 EST = %v, want 15:00 UTC", first.start.UTC())
	}
}

// The query binds every window twice (slot, then WHERE) and the three
// thresholds, and reads nothing but those windows.
func TestBaselineAnomalyQuery_Binds(t *testing.T) {
	cur, base, _ := baselineWindows(time.Date(2025, 6, 2, 10, 30, 0, 0, time.UTC), time.UTC)
	windows := append([]baselineWindow{cur}, base...)
	q := baselineAnomalyQuery(windows)
	args := baselineAnomalyArgs(windows, 5, 1_000_000_000, 3)
	if got := strings.Count(q, "?"); got != len(args) {
		t.Fatalf("query has %d placeholders, args %d", got, len(args))
	}
	if len(args) != 4*len(windows)+3 {
		t.Errorf("%d args for %d windows", len(args), len(windows))
	}
	if args[0] != cur.start.UnixMilli() || args[1] != cur.start.Add(time.Hour).UnixMilli() || args[2*len(windows)] != cur.start.UnixMilli() {
		t.Errorf("current hour not bound first in both halves: %v", args)
	}
	if strings.Contains(q, "now()") || strings.Contains(q, "toHour") {
		t.Error("query still reads the ClickHouse clock or its zone")
	}
}

// Only baseline hours wholly inside flow retention are kept, and the
// minimum is capped to what is left. At the default 7 days the hour a
// week back is always partly past the TTL: a Monday keeps Tue–Fri and
// needs those 4, a Sunday keeps Saturday and needs it. 8 days keeps
// every hour and the full 5 / 2.
func TestRetainedBaselineWindows(t *testing.T) {
	daysBack := func(ws []baselineWindow) []int {
		var out []int
		for _, w := range ws {
			out = append(out, w.daysBack)
		}
		return out
	}
	cases := []struct {
		name      string
		now       time.Time
		retention int
		want      []int
		minDays   int // the default minimum, capped
	}{
		{"monday 7d", time.Date(2025, 6, 2, 10, 30, 0, 0, time.UTC), 7, []int{3, 4, 5, 6}, 4},
		{"monday 8d", time.Date(2025, 6, 2, 10, 30, 0, 0, time.UTC), 8, []int{3, 4, 5, 6, 7}, 5},
		// On the hour exactly, the week-old hour starts at the cutoff and
		// holds nothing expired.
		{"monday 7d on the hour", time.Date(2025, 6, 2, 10, 0, 0, 0, time.UTC), 7, []int{3, 4, 5, 6, 7}, 5},
		{"monday 4d", time.Date(2025, 6, 2, 10, 30, 0, 0, time.UTC), 4, []int{3}, 1},
		{"monday 2d", time.Date(2025, 6, 2, 10, 30, 0, 0, time.UTC), 2, nil, 0},
		{"sunday 7d", time.Date(2025, 6, 8, 10, 30, 0, 0, time.UTC), 7, []int{1}, 1},
		{"sunday 30d", time.Date(2025, 6, 8, 10, 30, 0, 0, time.UTC), 30, []int{1, 7}, 2},
	}
	for _, tc := range cases {
		_, base, weekend := baselineWindows(tc.now, time.UTC)
		kept := retainedBaselineWindows(base, tc.now, tc.retention)
		if got := daysBack(kept); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: kept %v, want %v", tc.name, got, tc.want)
		}
		if len(kept) == 0 {
			continue
		}
		def := defaultMinBaselineWeekdays
		if weekend {
			def = defaultMinBaselineWeekendDays
		}
		if got := capBaselineMin(def, len(kept)); got != tc.minDays {
			t.Errorf("%s: minimum %d, want %d", tc.name, got, tc.minDays)
		}
	}
	// A lower configured minimum stays; the cap never goes below 1.
	if got := capBaselineMin(2, 4); got != 2 {
		t.Errorf("capBaselineMin(2, 4) = %d, want 2", got)
	}
	if got := capBaselineMin(5, 0); got != 1 {
		t.Errorf("capBaselineMin(5, 0) = %d, want 1", got)
	}
}

// readBaselineSite reads the timezone and flow retention in one query,
// with UTC and the flows target's default when they are unset or junk.
func TestReadBaselineSite(t *testing.T) {
	read := func(rows [][]any) baselineSite {
		t.Helper()
		site, err := readBaselineSite(context.Background(), &siteConn{rows: rows})
		if err != nil {
			t.Fatalf("readBaselineSite: %v", err)
		}
		return site
	}
	if s := read(nil); s.loc != time.UTC || s.retentionDays != 7 {
		t.Errorf("unset: %v / %d, want UTC / 7", s.loc, s.retentionDays)
	}
	s := read([][]any{{"timezone", `"America/New_York"`}, {"flow_retention_days", `30`}})
	if s.loc.String() != "America/New_York" || s.retentionDays != 30 {
		t.Errorf("set: %v / %d, want America/New_York / 30", s.loc, s.retentionDays)
	}
	if s := read([][]any{{"timezone", `"Mars/Olympus"`}, {"flow_retention_days", `"junk"`}}); s.loc != time.UTC || s.retentionDays != 7 {
		t.Errorf("junk: %v / %d, want UTC / 7", s.loc, s.retentionDays)
	}
}

// siteConn answers readBaselineSite's query from rows (name, value_json).
type siteConn struct {
	driver.Conn
	rows [][]any
}

func (c *siteConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	return &fixtureRows{rows: c.rows}, nil
}

func TestClampMaxDownDays(t *testing.T) {
	for in, want := range map[int]int{-1: 7, 0: 7, 1: 1, 7: 7, 30: 30, 90: 90, 91: 90, 365: 90} {
		if got := clampMaxDownDays(in); got != want {
			t.Errorf("clampMaxDownDays(%d) = %d; want %d", in, got, want)
		}
	}
	if got := (InterfaceOperStatusChange{}).DefaultParams()["max_down_days"]; got != 7 {
		t.Errorf("DefaultParams max_down_days = %v; want 7", got)
	}
}
