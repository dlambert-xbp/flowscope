package store

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Fixture devices. Each has Ethernet1..Ethernet4 as ifindex 1..4 unless
// a test says otherwise.
const (
	topoA = "192.0.2.1"
	topoB = "192.0.2.2"
	topoC = "192.0.2.3"
	topoD = "192.0.2.4"
)

var topoNow = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// topoFixture collects the inputs of buildTopology.
type topoFixture struct {
	rows    []lldpRow
	devices map[string]devInfo
	ifaces  []ifaceRow
	seen    map[string]time.Time
}

func newTopoFixture(devices ...string) *topoFixture {
	f := &topoFixture{devices: map[string]devInfo{}, seen: map[string]time.Time{}}
	for _, d := range devices {
		f.device(d)
	}
	return f
}

// device adds a walked device named after the last part of its address
// ("sw1" for 192.0.2.1) with four Ethernet ports.
func (f *topoFixture) device(ip string) {
	f.devices[ip] = devInfo{sysName: "sw" + ip[strings.LastIndex(ip, ".")+1:]}
	for i := uint32(1); i <= 4; i++ {
		f.ifaces = append(f.ifaces, ifaceRow{exporter: ip, ifIndex: i, descr: fmt.Sprintf("Ethernet%d", i)})
	}
}

// says adds one neighbour row: local saw remote (by management address)
// on its port localIf, and the remote called its own port remotePort.
func (f *topoFixture) says(local string, localIf uint32, remote, remotePort string) {
	f.rows = append(f.rows, lldpRow{
		localExporter: local,
		localIfIndex:  localIf,
		localPortName: fmt.Sprintf("Ethernet%d", localIf),
		proto:         "lldp",
		chassisID:     "mac-" + remote,
		remotePortID:  remotePort,
		remoteMgmt:    remote,
		lastSeen:      topoNow,
	})
}

// link adds a cable both ends report.
func (f *topoFixture) link(a string, aIf uint32, b string, bIf uint32) {
	f.says(a, aIf, b, fmt.Sprintf("Ethernet%d", bIf))
	f.says(b, bIf, a, fmt.Sprintf("Ethernet%d", aIf))
}

func (f *topoFixture) build() *TopologySnapshot {
	return buildTopology(f.rows, f.devices, f.ifaces, f.seen, topoNow)
}

func edgeIDs(s *TopologySnapshot) []string {
	out := []string{}
	for _, e := range s.Response.Edges {
		out = append(out, e.ID)
	}
	return out
}

func TestBuildTopology_BothEndsMergeIntoOneEdge(t *testing.T) {
	f := newTopoFixture(topoA, topoB)
	f.link(topoA, 2, topoB, 1)
	snap := f.build()
	if len(snap.Response.Edges) != 1 {
		t.Fatalf("edges = %v, want one", edgeIDs(snap))
	}
	e := snap.Response.Edges[0]
	want := TopologyEdge{
		ID: "192.0.2.1|2|192.0.2.2|1", Source: topoA, Target: topoB,
		SourcePort: "Ethernet2", TargetPort: "Ethernet1",
		SourceIfIndex: 2, TargetIfIndex: 1, BothEnds: true,
		DiscoveryProto: "lldp", LastSeen: "2026-01-02T03:04:05Z",
	}
	if e != want {
		t.Errorf("edge = %+v\nwant   %+v", e, want)
	}
	if snap.Response.GeneratedAt != "2026-01-02T03:04:05Z" {
		t.Errorf("generated_at = %q", snap.Response.GeneratedAt)
	}
	if len(snap.Response.Nodes) != 2 || snap.Response.Nodes[0].Label != "sw1" || snap.Response.Nodes[0].Discovered {
		t.Errorf("nodes = %+v", snap.Response.Nodes)
	}
}

func TestBuildTopology_ParallelLinksStaySeparate(t *testing.T) {
	f := newTopoFixture(topoA, topoB)
	f.link(topoA, 1, topoB, 1)
	f.link(topoA, 2, topoB, 2)
	got := edgeIDs(f.build())
	want := []string{"192.0.2.1|1|192.0.2.2|1", "192.0.2.1|2|192.0.2.2|2"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("edges = %v, want %v", got, want)
	}
}

func TestBuildTopology_OneSidedReportResolvedByName(t *testing.T) {
	f := newTopoFixture(topoA, topoB)
	// Only A reports; B's port is found by its if_descr, whatever the
	// case or padding of the advertised port ID.
	f.says(topoA, 2, topoB, " ethernet3 ")
	snap := f.build()
	if len(snap.Response.Edges) != 1 {
		t.Fatalf("edges = %v", edgeIDs(snap))
	}
	e := snap.Response.Edges[0]
	if e.TargetIfIndex != 3 || e.TargetPort != "Ethernet3" || e.BothEnds {
		t.Errorf("edge = %+v, want target ifindex 3, port Ethernet3, one end", e)
	}
}

