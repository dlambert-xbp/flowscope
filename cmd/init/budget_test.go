package main

import (
	"testing"
	"time"
)

func TestParseBackfillBudget(t *testing.T) {
	for _, c := range []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"", defaultBackfillBudget, true},
		{"0", 0, true},
		{"90s", 90 * time.Second, true},
		{"10m", 10 * time.Minute, true},
		{"4", 0, false},
		{"-1m", 0, false},
		{"soon", 0, false},
	} {
		got, err := parseBackfillBudget(c.in)
		if (err == nil) != c.ok || (c.ok && got != c.want) {
			t.Errorf("parseBackfillBudget(%q) = %v, %v; want %v, ok=%v", c.in, got, err, c.want, c.ok)
		}
	}
}
