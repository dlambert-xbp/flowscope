package netflow

import (
	"encoding/binary"
	"hash/maphash"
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
// What a Check Point sends, measured live (~6.7k records/s from one
// firewall): almost every connection is reported once (480k rows held
// 472k distinct 5-tuples in 70 s); long-lived ones are re-reported on a
// wall-clock-aligned sweep about every 10 minutes, each time with their
// lifetime total. So the state has to live longer than 10 minutes, and
// it can only afford to if it skips the connections that never matter:
//
//   - Small connections are not remembered. A record whose running
//     total is under MinBytes (default 16 KiB) and that is not already
//     remembered is emitted whole and forgotten (small_untracked). If
//     it is re-reported, the earlier total is counted again: under
//     MinBytes per re-report, bounded and negligible next to the
//     traffic (rows under 16 KiB were ~3 GB of ~19 TB per 10 min).
//     Once remembered, a connection is differenced whatever its size.
//   - A TCP record with FIN or RST is the connection's last report:
//     it is converted as usual and its state deleted.
//   - State is two generations of map[hash]totals, cur and prev,
//     rotated every Period (default 30 min): an entry lives between one
//     and two periods after its last update, so the firewall's ~10-minute
//     re-report always finds it. A hit in prev moves the entry to cur.
//     When cur + prev reach MaxEntries the tracker rotates early,
//     dropping prev (counted as capacity evictions).
//
// First sighting. A connection not remembered is either new (or all its
// earlier reports were small and untracked), and its totals are emitted
// whole — or it is a long-lived connection whose earlier reports this
// replica missed: ingest restarted, the exporter moved here from
// another replica, or its state was dropped (a capacity rotation, or
// nothing at all received for two periods). The tracker keeps
// memorySince, when its memory became unbroken (its first record, or
// the last time it dropped state other than by idleness). A connection
// is a missed one when it is older than that memory: its age on the
// exporter's own clock (IPFIX export time, else flowEnd, minus
// flowStart) exceeds now − memorySince on ours, so the two clocks need
// not agree. Such a first sighting, when longer than firstSightingWindow,
// is prorated rather than emitted with its lifetime total:
//
//	emitted = total × firstSightingWindow / (flowEnd − flowStart)
//
// i.e. its lifetime average rate over two minutes, an estimate. Any
// other first sighting is emitted whole. (Measured on a Check Point:
// a 30-day-old connection first reported 12 minutes after a restart
// would otherwise have landed 663 GB in one row.)
//
// The state lives in this ingest replica, like the template cache, and
// relies on the same thing: the 5-tuple-hashed UDP load balancer keeps
// an exporter on one replica.
const (
	// checkPointPEN is Check Point's IANA private enterprise number.
	checkPointPEN = 2620

	// fieldPrivateEnterpriseNumber is IANA IE 346, a plain (not
	// enterprise-specific) information element.
	fieldPrivateEnterpriseNumber = 346
	fieldFlowStartSeconds        = 150
	fieldFlowEndSeconds          = 151

	// DefaultCumulativeMaxEntries bounds the connections remembered per
	// replica (cur + prev). An entry is a 64-bit key and a 24-byte value:
	// a 32-byte Swiss-table slot plus a control byte, at a load between
	// 7/8 (just before a table grows) and 7/16 (just after), so 38-75
	// bytes of live heap; 2M entries is 75-150 MB, and up to about twice
	// that in RSS with the default GOGC. TestCumulative_MemoryPerEntry
	// measures it (1M entries) and fails above 120 bytes; on linux/amd64
	// with Go 1.26 it measured 84 bytes per entry (about 170 MB of heap
	// at the 2M cap).
	DefaultCumulativeMaxEntries = 2_000_000

	// DefaultCumulativePeriod is the generation rotation period. Well
	// above the ~10 min re-report sweep, so a sweep that is late or
	// skips a connection once still finds its state; the state is
	// small (tens of thousands of entries on a busy firewall).
	DefaultCumulativePeriod = 30 * time.Minute

	// DefaultCumulativeMinBytes is the running total below which a
	// connection not already remembered is not remembered.
	DefaultCumulativeMinBytes = 16 << 10

	// firstSightingWindow (seconds): a first-seen connection older than
	// the tracker's memory and longer than this is prorated to this long.
	firstSightingWindow = 120

	tcpFlagFIN = 0x01
	tcpFlagRST = 0x04
)

// CumulativeOptions configures a CumulativeTracker.
type CumulativeOptions struct {
	// MaxEntries bounds cur + prev; ≤ 0 = DefaultCumulativeMaxEntries.
	MaxEntries int
	// Period is the generation rotation period;
	// ≤ 0 = DefaultCumulativePeriod.
	Period time.Duration
	// MinBytes: a connection not remembered is remembered only once its
	// running total reaches this. 0 remembers every connection.
	MinBytes uint64
}

// cumulativeMeta is what the decoder found in a record beyond the
// canonical Flow, for the tracker.
type cumulativeMeta struct {
	pen          uint32
	flowStartSec uint32
	flowEndSec   uint32
	// exportSec is the export time from the message header, on the
	// exporter's clock (0 = unknown).
	exportSec uint32
	haveStart bool
	haveEnd   bool
}

// cumVal is the remembered state of one connection.
type cumVal struct {
	bytes   uint64
	packets uint64
	endSec  uint32
}

// CumulativeTracker converts running totals to deltas for the records
// that need it. Safe for concurrent use: the netflow and ipfix
// listeners share one.
//
// Connections are keyed by a 64-bit maphash of the full key (seed
// fixed per tracker), not the key itself, to keep an entry small. Two
// connections with the same hash would be treated as one; with n
// entries the odds of any such pair are about n²/2^65 (~1e-7 at 2M).
type CumulativeTracker struct {
	maxEntries int
	period     time.Duration
	minBytes   uint64
	seed       maphash.Seed
	now        func() time.Time

	mu sync.Mutex
	// Guarded by mu: cur, prev, rotated, memorySince, started.
	cur, prev   map[uint64]cumVal
	rotated     time.Time // when cur became cur
	memorySince time.Time // state is unbroken since (see First sighting)
	started     bool      // rotated / memorySince set (on the first record)
}

// NewCumulativeTracker returns an empty tracker. Its memory starts with
// the first record it sees.
func NewCumulativeTracker(opts CumulativeOptions) *CumulativeTracker {
	if opts.MaxEntries <= 0 {
		opts.MaxEntries = DefaultCumulativeMaxEntries
	}
	if opts.Period <= 0 {
		opts.Period = DefaultCumulativePeriod
	}
	return &CumulativeTracker{
		maxEntries: opts.MaxEntries,
		period:     opts.Period,
		minBytes:   opts.MinBytes,
		seed:       maphash.MakeSeed(),
		now:        time.Now,
		cur:        make(map[uint64]cumVal),
		prev:       make(map[uint64]cumVal),
	}
}

// Len returns the number of connections remembered (cur + prev).
func (t *CumulativeTracker) Len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.cur) + len(t.prev)
}

