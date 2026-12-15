package store

import (
	"strings"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/alertclass"
)

// SQLAnomalyOwner is built from the caller's two expressions and the
// templates alertclass names. These are the properties its readers
// rely on; what it matches is covered against ClickHouse in
// anomalies_integration_test.go.
func TestSQLAnomalyOwner(t *testing.T) {
	frag := SQLAnomalyOwner("the_owner", "the_rule")

	// One parenthesised condition, so "NOT " + fragment negates all of it.
	if !strings.HasPrefix(frag, "(") || !strings.HasSuffix(frag, ")") {
		t.Errorf("fragment is not wrapped in parentheses:\n%s", frag)
	}
	if open, shut := strings.Count(frag, "("), strings.Count(frag, ")"); open != shut {
		t.Errorf("%d opening and %d closing parentheses", open, shut)
	}
	// No bound parameters: it is spliced into queries that bind their own.
	if strings.Contains(frag, "?") {
		t.Errorf("fragment has a bound parameter:\n%s", frag)
	}
	// The newest version is the one FINAL keeps, as in Settings, not
	// argMax over a time that two edits in one second share.
	if strings.Contains(frag, "argMax") {
		t.Errorf("fragment picks the instance version with argMax:\n%s", frag)
	}
	for _, want := range []string{
		"the_owner IN (",
		"the_owner NOT IN (SELECT instance_id FROM alert_rule_instances)",
		"i_class = 'anomaly'",
		"i_class NOT IN ('alert', 'anomaly')",
		"FROM alert_rule_instances FINAL",
	} {
		if !strings.Contains(frag, want) {
			t.Errorf("fragment lacks %q:\n%s", want, frag)
		}
	}
	// Every template that is an anomaly by default is named for both
	// ways an owner takes a default: through its instance's template,
	// and through the alert's rule when it has no instance.
	for _, id := range alertclass.AnomalyTemplates() {
		if n := strings.Count(frag, "'"+id+"'"); n != 2 {
			t.Errorf("template %s is named %d times, want 2", id, n)
		}
	}
	if !strings.Contains(frag, "i_template IN ('") || !strings.Contains(frag, "the_rule IN ('") {
		t.Errorf("fragment does not test both the instance's template and the alert's rule:\n%s", frag)
	}
}

func TestNewAnomaly(t *testing.T) {
	closedAt := time.Date(2026, 12, 15, 10, 30, 0, 0, time.UTC)
	for _, c := range []struct {
		state  string
		active bool
	}{
		{"opened", true},
		{"acknowledged", true},
		{"closed", false},
	} {
		an := newAnomaly(alertRecord{Alert: Alert{State: c.state}, lastTransitionAt: closedAt})
		if an.Active != c.active {
			t.Errorf("%s: active = %v, want %v", c.state, an.Active, c.active)
		}
		switch {
		case c.active && an.EndedAt != nil:
			t.Errorf("%s: ended_at = %v, want none while active", c.state, an.EndedAt)
		case !c.active && (an.EndedAt == nil || !an.EndedAt.Equal(closedAt)):
			t.Errorf("%s: ended_at = %v, want %v", c.state, an.EndedAt, closedAt)
		}
	}
}

func TestClampInt(t *testing.T) {
	for _, c := range []struct{ v, lo, hi, want int }{
		{0, 1, 10, 1}, {-5, 1, 10, 1}, {5, 1, 10, 5}, {10, 1, 10, 10}, {11, 1, 10, 10},
	} {
		if got := clampInt(c.v, c.lo, c.hi); got != c.want {
			t.Errorf("clampInt(%d, %d, %d) = %d, want %d", c.v, c.lo, c.hi, got, c.want)
		}
	}
}
