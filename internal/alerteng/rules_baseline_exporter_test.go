package alerteng

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

func TestLabelTopExporters(t *testing.T) {
	vs := []Violation{
		buildBaselineAnomalyViolation("198.51.100.7", "203.0.113.9", 5_000_000_000, 1_000_000_000, 3),
		buildBaselineAnomalyViolation("198.51.100.8", "203.0.113.9", 4_000_000_000, 1_000_000_000, 3),
		buildBaselineAnomalyViolation("2001:db8::1", "2001:db8::2", 4_000_000_000, 1_000_000_000, 3),
		buildBaselineAnomalyViolation("198.51.100.9", "203.0.113.9", 4_000_000_000, 1_000_000_000, 3),
	}
	before := make([][2]string, len(vs))
	for i, v := range vs {
		before[i] = [2]string{v.Scope, v.GroupKey}
	}
	labelTopExporters(vs, map[flowPair]string{
		{src: "198.51.100.7", dst: "203.0.113.9"}: "192.0.2.10",
		{src: "2001:db8::1", dst: "2001:db8::2"}:  "2001:db8::10",
		// The reverse direction of the second pair is another pair.
		{src: "203.0.113.9", dst: "198.51.100.8"}: "192.0.2.11",
		// Found, but with nothing to name.
		{src: "198.51.100.9", dst: "203.0.113.9"}: "",
	})
	want := []string{"192.0.2.10", "", "2001:db8::10", ""}
	for i, v := range vs {
		got, has := v.Labels["exporter"]
		if got != want[i] {
			t.Errorf("violation %d (%s): exporter %q, want %q", i, v.Scope, got, want[i])
		}
		if want[i] == "" && has {
			t.Errorf("violation %d (%s): an empty exporter label was written; it must be absent", i, v.Scope)
		}
		// The device is a label only: an anomaly recorded before the
		// label existed must stay the same alert.
		if v.Scope != before[i][0] || v.GroupKey != before[i][1] {
			t.Errorf("violation %d: identity changed to %q/%q", i, v.Scope, v.GroupKey)
		}
		if v.Labels["src_addr"] == "" || v.Labels["ratio"] == "" {
			t.Errorf("violation %d: the rule's own labels were lost: %v", i, v.Labels)
		}
	}
	// Nothing found at all leaves every violation as it was.
	labelTopExporters(vs[1:2], nil)
	if _, has := vs[1].Labels["exporter"]; has {
		t.Error("a nil lookup wrote an exporter label")
	}
}

func TestPairsWhere(t *testing.T) {
	const one = "(src_addr = toIPv6(?) AND dst_addr = toIPv6(?))"
	if got := pairsWhere(1); got != one {
		t.Errorf("pairsWhere(1) = %q", got)
	}
	if got, want := pairsWhere(3), one+" OR "+one+" OR "+one; got != want {
		t.Errorf("pairsWhere(3) = %q, want %q", got, want)
	}
	if got := strings.Count(pairsWhere(25), "?"); got != 50 {
		t.Errorf("pairsWhere(25) binds %d values, want 50", got)
	}
}

// baselineConn serves the baseline rule's two queries from fixtures:
// the site timezone, the pairs it judged anomalous, then the device lookup. Any other
// call panics through the nil embedded interface.
type baselineConn struct {
	driver.Conn
	pairs     [][]any // src, dst, bytes_now, baseline_avg
	top       [][]any // src, dst, top_exporter
	lookupErr error
	lookups   int
	lookupArg []any
}

func (c *baselineConn) Query(_ context.Context, q string, args ...any) (driver.Rows, error) {
	if strings.Contains(q, "top_exporter") {
		c.lookups++
		c.lookupArg = args
		if c.lookupErr != nil {
			return nil, c.lookupErr
		}
		return &fixtureRows{rows: c.top}, nil
	}
	if strings.Contains(q, "app_settings") {
		// The site timezone (the lookup above reads app_settings too,
		// for the new-devices mode): never set here, so UTC.
		return &fixtureRows{}, nil
	}
	return &fixtureRows{rows: c.pairs}, nil
}

// fixtureRows is a driver.Rows over values held in memory.
type fixtureRows struct {
	driver.Rows
	rows [][]any
	at   int
}

func (r *fixtureRows) Next() bool {
	if r.at >= len(r.rows) {
		return false
	}
	r.at++
	return true
}

