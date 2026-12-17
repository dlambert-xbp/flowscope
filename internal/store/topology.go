package store

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// NeighborRow is one row of the lldp_neighbors table, as returned by
// QueryNeighbors. Mirrors the table layout plus a couple of derived
// JSON-friendly fields (RemoteManagementAddr is rendered as a string,
// or empty when NULL).
type NeighborRow struct {
	LastSeen             time.Time `json:"last_seen"`
	FirstSeen            time.Time `json:"first_seen"`
	LocalExporter        string    `json:"local_exporter"`
	LocalIfIndex         uint32    `json:"local_ifindex"`
	LocalPortName        string    `json:"local_port_name"`
	DiscoveryProto       string    `json:"discovery_proto"`
	RemoteChassisID      string    `json:"remote_chassis_id"`
	RemoteSysName        string    `json:"remote_sys_name"`
	RemoteSysDesc        string    `json:"remote_sys_desc"`
	RemotePortID         string    `json:"remote_port_id"`
	RemoteCapabilities   string    `json:"remote_capabilities"`
	RemoteManagementAddr string    `json:"remote_management_addr"`
}

// QueryNeighbors returns the neighbors one exporter reported in its
// newest neighbor walk: what is plugged into each port now. The snmp
// scheduler writes every row of a walk with the same last_seen, so
// those are the rows whose last_seen is the newest. The table keys a
// row by (local_ifindex, discovery_proto, remote_chassis_id,
// remote_port_id) and keeps it for 30 days, so a neighbor that has gone,
// or one an older walk wrote differently, stays in it as a row of its
// own; FINAL folds the copies of one key that it has not merged yet.
//
// Walks from before the walker stopped storing incomplete tables could
// record a neighbor with its chassis ID and nothing else, not even the
// port ID that LLDP and CDP always carry. The newest walk is therefore
// taken among rows that have a port ID, so such a walk is passed over
// rather than shown. When no row has one, the result is empty.
func QueryNeighbors(ctx context.Context, conn driver.Conn, exporter netip.Addr) ([]NeighborRow, error) {
	exp16 := toIPv6(exporter)
	const q = `
WITH (
    SELECT max(last_seen) FROM lldp_neighbors
    WHERE local_exporter = ? AND remote_port_id != ''
) AS walk_at
SELECT
    last_seen, first_seen,
    local_ifindex, local_port_name,
    discovery_proto,
    remote_chassis_id, remote_sys_name, remote_sys_desc,
    remote_port_id, remote_capabilities,
    remote_management_addr
FROM lldp_neighbors FINAL
WHERE local_exporter = ? AND last_seen = walk_at
ORDER BY local_ifindex, discovery_proto, remote_chassis_id`
	rows, err := conn.Query(ctx, q, exp16, exp16)
	if err != nil {
		return nil, fmt.Errorf("store: query neighbors: %w", err)
	}
	defer rows.Close()
	out := make([]NeighborRow, 0, 16)
	for rows.Next() {
		var (
			r    NeighborRow
			mgmt *netip.Addr
		)
		if err := rows.Scan(
			&r.LastSeen, &r.FirstSeen,
			&r.LocalIfIndex, &r.LocalPortName,
			&r.DiscoveryProto,
			&r.RemoteChassisID, &r.RemoteSysName, &r.RemoteSysDesc,
			&r.RemotePortID, &r.RemoteCapabilities,
			&mgmt,
		); err != nil {
			return nil, fmt.Errorf("store: scan neighbor: %w", err)
		}
		r.LocalExporter = exporter.Unmap().String()
		if mgmt != nil {
			r.RemoteManagementAddr = mgmt.Unmap().String()
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// TopologyNode is one device on the network graph. Discovered = true
// means the device was named in someone else's LLDP/CDP table but is
// not a device here: nothing was heard from it and SNMP has not walked
// it, or it is a hidden sender (SQLHiddenExporters). Reachable is true
// when the device was heard from in the last 5 minutes.
type TopologyNode struct {
	ID           string   `json:"id"`
	Label        string   `json:"label"`
	Address      string   `json:"address"` // canonical IP; for a discovered-only node the management address its neighbour reported, or empty
	SysDescr     string   `json:"sys_descr"`
	SysLocation  string   `json:"sys_location"` // device_inventory.sys_location; empty for discovered-only nodes and devices SNMP has not walked
	Capabilities []string `json:"capabilities"` // what its neighbours report ("bridge", "router", ...), sorted; empty when unknown
	Discovered   bool     `json:"discovered"`   // true = not a monitored device
	Reachable    bool     `json:"reachable"`    // heard from in the last 5 minutes; always false for a discovered-only node
	LastSeen     string   `json:"last_seen"`    // RFC3339; empty when never heard from
}

// TopologyEdge is one physical link: a pair of ports. Two devices
// joined by two cables have two edges. Source is the smaller of the two
// node IDs, so a link both ends reported is one edge, not two.
//
// An ifindex is 0 when the port could not be tied to a walked
// interface: the far end is not a monitored device, or its port ID
// matched none of its interface names.
type TopologyEdge struct {
	ID             string `json:"id"` // "<source>|<source_ifindex>|<target>|<target_ifindex>"
	Source         string `json:"source"`
	Target         string `json:"target"`
	SourcePort     string `json:"source_port"`
	TargetPort     string `json:"target_port"`
	SourceIfIndex  uint32 `json:"source_ifindex"`
	TargetIfIndex  uint32 `json:"target_ifindex"`
	BothEnds       bool   `json:"both_ends"` // both devices reported this link
	DiscoveryProto string `json:"discovery_proto"`
	LastSeen       string `json:"last_seen"`
}

// TopologyResponse is what /api/topology returns. GeneratedAt is the
// server's time when the graph was built, so a client can judge how old
// a link's last_seen is without trusting the browser's clock.
type TopologyResponse struct {
	Nodes       []TopologyNode `json:"nodes"`
	Edges       []TopologyEdge `json:"edges"`
	GeneratedAt string         `json:"generated_at"`
}

// topologyReachableWithin is how recently a device must have been heard
// from to read as reachable.
const topologyReachableWithin = 5 * time.Minute

// portKey names one interface of one device.
type portKey struct {
	exporter string
	ifIndex  uint32
}

// TopologySnapshot is the graph plus the lookups the flow-path trace
// needs to follow it. It is the single definition of which ports are
// joined: /api/topology serves Response and BuildTrace chains hops over
// the same edges, so the map and a trace cannot disagree about a link.
//
// It is built once and never modified after LoadTopology returns; the
// api shares one pointer between requests without a lock.
type TopologySnapshot struct {
	Response TopologyResponse

	// edgesByPort lists, per port with a known ifindex, the indexes
	// into Response.Edges of the links on it.
	edgesByPort map[portKey][]int
	// hasEdges holds the nodes that have at least one link.
	hasEdges map[string]bool
	// lagOf is a member port's port-channel; membersOf is the reverse.
	lagOf     map[portKey]uint32
	membersOf map[portKey][]uint32
	// ifName holds every walked interface, its name possibly empty.
	// hasIfaces holds the devices that have any walked interface.
	ifName    map[portKey]string
	hasIfaces map[string]bool
	// nodeByID indexes Response.Nodes.
	nodeByID map[string]int
	// seenBy lists, per device, where other devices reported it.
	seenBy map[string][]SeenByNeighbor
}

// SeenByNeighbor is one port of another device on which a device was
// reported as the neighbour: the far end's account of a link. A device
// whose own LLDP/CDP table is empty or not served over SNMP (a
// firewall, often) still has neighbours this way.
type SeenByNeighbor struct {
	// Reporter is the device that reported it, and the port it was on.
	Reporter        string `json:"reporter"`
	ReporterName    string `json:"reporter_name"` // its sysName; empty when SNMP has not walked it
	ReporterPort    string `json:"reporter_port"`
	ReporterIfIndex uint32 `json:"reporter_ifindex"`
	// Port is this device's own port as the reporter was told it: the
	// name of the walked interface when the advertised port ID matched
	// one (IfIndex is then set), else the advertised port ID as it is.
	Port           string    `json:"port"`
	IfIndex        uint32    `json:"ifindex"`
	DiscoveryProto string    `json:"discovery_proto"`
	LastSeen       time.Time `json:"last_seen"`
	// ReportedHere is true when the device's own newest neighbour walk
	// lists the reporter too: on this port when it is known, on any
	// port otherwise.
	ReportedHere bool `json:"reported_here"`
}

// SeenBy returns where other devices reported exporter as their
// neighbour, in the reporter's address and port order. Never nil.
func (s *TopologySnapshot) SeenBy(exporter netip.Addr) []SeenByNeighbor {
	rows := s.seenBy[exporter.Unmap().String()]
	out := make([]SeenByNeighbor, len(rows))
	copy(out, rows)
	return out
}

// lldpRow is one lldp_neighbors row of a device's newest walk.
type lldpRow struct {
	localExporter string
	localIfIndex  uint32
	localPortName string
	proto         string
	chassisID     string
	remoteSysName string
	remoteSysDesc string
	remotePortID  string
	remoteCaps    string
	remoteMgmt    string
	lastSeen      time.Time
}

// devInfo is a device's newest device_inventory row.
type devInfo struct {
	sysName     string
	sysDescr    string
	sysLocation string
}

// ifaceRow is one walked interface: its name and, for a member port,
// the ifindex of its port-channel (0 otherwise).
type ifaceRow struct {
	exporter string
	ifIndex  uint32
	descr    string
	lag      uint32
}

// QueryTopology returns the graph alone. See LoadTopology.
func QueryTopology(ctx context.Context, conn driver.Conn) (*TopologyResponse, error) {
	snap, err := LoadTopology(ctx, conn)
	if err != nil {
		return nil, err
	}
	return &snap.Response, nil
}

// LoadTopology reads what the graph is built from and builds it
// (buildTopology has the rules). The devices are the ones the Devices
// list shows: heard from, or walked by SNMP in the last 7 days, and not
// hidden (SQLHiddenExporters). A hidden sender is never a node; a
// neighbour that turns out to be one is drawn as a not-monitored
// "chassis:" node, because the cable is real but the sender is not a
// device.
//
// Only each device's newest neighbour walk counts, as in
// QueryNeighbors: lldp_neighbors keeps a row for 30 days, so without
// that a link unplugged weeks ago would still be drawn, and a trace
// would follow it.
//
// Every read that fails fails the load. A graph missing its names, its
// interfaces or its hidden set would look complete and be wrong.
func LoadTopology(ctx context.Context, conn driver.Conn) (*TopologySnapshot, error) {
	hidden, err := loadTopologyHidden(ctx, conn)
	if err != nil {
		return nil, err
	}
	rows, err := loadTopologyNeighbors(ctx, conn, hidden)
	if err != nil {
		return nil, err
	}
	devices, err := loadTopologyInventory(ctx, conn, hidden)
	if err != nil {
		return nil, err
	}
	ifaces, err := loadTopologyInterfaces(ctx, conn, hidden)
	if err != nil {
		return nil, err
	}
	seen, err := loadTopologyLastSeen(ctx, conn, hidden)
	if err != nil {
		return nil, err
	}
	return buildTopology(rows, devices, ifaces, seen, time.Now()), nil
}

func loadTopologyHidden(ctx context.Context, conn driver.Conn) (map[string]bool, error) {
	rows, err := conn.Query(ctx, `SELECT DISTINCT IPv6NumToString(exporter) FROM (`+SQLHiddenExporters+`)`)
	if err != nil {
		return nil, fmt.Errorf("store: query topology hidden senders: %w", err)
	}
	defer func() { _ = rows.Close() }()
	hidden := map[string]bool{}
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err != nil {
			return nil, fmt.Errorf("store: scan topology hidden sender: %w", err)
		}
		hidden[unmap4in6(ip)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read topology hidden senders: %w", err)
	}
	return hidden, nil
}

func loadTopologyNeighbors(ctx context.Context, conn driver.Conn, hidden map[string]bool) ([]lldpRow, error) {
	// The newest walk is taken among rows that have a port ID, for the
	// reason QueryNeighbors gives. FINAL folds the copies of one key
	// that have not merged yet; a neighbour that has gone keeps its
	// older last_seen and is left out by the IN.
	const q = `
SELECT
    IPv6NumToString(local_exporter),
    local_ifindex, local_port_name,
    discovery_proto,
    remote_chassis_id, remote_sys_name, remote_sys_desc,
    remote_port_id, remote_capabilities, remote_management_addr,
    last_seen
FROM lldp_neighbors FINAL
WHERE (local_exporter, last_seen) IN (
    SELECT local_exporter, max(last_seen)
    FROM lldp_neighbors
    WHERE remote_port_id != '' AND last_seen >= now() - INTERVAL 7 DAY
    GROUP BY local_exporter
)`
	rows, err := conn.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("store: query topology neighbors: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []lldpRow
	for rows.Next() {
		var (
			r    lldpRow
			mgmt *netip.Addr
		)
		if err := rows.Scan(
			&r.localExporter,
			&r.localIfIndex, &r.localPortName,
			&r.proto,
			&r.chassisID, &r.remoteSysName, &r.remoteSysDesc,
			&r.remotePortID, &r.remoteCaps, &mgmt,
			&r.lastSeen,
		); err != nil {
			return nil, fmt.Errorf("store: scan topology neighbor: %w", err)
		}
		r.localExporter = unmap4in6(r.localExporter)
		if hidden[r.localExporter] {
			continue
		}
		if mgmt != nil {
			r.remoteMgmt = mgmt.Unmap().String()
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read topology neighbors: %w", err)
	}
	return out, nil
}

func loadTopologyInventory(ctx context.Context, conn driver.Conn, hidden map[string]bool) (map[string]devInfo, error) {
	const q = `
SELECT
    IPv6NumToString(exporter),
    argMax(sys_name, polled_at)     AS a_name,
    argMax(sys_descr, polled_at)    AS a_descr,
    argMax(sys_location, polled_at) AS a_location
FROM device_inventory
WHERE polled_at >= now() - INTERVAL 7 DAY
GROUP BY exporter`
	rows, err := conn.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("store: query topology inventory: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]devInfo{}
	for rows.Next() {
		var (
			ip string
			d  devInfo
		)
		if err := rows.Scan(&ip, &d.sysName, &d.sysDescr, &d.sysLocation); err != nil {
			return nil, fmt.Errorf("store: scan topology inventory: %w", err)
		}
		ip = unmap4in6(ip)
		if !hidden[ip] {
			out[ip] = d
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read topology inventory: %w", err)
	}
	return out, nil
}

func loadTopologyInterfaces(ctx context.Context, conn driver.Conn, hidden map[string]bool) ([]ifaceRow, error) {
	const q = `
SELECT
    IPv6NumToString(exporter),
    ifindex,
    argMax(if_descr, polled_at)    AS a_descr,
    argMax(lag_ifindex, polled_at) AS a_lag
FROM device_snmp_interfaces_latest
WHERE polled_at >= now() - INTERVAL 7 DAY
GROUP BY exporter, ifindex`
	rows, err := conn.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("store: query topology interfaces: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ifaceRow
	for rows.Next() {
		var r ifaceRow
		if err := rows.Scan(&r.exporter, &r.ifIndex, &r.descr, &r.lag); err != nil {
			return nil, fmt.Errorf("store: scan topology interface: %w", err)
		}
		r.exporter = unmap4in6(r.exporter)
		if !hidden[r.exporter] {
			out = append(out, r)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read topology interfaces: %w", err)
	}
	return out, nil
}

// loadTopologyLastSeen reads when each sender was last heard from.
// exporter_last_seen rather than exporter_health: an sFlow device's
// health rows are stored under the UDP source address, its data under
// its agent address, so health would read such a device as silent.
func loadTopologyLastSeen(ctx context.Context, conn driver.Conn, hidden map[string]bool) (map[string]time.Time, error) {
	const q = `
SELECT IPv6NumToString(exporter), max(last_seen) AS a_heard
FROM exporter_last_seen
GROUP BY exporter`
	rows, err := conn.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("store: query topology last seen: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]time.Time{}
	for rows.Next() {
		var (
			ip string
			ts time.Time
		)
		if err := rows.Scan(&ip, &ts); err != nil {
			return nil, fmt.Errorf("store: scan topology last seen: %w", err)
		}
		ip = unmap4in6(ip)
		if !hidden[ip] {
			out[ip] = ts
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read topology last seen: %w", err)
	}
	return out, nil
}

// normPort is the form two port names are compared in.
func normPort(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// buildTopology turns one read of the tables into the graph. It is
// pure: the same input gives the same output, in the same order.
// Hidden senders must already be absent from every argument.
//
// Nodes. Every device in devices or seen, and every device that
// reported a neighbour, is a node whether or not it has a link. A
// neighbour is tied to a device by the management address it
// advertises, then by its system name (compared without case; a name
// two devices share ties to neither). A neighbour tied to no device is
// a "chassis:<id>" node with Discovered set.
//
// Edges. One per pair of ports. The reporting device's port is known by
// ifindex. The far port is found by name: the far device's interface
// whose if_descr, or whose own neighbour-walk port name, equals the
// advertised port ID. Aliases and numbers are not tried, because they
// are not unique and mean different things per vendor. When no name
// matches, the far ifindex is 0.
//
//   - Both ends reporting the same pair of ports is one edge with
//     BothEnds set.
//   - An edge whose far port is unknown is dropped when another edge
//     between the same two devices already uses its known port: it is
//     the same cable, seen from the end whose port ID did not resolve.
//   - When each device reports exactly one such unresolved link to the
//     other, the two are the same cable and become one edge.
//   - LLDP and CDP describing the same pair of ports is one edge,
//     labelled lldp.
//   - A device that sees itself on a port is not an edge.
func buildTopology(rows []lldpRow, devices map[string]devInfo, ifaces []ifaceRow, seen map[string]time.Time, now time.Time) *TopologySnapshot {
	snap := &TopologySnapshot{
		edgesByPort: map[portKey][]int{},
		hasEdges:    map[string]bool{},
		lagOf:       map[portKey]uint32{},
		membersOf:   map[portKey][]uint32{},
		ifName:      map[portKey]string{},
		hasIfaces:   map[string]bool{},
		nodeByID:    map[string]int{},
		seenBy:      map[string][]SeenByNeighbor{},
	}

	// Map iteration and the caller's row order must not show in the
	// result, so the rows are put in one order first.
	rows = append([]lldpRow(nil), rows...)
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		switch {
		case a.localExporter != b.localExporter:
			return a.localExporter < b.localExporter
		case a.localIfIndex != b.localIfIndex:
			return a.localIfIndex < b.localIfIndex
		case a.proto != b.proto:
			// LLDP is the vendor-neutral one, so its rows lead and name
			// a node both protocols describe.
			if (a.proto == "lldp") != (b.proto == "lldp") {
				return a.proto == "lldp"
			}
			return a.proto < b.proto
		case a.chassisID != b.chassisID:
			return a.chassisID < b.chassisID
		default:
			return a.remotePortID < b.remotePortID
		}
	})

	// portByName maps a device's port name to its ifindex. 0 marks a
	// name two of its ports share: it then identifies neither.
	portByName := map[string]map[string]uint32{}
	addPortName := func(exporter, name string, ifIndex uint32) {
		name = normPort(name)
		if name == "" || ifIndex == 0 {
			return
		}
		m := portByName[exporter]
		if m == nil {
			m = map[string]uint32{}
			portByName[exporter] = m
		}
		if prev, ok := m[name]; ok && prev != ifIndex {
			m[name] = 0
			return
		}
		m[name] = ifIndex
	}
	for _, r := range ifaces {
		k := portKey{r.exporter, r.ifIndex}
		snap.ifName[k] = r.descr
		snap.hasIfaces[r.exporter] = true
		addPortName(r.exporter, r.descr, r.ifIndex)
		if r.lag != 0 && r.lag != r.ifIndex {
			snap.lagOf[k] = r.lag
			lk := portKey{r.exporter, r.lag}
			snap.membersOf[lk] = append(snap.membersOf[lk], r.ifIndex)
		}
	}
	for _, members := range snap.membersOf {
		sort.Slice(members, func(i, j int) bool { return members[i] < members[j] })
	}
	for _, r := range rows {
		addPortName(r.localExporter, r.localPortName, r.localIfIndex)
	}

	// The devices, and how a neighbour's advertisement leads to one.
	known := map[string]bool{}
	for ip := range devices {
		known[ip] = true
	}
	for ip := range seen {
		known[ip] = true
	}
	for _, r := range rows {
		known[r.localExporter] = true
	}
	bySysName := map[string]string{} // "" marks a name two devices share
	for ip, d := range devices {
		name := strings.ToLower(strings.TrimSpace(d.sysName))
		if name == "" {
			continue
		}
		if prev, ok := bySysName[name]; ok && prev != ip {
			bySysName[name] = ""
			continue
		}
		bySysName[name] = ip
	}

	type nodeAgg struct {
		node TopologyNode
		caps map[string]bool
	}
	nodes := map[string]*nodeAgg{}
	for ip := range known {
		d := devices[ip]
		n := TopologyNode{
			ID:          ip,
			Label:       firstNonEmpty(d.sysName, ip),
			Address:     ip,
			SysDescr:    d.sysDescr,
			SysLocation: d.sysLocation,
		}
		if ts, ok := seen[ip]; ok {
			n.LastSeen = ts.UTC().Format(time.RFC3339)
			n.Reachable = now.Sub(ts) < topologyReachableWithin
		}
		nodes[ip] = &nodeAgg{node: n, caps: map[string]bool{}}
	}

	// remoteNode returns the node a row's neighbour is, adding a
	// chassis node the first time one is named. "" means the row names
	// nothing a node could be keyed on.
	remoteNode := func(r lldpRow) string {
		if r.remoteMgmt != "" && known[r.remoteMgmt] {
			return r.remoteMgmt
		}
		if ip := bySysName[strings.ToLower(strings.TrimSpace(r.remoteSysName))]; ip != "" {
			return ip
		}
		key := firstNonEmpty(r.chassisID, firstNonEmpty(r.remoteSysName, r.remoteMgmt))
		if key == "" {
			return ""
		}
		id := "chassis:" + key
		agg := nodes[id]
		if agg == nil {
			agg = &nodeAgg{node: TopologyNode{ID: id, Discovered: true}, caps: map[string]bool{}}
			nodes[id] = agg
		}
		// Several ports, or LLDP and CDP, can describe one chassis
		// with different detail: keep the first of each that is set.
		agg.node.Label = firstNonEmpty(agg.node.Label, r.remoteSysName)
		agg.node.Address = firstNonEmpty(agg.node.Address, r.remoteMgmt)
		agg.node.SysDescr = firstNonEmpty(agg.node.SysDescr, r.remoteSysDesc)
		return id
	}

	type edgeKey struct {
		a   string
		aIf uint32
		b   string
		bIf uint32
	}
	type edgeAgg struct {
		aPort, bPort string
		// aSaid and bSaid record which end reported the link. A port
		// name from the port's own device replaces one from the far
		// end, which only relays what it was told.
		aSaid, bSaid bool
		proto        string
		lastSeen     time.Time
	}
	edges := map[edgeKey]*edgeAgg{}
	// said holds, per device and neighbour device, the device's own
	// ports it reported that neighbour on.
	type saidKey struct{ local, remote string }
	said := map[saidKey]map[uint32]bool{}
	// LLDP and CDP rows of one port describing one neighbour port are
	// one sighting; the LLDP row comes first and is the one kept.
	type sightKey struct {
		reporter   string
		reporterIf uint32
		device     string
		port       string
	}
	sighted := map[sightKey]bool{}
	for _, r := range rows {
		remote := remoteNode(r)
		if remote == "" || remote == r.localExporter {
			continue
		}
		for _, c := range splitCaps(r.remoteCaps) {
			nodes[remote].caps[c] = true
		}

		localPort := firstNonEmpty(strings.TrimSpace(r.localPortName), snap.ifName[portKey{r.localExporter, r.localIfIndex}])
		if localPort == "" && r.localIfIndex != 0 {
			localPort = fmt.Sprintf("ifindex %d", r.localIfIndex)
		}
		var remoteIf uint32
		if !nodes[remote].node.Discovered {
			remoteIf = portByName[remote][normPort(r.remotePortID)]
		}
		remotePort := strings.TrimSpace(r.remotePortID)
		if remoteIf != 0 {
			remotePort = firstNonEmpty(snap.ifName[portKey{remote, remoteIf}], remotePort)
		}

		if !nodes[remote].node.Discovered {
			sk := saidKey{r.localExporter, remote}
			if said[sk] == nil {
				said[sk] = map[uint32]bool{}
			}
			said[sk][r.localIfIndex] = true
			sight := sightKey{r.localExporter, r.localIfIndex, remote, normPort(remotePort)}
			if !sighted[sight] {
				sighted[sight] = true
				snap.seenBy[remote] = append(snap.seenBy[remote], SeenByNeighbor{
					Reporter:        r.localExporter,
					ReporterName:    devices[r.localExporter].sysName,
					ReporterPort:    localPort,
					ReporterIfIndex: r.localIfIndex,
					Port:            remotePort,
					IfIndex:         remoteIf,
					DiscoveryProto:  r.proto,
					LastSeen:        r.lastSeen,
				})
			}
		}

		k := edgeKey{a: r.localExporter, aIf: r.localIfIndex, b: remote, bIf: remoteIf}
		aPort, bPort, localIsA := localPort, remotePort, true
		if k.a > k.b {
			k = edgeKey{a: k.b, aIf: k.bIf, b: k.a, bIf: k.aIf}
			aPort, bPort, localIsA = bPort, aPort, false
		}
		e := edges[k]
		if e == nil {
			e = &edgeAgg{proto: r.proto}
			edges[k] = e
		}
		if localIsA {
			e.aPort = firstNonEmpty(aPort, e.aPort)
			e.bPort = firstNonEmpty(e.bPort, bPort)
			e.aSaid = true
		} else {
			e.bPort = firstNonEmpty(bPort, e.bPort)
			e.aPort = firstNonEmpty(e.aPort, aPort)
			e.bSaid = true
		}
		if r.proto == "lldp" {
			e.proto = "lldp"
		}
		if r.lastSeen.After(e.lastSeen) {
			e.lastSeen = r.lastSeen
		}
	}

	for device, sightings := range snap.seenBy {
		for i := range sightings {
			own := said[saidKey{device, sightings[i].Reporter}]
			if sightings[i].IfIndex != 0 {
				sightings[i].ReportedHere = own[sightings[i].IfIndex]
			} else {
				sightings[i].ReportedHere = len(own) > 0
			}
		}
	}

	// fold merges a dropped edge's evidence into the one that stays.
	fold := func(into, from *edgeAgg) {
		into.aSaid = into.aSaid || from.aSaid
		into.bSaid = into.bSaid || from.bSaid
		if from.lastSeen.After(into.lastSeen) {
			into.lastSeen = from.lastSeen
		}
		if from.proto == "lldp" {
			into.proto = "lldp"
		}
	}
	sortedKeys := func() []edgeKey {
		keys := make([]edgeKey, 0, len(edges))
		for k := range edges {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			x, y := keys[i], keys[j]
			switch {
			case x.a != y.a:
				return x.a < y.a
			case x.b != y.b:
				return x.b < y.b
			case x.aIf != y.aIf:
				return x.aIf < y.aIf
			default:
				return x.bIf < y.bIf
			}
		})
		return keys
	}

	// A half edge (one port unknown) is the same cable as a full edge
	// between the same devices on its known port.
	type endKey struct {
		a, b    string
		ifIndex uint32
		onA     bool
	}
	fullByEnd := map[endKey][]*edgeAgg{}
	for _, k := range sortedKeys() {
		if k.aIf != 0 && k.bIf != 0 {
			e := edges[k]
			fullByEnd[endKey{k.a, k.b, k.aIf, true}] = append(fullByEnd[endKey{k.a, k.b, k.aIf, true}], e)
			fullByEnd[endKey{k.a, k.b, k.bIf, false}] = append(fullByEnd[endKey{k.a, k.b, k.bIf, false}], e)
		}
	}
	type pairKey struct{ a, b string }
	type halves struct{ onA, onB []edgeKey }
	halfByPair := map[pairKey]*halves{}
	for _, k := range sortedKeys() {
		if (k.aIf == 0) == (k.bIf == 0) {
			continue
		}
		end := endKey{k.a, k.b, k.aIf, true}
		if k.aIf == 0 {
			end = endKey{k.a, k.b, k.bIf, false}
		}
		if full := fullByEnd[end]; len(full) > 0 {
			for _, f := range full {
				fold(f, edges[k])
			}
			delete(edges, k)
			continue
		}
		h := halfByPair[pairKey{k.a, k.b}]
		if h == nil {
			h = &halves{}
			halfByPair[pairKey{k.a, k.b}] = h
		}
		if k.aIf != 0 {
			h.onA = append(h.onA, k)
		} else {
			h.onB = append(h.onB, k)
		}
	}
	// One unresolved link reported from each side, between monitored
	// devices, is one cable. With more than one a side there is no
	// telling which goes with which, so they stay as they are.
	for pair, h := range halfByPair {
		if len(h.onA) != 1 || len(h.onB) != 1 {
			continue
		}
		ea, eb := edges[h.onA[0]], edges[h.onB[0]]
		if !ea.aSaid || !eb.bSaid {
			continue
		}
		k := edgeKey{a: pair.a, aIf: h.onA[0].aIf, b: pair.b, bIf: h.onB[0].bIf}
		merged := &edgeAgg{aPort: ea.aPort, bPort: eb.bPort, proto: ea.proto}
		fold(merged, ea)
		fold(merged, eb)
		delete(edges, h.onA[0])
		delete(edges, h.onB[0])
		edges[k] = merged
	}

	snap.Response = TopologyResponse{
		Nodes:       make([]TopologyNode, 0, len(nodes)),
		Edges:       make([]TopologyEdge, 0, len(edges)),
		GeneratedAt: now.UTC().Format(time.RFC3339),
	}
	for _, agg := range nodes {
		n := agg.node
		if n.Discovered {
			n.Label = firstNonEmpty(n.Label, strings.TrimPrefix(n.ID, "chassis:"))
		}
		n.Capabilities = make([]string, 0, len(agg.caps))
		for c := range agg.caps {
			n.Capabilities = append(n.Capabilities, c)
		}
		sort.Strings(n.Capabilities)
		snap.Response.Nodes = append(snap.Response.Nodes, n)
	}
	sort.Slice(snap.Response.Nodes, func(i, j int) bool { return snap.Response.Nodes[i].ID < snap.Response.Nodes[j].ID })
	for i, n := range snap.Response.Nodes {
		snap.nodeByID[n.ID] = i
	}
	for _, k := range sortedKeys() {
		e := edges[k]
		i := len(snap.Response.Edges)
		snap.Response.Edges = append(snap.Response.Edges, TopologyEdge{
			ID:             fmt.Sprintf("%s|%d|%s|%d", k.a, k.aIf, k.b, k.bIf),
			Source:         k.a,
			Target:         k.b,
			SourcePort:     e.aPort,
			TargetPort:     e.bPort,
			SourceIfIndex:  k.aIf,
			TargetIfIndex:  k.bIf,
			BothEnds:       e.aSaid && e.bSaid,
			DiscoveryProto: e.proto,
			LastSeen:       e.lastSeen.UTC().Format(time.RFC3339),
		})
		snap.hasEdges[k.a] = true
		snap.hasEdges[k.b] = true
		if k.aIf != 0 {
			snap.edgesByPort[portKey{k.a, k.aIf}] = append(snap.edgesByPort[portKey{k.a, k.aIf}], i)
		}
		if k.bIf != 0 {
			snap.edgesByPort[portKey{k.b, k.bIf}] = append(snap.edgesByPort[portKey{k.b, k.bIf}], i)
		}
	}
	return snap
}

// splitCaps splits the comma-separated capabilities string the walker
// produces into a slice. Empty in → empty out (not nil) so the JSON
// always renders [] rather than null.
func splitCaps(s string) []string {
	if s == "" {
		return []string{}
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		t := strings.TrimSpace(p)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

// firstNonEmpty returns a if non-empty, else b.
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// unmap4in6 strips ClickHouse's "::ffff:" prefix from a v4-mapped IPv6
// string so the API returns dotted-quad. Mirrors the helper in
// internal/snmpx; duplicated here to avoid an import cycle.
func unmap4in6(s string) string {
	const pfx = "::ffff:"
	if len(s) > len(pfx) && s[:len(pfx)] == pfx {
		return s[len(pfx):]
	}
	return s
}
