package store

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// The flow-path trace reads raw flows, so it is bounded four ways: the
// longest range it reads, how long the query may run, how many result
// groups come back, and (in the SPA) no auto-refresh.
//
// What it costs: the time range prunes partitions and the leading key
// column (toStartOfMinute(observed)). src_addr and dst_addr sit behind
// exporter in the key and ports and proto are not indexed, so the
// server reads the observed, src_addr and dst_addr columns of roughly
// every row in the range, and the other columns only for rows that
// match. The 6 h and 20 s figures are a judgement, not a measurement.
const (
	// TraceMaxWindow is the longest range a trace reads. A longer
	// request is cut to its newest part and the response says so.
	TraceMaxWindow = 6 * time.Hour
	// TraceDefaultWindow is the range when the request names none.
	TraceDefaultWindow = time.Hour
	// traceMaxGroups caps the (exporter, direction, in, out) groups
	// returned. One conversation crosses a handful of devices, so a
	// result this large means the pair is unusually widespread; the
	// smallest groups by bytes are the ones left out.
	traceMaxGroups = 2000
	// traceMaxExecution is how long the query may run.
	traceMaxExecution = 20 * time.Second
	// traceUnknownIfIndex is what sFlow sends for an interface it does
	// not know (all 30 bits of the index set).
	traceUnknownIfIndex = 0x3FFFFFFF
)

// TraceQuery is the conversation to trace. Proto, SrcPort and DstPort
// are optional: 0 means any.
type TraceQuery struct {
	Src, Dst netip.Addr
	Proto    uint8
	SrcPort  uint16
	DstPort  uint16
}

// TraceObservation is what one device reported for the conversation on
// one pair of interfaces, in one direction. Bytes and packets are that
// device's own figures.
type TraceObservation struct {
	Exporter string
	// Reverse is true for rows sent from the query's Dst to its Src.
	Reverse     bool
	InIf, OutIf uint32
	Bytes       uint64
	Packets     uint64
	Flows       uint64
	First, Last time.Time
	// RateMin and RateMax are the smallest and largest sampling rate
	// applied to the rows; 0 means no rate was applied.
	RateMin, RateMax uint32
}

// TopologyTraceResponse is what /api/topology/trace returns.
type TopologyTraceResponse struct {
	// From and To are the range actually read.
	From string `json:"from"`
	To   string `json:"to"`
	// Clamped is true when the request asked for more than
	// MaxWindowSeconds and only its newest part was read.
	Clamped          bool `json:"clamped"`
	MaxWindowSeconds int  `json:"max_window_seconds"`
	// Truncated is true when the conversation had more result groups
	// than the cap; the smallest by bytes were left out.
	Truncated   bool             `json:"truncated"`
	GeneratedAt string           `json:"generated_at"`
	Directions  []TraceDirection `json:"directions"`
}

// TraceDirection is the path in one direction of the conversation.
type TraceDirection struct {
	Direction string `json:"direction"` // "forward" or "reverse"
	SrcAddr   string `json:"src_addr"`
	DstAddr   string `json:"dst_addr"`
	// Ordering says how far the hops could be put in order: "full"
	// (one chain holds every device that reported), "partial" (more
	// than one piece, or some device placed nowhere) or "none".
	Ordering string `json:"ordering"`
	// OrderingReason explains "none": "no_neighbour_data" (no device
	// that reported has any link in the graph) or "no_interface_match"
	// (links exist, but no reported interface is on one).
	OrderingReason string      `json:"ordering_reason"`
	Loop           bool        `json:"loop"`
	Hops           []TraceHop  `json:"hops"`
	Links          []TraceLink `json:"links"`
}

// TraceHop is one device on, or beside, the path.
type TraceHop struct {
	ID       string `json:"id"`       // topology node ID
	Exporter string `json:"exporter"` // "" for not_monitored
	Label    string `json:"label"`
	// Kind is "reported" (the device sent flows for the conversation),
	// "no_flows_seen" (a monitored device the path leads through that
	// sent none: not exporting, or sampling missed a small stream) or
	// "not_monitored" (a neighbour that is not a device here).
	Kind string `json:"kind"`
	// Segment is the connected piece of the path the hop is in and
	// Rank its position in it, both from 0. -1 for a device that
	// reported but could not be placed.
	Segment int `json:"segment"`
	Rank    int `json:"rank"`
	// Bytes, Packets and Flows are this device's own totals. They are
	// never added to another device's: each device counts the same
	// traffic again.
	Bytes           uint64              `json:"bytes"`
	Packets         uint64              `json:"packets"`
	Flows           uint64              `json:"flows"`
	FirstSeen       string              `json:"first_seen"`
	LastSeen        string              `json:"last_seen"`
	SamplingRateMin uint32              `json:"sampling_rate_min"`
	SamplingRateMax uint32              `json:"sampling_rate_max"`
	Interfaces      []TraceHopInterface `json:"interfaces"`
}

