//go:build integration

// Integration tests for QueryTopology. Spin up a real ClickHouse,
// seed lldp_neighbors, device_inventory, the walked interfaces and
// exporter_last_seen, and assert what LoadTopology reads from them:
// newest walk only, hidden senders left out, one edge per cable.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// toIPv6BytesT is the test helper — store has toIPv6 already but it
// takes a netip.Addr, and we want raw strings for fixture ergonomics.
func toIPv6BytesT(s string) net.IP {
	addr, err := netip.ParseAddr(s)
	if err != nil {
		panic(err)
	}
	a := addr.As16()
	return a[:]
}

type neighborFixture struct {
	LastSeen         time.Time
	LocalExporter    string
	LocalIfIndex     uint32
	LocalPortName    string
	Proto            string
	RemoteChassisID  string
	RemoteSysName    string
	RemoteSysDesc    string
	RemotePortID     string
	RemoteCaps       string
	RemoteManagement string // optional; empty → NULL
}

func insertNeighbors(ctx context.Context, t *testing.T, conn driver.Conn, rows []neighborFixture) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO lldp_neighbors (
        last_seen, first_seen, local_exporter, local_ifindex, local_port_name,
        discovery_proto, remote_chassis_id, remote_sys_name, remote_sys_desc,
        remote_port_id, remote_capabilities, remote_management_addr
    )`)
	if err != nil {
		t.Fatalf("prepare lldp_neighbors batch: %v", err)
	}
	for _, r := range rows {
		var mgmt any
		if r.RemoteManagement != "" {
			mgmt = toIPv6BytesT(r.RemoteManagement)
		}
		if err := batch.Append(
			r.LastSeen, r.LastSeen, toIPv6BytesT(r.LocalExporter),
			r.LocalIfIndex, r.LocalPortName,
			r.Proto, r.RemoteChassisID, r.RemoteSysName, r.RemoteSysDesc,
			r.RemotePortID, r.RemoteCaps, mgmt,
		); err != nil {
			t.Fatalf("append neighbor row: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send neighbor batch: %v", err)
	}
}

func insertInventoryT(ctx context.Context, t *testing.T, conn driver.Conn, exporter, sysName, sysDescr string) {
	t.Helper()
	insertInventoryAtT(ctx, t, conn, exporter, sysName, sysDescr, "")
}

// insertInventoryAtT extends insertInventoryT with an explicit
// sys_location. The topology scope-selector test asserts the
// QueryTopology join propagates this field to every TopologyNode.
func insertInventoryAtT(ctx context.Context, t *testing.T, conn driver.Conn, exporter, sysName, sysDescr, sysLocation string) {
	t.Helper()
	if err := conn.Exec(ctx,
		`INSERT INTO device_inventory
		   (polled_at, exporter, sys_descr, sys_object_id, sys_uptime_ms,
		    sys_name, sys_location, sys_contact, iface_count,
		    poll_duration_ms, poll_status)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		time.Now().UTC(), toIPv6BytesT(exporter), sysDescr, "1.3.6.1.4.1.9.1.2370",
		uint64(0), sysName, sysLocation, "", uint32(0), uint32(0), "ok",
	); err != nil {
		t.Fatalf("insert inventory: %v", err)
	}
}

func insertHealthT(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, ts time.Time) {
	t.Helper()
	if err := conn.Exec(ctx,
		`INSERT INTO exporter_health (ts, exporter, source, datagrams, seq_gaps, last_seq)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		ts, toIPv6BytesT(exporter), "netflow_v9", uint64(100), uint64(0), uint32(0),
	); err != nil {
		t.Fatalf("insert exporter_health: %v", err)
	}
}

// insertSeenT records that exporter was last heard from at ts, as the
// exporter_last_seen views would. Written directly so a test can make a
// device silent: the views stamp the insert time, not ts.
func insertSeenT(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, ts time.Time) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO exporter_last_seen (exporter, source, last_seen)`)
	if err != nil {
		t.Fatalf("prepare exporter_last_seen batch: %v", err)
	}
	if err := batch.Append(toIPv6BytesT(exporter), "flows", ts); err != nil {
		t.Fatalf("append exporter_last_seen row: %v", err)
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send exporter_last_seen row: %v", err)
	}
}