// sendsCumulative reports whether a record's counters are running
// totals. Deterministic: the record names its vendor.
func sendsCumulative(m *cumulativeMeta) bool {
	return m.pen == checkPointPEN
}

// hashKey hashes the connection key.
func (t *CumulativeTracker) hashKey(f *record.Flow, domainID, startSec uint32) uint64 {
	var b [16*3 + 4 + 4 + 2 + 2 + 1]byte
	ex, src, dst := f.Exporter.As16(), addr16(f.SrcAddr), addr16(f.DstAddr)
	copy(b[0:16], ex[:])
	copy(b[16:32], src[:])
	copy(b[32:48], dst[:])
	binary.BigEndian.PutUint32(b[48:52], domainID)
	binary.BigEndian.PutUint32(b[52:56], startSec)
	binary.BigEndian.PutUint16(b[56:58], f.SrcPort)
	binary.BigEndian.PutUint16(b[58:60], f.DstPort)
	b[60] = f.Proto
	return maphash.Bytes(t.seed, b[:])
}

// convert rewrites f's Bytes and Packets from running totals to the
// traffic since the connection's previous update. It returns false
// when the row should not be emitted (nothing new, or an update older
// than one already counted). Every outcome is counted in
// flowscope_netflow_cumulative_records_total.
func (t *CumulativeTracker) convert(f *record.Flow, domainID uint32, m *cumulativeMeta) bool {
	var startSec, endSec uint32
	if m.haveStart {
		startSec = m.flowStartSec
	}
	if m.haveEnd {
		endSec = m.flowEndSec
	}
	h := t.hashKey(f, domainID, startSec)
	curBytes, curPackets := f.Bytes, f.Packets
	closed := f.Proto == 6 && f.TCPFlags&(tcpFlagFIN|tcpFlagRST) != 0

	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	t.rotateLocked(now)
	defer t.gaugeLocked()

	v, ok := t.cur[h]
	if !ok {
		if v, ok = t.prev[h]; ok {
			// Move to cur: it was updated in this period.
			delete(t.prev, h)
			t.cur[h] = v
		}
	}

	if !ok {
		// Memory as it stood before this record: a capacity rotation
		// the insert below may cause concerns the connections it drops,
		// not this one.
		missed := t.olderThanMemoryLocked(m, now)
		if curBytes < t.minBytes {
			return countKept(f, "small_untracked")
		}
		if !closed {
			t.insertLocked(h, cumVal{bytes: curBytes, packets: curPackets, endSec: endSec}, now)
		}
		if missed && m.flowEndSec > m.flowStartSec {
			if dur := uint64(m.flowEndSec - m.flowStartSec); dur > firstSightingWindow {
				f.Bytes = prorate(curBytes, dur)
				f.Packets = prorate(curPackets, dur)
				return countKept(f, "first_prorated")
			}
		}
		return countKept(f, "first")
	}

	if curBytes < v.bytes || curPackets < v.packets {
		// A total went down. If the update is older than the one
		// remembered (UDP reordering: same or earlier end second), the
		// later update already counted this traffic: drop it and keep
		// the state. Otherwise the counter restarted: what it holds now
		// is all new.
		if endSec <= v.endSec {
			obs.NetflowCumulativeRecords.WithLabelValues("stale_dropped").Inc()
			return false
		}
		t.updateLocked(h, cumVal{bytes: curBytes, packets: curPackets, endSec: endSec}, closed)
		return countKept(f, "reset")
	}

	f.Bytes = curBytes - v.bytes
	f.Packets = curPackets - v.packets
	t.updateLocked(h, cumVal{bytes: curBytes, packets: curPackets, endSec: max(endSec, v.endSec)}, closed)
	return countKept(f, "delta")
}