// TraceHopInterface is one (in, out) pair of interfaces a device
// reported the conversation on. An ifindex of 0 means not known.
type TraceHopInterface struct {
	InIfIndex       uint32 `json:"in_ifindex"`
	OutIfIndex      uint32 `json:"out_ifindex"`
	InName          string `json:"in_name"`
	OutName         string `json:"out_name"`
	Bytes           uint64 `json:"bytes"`
	Packets         uint64 `json:"packets"`
	Flows           uint64 `json:"flows"`
	FirstSeen       string `json:"first_seen"`
	LastSeen        string `json:"last_seen"`
	SamplingRateMin uint32 `json:"sampling_rate_min"`
	SamplingRateMax uint32 `json:"sampling_rate_max"`
}

// TraceLink is one step of the path: traffic went from one hop to the
// next over these links.
type TraceLink struct {
	From string `json:"from"`
	To   string `json:"to"`
	// State is "confirmed" when both devices agree (the sender's out
	// interface and the receiver's in interface are the two ends of
	// one link) and "inferred" when only one end says so.
	State    string   `json:"state"`
	EdgeIDs  []string `json:"edge_ids"`
	FromPort string   `json:"from_port"`
	ToPort   string   `json:"to_port"`
	// Back marks a step left out of the ranking to break a loop.
	Back bool `json:"back"`
}

// ClampTraceRange cuts tr to TraceMaxWindow and reports whether it had
// to. An absolute range keeps its end and loses its oldest part; a
// trailing window shrinks. A trailing window of zero or less becomes
// TraceDefaultWindow.
func ClampTraceRange(tr TimeRange) (TimeRange, bool) {
	if tr.IsAbsolute() {
		if tr.To.Sub(tr.From) > TraceMaxWindow {
			return TimeRange{From: tr.To.Add(-TraceMaxWindow), To: tr.To}, true
		}
		return tr, false
	}
	if tr.Window <= 0 {
		return TimeRange{Window: TraceDefaultWindow}, false
	}
	if tr.Window > TraceMaxWindow {
		return TimeRange{Window: TraceMaxWindow}, true
	}
	return tr, false
}