// insertTopoIfaces writes one walk of exporter's interfaces: name by
// ifindex, with lag giving a member port's port-channel.
func insertTopoIfaces(ctx context.Context, t *testing.T, conn driver.Conn, exporter string, names map[uint32]string, lag map[uint32]uint32) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO device_snmp_interfaces (
        polled_at, exporter, ifindex, if_descr, if_alias, if_type, if_speed_bps, if_mtu,
        if_admin_status, if_oper_status, if_in_errors, if_out_errors, if_in_discards, if_out_discards,
        lag_ifindex)`)
	if err != nil {
		t.Fatalf("prepare device_snmp_interfaces batch: %v", err)
	}
	for ifindex, name := range names {
		if err := batch.Append(time.Now().UTC(), toIPv6BytesT(exporter), ifindex, name, "", uint32(6),
			uint64(10_000_000_000), uint32(1500), "up", "up", uint64(0), uint64(0), uint64(0), uint64(0),
			lag[ifindex]); err != nil {
			t.Fatalf("append interface: %v", err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send interfaces: %v", err)
	}
}

func topoNode(resp *store.TopologyResponse, id string) *store.TopologyNode {
	for i := range resp.Nodes {
		if resp.Nodes[i].ID == id {
			return &resp.Nodes[i]
		}
	}
	return nil
}

func topoEdgeIDs(resp *store.TopologyResponse) []string {
	ids := make([]string, 0, len(resp.Edges))
	for _, e := range resp.Edges {
		ids = append(ids, e.ID)
	}
	return ids
}

// TestQueryTopology_Empty covers the "no data yet" path that the UI's
// empty state depends on. Tables must be empty and the response well-
// formed (non-nil slices) so JSON encoding never emits null.
func TestQueryTopology_Empty(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	// Don't bother truncating — empty container is already clean.

	before := time.Now().UTC().Add(-time.Second)
	resp, err := store.QueryTopology(ctx, h.Conn)
	if err != nil {
		t.Fatalf("QueryTopology: %v", err)
	}
	if resp == nil {
		t.Fatal("nil response on empty topology")
	}
	if resp.Nodes == nil || len(resp.Nodes) != 0 {
		t.Errorf("want an empty, non-nil node list, got %#v", resp.Nodes)
	}
	if resp.Edges == nil || len(resp.Edges) != 0 {
		t.Errorf("want an empty, non-nil edge list, got %#v", resp.Edges)
	}
	at, err := time.Parse(time.RFC3339, resp.GeneratedAt)
	if err != nil || at.Before(before.Truncate(time.Second)) || at.After(time.Now().Add(time.Second)) {
		t.Errorf("generated_at = %q (%v), want the time of this call", resp.GeneratedAt, err)
	}
}

// TestQueryTopology_BothEndsOneEdge: when both ends of a link report
// each other, the API serves ONE edge, with both ifindexes. Neither
// device has walked interfaces here, so each far port is found from the
// port name the far device's own neighbour walk carries.
func TestQueryTopology_BothEndsOneEdge(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)

	now := time.Now().UTC()
	insertInventoryT(ctx, t, h.Conn, "192.0.2.1", "core-01", "switch")
	insertInventoryT(ctx, t, h.Conn, "192.0.2.2", "core-02", "switch")

	insertNeighbors(ctx, t, h.Conn, []neighborFixture{
		{
			LastSeen: now, LocalExporter: "192.0.2.1", LocalIfIndex: 11,
			LocalPortName: "Ethernet11", Proto: "lldp",
			RemoteChassisID: "00:00:5e:00:53:02", RemoteSysName: "core-02",
			RemotePortID: "Ethernet22", RemoteCaps: "bridge,router",
			RemoteManagement: "192.0.2.2",
		},
		{
			LastSeen: now, LocalExporter: "192.0.2.2", LocalIfIndex: 22,
			LocalPortName: "Ethernet22", Proto: "lldp",
			RemoteChassisID: "00:00:5e:00:53:01", RemoteSysName: "core-01",
			RemotePortID: "Ethernet11", RemoteCaps: "bridge,router",
			RemoteManagement: "192.0.2.1",
		},
	})

	resp, err := store.QueryTopology(ctx, h.Conn)
	if err != nil {
		t.Fatalf("QueryTopology: %v", err)
	}
	if len(resp.Nodes) != 2 {
		t.Errorf("want 2 nodes, got %d: %+v", len(resp.Nodes), resp.Nodes)
	}
	if len(resp.Edges) != 1 {
		t.Fatalf("want 1 edge for the one cable, got %v", topoEdgeIDs(resp))
	}
	e := resp.Edges[0]
	if e.ID != "192.0.2.1|11|192.0.2.2|22" || e.Source != "192.0.2.1" || e.Target != "192.0.2.2" {
		t.Errorf("edge = %+v, want the smaller address as source and both ifindexes in the id", e)
	}
	if e.SourceIfIndex != 11 || e.TargetIfIndex != 22 || e.SourcePort != "Ethernet11" || e.TargetPort != "Ethernet22" {
		t.Errorf("edge ports = %+v", e)
	}
	if !e.BothEnds || e.DiscoveryProto != "lldp" {
		t.Errorf("both_ends = %v proto = %q, want true and lldp", e.BothEnds, e.DiscoveryProto)
	}
	if n := topoNode(resp, "192.0.2.2"); n == nil || n.Label != "core-02" || len(n.Capabilities) != 2 {
		t.Errorf("node 192.0.2.2 = %+v, want its name and the capabilities its neighbour reports", n)
	}
}

// TestQueryTopology_InterfaceNamesAndParallelLinks reads the walked
// interfaces: a one-sided report is resolved by if_descr, and two
// cables between the same devices are two edges.
func TestQueryTopology_InterfaceNamesAndParallelLinks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)

	now := time.Now().UTC()
	insertInventoryT(ctx, t, h.Conn, "192.0.2.1", "core-01", "switch")
	insertInventoryT(ctx, t, h.Conn, "192.0.2.2", "core-02", "switch")
	insertTopoIfaces(ctx, t, h.Conn, "192.0.2.2", map[uint32]string{1: "Ethernet1", 2: "Ethernet2", 100: "Port-Channel1"},
		map[uint32]uint32{1: 100, 2: 100})

	// Only 192.0.2.1 reports; it has no walked interfaces of its own.
	nb := func(ifindex uint32, remotePort string) neighborFixture {
		return neighborFixture{
			LastSeen: now, LocalExporter: "192.0.2.1", LocalIfIndex: ifindex,
			Proto: "lldp", RemoteChassisID: "00:00:5e:00:53:02", RemoteSysName: "core-02",
			RemotePortID: remotePort, RemoteManagement: "192.0.2.2",
		}
	}
	insertNeighbors(ctx, t, h.Conn, []neighborFixture{nb(5, "Ethernet1"), nb(6, "ethernet2")})

	resp, err := store.QueryTopology(ctx, h.Conn)
	if err != nil {
		t.Fatalf("QueryTopology: %v", err)
	}
	got := topoEdgeIDs(resp)
	want := []string{"192.0.2.1|5|192.0.2.2|1", "192.0.2.1|6|192.0.2.2|2"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("edges = %v, want %v", got, want)
	}
	if e := resp.Edges[1]; e.SourcePort != "ifindex 6" || e.TargetPort != "Ethernet2" || e.BothEnds {
		t.Errorf("edge = %+v, want the walked name on the far port and one end reporting", e)
	}
}

// TestQueryTopology_DiscoveredOnly covers the case where a walked
// device reports a neighbor we don't actively monitor. The remote
// must show up as a Discovered=true node with a synthetic
// "chassis:..." ID, not collapse into nothing.
func TestQueryTopology_DiscoveredOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)

	now := time.Now().UTC()
	insertInventoryT(ctx, t, h.Conn, "192.0.2.1", "core-01", "switch")

	insertNeighbors(ctx, t, h.Conn, []neighborFixture{
		{
			LastSeen: now, LocalExporter: "192.0.2.1", LocalIfIndex: 5,
			LocalPortName: "Ethernet5", Proto: "cdp",
			RemoteChassisID: "unknown-ap-42", RemoteSysName: "unknown-ap-42",
			RemoteSysDesc: "an access point", RemotePortID: "Gi0/0",
			RemoteCaps: "wlan-ap",
		},
	})

	resp, err := store.QueryTopology(ctx, h.Conn)
	if err != nil {
		t.Fatalf("QueryTopology: %v", err)
	}
	if len(resp.Nodes) != 2 {
		t.Fatalf("want the device and its neighbour, got %+v", resp.Nodes)
	}
	ap := topoNode(resp, "chassis:unknown-ap-42")
	if ap == nil || !ap.Discovered || ap.Reachable || ap.SysDescr != "an access point" {
		t.Errorf("neighbour node = %+v, want a discovered-only chassis node", ap)
	}
	if dev := topoNode(resp, "192.0.2.1"); dev == nil || dev.Discovered {
		t.Errorf("device node = %+v, want a monitored device", dev)
	}
	if len(resp.Edges) != 1 {
		t.Fatalf("want 1 edge, got %v", topoEdgeIDs(resp))
	}
	if e := resp.Edges[0]; e.ID != "192.0.2.1|5|chassis:unknown-ap-42|0" || e.DiscoveryProto != "cdp" || e.TargetPort != "Gi0/0" {
		t.Errorf("edge = %+v", e)
	}
}

// TestQueryTopology_Reachability: reachable means heard from in the
// last 5 minutes, read from exporter_last_seen. A device heard from
// only through flows (never walked) is still a device node.
func TestQueryTopology_Reachability(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)

	now := time.Now().UTC()
	insertInventoryT(ctx, t, h.Conn, "192.0.2.1", "core-01", "switch")
	insertInventoryT(ctx, t, h.Conn, "192.0.2.2", "core-02", "switch")
	insertInventoryT(ctx, t, h.Conn, "192.0.2.4", "core-04", "switch")
	insertSeenT(ctx, t, h.Conn, "192.0.2.1", now.Add(-time.Minute))
	insertSeenT(ctx, t, h.Conn, "192.0.2.2", now.Add(-30*time.Minute))
	insertSeenT(ctx, t, h.Conn, "192.0.2.3", now.Add(-time.Minute)) // flows only, never walked

	insertNeighbors(ctx, t, h.Conn, []neighborFixture{
		{
			LastSeen: now, LocalExporter: "192.0.2.1", LocalIfIndex: 1,
			Proto: "lldp", RemoteChassisID: "00:00:5e:00:53:03",
			RemoteSysName: "edge-03", RemotePortID: "Ethernet1",
			RemoteManagement: "192.0.2.3",
		},
	})

	resp, err := store.QueryTopology(ctx, h.Conn)
	if err != nil {
		t.Fatalf("QueryTopology: %v", err)
	}
	for id, want := range map[string]bool{"192.0.2.1": true, "192.0.2.2": false, "192.0.2.3": true, "192.0.2.4": false} {
		n := topoNode(resp, id)
		if n == nil {
			t.Errorf("no node %s in %+v", id, resp.Nodes)
			continue
		}
		if n.Reachable != want || n.Discovered {
			t.Errorf("node %s reachable = %v discovered = %v, want %v and a device", id, n.Reachable, n.Discovered, want)
		}
		if (n.LastSeen == "") != (id == "192.0.2.4") {
			t.Errorf("node %s last_seen = %q", id, n.LastSeen)
		}
	}
	if got := topoEdgeIDs(resp); len(got) != 1 || got[0] != "192.0.2.1|1|192.0.2.3|0" {
		t.Errorf("edges = %v, want the neighbour resolved to the flow-only device", got)
	}
}

// TestQueryTopology_SysLocation covers the join propagation of
// sys_location. Every walked device's sys_location must surface on its
// TopologyNode; discovered-only nodes must carry an empty string (no
// inventory row to source it from).
func TestQueryTopology_SysLocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)

	const site = "Site A / Rack 1"
	now := time.Now().UTC()
	insertInventoryAtT(ctx, t, h.Conn, "192.0.2.1", "core-01", "switch", site)
	insertInventoryAtT(ctx, t, h.Conn, "192.0.2.2", "core-02", "switch", site)

	insertNeighbors(ctx, t, h.Conn, []neighborFixture{
		{
			LastSeen: now, LocalExporter: "192.0.2.1", LocalIfIndex: 1,
			LocalPortName: "Ethernet1", Proto: "lldp",
			RemoteChassisID: "00:00:5e:00:53:02", RemoteSysName: "core-02",
			RemotePortID: "Ethernet1", RemoteManagement: "192.0.2.2",
		},
		// Discovered-only neighbor — verify its SysLocation is empty.
		{
			LastSeen: now, LocalExporter: "192.0.2.1", LocalIfIndex: 5,
			LocalPortName: "Ethernet5", Proto: "cdp",
			RemoteChassisID: "unknown-ap-99", RemoteSysName: "unknown-ap-99",
			RemoteSysDesc: "an access point", RemotePortID: "Gi0/0",
		},
	})

	resp, err := store.QueryTopology(ctx, h.Conn)
	if err != nil {
		t.Fatalf("QueryTopology: %v", err)
	}
	if len(resp.Nodes) != 3 {
		t.Fatalf("nodes = %+v, want three", resp.Nodes)
	}
	for _, n := range resp.Nodes {
		switch {
		case n.ID == "192.0.2.1" || n.ID == "192.0.2.2":
			if n.SysLocation != site {
				t.Errorf("node %s sys_location = %q, want %q", n.ID, n.SysLocation, site)
			}
		case n.Discovered:
			if n.SysLocation != "" {
				t.Errorf("discovered node %s sys_location = %q, want empty", n.ID, n.SysLocation)
			}
		}
	}
}

// TestQueryTopology_HiddenSenderIsNotADevice: an ignored sender is not
// a node, its own neighbour walk draws nothing, and a device that sees
// it on a port shows it as a not-monitored chassis node, not as the
// device it would otherwise resolve to.
func TestQueryTopology_HiddenSenderIsNotADevice(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)

	now := time.Now().UTC()
	const hidden = "192.0.2.9"
	insertInventoryT(ctx, t, h.Conn, "192.0.2.1", "core-01", "switch")
	insertInventoryT(ctx, t, h.Conn, hidden, "lab-09", "switch")
	insertSeenT(ctx, t, h.Conn, hidden, now)
	insertTopoIfaces(ctx, t, h.Conn, hidden, map[uint32]string{1: "Ethernet1"}, nil)
	decide(ctx, t, h.Conn, store.DecisionIgnored, now, hidden)

	insertNeighbors(ctx, t, h.Conn, []neighborFixture{
		{
			LastSeen: now, LocalExporter: "192.0.2.1", LocalIfIndex: 3,
			LocalPortName: "Ethernet3", Proto: "lldp",
			RemoteChassisID: "00:00:5e:00:53:09", RemoteSysName: "lab-09",
			RemotePortID: "Ethernet1", RemoteManagement: hidden,
		},
		// The hidden sender's own walk: it sees core-01 and a printer.
		{
			LastSeen: now, LocalExporter: hidden, LocalIfIndex: 1,
			LocalPortName: "Ethernet1", Proto: "lldp",
			RemoteChassisID: "00:00:5e:00:53:01", RemoteSysName: "core-01",
			RemotePortID: "Ethernet3", RemoteManagement: "192.0.2.1",
		},
		{
			LastSeen: now, LocalExporter: hidden, LocalIfIndex: 2,
			LocalPortName: "Ethernet2", Proto: "lldp",
			RemoteChassisID: "00:00:5e:00:53:77", RemoteSysName: "printer",
			RemotePortID: "eth0",
		},
	})

	resp, err := store.QueryTopology(ctx, h.Conn)
	if err != nil {
		t.Fatalf("QueryTopology: %v", err)
	}
	if n := topoNode(resp, hidden); n != nil {
		t.Errorf("hidden sender is a node: %+v", n)
	}
	if n := topoNode(resp, "chassis:00:00:5e:00:53:77"); n != nil {
		t.Errorf("a neighbour only the hidden sender sees is a node: %+v", n)
	}
	ch := topoNode(resp, "chassis:00:00:5e:00:53:09")
	if ch == nil || !ch.Discovered || ch.Reachable || ch.LastSeen != "" {
		t.Errorf("node for the hidden sender's chassis = %+v, want discovered-only with no liveness", ch)
	}
	if got := topoEdgeIDs(resp); len(got) != 1 || got[0] != "192.0.2.1|3|chassis:00:00:5e:00:53:09|0" {
		t.Errorf("edges = %v, want only core-01's link to the chassis node", got)
	}
	if len(resp.Nodes) != 2 {
		t.Errorf("nodes = %+v, want core-01 and the chassis node", resp.Nodes)
	}
}

// TestQueryTopology_NewestWalkOnly: a neighbour the device's newest
// walk no longer reports is not an edge, although its row is kept for
// 30 days.
func TestQueryTopology_NewestWalkOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)

	now := time.Now().UTC().Truncate(time.Millisecond)
	earlier := now.Add(-10 * time.Minute)
	insertInventoryT(ctx, t, h.Conn, "192.0.2.1", "core-01", "switch")
	nb := func(at time.Time, ifindex uint32, chassis string) neighborFixture {
		return neighborFixture{
			LastSeen: at, LocalExporter: "192.0.2.1", LocalIfIndex: ifindex,
			LocalPortName: "Ethernet", Proto: "lldp",
			RemoteChassisID: chassis, RemoteSysName: chassis, RemotePortID: "eth0",
		}
	}
	// The earlier walk saw two neighbours; the newest sees one of them.
	insertNeighbors(ctx, t, h.Conn, []neighborFixture{nb(earlier, 1, "stays"), nb(earlier, 2, "unplugged")})
	insertNeighbors(ctx, t, h.Conn, []neighborFixture{nb(now, 1, "stays")})
	// Another device's only walk is older than both: it still counts,
	// because newest is judged per device.
	insertNeighbors(ctx, t, h.Conn, []neighborFixture{{
		LastSeen: earlier.Add(-time.Hour), LocalExporter: "192.0.2.2", LocalIfIndex: 1,
		LocalPortName: "Ethernet1", Proto: "lldp",
		RemoteChassisID: "other", RemoteSysName: "other", RemotePortID: "eth0",
	}})

	resp, err := store.QueryTopology(ctx, h.Conn)
	if err != nil {
		t.Fatalf("QueryTopology: %v", err)
	}
	got := topoEdgeIDs(resp)
	if len(got) != 2 || got[0] != "192.0.2.1|1|chassis:stays|0" || got[1] != "192.0.2.2|1|chassis:other|0" {
		t.Errorf("edges = %v, want the link still reported and the other device's link", got)
	}
	if n := topoNode(resp, "chassis:unplugged"); n != nil {
		t.Errorf("unplugged neighbour is still a node: %+v", n)
	}
}