func TestBuildTopology_PortNameFromNeighbourWalkResolves(t *testing.T) {
	// B has no walked interfaces, but its own neighbour walk names its
	// port 7 "Uplink7"; that is enough to resolve A's report.
	f := newTopoFixture(topoA)
	f.devices[topoB] = devInfo{sysName: "sw2"}
	f.rows = append(f.rows, lldpRow{
		localExporter: topoB, localIfIndex: 7, localPortName: "Uplink7", proto: "lldp",
		chassisID: "mac-a", remotePortID: "Ethernet2", remoteMgmt: topoA, lastSeen: topoNow,
	})
	f.says(topoA, 2, topoB, "Uplink7")
	got := edgeIDs(f.build())
	if want := []string{"192.0.2.1|2|192.0.2.2|7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("edges = %v, want %v", got, want)
	}
}

func TestBuildTopology_UnresolvablePortIDGivesIfIndexZero(t *testing.T) {
	f := newTopoFixture(topoA, topoB)
	f.says(topoA, 2, topoB, "aa:bb:cc:00:00:07")
	snap := f.build()
	if len(snap.Response.Edges) != 1 {
		t.Fatalf("edges = %v", edgeIDs(snap))
	}
	e := snap.Response.Edges[0]
	if e.ID != "192.0.2.1|2|192.0.2.2|0" || e.TargetIfIndex != 0 || e.TargetPort != "aa:bb:cc:00:00:07" {
		t.Errorf("edge = %+v, want far ifindex 0 and the raw port ID", e)
	}
}

func TestBuildTopology_AmbiguousPortNameIsNotResolved(t *testing.T) {
	f := newTopoFixture(topoA, topoB)
	f.ifaces = append(f.ifaces, ifaceRow{exporter: topoB, ifIndex: 9, descr: "Ethernet1"})
	f.says(topoA, 2, topoB, "Ethernet1")
	if got := edgeIDs(f.build()); !reflect.DeepEqual(got, []string{"192.0.2.1|2|192.0.2.2|0"}) {
		t.Errorf("edges = %v, want the far port unknown", got)
	}
}

func TestBuildTopology_HalfEdgeDroppedWhenFullEdgeExists(t *testing.T) {
	f := newTopoFixture(topoA, topoB)
	// B's report resolves A's port; A's report carries a port ID that
	// matches nothing on B. It is the same cable.
	f.says(topoB, 1, topoA, "Ethernet2")
	f.says(topoA, 2, topoB, "port-1-of-b")
	snap := f.build()
	if got := edgeIDs(snap); !reflect.DeepEqual(got, []string{"192.0.2.1|2|192.0.2.2|1"}) {
		t.Fatalf("edges = %v, want only the full edge", got)
	}
	if !snap.Response.Edges[0].BothEnds {
		t.Error("both_ends = false, want true: each end reported the link")
	}
}

func TestBuildTopology_TwoUnresolvedHalvesAreOneCable(t *testing.T) {
	f := newTopoFixture(topoA, topoB)
	f.says(topoA, 2, topoB, "mac-of-b-port")
	f.says(topoB, 1, topoA, "mac-of-a-port")
	snap := f.build()
	if got := edgeIDs(snap); !reflect.DeepEqual(got, []string{"192.0.2.1|2|192.0.2.2|1"}) {
		t.Fatalf("edges = %v, want the two halves joined", got)
	}
	if e := snap.Response.Edges[0]; !e.BothEnds || e.SourcePort != "Ethernet2" || e.TargetPort != "Ethernet1" {
		t.Errorf("edge = %+v", e)
	}

	// Two a side: no telling which goes with which, so nothing is joined.
	f.says(topoA, 3, topoB, "another-mac")
	f.says(topoB, 4, topoA, "yet-another")
	if got := edgeIDs(f.build()); len(got) != 4 {
		t.Errorf("edges = %v, want the four halves kept apart", got)
	}
}

func TestBuildTopology_LLDPAndCDPSamePairKeepsLLDP(t *testing.T) {
	f := newTopoFixture(topoA, topoB)
	f.says(topoA, 2, topoB, "Ethernet1")
	cdp := f.rows[0]
	cdp.proto = "cdp"
	cdp.chassisID = "sw2.example.com"
	f.rows = []lldpRow{cdp, f.rows[0]}
	snap := f.build()
	if len(snap.Response.Edges) != 1 || snap.Response.Edges[0].DiscoveryProto != "lldp" {
		t.Errorf("edges = %+v, want one lldp edge", snap.Response.Edges)
	}

	f.rows = []lldpRow{cdp}
	if e := f.build().Response.Edges; len(e) != 1 || e[0].DiscoveryProto != "cdp" {
		t.Errorf("cdp alone: edges = %+v", e)
	}
}