// IsQueryTimeout reports whether err is a query that ran out of time:
// the context's deadline, the socket's read deadline, or ClickHouse's
// own max_execution_time (TIMEOUT_EXCEEDED, code 159).
func IsQueryTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ex *clickhouse.Exception
	if errors.As(err, &ex) && ex.Code == 159 {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// QueryTraceObservations reads, for both directions of the
// conversation, what each device reported per pair of interfaces over
// tr. Hidden senders are left out (sqlNotHidden): they are not devices,
// so they are not hops. Rows are grouped per device and never summed
// across devices.
//
// truncated is true when there were more than traceMaxGroups groups;
// the largest by bytes are returned. tr should already be clamped
// (ClampTraceRange). When Src equals Dst every row is "forward".
//
// A filter on ports applies swapped to the reverse direction: the
// reply to a flow from port 51000 to port 443 comes from 443 to 51000.
func QueryTraceObservations(ctx context.Context, conn driver.Conn, tr TimeRange, q TraceQuery) (obs []TraceObservation, truncated bool, err error) {
	src, dst := toIPv6(q.Src), toIPv6(q.Dst)
	pred, predArgs := tr.Predicate("observed")

	args := []any{src}
	args = append(args, predArgs...)
	direction := func(from, to net.IP, fromPort, toPort uint16) string {
		terms := []string{"src_addr = ?", "dst_addr = ?"}
		args = append(args, from, to)
		if fromPort != 0 {
			terms = append(terms, "src_port = ?")
			args = append(args, fromPort)
		}
		if toPort != 0 {
			terms = append(terms, "dst_port = ?")
			args = append(args, toPort)
		}
		return "(" + strings.Join(terms, " AND ") + ")"
	}
	forward := direction(src, dst, q.SrcPort, q.DstPort)
	reverse := direction(dst, src, q.DstPort, q.SrcPort)
	protoTerm := ""
	if q.Proto != 0 {
		protoTerm = "\n  AND proto = ?"
		args = append(args, q.Proto)
	}
	args = append(args, uint64(traceMaxGroups+1))

	// No alias here may be a column SQLHiddenExporters reads (see
	// sqlNotHidden), hence the a_ prefix and no "last_seen".
	sql := `
SELECT
    exporter,
    (src_addr = ?)     AS a_fwd,
    input_ifindex,
    output_ifindex,
    sum(bytes)         AS a_bytes,
    sum(packets)       AS a_packets,
    count()            AS a_flows,
    min(observed)      AS a_first,
    max(observed)      AS a_last,
    min(sampling_rate) AS a_rate_min,
    max(sampling_rate) AS a_rate_max
FROM flows
WHERE ` + pred + `
  AND (` + forward + ` OR ` + reverse + `)` + protoTerm + `
  AND ` + sqlNotHidden("") + `
GROUP BY exporter, a_fwd, input_ifindex, output_ifindex
ORDER BY a_bytes DESC, exporter, a_fwd DESC, input_ifindex, output_ifindex
LIMIT ?`

	// The deadline does three things in the driver: it becomes the
	// query's max_execution_time (plus a few seconds of slack), it
	// replaces the read timeout on the socket, and reaching it cancels
	// the query. So this one value is the trace's time limit.
	ctx, cancel := context.WithTimeout(ctx, traceMaxExecution)
	defer cancel()
	rows, err := conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, false, fmt.Errorf("store: query trace: %w", err)
	}
	defer func() { _ = rows.Close() }()
	obs = make([]TraceObservation, 0, 16)
	for rows.Next() {
		var (
			o        TraceObservation
			exporter netip.Addr
			fwd      uint8
		)
		if err := rows.Scan(
			&exporter, &fwd, &o.InIf, &o.OutIf,
			&o.Bytes, &o.Packets, &o.Flows,
			&o.First, &o.Last,
			&o.RateMin, &o.RateMax,
		); err != nil {
			return nil, false, fmt.Errorf("store: scan trace row: %w", err)
		}
		o.Exporter = exporter.Unmap().String()
		o.Reverse = fwd == 0
		obs = append(obs, o)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("store: read trace rows: %w", err)
	}
	if len(obs) > traceMaxGroups {
		return obs[:traceMaxGroups], true, nil
	}
	return obs, false, nil
}

// flowIfIndex returns the ifindex a flow row named, or 0 when it names
// no interface the graph could know: 0 itself, sFlow's "unknown"
// value, and, for a device whose interfaces SNMP has walked, a number
// that is none of them. The other end's evidence is then what places
// the hop.
func (s *TopologySnapshot) flowIfIndex(exporter string, ifIndex uint32) uint32 {
	if ifIndex == 0 || ifIndex >= traceUnknownIfIndex {
		return 0
	}
	if s.hasIfaces[exporter] {
		if _, ok := s.ifName[portKey{exporter, ifIndex}]; !ok {
			return 0
		}
	}
	return ifIndex
}

// portLinks returns the links (indexes into Response.Edges) a flow's
// interface is on. Neighbour discovery runs on physical ports while a
// device may report a flow under the port-channel, or the other way
// round, so three things match: a link on the port itself, a link on
// any member when the port is a port-channel, and a link on the
// port-channel when the port is one of its members.
func (s *TopologySnapshot) portLinks(exporter string, ifIndex uint32) []int {
	if ifIndex == 0 {
		return nil
	}
	var out []int
	seen := map[int]bool{}
	add := func(list []int) {
		for _, i := range list {
			if !seen[i] {
				seen[i] = true
				out = append(out, i)
			}
		}
	}
	k := portKey{exporter, ifIndex}
	add(s.edgesByPort[k])
	for _, m := range s.membersOf[k] {
		add(s.edgesByPort[portKey{exporter, m}])
	}
	if lag := s.lagOf[k]; lag != 0 {
		add(s.edgesByPort[portKey{exporter, lag}])
	}
	return out
}

