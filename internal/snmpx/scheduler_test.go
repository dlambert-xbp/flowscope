package snmpx

import (
	"testing"
	"time"
)

func TestEffectiveInterval(t *testing.T) {
	s := &Scheduler{interval: 15 * time.Minute}

	tests := []struct {
		name      string
		exp       string
		overrides map[string]time.Duration
		want      time.Duration
	}{
		{
			name: "per-binding override wins",
			exp:  "10.0.0.1",
			overrides: map[string]time.Duration{
				"10.0.0.1": 60 * time.Second,
			},
			want: 60 * time.Second,
		},
		{
			name:      "no override falls back to cluster default",
			exp:       "10.0.0.2",
			overrides: map[string]time.Duration{},
			want:      15 * time.Minute,
		},
		{
			name:      "nil map falls back to cluster default",
			exp:       "10.0.0.3",
			overrides: nil,
			want:      15 * time.Minute,
		},
		{
			name: "zero override is ignored",
			exp:  "10.0.0.4",
			overrides: map[string]time.Duration{
				"10.0.0.4": 0,
			},
			want: 15 * time.Minute,
		},
		{
			name: "override on a different exporter does not bleed through",
			exp:  "10.0.0.5",
			overrides: map[string]time.Duration{
				"10.0.0.99": 30 * time.Second,
			},
			want: 15 * time.Minute,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := s.effectiveInterval(tc.exp, tc.overrides)
			if got != tc.want {
				t.Fatalf("effectiveInterval(%q) = %v; want %v", tc.exp, got, tc.want)
			}
		})
	}
}

// TestIsForcedByARequestStoredToTheSecond: a walk-now request is stored
// to the whole second, the end of the last walk exactly. A request made
// after the walk ended, in the same second, must still force a walk.
func TestIsForcedByARequestStoredToTheSecond(t *testing.T) {
	s := &Scheduler{}
	const exp = "10.0.0.1"
	walkEnded := time.Date(2026, 12, 11, 14, 0, 7, 600_000_000, time.UTC)
	cases := []struct {
		name string
		made time.Time // when the operator asked; stored to the second
		last time.Time
		want bool
	}{
		{"made before the walk, in an earlier second", walkEnded.Add(-2 * time.Second), walkEnded, false},
		{"made after the walk, in the second it ended", walkEnded.Add(300 * time.Millisecond), walkEnded, true},
		{"made after the walk, in a later second", walkEnded.Add(5 * time.Second), walkEnded, true},
		{"never walked", walkEnded, time.Time{}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forced := map[string]time.Time{exp: tc.made.Truncate(time.Second)}
			if got := s.isForced(exp, tc.last, forced); got != tc.want {
				t.Errorf("isForced = %v, want %v", got, tc.want)
			}
		})
	}
	if s.isForced(exp, walkEnded, nil) {
		t.Error("isForced with no request = true")
	}
}