func TestBuildTopology_RemoteThatIsNotADeviceIsAChassisNode(t *testing.T) {
	// 192.0.2.9 is hidden, so the loader left it out of devices and
	// seen. A still sees it on a port: it is drawn, but not as a device.
	f := newTopoFixture(topoA)
	f.rows = append(f.rows, lldpRow{
		localExporter: topoA, localIfIndex: 3, localPortName: "Ethernet3", proto: "lldp",
		chassisID: "00:00:5e:00:53:09", remoteSysName: "hidden-sw", remoteSysDesc: "a switch",
		remotePortID: "Ethernet1", remoteCaps: "router, bridge", remoteMgmt: "192.0.2.9", lastSeen: topoNow,
	})
	snap := f.build()
	if len(snap.Response.Nodes) != 2 {
		t.Fatalf("nodes = %+v", snap.Response.Nodes)
	}
	n := snap.Response.Nodes[1]
	want := TopologyNode{
		ID: "chassis:00:00:5e:00:53:09", Label: "hidden-sw", Address: "192.0.2.9", SysDescr: "a switch",
		Capabilities: []string{"bridge", "router"}, Discovered: true,
	}
	if !reflect.DeepEqual(n, want) {
		t.Errorf("node = %+v\nwant   %+v", n, want)
	}
	if got := edgeIDs(snap); !reflect.DeepEqual(got, []string{"192.0.2.1|3|chassis:00:00:5e:00:53:09|0"}) {
		t.Errorf("edges = %v", got)
	}
}

func TestBuildTopology_ResolvesBySysNameAndSkipsSharedNames(t *testing.T) {
	f := newTopoFixture(topoA, topoB, topoC)
	row := lldpRow{
		localExporter: topoA, localIfIndex: 1, localPortName: "Ethernet1", proto: "lldp",
		chassisID: "mac-x", remoteSysName: "SW2", remotePortID: "Ethernet1", lastSeen: topoNow,
	}
	f.rows = []lldpRow{row}
	if got := edgeIDs(f.build()); !reflect.DeepEqual(got, []string{"192.0.2.1|1|192.0.2.2|1"}) {
		t.Errorf("by name: edges = %v", got)
	}
	// Two devices called sw2: the name identifies neither.
	f.devices[topoC] = devInfo{sysName: "sw2"}
	if got := edgeIDs(f.build()); !reflect.DeepEqual(got, []string{"192.0.2.1|1|chassis:mac-x|0"}) {
		t.Errorf("shared name: edges = %v", got)
	}
}

func TestBuildTopology_HeardFromSenderIsADeviceAndReachability(t *testing.T) {
	// 192.0.2.7 sends flows but SNMP never walked it. It is a device,
	// so a neighbour advertising its address resolves to it.
	f := newTopoFixture(topoA)
	f.seen[topoA] = topoNow.Add(-10 * time.Minute)
	f.seen["192.0.2.7"] = topoNow.Add(-time.Minute)
	f.says(topoA, 1, "192.0.2.7", "Ethernet1")
	snap := f.build()
	if got := edgeIDs(snap); !reflect.DeepEqual(got, []string{"192.0.2.1|1|192.0.2.7|0"}) {
		t.Fatalf("edges = %v", got)
	}
	a, b := snap.Response.Nodes[0], snap.Response.Nodes[1]
	if a.Reachable || a.LastSeen != "2026-01-02T02:54:05Z" {
		t.Errorf("A = %+v, want unreachable (heard 10 minutes ago)", a)
	}
	if !b.Reachable || b.Discovered || b.Label != "192.0.2.7" {
		t.Errorf("192.0.2.7 = %+v, want a reachable device labelled by address", b)
	}
}

func TestBuildTopology_SelfLinkIsNotAnEdge(t *testing.T) {
	f := newTopoFixture(topoA)
	f.says(topoA, 1, topoA, "Ethernet2")
	if got := edgeIDs(f.build()); len(got) != 0 {
		t.Errorf("edges = %v, want none", got)
	}
}

func TestBuildTopology_DeterministicOrder(t *testing.T) {
	f := newTopoFixture(topoA, topoB, topoC)
	f.link(topoB, 2, topoC, 1)
	f.link(topoA, 2, topoB, 1)
	f.link(topoA, 3, topoC, 2)
	f.says(topoC, 4, "198.51.100.50", "eth0")
	first, err := json.Marshal(f.build().Response)
	if err != nil {
		t.Fatal(err)
	}
	// The same rows the other way round give the same bytes.
	for i, j := 0, len(f.rows)-1; i < j; i, j = i+1, j-1 {
		f.rows[i], f.rows[j] = f.rows[j], f.rows[i]
	}
	for i := 0; i < 20; i++ {
		again, _ := json.Marshal(f.build().Response)
		if string(again) != string(first) {
			t.Fatalf("run %d differs:\n%s\n%s", i, first, again)
		}
	}
	got := edgeIDs(f.build())
	want := []string{
		"192.0.2.1|2|192.0.2.2|1",
		"192.0.2.1|3|192.0.2.3|2",
		"192.0.2.2|2|192.0.2.3|1",
		"192.0.2.3|4|chassis:mac-198.51.100.50|0",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("edges = %v\nwant    %v", got, want)
	}
}

func TestBuildTopology_EmptyInputGivesEmptyArrays(t *testing.T) {
	snap := buildTopology(nil, nil, nil, nil, topoNow)
	raw, err := json.Marshal(snap.Response)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"nodes":[],"edges":[],"generated_at":"2026-01-02T03:04:05Z"}`; string(raw) != want {
		t.Errorf("json = %s, want %s", raw, want)
	}
}
