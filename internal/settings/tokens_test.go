package settings

import (
	"testing"
	"time"
)

// "No expiry" comes back from ClickHouse as the Unix epoch. It must
// not read as "expired in 1970".
func TestTokenExpired(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		expires time.Time
		want    bool
	}{
		{"go zero time: no expiry", time.Time{}, false},
		{"unix epoch (the column default): no expiry", time.Unix(0, 0).UTC(), false},
		{"unix epoch in another zone: no expiry", time.Unix(0, 0).In(time.FixedZone("x", -5*3600)), false},
		{"in the future", now.Add(time.Hour), false},
		{"exactly now", now, false},
		{"in the past", now.Add(-time.Second), true},
		{"long past", time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), true},
	}
	for _, c := range cases {
		if got := tokenExpired(c.expires, now); got != c.want {
			t.Errorf("%s: tokenExpired = %v, want %v", c.name, got, c.want)
		}
	}
}