func (r *fixtureRows) Scan(dest ...any) error {
	row := r.rows[r.at-1]
	if len(dest) != len(row) {
		return fmt.Errorf("scan: %d destinations for %d columns", len(dest), len(row))
	}
	for i, d := range dest {
		reflect.ValueOf(d).Elem().Set(reflect.ValueOf(row[i]))
	}
	return nil
}

func (r *fixtureRows) Close() error { return nil }
func (r *fixtureRows) Err() error   { return nil }

func baselineFixture() *baselineConn {
	return &baselineConn{
		pairs: [][]any{
			{"::ffff:198.51.100.7", "::ffff:203.0.113.9", uint64(5_000_000_000), float64(1_000_000_000)},
			{"::ffff:198.51.100.8", "::ffff:203.0.113.9", uint64(4_000_000_000), float64(1_000_000_000)},
		},
		top: [][]any{
			{"::ffff:198.51.100.7", "::ffff:203.0.113.9", "::ffff:192.0.2.10"},
		},
	}
}

func TestBaselineAnomaly_NamesTheTopExporter(t *testing.T) {
	conn := baselineFixture()
	rule := TopTalkerBaselineAnomaly{Multiplier: 3, MinBaselineBytes: 1_000_000_000}
	vs, err := rule.Evaluate(context.Background(), conn)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if len(vs) != 2 {
		t.Fatalf("%d violations, want 2", len(vs))
	}
	if got := vs[0].Labels["exporter"]; got != "192.0.2.10" {
		t.Errorf("first pair's exporter = %q, want 192.0.2.10 as plain IPv4", got)
	}
	// The lookup found no rows for the second pair: it is still an
	// anomaly, about no device.
	if got, has := vs[1].Labels["exporter"]; has {
		t.Errorf("second pair has exporter %q; the lookup named none", got)
	}
	if vs[0].GroupKey != "baseline_198.51.100.7_203.0.113.9" || vs[0].Scope != "198.51.100.7 → 203.0.113.9" {
		t.Errorf("identity changed: %q / %q", vs[0].Scope, vs[0].GroupKey)
	}
	// One lookup for all the pairs, each bound as the first query
	// printed it, after the bounds of the hour.
	wantArgs := []any{"::ffff:198.51.100.7", "::ffff:203.0.113.9", "::ffff:198.51.100.8", "::ffff:203.0.113.9"}
	if conn.lookups != 1 || len(conn.lookupArg) != 2+len(wantArgs) || !reflect.DeepEqual(conn.lookupArg[2:], wantArgs) {
		t.Errorf("%d lookups with %v; want 1 with %v", conn.lookups, conn.lookupArg, wantArgs)
	}
}

// A failed device lookup must not cost the anomalies themselves: they
// go out without a device, and the failure is counted.
func TestBaselineAnomaly_LookupFailureKeepsViolations(t *testing.T) {
	conn := baselineFixture()
	conn.lookupErr = errors.New("clickhouse: timeout")
	rule := TopTalkerBaselineAnomaly{Multiplier: 3, MinBaselineBytes: 1_000_000_000}
	counter := obs.AlertRuleEvalFailuresTotal.WithLabelValues(rule.ID())
	before := testutil.ToFloat64(counter)
	vs, err := rule.Evaluate(context.Background(), conn)
	if err != nil {
		t.Fatalf("Evaluate failed with the lookup: %v", err)
	}
	if len(vs) != 2 {
		t.Fatalf("%d violations, want both", len(vs))
	}
	for _, v := range vs {
		if got, has := v.Labels["exporter"]; has {
			t.Errorf("%s has exporter %q after a failed lookup", v.Scope, got)
		}
	}
	if got := testutil.ToFloat64(counter) - before; got != 1 {
		t.Errorf("failure counter moved by %v, want 1", got)
	}
}

// Nothing anomalous means nothing to look up.
func TestBaselineAnomaly_NoViolationsNoLookup(t *testing.T) {
	conn := &baselineConn{}
	vs, err := (TopTalkerBaselineAnomaly{}).Evaluate(context.Background(), conn)
	if err != nil || len(vs) != 0 {
		t.Fatalf("violations %v, err %v; want none", vs, err)
	}
	if conn.lookups != 0 {
		t.Errorf("%d device lookups with no pairs", conn.lookups)
	}
}
