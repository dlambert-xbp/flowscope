package netflow

import (
	"net/netip"
	"sync"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/record"
)

// Some exporters put a connection's running total in octetDeltaCount /
// packetDeltaCount: every update for a connection repeats everything
// sent since it opened, not what was sent since the last update.
// Summing those rows as deltas, which is what every FlowScope query
// does, counts the same traffic again in each update.
//
// Check Point firewalls do this. Their IPFIX records carry the
// standard IE 346 privateEnterpriseNumber with value 2620, and that is
// the only trigger: no heuristic looks at the numbers, and a record
// from any other exporter passes through untouched. For a record that
// carries it, CumulativeTracker remembers the last totals per
// connection and turns each update into the difference.
//
// A connection is (exporter, observation domain, src, dst, src port,
// dst port, protocol, flowStartSeconds): the start second separates a
// new connection from an old one on the same 5-tuple.
//
// The state lives in this ingest replica, like the template cache, and
// relies on the same thing: the 5-tuple-hashed UDP load balancer keeps
// an exporter on one replica. After a restart or a move to another
// replica the state starts empty (see the first-sighting rule below).
const (
	// checkPointPEN is Check Point's IANA private enterprise number.
	checkPointPEN = 2620

	// fieldPrivateEnterpriseNumber is IANA IE 346, a plain (not
	// enterprise-specific) information element.
	fieldPrivateEnterpriseNumber = 346
	fieldFlowStartSeconds        = 150
	fieldFlowEndSeconds          = 151

	// DefaultCumulativeMaxEntries bounds the connections remembered per
	// replica. An entry costs roughly 200-250 bytes (key, totals, list
	// links and map overhead), so the default is about 250 MB at worst,
	// inside the ingest container's 1 GiB limit with the flow buffer.
	DefaultCumulativeMaxEntries = 1_000_000

	// DefaultCumulativeIdle is how long a connection with no update is
	// remembered. Check Point re-reports a long-lived connection
	// periodically; one not reported for this long has most likely
	// ended. Forgetting a connection that is still open costs one
	// prorated estimate on its next update (see firstSightingWindow).
	DefaultCumulativeIdle = 15 * time.Minute

	// firstSightingWindow decides what a connection seen for the first
	// time contributes. Its totals cover flowEnd − flowStart seconds. A
	// connection that young is new and its totals are emitted whole. An
	// older one is a long-lived connection whose earlier updates this
	// replica never saw (ingest restart, a move from another replica,
	// or its state was evicted); its lifetime total must not land in
	// one row, so it is prorated to the window:
	//
	//	emitted = total × min(1, window / (flowEnd − flowStart))
	//
	// i.e. its lifetime average rate over one window, an estimate. One
	// rule with one constant: there is no step at the boundary. 120 s
	// is a generous active timeout, so a new connection reported for
	// the first time late is still emitted whole; the cost is that a
	// long-lived one first seen after a restart may contribute up to
	// two minutes of its average rate, once.
	firstSightingWindow = 120 // seconds

	// cumulativeSweepEvery is how often idle entries are looked for.
	cumulativeSweepEvery = 10 * time.Second
)

// cumulativeMeta is what the decoder found in a record beyond the
// canonical Flow, for the tracker.
type cumulativeMeta struct {
	pen          uint32
	flowStartSec uint32
	flowEndSec   uint32
	haveStart    bool
	haveEnd      bool
}

// cumKey identifies one connection. Addresses are stored as 16 bytes
// (IPv4 as IPv4-mapped) to keep the key small and comparable.
type cumKey struct {
	exporter [16]byte
	src      [16]byte
	dst      [16]byte
	domainID uint32
	startSec uint32
	srcPort  uint16
	dstPort  uint16
	proto    uint8
}

// cumEntry is one remembered connection, linked into the tracker's
// least-recently-updated list.
type cumEntry struct {
	key        cumKey
	bytes      uint64
	packets    uint64
	endSec     uint32
	updated    time.Time
	prev, next *cumEntry
}

// CumulativeTracker converts running totals to deltas for the records
// that need it. Safe for concurrent use: the netflow and ipfix
// listeners share one.
type CumulativeTracker struct {
	maxEntries int
	idle       time.Duration
	now        func() time.Time

	mu sync.Mutex
	// Guarded by mu: entries, head, tail, lastSweep. head is the least
	// recently updated entry, tail the most recent.
	entries    map[cumKey]*cumEntry
	head, tail *cumEntry
	lastSweep  time.Time
}

// NewCumulativeTracker returns an empty tracker remembering at most
// maxEntries connections, each for idle after its last update. Zero or
// negative values take the defaults.
func NewCumulativeTracker(maxEntries int, idle time.Duration) *CumulativeTracker {
	if maxEntries <= 0 {
		maxEntries = DefaultCumulativeMaxEntries
	}
	if idle <= 0 {
		idle = DefaultCumulativeIdle
	}
	return &CumulativeTracker{
		maxEntries: maxEntries,
		idle:       idle,
		now:        time.Now,
		entries:    make(map[cumKey]*cumEntry),
	}
}

// Len returns the number of connections remembered.
func (t *CumulativeTracker) Len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.entries)
}

// sendsCumulative reports whether a record's counters are running
// totals. Deterministic: the record names its vendor.
func sendsCumulative(m *cumulativeMeta) bool {
	return m.pen == checkPointPEN
}

