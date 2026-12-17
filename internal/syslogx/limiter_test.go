package syslogx

import (
	"net/netip"
	"testing"
	"time"
)

var (
	senderA = netip.MustParseAddr("192.0.2.1")
	senderB = netip.MustParseAddr("192.0.2.2")
	senderC = netip.MustParseAddr("192.0.2.3")
	t0      = time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
)

func allowN(l *Limiter, src netip.Addr, now time.Time, n int) (allowed int) {
	for i := 0; i < n; i++ {
		if l.Allow(src, now) == Allowed {
			allowed++
		}
	}
	return allowed
}

func TestLimiter_BurstThenRefusal(t *testing.T) {
	l := NewLimiter(2, 5, 100, time.Minute)
	if got := allowN(l, senderA, t0, 8); got != 5 {
		t.Errorf("allowed %d of 8 at once, want the burst of 5", got)
	}
	if v := l.Allow(senderA, t0); v != RateLimited {
		t.Errorf("verdict after the burst = %v, want RateLimited", v)
	}
}

func TestLimiter_RefillsAtTheRate(t *testing.T) {
	l := NewLimiter(2, 5, 100, time.Minute)
	allowN(l, senderA, t0, 5)
	// 1.5 s at 2/s = 3 tokens.
	if got := allowN(l, senderA, t0.Add(1500*time.Millisecond), 10); got != 3 {
		t.Errorf("allowed %d after 1.5s, want 3", got)
	}
	// A long quiet spell refills to the burst, never past it.
	if got := allowN(l, senderA, t0.Add(time.Hour), 10); got != 5 {
		t.Errorf("allowed %d after an hour, want the burst of 5", got)
	}
}

func TestLimiter_ZeroRateIsUnlimitedAndTracksNothing(t *testing.T) {
	l := NewLimiter(0, 0, 1, time.Minute)
	for _, src := range []netip.Addr{senderA, senderB, senderC} {
		if got := allowN(l, src, t0, 1000); got != 1000 {
			t.Errorf("allowed %d of 1000 with no limit", got)
		}
	}
	if len(l.senders) != 0 {
		t.Errorf("tracking %d senders with limiting off", len(l.senders))
	}
}

func TestLimiter_OneSenderDoesNotAffectAnother(t *testing.T) {
	l := NewLimiter(1, 2, 100, time.Minute)
	allowN(l, senderA, t0, 50)
	if v := l.Allow(senderA, t0); v != RateLimited {
		t.Fatalf("A = %v, want RateLimited", v)
	}
	if got := allowN(l, senderB, t0, 2); got != 2 {
		t.Errorf("B allowed %d of 2 while A is limited", got)
	}
}

func TestLimiter_TableFullAndIdleEviction(t *testing.T) {
	l := NewLimiter(1, 2, 2, time.Minute)
	l.Allow(senderA, t0)
	l.Allow(senderB, t0)
	if v := l.Allow(senderC, t0.Add(time.Second)); v != TableFull {
		t.Fatalf("third sender at a full table = %v, want TableFull", v)
	}
	// Known senders are still served while the table is full.
	if v := l.Allow(senderA, t0.Add(2*time.Second)); v != Allowed {
		t.Errorf("known sender at a full table = %v, want Allowed", v)
	}
	// B has been quiet for over a minute: the sweep frees its slot. A
	// spoke at +2s and stays.
	later := t0.Add(61 * time.Second)
	if v := l.Allow(senderC, later); v != Allowed {
		t.Fatalf("new sender after an idle one aged out = %v, want Allowed", v)
	}
	if _, ok := l.senders[senderB]; ok {
		t.Error("idle sender B was not evicted")
	}
	if _, ok := l.senders[senderA]; !ok {
		t.Error("active sender A was evicted")
	}
}

// A flood of new addresses against a full table sweeps at most once a
// second.
func TestLimiter_SweepIsRateLimited(t *testing.T) {
	l := NewLimiter(1, 2, 1, time.Millisecond)
	l.Allow(senderA, t0)
	// First refusal sweeps (A is not idle yet at the same instant).
	if v := l.Allow(senderB, t0); v != TableFull {
		t.Fatalf("got %v, want TableFull", v)
	}
	// 10 ms later A is idle, but the last sweep was under a second ago.
	if v := l.Allow(senderB, t0.Add(10*time.Millisecond)); v != TableFull {
		t.Errorf("got %v, want TableFull (no second sweep yet)", v)
	}
	if v := l.Allow(senderB, t0.Add(1100*time.Millisecond)); v != Allowed {
		t.Errorf("got %v, want Allowed once a sweep may run again", v)
	}
}

// A sender that keeps sending while refused never earns a fresh burst
// by being "forgotten".
func TestLimiter_FloodingSenderIsNotForgotten(t *testing.T) {
	l := NewLimiter(1, 2, 1, 10*time.Second)
	allowN(l, senderA, t0, 2)
	now := t0
	for i := 0; i < 400; i++ { // 20 s of 20 msg/s
		now = now.Add(50 * time.Millisecond)
		l.Allow(senderA, now)
	}
	if v := l.Allow(senderB, now); v != TableFull {
		t.Errorf("flooding sender was evicted as idle: got %v", v)
	}
}
