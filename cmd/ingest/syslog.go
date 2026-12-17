package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/syslogx"
)

// Sizing of the syslog rate limiter. The rate itself is
// FLOWSCOPE_SYSLOG_RATE_PER_SENDER.
const (
	// syslogBurstFactor: a sender may send this many seconds' worth of
	// its rate at once. A reload or a flap storm logs a few hundred
	// lines in a second and should arrive whole; a device left in debug
	// is held to the rate once the burst is spent.
	syslogBurstFactor = 10
	// syslogMaxSenders bounds the senders the limiter tracks, so forged
	// source addresses cannot grow ingest's memory. Well above the
	// number of devices one ingest replica serves.
	syslogMaxSenders = 8192
	// syslogSenderIdle is how long a sender must be quiet before its
	// slot can be reused.
	syslogSenderIdle = time.Minute
	// syslogDropLogEvery rate-limits the "dropped" warning: a flood
	// logs a summary every few seconds, never a line per datagram.
	syslogDropLogEvery = 10 * time.Second
)

// newSyslogLimiter builds the per-sender limiter for a rate in
// messages per second (0 = no limit).
func newSyslogLimiter(ratePerSender int) *syslogx.Limiter {
	return syslogx.NewLimiter(ratePerSender, ratePerSender*syslogBurstFactor, syslogMaxSenders, syslogSenderIdle)
}

// serveSyslog reads the device syslog socket. One datagram is one
// message, keyed by its UDP source address: the same form a flow's
// exporter takes, so a device that sends syslog from the address its
// flows are stored under has its logs on its device page.
//
// Each datagram goes through, in order:
//
//  1. the gate (ignored senders and the exporter allowlist), before
//     anything else, exactly as for flow datagrams;
//  2. the per-sender rate limit, still before parsing, so a flooding
//     device costs one map lookup per datagram;
//  3. the parser. A datagram that is not syslog is counted and not
//     stored;
//  4. the emitter, the one fan-out point for log messages.
//
// Every datagram ends up counted in exactly one of parsed, malformed
// or dropped (see the syslog metrics in internal/obs).
//
// Unlike the flow listeners this one never touches the sequence
// tracker or exporter_health: those feed exporter_last_seen, and a
// host that only sends syslog must not become a device or show up in
// the Discovered inbox.
func serveSyslog(ctx context.Context, conn *net.UDPConn, emitter *syslogx.Emitter, gate *allowlistGate, limiter *syslogx.Limiter) error {
	var (
		droppedIgnored      = obs.SyslogDropped.WithLabelValues("ignored")
		droppedUnauthorized = obs.SyslogDropped.WithLabelValues("unauthorized")
		droppedRate         = obs.SyslogDropped.WithLabelValues("rate_limited")
		droppedTableFull    = obs.SyslogDropped.WithLabelValues("sender_table_full")
	)
	buf := make([]byte, 65535)

	// seq orders messages that arrive in the same millisecond. It
	// starts at the process start time in nanoseconds and counts up,
	// so it keeps rising across restarts without being stored anywhere.
	// Only this goroutine reads or writes it, so it needs no lock.
	seq := uint64(time.Now().UnixNano())

	// Refusals since the last warning. This goroutine only; no lock.
	var drops syslogDropLog

	for {
		n, addr, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("read udp: %w", err)
		}
		obs.SyslogReceived.Inc()
		now := time.Now().UTC()
		src := addr.Addr().Unmap()

		// Before the limiter as well as before parsing: a refused
		// sender must not take one of the limiter's slots.
		switch gate.check(src) {
		case gateIgnored:
			obs.IngestDroppedIgnored.WithLabelValues(src.String()).Inc()
			droppedIgnored.Inc()
			continue
		case gateUnauthorized:
			obs.IngestDroppedUnauthorized.WithLabelValues(src.String()).Inc()
			droppedUnauthorized.Inc()
			continue
		}

		switch limiter.Allow(src, now) {
		case syslogx.RateLimited:
			droppedRate.Inc()
			drops.note(now, &drops.rateLimited)
			continue
		case syslogx.TableFull:
			droppedTableFull.Inc()
			drops.note(now, &drops.tableFull)
			continue
		}

		msg, err := syslogx.Parse(buf[:n], now)
		if err != nil {
			obs.SyslogMalformed.WithLabelValues(syslogx.ErrReason(err)).Inc()
			slog.Debug("syslog datagram is not syslog", "err", err, "src", addr)
			continue
		}
		seq++
		msg.ReceivedAt, msg.Exporter, msg.Seq = now, src, seq
		if msg.Truncated {
			obs.SyslogTruncated.Inc()
		}
		obs.SyslogParsed.Inc()
		if err := emitter.Emit(ctx, msg); err != nil {
			obs.EmitErrorsTotal.WithLabelValues("syslog").Inc()
			slog.Warn("syslog emit failed", "err", err)
		}
	}
}

// syslogDropLog turns per-datagram refusals into one warning every
// syslogDropLogEvery. The counters in /metrics are exact; this is only
// so an operator reading the log sees that it is happening and why.
type syslogDropLog struct {
	rateLimited, tableFull int
	last                   time.Time
}

// note counts one refusal and, if the last warning is old enough, logs
// what has built up since and starts again. The first refusal after a
// quiet spell is therefore logged at once.
func (d *syslogDropLog) note(now time.Time, counter *int) {
	*counter++
	if now.Sub(d.last) < syslogDropLogEvery {
		return
	}
	slog.Warn("syslog messages dropped by the per-sender limit",
		"rate_limited", d.rateLimited,
		"sender_table_full", d.tableFull,
		"hint", "a sender is over FLOWSCOPE_SYSLOG_RATE_PER_SENDER, or more senders than the limiter tracks",
	)
	d.rateLimited, d.tableFull, d.last = 0, 0, now
}