// convert rewrites f's Bytes and Packets from running totals to the
// traffic since the connection's previous update. It returns false
// when the row should not be emitted (nothing new, or an update older
// than one already counted). Every outcome is counted in
// flowscope_netflow_cumulative_records_total.
func (t *CumulativeTracker) convert(f *record.Flow, domainID uint32, m *cumulativeMeta) bool {
	k := cumKey{
		exporter: f.Exporter.As16(),
		src:      addr16(f.SrcAddr),
		dst:      addr16(f.DstAddr),
		domainID: domainID,
		srcPort:  f.SrcPort,
		dstPort:  f.DstPort,
		proto:    f.Proto,
	}
	if m.haveStart {
		k.startSec = m.flowStartSec
	}
	var endSec uint32
	if m.haveEnd {
		endSec = m.flowEndSec
	}
	curBytes, curPackets := f.Bytes, f.Packets

	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	t.sweepLocked(now)

	e, ok := t.entries[k]
	if !ok {
		t.insertLocked(&cumEntry{key: k, bytes: curBytes, packets: curPackets, endSec: endSec, updated: now})
		obs.NetflowCumulativeEntries.Set(float64(len(t.entries)))
		if m.haveStart && m.haveEnd && m.flowEndSec > m.flowStartSec {
			if dur := uint64(m.flowEndSec - m.flowStartSec); dur > firstSightingWindow {
				f.Bytes = prorate(curBytes, dur)
				f.Packets = prorate(curPackets, dur)
				return countKept(f, "first_prorated")
			}
		}
		return countKept(f, "first")
	}

	if curBytes < e.bytes || curPackets < e.packets {
		// A total went down. If the update is older than the one
		// remembered (UDP reordering: same or earlier end second), the
		// later update already counted this traffic: drop it and keep
		// the state. Otherwise the counter restarted: what it holds now
		// is all new.
		if endSec <= e.endSec {
			t.touchLocked(e, now)
			obs.NetflowCumulativeRecords.WithLabelValues("stale_dropped").Inc()
			return false
		}
		e.bytes, e.packets, e.endSec = curBytes, curPackets, endSec
		t.touchLocked(e, now)
		return countKept(f, "reset")
	}

	f.Bytes = curBytes - e.bytes
	f.Packets = curPackets - e.packets
	e.bytes, e.packets = curBytes, curPackets
	if endSec > e.endSec {
		e.endSec = endSec
	}
	t.touchLocked(e, now)
	return countKept(f, "delta")
}

// countKept counts a converted row under outcome and keeps it, unless
// it holds nothing (0 bytes and 0 packets): then it is dropped and
// counted as zero_dropped instead.
func countKept(f *record.Flow, outcome string) bool {
	if f.Bytes == 0 && f.Packets == 0 {
		outcome = "zero_dropped"
	}
	obs.NetflowCumulativeRecords.WithLabelValues(outcome).Inc()
	return outcome != "zero_dropped"
}

// prorate returns v × window / dur, rounded down, without overflowing
// for any uint64 v.
func prorate(v, dur uint64) uint64 {
	q, r := v/dur, v%dur
	return q*firstSightingWindow + r*firstSightingWindow/dur
}

func addr16(a netip.Addr) [16]byte {
	if !a.IsValid() {
		return [16]byte{}
	}
	return a.As16()
}

// insertLocked adds e as the most recently updated entry, evicting the
// least recently updated one when full. Caller holds t.mu.
func (t *CumulativeTracker) insertLocked(e *cumEntry) {
	for len(t.entries) >= t.maxEntries && t.head != nil {
		t.removeLocked(t.head)
		obs.NetflowCumulativeEvictions.WithLabelValues("capacity").Inc()
	}
	t.entries[e.key] = e
	t.appendLocked(e)
}

// touchLocked marks e updated at now. Caller holds t.mu.
func (t *CumulativeTracker) touchLocked(e *cumEntry, now time.Time) {
	e.updated = now
	if t.tail == e {
		return
	}
	t.unlinkLocked(e)
	t.appendLocked(e)
}

// sweepLocked forgets connections not updated for t.idle. The list is
// in update order, so it stops at the first entry still fresh. Runs at
// most every cumulativeSweepEvery. Caller holds t.mu.
func (t *CumulativeTracker) sweepLocked(now time.Time) {
	if now.Sub(t.lastSweep) < cumulativeSweepEvery {
		return
	}
	t.lastSweep = now
	cutoff := now.Add(-t.idle)
	n := 0
	for t.head != nil && t.head.updated.Before(cutoff) {
		t.removeLocked(t.head)
		n++
	}
	if n > 0 {
		obs.NetflowCumulativeEvictions.WithLabelValues("idle").Add(float64(n))
		obs.NetflowCumulativeEntries.Set(float64(len(t.entries)))
	}
}

func (t *CumulativeTracker) removeLocked(e *cumEntry) {
	t.unlinkLocked(e)
	delete(t.entries, e.key)
}

func (t *CumulativeTracker) appendLocked(e *cumEntry) {
	e.prev, e.next = t.tail, nil
	if t.tail != nil {
		t.tail.next = e
	} else {
		t.head = e
	}
	t.tail = e
}

func (t *CumulativeTracker) unlinkLocked(e *cumEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		t.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		t.tail = e.prev
	}
	e.prev, e.next = nil, nil
}
