package main

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/internal/syslogx"
)

// Every test here sends from 127.0.0.1 to a listener on 127.0.0.1:0,
// so that is the sender the gate and the limiter see.
const loopback = "127.0.0.1"

var (
	syslogMalformedReasons = []string{"empty", "no_pri", "bad_pri", "other"}
	syslogDroppedReasons   = []string{"ignored", "unauthorized", "rate_limited", "sender_table_full"}
)

// syslogCounts is a reading of the syslog counters. The registry is
// shared by the whole test binary, so tests compare two readings.
type syslogCounts struct {
	received, parsed, truncated float64
	malformed, dropped          map[string]float64
}

func readSyslogCounts() syslogCounts {
	c := syslogCounts{
		received:  testutil.ToFloat64(obs.SyslogReceived),
		parsed:    testutil.ToFloat64(obs.SyslogParsed),
		truncated: testutil.ToFloat64(obs.SyslogTruncated),
		malformed: map[string]float64{},
		dropped:   map[string]float64{},
	}
	for _, r := range syslogMalformedReasons {
		c.malformed[r] = testutil.ToFloat64(obs.SyslogMalformed.WithLabelValues(r))
	}
	for _, r := range syslogDroppedReasons {
		c.dropped[r] = testutil.ToFloat64(obs.SyslogDropped.WithLabelValues(r))
	}
	return c
}

// accounted is the datagrams that have reached an outcome.
func (c syslogCounts) accounted() float64 {
	n := c.parsed
	for _, v := range c.malformed {
		n += v
	}
	for _, v := range c.dropped {
		n += v
	}
	return n
}

// since returns the change from before to c.
func (c syslogCounts) since(before syslogCounts) syslogCounts {
	d := syslogCounts{
		received:  c.received - before.received,
		parsed:    c.parsed - before.parsed,
		truncated: c.truncated - before.truncated,
		malformed: map[string]float64{},
		dropped:   map[string]float64{},
	}
	for k, v := range c.malformed {
		d.malformed[k] = v - before.malformed[k]
	}
	for k, v := range c.dropped {
		d.dropped[k] = v - before.dropped[k]
	}
	return d
}

// syslogHarness runs serveSyslog on a loopback socket with a sink that
// keeps what it is given.
type syslogHarness struct {
	t      *testing.T
	client *net.UDPConn
	before syslogCounts
	sent   int

	mu   sync.Mutex
	msgs []syslogx.Message // guarded by mu
}

func startSyslog(t *testing.T, gate *allowlistGate, limiter *syslogx.Limiter) *syslogHarness {
	t.Helper()
	server, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	client, err := net.DialUDP("udp", nil, server.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	h := &syslogHarness{t: t, client: client, before: readSyslogCounts()}
	emitter := syslogx.NewEmitter(syslogx.SinkFunc(func(_ context.Context, m syslogx.Message) error {
		h.mu.Lock()
		h.msgs = append(h.msgs, m)
		h.mu.Unlock()
		return nil
	}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveSyslog(ctx, server, emitter, gate, limiter) }()
	t.Cleanup(func() {
		cancel()
		_ = server.Close()
		_ = client.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("serveSyslog returned %v after a clean stop", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("serveSyslog did not stop")
		}
	})
	return h
}

func (h *syslogHarness) send(datagrams ...string) {
	h.t.Helper()
	for _, d := range datagrams {
		if _, err := h.client.Write([]byte(d)); err != nil {
			h.t.Fatalf("send: %v", err)
		}
		h.sent++
	}
}

// settle waits until every datagram sent so far has reached an outcome
// and returns the counter changes since the harness started. It also
// checks the accounting rule: received = parsed + malformed + dropped.
func (h *syslogHarness) settle() syslogCounts {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		d := readSyslogCounts().since(h.before)
		if int(d.accounted()) >= h.sent {
			// The counters are read one after another while the listener
			// runs, so the first reading that shows every datagram at an
			// outcome can hold a received count from before the last one
			// arrived. Every datagram is finished now: read again.
			d = readSyslogCounts().since(h.before)
			if d.received != d.accounted() || int(d.received) != h.sent {
				h.t.Fatalf("sent %d: received %v, accounted for %v (parsed %v, malformed %v, dropped %v)",
					h.sent, d.received, d.accounted(), d.parsed, d.malformed, d.dropped)
			}
			return d
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("sent %d datagrams, only %v reached an outcome", h.sent, d.accounted())
		}
		time.Sleep(time.Millisecond)
	}
}

func (h *syslogHarness) messages() []syslogx.Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]syslogx.Message(nil), h.msgs...)
}

