package main

import (
	"errors"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/syslogx"
)

// What synth sends must be what the receiver expects: every form
// parses as the format it imitates, the deliberate bad datagram is
// refused, and the deliberate long one is cut.
func TestSyslogLine_MatchesTheReceiver(t *testing.T) {
	now := time.Date(2026, 12, 7, 9, 5, 1, 250_000_000, time.UTC)
	formats := map[string]int{}
	var malformed, truncated int
	for n := 0; n < 100; n++ {
		m, err := syslogx.Parse([]byte(syslogLine(n, now)), now)
		if err != nil {
			if !errors.Is(err, syslogx.ErrNoPRI) {
				t.Fatalf("line %d: %v", n, err)
			}
			malformed++
			continue
		}
		formats[m.Format]++
		if m.Truncated {
			truncated++
		}
		if m.Format == syslogx.FormatRaw {
			t.Errorf("line %d parsed as raw: %q", n, syslogLine(n, now))
		}
		if m.DeviceTime.IsZero() || m.DeviceTime.Sub(now).Abs() > time.Second {
			t.Errorf("line %d device time = %v, want about %v", n, m.DeviceTime, now)
		}
		if m.App == "" {
			t.Errorf("line %d has no app: %q", n, syslogLine(n, now))
		}
	}
	if malformed != 2 || truncated != 2 {
		t.Errorf("in 100 lines: %d malformed, %d truncated; want 2 and 2", malformed, truncated)
	}
	if formats[syslogx.FormatRFC5424] == 0 || formats[syslogx.FormatRFC3164] == 0 {
		t.Errorf("formats sent = %v; want both rfc5424 and rfc3164", formats)
	}
}
