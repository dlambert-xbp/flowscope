package syslogx

import (
	"net/netip"
	"time"
)

// Verdict is what the Limiter decided about one datagram.
type Verdict int

const (
	// Allowed: the sender is within its rate.
	Allowed Verdict = iota
	// RateLimited: the sender has used up its burst and is sending
	// faster than the rate.
	RateLimited
	// TableFull: the sender is new and the limiter is already tracking
	// as many senders as it may.
	TableFull
)

// sweepEvery is the least time between two sweeps for idle senders, so
// a flood of new source addresses against a full table costs one sweep
// a second, not one per datagram.
const sweepEvery = time.Second

// bucket is one sender's token bucket.
type bucket struct {
	tokens float64
	last   time.Time // when tokens was last brought up to date
}

// Limiter holds a token bucket per sender so one device (a switch left
// in debug, a flapping link logging every transition) cannot fill the
// table on its own.
//
// The number of senders it tracks is bounded: UDP source addresses can
// be forged, and an unbounded map would let anyone who can reach the
// port grow ingest's memory.
//
// Used by the syslog listener goroutine only; no lock.
type Limiter struct {
	rate      float64 // tokens added per second; 0 = no limit
	burst     float64 // bucket size
	max       int     // most senders tracked at once
	idle      time.Duration
	senders   map[netip.Addr]bucket
	lastSweep time.Time
}

// NewLimiter returns a Limiter that lets each sender send ratePerSec
// messages a second with bursts of up to burst messages, tracking at
// most maxSenders senders and forgetting one that has sent nothing for
// idle. ratePerSec 0 (or less) disables limiting: every datagram is
// Allowed and nothing is tracked.
func NewLimiter(ratePerSec, burst, maxSenders int, idle time.Duration) *Limiter {
	if burst < 1 {
		burst = 1
	}
	if maxSenders < 1 {
		maxSenders = 1
	}
	return &Limiter{
		rate:    float64(ratePerSec),
		burst:   float64(burst),
		max:     maxSenders,
		idle:    idle,
		senders: make(map[netip.Addr]bucket),
	}
}

// Allow decides one datagram from src arriving at now. The clock is
// passed in so tests need not sleep.
func (l *Limiter) Allow(src netip.Addr, now time.Time) Verdict {
	if l.rate <= 0 {
		return Allowed
	}
	b, known := l.senders[src]
	if !known {
		if len(l.senders) >= l.max {
			if now.Sub(l.lastSweep) >= sweepEvery {
				l.sweep(now)
			}
			if len(l.senders) >= l.max {
				return TableFull
			}
		}
		b = bucket{tokens: l.burst, last: now}
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * l.rate
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
	}
	// A refused datagram still counts as activity, so a sender that
	// keeps flooding is never forgotten and handed a fresh burst.
	b.last = now
	verdict := RateLimited
	if b.tokens >= 1 {
		b.tokens--
		verdict = Allowed
	}
	l.senders[src] = b
	return verdict
}

// sweep forgets every sender that has been quiet for longer than idle.
func (l *Limiter) sweep(now time.Time) {
	l.lastSweep = now
	for addr, b := range l.senders {
		if now.Sub(b.last) > l.idle {
			delete(l.senders, addr)
		}
	}
}