func noLimit() *syslogx.Limiter { return newSyslogLimiter(0) }

func TestServeSyslog_ParsesAndEmits(t *testing.T) {
	h := startSyslog(t, newAllowlistGate(), noLimit())
	start := time.Now().UTC()
	h.send(
		"<189>Dec 17 10:15:02 sw1 Ebra: %LINEPROTO-5-UPDOWN: Line protocol on Interface Ethernet1, changed state to down",
		"<165>1 2026-12-17T10:15:02.003Z sw1.example.com evntslog 8710 ID47 - An application event log entry",
	)
	d := h.settle()
	if d.parsed != 2 {
		t.Fatalf("parsed rose by %v, want 2", d.parsed)
	}
	msgs := h.messages()
	if len(msgs) != 2 {
		t.Fatalf("sink got %d messages, want 2", len(msgs))
	}
	if msgs[0].Format != syslogx.FormatRFC3164 || msgs[0].App != "Ebra" || msgs[0].Hostname != "sw1" {
		t.Errorf("first message = %+v", msgs[0])
	}
	if msgs[1].Format != syslogx.FormatRFC5424 || msgs[1].MsgID != "ID47" {
		t.Errorf("second message = %+v", msgs[1])
	}
	for i, m := range msgs {
		if m.Exporter != netip.MustParseAddr(loopback) {
			t.Errorf("message %d exporter = %v, want the UDP source %s", i, m.Exporter, loopback)
		}
		if m.ReceivedAt.Before(start) || m.ReceivedAt.After(time.Now().UTC()) || m.ReceivedAt.Location() != time.UTC {
			t.Errorf("message %d ReceivedAt = %v, want the receive time in UTC", i, m.ReceivedAt)
		}
	}
	if msgs[1].Seq <= msgs[0].Seq {
		t.Errorf("seq did not rise: %d then %d", msgs[0].Seq, msgs[1].Seq)
	}
	// seq starts from the clock so it keeps rising across restarts.
	if msgs[0].Seq < uint64(start.UnixNano()) {
		t.Errorf("seq %d is below the start time in nanoseconds", msgs[0].Seq)
	}
}

func TestServeSyslog_DropsIgnoredSenderBeforeParse(t *testing.T) {
	ign := &fakeIgnored{}
	ign.set(loopback)
	gate := newAllowlistGate()
	gate.listIgnored = ign.list
	if err := gate.refreshOnce(context.Background(), &fakeAllowlistStore{}); err != nil {
		t.Fatal(err)
	}
	perSender := ignoredDrops(loopback)

	h := startSyslog(t, gate, noLimit())
	// The second datagram is not syslog: had it been parsed it would
	// count as malformed, not as ignored.
	h.send("<189>Dec 17 10:15:02 sw1 Ebra: port up", "not syslog at all")
	d := h.settle()
	if d.dropped["ignored"] != 2 || d.parsed != 0 || d.malformed["no_pri"] != 0 {
		t.Errorf("dropped ignored %v, parsed %v, malformed %v; want 2, 0, none", d.dropped["ignored"], d.parsed, d.malformed)
	}
	if got := ignoredDrops(loopback) - perSender; got != 2 {
		t.Errorf("flowscope_ingest_dropped_ignored_total{%s} rose by %v, want 2 (counted like any other datagram)", loopback, got)
	}
	if n := len(h.messages()); n != 0 {
		t.Errorf("%d messages from an ignored sender reached the sink", n)
	}
}