// BuildTrace puts the devices that reported a conversation in path
// order, per direction, by following the graph's links. It is pure.
// It always returns two directions, "forward" (Src to Dst) first.
//
// Two devices are joined in the order U then V when U's out interface
// is on a link to V ("out evidence"), or V's in interface is on a link
// to U ("in evidence"). Both on the same link is a confirmed step; one
// alone is inferred. A neighbour that such a link leads to and that
// reported nothing becomes a gap hop, which is how a single silent
// device in the middle is bridged: the device before points at it with
// its out interface and the device after with its in interface. Two or
// more silent devices in a row leave nothing to join across, so the
// path comes out in separate segments.
//
// What it cannot see: a flow whose addresses or ports are rewritten on
// the way (NAT) does not match on the far side, and a sampled device
// may have seen none of a small stream.
func BuildTrace(snap *TopologySnapshot, q TraceQuery, obs []TraceObservation) []TraceDirection {
	var fwd, rev []TraceObservation
	for _, o := range obs {
		if o.Reverse {
			rev = append(rev, o)
		} else {
			fwd = append(fwd, o)
		}
	}
	src, dst := q.Src.Unmap().String(), q.Dst.Unmap().String()
	return []TraceDirection{
		buildTraceDirection(snap, "forward", src, dst, fwd),
		buildTraceDirection(snap, "reverse", dst, src, rev),
	}
}

// traceHopAgg is a hop while its rows are still being added up.
type traceHopAgg struct {
	hop         TraceHop
	ifs         map[[2]uint32]*traceIfAgg
	first, last time.Time
}

type traceIfAgg struct {
	row         TraceHopInterface
	first, last time.Time
}

// traceLinkAgg is the evidence for one ordered pair of hops: which
// links the sender's out interface named and which the receiver's in
// interface named.
type traceLinkAgg struct {
	out, in map[int]bool
}

// mergeRate folds one row's sampling rates into a running min and max.
// first says the running values are not set yet.
func mergeRate(lo, hi *uint32, rowLo, rowHi uint32, first bool) {
	if first || rowLo < *lo {
		*lo = rowLo
	}
	if first || rowHi > *hi {
		*hi = rowHi
	}
}

func traceTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func buildTraceDirection(snap *TopologySnapshot, name, src, dst string, obs []TraceObservation) TraceDirection {
	dir := TraceDirection{
		Direction: name,
		SrcAddr:   src,
		DstAddr:   dst,
		Ordering:  "none",
		Hops:      []TraceHop{},
		Links:     []TraceLink{},
	}

	// 1. One hop per device that reported, its rows folded per pair of
	// interfaces after unknown ifindexes are set to 0.
	hops := map[string]*traceHopAgg{}
	for _, o := range obs {
		h := hops[o.Exporter]
		newHop := h == nil
		if newHop {
			label := o.Exporter
			if i, ok := snap.nodeByID[o.Exporter]; ok {
				label = snap.Response.Nodes[i].Label
			}
			h = &traceHopAgg{
				hop: TraceHop{ID: o.Exporter, Exporter: o.Exporter, Label: label, Kind: "reported", Segment: -1, Rank: -1},
				ifs: map[[2]uint32]*traceIfAgg{},
			}
			hops[o.Exporter] = h
		}
		h.hop.Bytes += o.Bytes
		h.hop.Packets += o.Packets
		h.hop.Flows += o.Flows
		mergeRate(&h.hop.SamplingRateMin, &h.hop.SamplingRateMax, o.RateMin, o.RateMax, newHop)
		if h.first.IsZero() || o.First.Before(h.first) {
			h.first = o.First
		}
		if o.Last.After(h.last) {
			h.last = o.Last
		}

		in, out := snap.flowIfIndex(o.Exporter, o.InIf), snap.flowIfIndex(o.Exporter, o.OutIf)
		pair := [2]uint32{in, out}
		fi := h.ifs[pair]
		newIf := fi == nil
		if newIf {
			fi = &traceIfAgg{row: TraceHopInterface{
				InIfIndex:  in,
				OutIfIndex: out,
				InName:     snap.ifName[portKey{o.Exporter, in}],
				OutName:    snap.ifName[portKey{o.Exporter, out}],
			}}
			h.ifs[pair] = fi
		}
		fi.row.Bytes += o.Bytes
		fi.row.Packets += o.Packets
		fi.row.Flows += o.Flows
		mergeRate(&fi.row.SamplingRateMin, &fi.row.SamplingRateMax, o.RateMin, o.RateMax, newIf)
		if fi.first.IsZero() || o.First.Before(fi.first) {
			fi.first = o.First
		}
		if o.Last.After(fi.last) {
			fi.last = o.Last
		}
	}
	reported := make([]string, 0, len(hops))
	for id := range hops {
		reported = append(reported, id)
	}
	sort.Strings(reported)

	// 2. Evidence. far is the other end of a link from a device; a far
	// end that did not report becomes a gap hop.
	edges := snap.Response.Edges
	far := func(edge int, from string) string {
		if edges[edge].Source == from {
			return edges[edge].Target
		}
		return edges[edge].Source
	}
	gap := func(id string) {
		if hops[id] != nil {
			return
		}
		n := snap.Response.Nodes[snap.nodeByID[id]]
		h := TraceHop{ID: id, Exporter: id, Label: n.Label, Kind: "no_flows_seen", Segment: -1, Rank: -1}
		if n.Discovered {
			h.Exporter, h.Kind = "", "not_monitored"
		}
		hops[id] = &traceHopAgg{hop: h}
	}
	cands := map[[2]string]*traceLinkAgg{}
	cand := func(from, to string) *traceLinkAgg {
		c := cands[[2]string{from, to}]
		if c == nil {
			c = &traceLinkAgg{out: map[int]bool{}, in: map[int]bool{}}
			cands[[2]string{from, to}] = c
		}
		return c
	}
	for _, id := range reported {
		for pair := range hops[id].ifs {
			for _, e := range snap.portLinks(id, pair[1]) {
				if next := far(e, id); next != id {
					gap(next)
					cand(id, next).out[e] = true
				}
			}
			for _, e := range snap.portLinks(id, pair[0]) {
				if prev := far(e, id); prev != id {
					gap(prev)
					cand(prev, id).in[e] = true
				}
			}
		}
	}

	// 3. One link per ordered pair.
	portOf := func(edge int, node string) string {
		if edges[edge].Source == node {
			return edges[edge].SourcePort
		}
		return edges[edge].TargetPort
	}
	links := make([]TraceLink, 0, len(cands))
	for pair, c := range cands {
		l := TraceLink{From: pair[0], To: pair[1], State: "inferred", EdgeIDs: []string{}}
		idx := make([]int, 0, len(c.out)+len(c.in))
		for e := range c.out {
			idx = append(idx, e)
			if c.in[e] {
				l.State = "confirmed"
			}
		}
		for e := range c.in {
			if !c.out[e] {
				idx = append(idx, e)
			}
		}
		// Response.Edges is sorted, so index order is a stable order.
		sort.Ints(idx)
		var fromPorts, toPorts []string
		for _, e := range idx {
			l.EdgeIDs = append(l.EdgeIDs, edges[e].ID)
			fromPorts = appendUnique(fromPorts, portOf(e, l.From))
			toPorts = appendUnique(toPorts, portOf(e, l.To))
		}
		l.FromPort, l.ToPort = strings.Join(fromPorts, ", "), strings.Join(toPorts, ", ")
		links = append(links, l)
	}
	sort.Slice(links, func(i, j int) bool {
		if links[i].From != links[j].From {
			return links[i].From < links[j].From
		}
		return links[i].To < links[j].To
	})

	// 4. Segments: the connected pieces, numbered by their smallest
	// hop ID so the numbering does not depend on map order.
	linked := map[string]bool{}
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		if parent[x] == x {
			return x
		}
		parent[x] = find(parent[x])
		return parent[x]
	}
	for _, l := range links {
		for _, id := range []string{l.From, l.To} {
			if !linked[id] {
				linked[id] = true
				parent[id] = id
			}
		}
		// The smaller root stays root, so a piece's root is its
		// smallest hop ID.
		a, b := find(l.From), find(l.To)
		if a < b {
			parent[b] = a
		} else if b < a {
			parent[a] = b
		}
	}
	placed := make([]string, 0, len(linked))
	for id := range linked {
		placed = append(placed, id)
	}
	sort.Strings(placed)
	segmentOf := map[string]int{}
	for _, id := range placed {
		root := find(id)
		if _, ok := segmentOf[root]; !ok {
			segmentOf[root] = len(segmentOf)
		}
		hops[id].hop.Segment = segmentOf[root]
	}

	// 5. Rank: a hop sits one past the latest hop that leads to it, so
	// equal-cost branches share a rank. When every hop left has one
	// leading to it the path loops; the hop with the fewest such steps
	// (then the smallest ID) is taken next and those steps are marked
	// back, which keeps the result the same on every run.
	rank := map[string]int{}
	indeg := map[string]int{}
	for _, l := range links {
		indeg[l.To]++
	}
	remaining := map[string]bool{}
	for _, id := range placed {
		remaining[id] = true
	}
	for len(remaining) > 0 {
		var ready []string
		for _, id := range placed {
			if remaining[id] && indeg[id] == 0 {
				ready = append(ready, id)
			}
		}
		if len(ready) == 0 {
			pick := ""
			for _, id := range placed {
				if remaining[id] && (pick == "" || indeg[id] < indeg[pick]) {
					pick = id
				}
			}
			for i := range links {
				if links[i].To == pick && remaining[links[i].From] && !links[i].Back {
					links[i].Back = true
				}
			}
			indeg[pick] = 0
			dir.Loop = true
			ready = []string{pick}
		}
		for _, id := range ready {
			delete(remaining, id)
		}
		for _, id := range ready {
			for _, l := range links {
				if l.From != id || l.Back || !remaining[l.To] {
					continue
				}
				if rank[id]+1 > rank[l.To] {
					rank[l.To] = rank[id] + 1
				}
				indeg[l.To]--
			}
		}
	}
	for _, id := range placed {
		hops[id].hop.Rank = rank[id]
	}

	// 6. Output order: placed hops by (segment, rank, id), then the
	// devices that reported but joined nothing, largest first.
	unplaced := 0
	for _, h := range hops {
		hop := h.hop
		hop.FirstSeen, hop.LastSeen = traceTime(h.first), traceTime(h.last)
		hop.Interfaces = make([]TraceHopInterface, 0, len(h.ifs))
		for _, fi := range h.ifs {
			row := fi.row
			row.FirstSeen, row.LastSeen = traceTime(fi.first), traceTime(fi.last)
			hop.Interfaces = append(hop.Interfaces, row)
		}
		sort.Slice(hop.Interfaces, func(i, j int) bool {
			a, b := hop.Interfaces[i], hop.Interfaces[j]
			switch {
			case a.Bytes != b.Bytes:
				return a.Bytes > b.Bytes
			case a.InIfIndex != b.InIfIndex:
				return a.InIfIndex < b.InIfIndex
			default:
				return a.OutIfIndex < b.OutIfIndex
			}
		})
		if hop.Segment < 0 {
			unplaced++
		}
		dir.Hops = append(dir.Hops, hop)
	}
	sort.Slice(dir.Hops, func(i, j int) bool {
		a, b := dir.Hops[i], dir.Hops[j]
		switch {
		case (a.Segment < 0) != (b.Segment < 0):
			return b.Segment < 0
		case a.Segment < 0:
			if a.Bytes != b.Bytes {
				return a.Bytes > b.Bytes
			}
			return a.ID < b.ID
		case a.Segment != b.Segment:
			return a.Segment < b.Segment
		case a.Rank != b.Rank:
			return a.Rank < b.Rank
		default:
			return a.ID < b.ID
		}
	})
	dir.Links = links

	// 7. How complete the ordering is.
	switch {
	case len(links) == 0:
		dir.Ordering = "none"
		if len(reported) > 0 {
			dir.OrderingReason = "no_neighbour_data"
			for _, id := range reported {
				if snap.hasEdges[id] {
					dir.OrderingReason = "no_interface_match"
					break
				}
			}
		}
	case len(segmentOf) == 1 && unplaced == 0:
		dir.Ordering = "full"
	default:
		dir.Ordering = "partial"
	}
	return dir
}

// appendUnique appends s unless it is empty or already there.
func appendUnique(list []string, s string) []string {
	if s == "" {
		return list
	}
	for _, x := range list {
		if x == s {
			return list
		}
	}
	return append(list, s)
}