// olderThanMemoryLocked reports whether a connection began before the
// tracker's memory did, comparing its age on the exporter's clock with
// the memory's age on ours. Without a start time it cannot tell: no.
// Caller holds t.mu.
func (t *CumulativeTracker) olderThanMemoryLocked(m *cumulativeMeta, now time.Time) bool {
	if !m.haveStart {
		return false
	}
	ref := m.exportSec
	if ref == 0 {
		if !m.haveEnd {
			return false
		}
		ref = m.flowEndSec
	}
	if ref <= m.flowStartSec {
		return false
	}
	age := time.Duration(ref-m.flowStartSec) * time.Second
	return age > now.Sub(t.memorySince)
}

// updateLocked stores a remembered connection's new totals, or deletes
// it when its last report (TCP FIN / RST) arrived. The entry is in cur.
// Caller holds t.mu.
func (t *CumulativeTracker) updateLocked(h uint64, v cumVal, closed bool) {
	if closed {
		delete(t.cur, h)
		obs.NetflowCumulativeEvictions.WithLabelValues("closed").Inc()
		return
	}
	t.cur[h] = v
}

// insertLocked remembers a new connection, rotating early when the
// tracker is full. Caller holds t.mu.
func (t *CumulativeTracker) insertLocked(h uint64, v cumVal, now time.Time) {
	if len(t.cur)+len(t.prev) >= t.maxEntries {
		obs.NetflowCumulativeEvictions.WithLabelValues("capacity").Add(float64(len(t.prev)))
		t.prev, t.cur = t.cur, make(map[uint64]cumVal)
		t.rotated = now
		// Connections dropped with prev may come back with lifetime
		// totals: memory restarts here.
		t.memorySince = now
		if len(t.prev) >= t.maxEntries {
			// cur alone was full (MaxEntries reached within one
			// period): drop it too, or prev would stay at the cap.
			obs.NetflowCumulativeEvictions.WithLabelValues("capacity").Add(float64(len(t.prev)))
			t.prev = make(map[uint64]cumVal)
		}
	}
	t.cur[h] = v
}

// rotateLocked starts the tracker's clock on the first record, then
// rotates the generations every period: prev (not updated for at least
// a period) is dropped and counted as idle evictions. Caller holds t.mu.
func (t *CumulativeTracker) rotateLocked(now time.Time) {
	if !t.started {
		t.started = true
		t.rotated = now
		t.memorySince = now
		return
	}
	since := now.Sub(t.rotated)
	if since < t.period {
		return
	}
	dropped := len(t.prev)
	if since >= 2*t.period {
		// Nothing was seen for a whole period: cur is stale too, and
		// memory restarts here.
		dropped += len(t.cur)
		t.cur = make(map[uint64]cumVal)
		t.memorySince = now
	}
	t.prev, t.cur = t.cur, make(map[uint64]cumVal)
	t.rotated = now
	if dropped > 0 {
		obs.NetflowCumulativeEvictions.WithLabelValues("idle").Add(float64(dropped))
	}
}

func (t *CumulativeTracker) gaugeLocked() {
	obs.NetflowCumulativeEntries.Set(float64(len(t.cur) + len(t.prev)))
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

// prorate returns v × firstSightingWindow / dur, rounded down, without
// overflowing for any uint64 v.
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