func TestServeSyslog_DropsSenderNotOnAllowlist(t *testing.T) {
	allow := &fakeAllowlistStore{}
	allow.setRows([]settings.ExporterEntry{{Exporter: "192.0.2.1", Enabled: true}})
	gate := newAllowlistGate()
	if err := gate.refreshOnce(context.Background(), allow); err != nil {
		t.Fatal(err)
	}
	perSender := testutil.ToFloat64(obs.IngestDroppedUnauthorized.WithLabelValues(loopback))

	h := startSyslog(t, gate, noLimit())
	h.send("<189>Dec 17 10:15:02 sw1 Ebra: port up")
	d := h.settle()
	if d.dropped["unauthorized"] != 1 || d.parsed != 0 {
		t.Errorf("dropped unauthorized %v, parsed %v; want 1, 0", d.dropped["unauthorized"], d.parsed)
	}
	if got := testutil.ToFloat64(obs.IngestDroppedUnauthorized.WithLabelValues(loopback)) - perSender; got != 1 {
		t.Errorf("flowscope_ingest_dropped_unauthorized_total{%s} rose by %v, want 1", loopback, got)
	}
	if n := len(h.messages()); n != 0 {
		t.Errorf("%d messages from a sender off the allowlist reached the sink", n)
	}
}

func TestServeSyslog_RateLimitsOneSender(t *testing.T) {
	// 1 a second with a burst of 2: of five sent at once, two pass.
	h := startSyslog(t, newAllowlistGate(), syslogx.NewLimiter(1, 2, 16, time.Minute))
	for i := 0; i < 5; i++ {
		h.send("<189>Dec 17 10:15:02 sw1 Ebra: flap")
	}
	d := h.settle()
	if d.parsed != 2 || d.dropped["rate_limited"] != 3 {
		t.Errorf("parsed %v, rate_limited %v; want 2, 3", d.parsed, d.dropped["rate_limited"])
	}
	if n := len(h.messages()); n != 2 {
		t.Errorf("sink got %d messages, want 2", n)
	}
}

func TestServeSyslog_DropsNewSenderWhenTableIsFull(t *testing.T) {
	// The one slot is taken by another address, and it is not idle.
	limiter := syslogx.NewLimiter(1, 2, 1, time.Hour)
	limiter.Allow(netip.MustParseAddr("192.0.2.1"), time.Now())
	h := startSyslog(t, newAllowlistGate(), limiter)
	h.send("<189>Dec 17 10:15:02 sw1 Ebra: port up")
	d := h.settle()
	if d.dropped["sender_table_full"] != 1 || d.parsed != 0 {
		t.Errorf("sender_table_full %v, parsed %v; want 1, 0", d.dropped["sender_table_full"], d.parsed)
	}
}

func TestServeSyslog_CountsMalformedAndStoresNothing(t *testing.T) {
	h := startSyslog(t, newAllowlistGate(), noLimit())
	h.send("", "\r\n", "GET / HTTP/1.1", "57 <13>octet-counted framing is for tcp", "<999>priority out of range")
	d := h.settle()
	if d.malformed["empty"] != 2 || d.malformed["no_pri"] != 2 || d.malformed["bad_pri"] != 1 {
		t.Errorf("malformed = %v; want empty 2, no_pri 2, bad_pri 1", d.malformed)
	}
	if d.parsed != 0 || len(h.messages()) != 0 {
		t.Errorf("parsed %v, %d at the sink; a malformed datagram is never stored", d.parsed, len(h.messages()))
	}
}

func TestServeSyslog_TruncatesOverlongMessage(t *testing.T) {
	h := startSyslog(t, newAllowlistGate(), noLimit())
	h.send("<189>Dec 17 10:15:02 sw1 Ebra: "+strings.Repeat("x", 3*syslogx.MaxMessageBytes), "<189>Dec 17 10:15:02 sw1 Ebra: short")
	d := h.settle()
	if d.parsed != 2 || d.truncated != 1 {
		t.Fatalf("parsed %v, truncated %v; want 2, 1 (a cut message is stored, not dropped)", d.parsed, d.truncated)
	}
	msgs := h.messages()
	if len(msgs) != 2 || !msgs[0].Truncated || len(msgs[0].Text) != syslogx.MaxMessageBytes || msgs[1].Truncated {
		t.Errorf("messages: %d; first truncated %v len %d", len(msgs), msgs[0].Truncated, len(msgs[0].Text))
	}
}

// Syslog keeps its own counters. Overview sums the flow receive and
// parse counters over every listener and protocol to judge the flow
// pipeline, so nothing from the syslog listener may land in them.
func TestServeSyslog_LeavesFlowCountersAlone(t *testing.T) {
	h := startSyslog(t, newAllowlistGate(), noLimit())
	h.send("<189>Dec 17 10:15:02 sw1 Ebra: port up", "not syslog")
	h.settle()

	snap := obs.SnapshotIngestHealth()
	if _, ok := snap.UDPReceived["syslog"]; ok {
		t.Error(`flowscope_udp_packets_received_total has a listener="syslog" series`)
	}
	for _, p := range append(snap.ParseErrors, snap.ParseRecords...) {
		if strings.Contains(p.Protocol, "syslog") {
			t.Errorf("a flow parse counter carries protocol %q", p.Protocol)
		}
	}
	if snap.Syslog.Received < 2 || snap.Syslog.Parsed < 1 || snap.Syslog.Malformed["no_pri"] < 1 {
		t.Errorf("/health/ingest syslog block = %+v; want the two datagrams above in it", snap.Syslog)
	}
}

// check decides without counting; Allow decides the same and counts.
func TestAllowlistGate_CheckCountsNothing(t *testing.T) {
	allow := &fakeAllowlistStore{}
	allow.setRows([]settings.ExporterEntry{{Exporter: "192.0.2.1", Enabled: true}, {Exporter: "192.0.2.2", Enabled: false}})
	ign := &fakeIgnored{}
	ign.set("192.0.2.9")
	g := newAllowlistGate()
	g.listIgnored = ign.list
	if err := g.refreshOnce(context.Background(), allow); err != nil {
		t.Fatal(err)
	}
	unauthorized := func(a string) float64 {
		return testutil.ToFloat64(obs.IngestDroppedUnauthorized.WithLabelValues(a))
	}
	cases := []struct {
		addr string
		want gateVerdict
	}{
		{"192.0.2.1", gateAllowed},
		{"::ffff:192.0.2.1", gateAllowed}, // mapped form is the same sender
		{"192.0.2.2", gateUnauthorized},   // listed but disabled
		{"192.0.2.3", gateUnauthorized},   // not listed
		{"192.0.2.9", gateIgnored},
	}
	for _, tc := range cases {
		plain := netip.MustParseAddr(tc.addr).Unmap().String()
		ignBefore, unBefore := ignoredDrops(plain), unauthorized(plain)
		if got := g.check(netip.MustParseAddr(tc.addr)); got != tc.want {
			t.Errorf("check(%s) = %v, want %v", tc.addr, got, tc.want)
		}
		if ignoredDrops(plain) != ignBefore || unauthorized(plain) != unBefore {
			t.Errorf("check(%s) changed a drop counter", tc.addr)
		}
		if got := g.Allow(netip.MustParseAddr(tc.addr)); got != (tc.want == gateAllowed) {
			t.Errorf("Allow(%s) = %v, disagrees with check", tc.addr, got)
		}
		wantIgn, wantUn := 0.0, 0.0
		switch tc.want {
		case gateIgnored:
			wantIgn = 1
		case gateUnauthorized:
			wantUn = 1
		}
		if ignoredDrops(plain)-ignBefore != wantIgn || unauthorized(plain)-unBefore != wantUn {
			t.Errorf("Allow(%s) counted ignored %v / unauthorized %v, want %v / %v",
				tc.addr, ignoredDrops(plain)-ignBefore, unauthorized(plain)-unBefore, wantIgn, wantUn)
		}
	}
}

// The warning for limiter drops is itself limited: the first drop logs
// at once, the next ones are held until the interval has passed.
func TestSyslogDropLog_LogsAtMostOncePerInterval(t *testing.T) {
	var d syslogDropLog
	t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	d.note(t0, &d.rateLimited)
	if d.rateLimited != 0 || !d.last.Equal(t0) {
		t.Fatalf("first drop was not reported at once: pending %d, last %v", d.rateLimited, d.last)
	}
	for i := 1; i <= 500; i++ {
		d.note(t0.Add(time.Duration(i)*time.Millisecond), &d.rateLimited)
	}
	d.note(t0.Add(time.Second), &d.tableFull)
	if d.rateLimited != 500 || d.tableFull != 1 || !d.last.Equal(t0) {
		t.Fatalf("drops inside the interval: pending %d/%d, last %v; want 500/1 held", d.rateLimited, d.tableFull, d.last)
	}
	next := t0.Add(syslogDropLogEvery)
	d.note(next, &d.rateLimited)
	if d.rateLimited != 0 || d.tableFull != 0 || !d.last.Equal(next) {
		t.Fatalf("after the interval: pending %d/%d, last %v; want a report and a reset", d.rateLimited, d.tableFull, d.last)
	}
}
