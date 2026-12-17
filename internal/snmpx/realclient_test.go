package snmpx

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/gosnmp/gosnmp"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

// bgpPeerRows returns BGP4-MIB bgpPeerTable rows for one peer.
func bgpPeerRows(peer string, remoteAS int) []gosnmp.SnmpPDU {
	return []gosnmp.SnmpPDU{
		pduInt(OIDBgpPeerState+"."+peer, 6),
		pduInt(OIDBgpPeerAdminStatus+"."+peer, 2),
		pduInt(OIDBgpPeerRemoteAS+"."+peer, remoteAS),
		pduUint(OIDBgpPeerFsmEstablishedTime+"."+peer, gosnmp.Counter32, 3600),
		pduUint(OIDBgpPeerInUpdateElapsedTime+"."+peer, gosnmp.Counter32, 10),
	}
}

// vrfRow is an aristaVrfTable row naming vrf.
func vrfRow(vrf string) gosnmp.SnmpPDU {
	idx := fmt.Sprint(len(vrf))
	for _, c := range []byte(vrf) {
		idx += fmt.Sprintf(".%d", c)
	}
	return pduBytes(OIDAristaVrfRoutingStatus+"."+idx, []byte{0x80})
}

// aristaPeerRows returns ARISTA-BGP4V2-MIB rows for an IPv4 peer in a
// numbered routing instance.
func aristaPeerRows(instance int, peer, descr string) []gosnmp.SnmpPDU {
	idx := fmt.Sprintf("%d.1.4.%s", instance, peer)
	return []gosnmp.SnmpPDU{
		pduInt(OIDAristaBgp4V2PeerState+"."+idx, 6),
		pduInt(OIDAristaBgp4V2PeerAdminStatus+"."+idx, 2),
		pduUint(OIDAristaBgp4V2PeerRemoteAs+"."+idx, gosnmp.Gauge32, 4200000001),
		pduUint(OIDAristaBgp4V2PeerLocalAs+"."+idx, gosnmp.Gauge32, 65000),
		pduStr(OIDAristaBgp4V2PeerDescription+"."+idx, descr),
		pduUint(OIDAristaBgp4V2PeerFsmEstTime+"."+idx, gosnmp.Gauge32, 3600),
		pduUint(OIDAristaBgp4V2PeerInUpdElapsed+"."+idx, gosnmp.Gauge32, 5),
	}
}

func mibOf(parts ...[]gosnmp.SnmpPDU) []gosnmp.SnmpPDU {
	var out []gosnmp.SnmpPDU
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// peerKeys renders peers as "vrf/addr/source" for comparison.
func peerKeys(peers []BGPPeer) []string {
	var out []string
	for _, p := range peers {
		out = append(out, p.VRF+"/"+p.PeerAddr+"/"+p.Source)
	}
	sort.Strings(out)
	return out
}

// TestWalkBGPWalksDefaultVRFAlongsideNamedOnes: aristaVrfTable lists only
// the named VRFs, so the default VRF's peers come from the default walk,
// which must run even when discovery finds VRFs. A VRF whose walk fails
// is named in the error and the other peers are still returned.
func TestWalkBGPWalksDefaultVRFAlongsideNamedOnes(t *testing.T) {
	localAS := []gosnmp.SnmpPDU{pduInt(OIDBgpPeerLocalAS+".0", 65000)}
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{
		"public":      mibOf(localAS, bgpPeerRows("10.0.0.1", 65001), []gosnmp.SnmpPDU{vrfRow("blue"), vrfRow("red")}),
		"public@blue": mibOf(localAS, bgpPeerRows("10.1.0.1", 65101)),
		// No "public@red": the agent never answers that context.
	})

	peers, err := NewClient(agent.config("public", lossTimeout)).WalkBGP(context.Background(), agentAddr)
	if err == nil || !strings.Contains(err.Error(), "vrf red") {
		t.Errorf("err = %v; want the red VRF's failure", err)
	}
	if strings.Contains(fmt.Sprint(err), "vrf blue") || strings.Contains(fmt.Sprint(err), "default vrf") {
		t.Errorf("err = %v; only the red VRF failed", err)
	}
	want := []string{"blue/10.1.0.1/bgp4-vrf", "default/10.0.0.1/bgp4"}
	if got := peerKeys(peers); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("peers = %v, want %v", got, want)
	}
	for _, p := range peers {
		if p.State != "established" || p.LocalASN != 65000 || p.Exporter != agentAddr {
			t.Errorf("peer %+v: want established, local AS 65000, exporter %s", p, agentAddr)
		}
	}
}

// TestWalkBGPDropsNumberedAristaInstancesOnceVRFsAreNamed: ARISTA-BGP4V2
// numbers routing instances; once the VRFs are walked by name, its
// non-default instances would repeat those peers as "vrf-N".
func TestWalkBGPDropsNumberedAristaInstancesOnceVRFsAreNamed(t *testing.T) {
	localAS := []gosnmp.SnmpPDU{pduInt(OIDBgpPeerLocalAS+".0", 65000)}
	arista := mibOf(aristaPeerRows(1, "10.0.0.2", "core"), aristaPeerRows(2, "10.1.0.2", "same peer as in blue"))

	t.Run("VRFs discovered", func(t *testing.T) {
		agent := startAgent(t, map[string][]gosnmp.SnmpPDU{
			"public":      mibOf(localAS, arista, []gosnmp.SnmpPDU{vrfRow("blue")}),
			"public@blue": mibOf(localAS, bgpPeerRows("10.1.0.2", 65101)),
		})
		peers, err := NewClient(agent.config("public", lossTimeout)).WalkBGP(context.Background(), agentAddr)
		if err != nil {
			t.Fatalf("WalkBGP: %v", err)
		}
		want := []string{"blue/10.1.0.2/bgp4-vrf", "default/10.0.0.2/aristabgp"}
		if got := peerKeys(peers); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("peers = %v, want %v", got, want)
		}
		for _, p := range peers {
			if p.Source == "aristabgp" && (p.PeerDescription != "core" || p.PeerASN != 4200000001) {
				t.Errorf("arista peer = %+v; want its description and 32-bit ASN", p)
			}
		}
	})

	// The walk is tried again next pass; "vrf-N" rows written now would
	// stand as peers of their own beside the named ones written then.
	t.Run("VRF discovery fails", func(t *testing.T) {
		agent := startAgent(t, map[string][]gosnmp.SnmpPDU{
			"public":      mibOf(localAS, arista, []gosnmp.SnmpPDU{vrfRow("blue")}),
			"public@blue": mibOf(localAS, bgpPeerRows("10.1.0.2", 65101)),
		})
		agent.set(func(a *fakeAgent) {
			a.lose = func(oid string) bool { return strings.HasPrefix(oid, "."+OIDAristaVrfRoutingStatus) }
		})
		peers, err := NewClient(agent.config("public", lossTimeout)).WalkBGP(context.Background(), agentAddr)
		if err == nil || !strings.Contains(err.Error(), "vrf discovery") {
			t.Errorf("err = %v; want the discovery failure", err)
		}
		want := []string{"default/10.0.0.2/aristabgp"}
		if got := peerKeys(peers); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("peers = %v, want %v", got, want)
		}
	})

	t.Run("no VRFs discovered", func(t *testing.T) {
		agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": mibOf(localAS, arista)})
		peers, err := NewClient(agent.config("public", lossTimeout)).WalkBGP(context.Background(), agentAddr)
		if err != nil {
			t.Fatalf("WalkBGP: %v", err)
		}
		// Without VRF names the numbered instance is the only record of
		// that peer, so it stays.
		want := []string{"default/10.0.0.2/aristabgp", "vrf-2/10.1.0.2/aristabgp"}
		if got := peerKeys(peers); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("peers = %v, want %v", got, want)
		}
	})
}

func lldpMIB() []gosnmp.SnmpPDU {
	const idx = "0.5.1" // timeMark.localPort.remIndex
	return []gosnmp.SnmpPDU{
		pduInt(OIDLldpRemChassisIdSubtype+"."+idx, 4),
		pduBytes(OIDLldpRemChassisID+"."+idx, []byte{0x00, 0x1c, 0x73, 0xaa, 0xbb, 0xcc}),
		pduInt(OIDLldpRemPortIDSubtype+"."+idx, 5),
		pduStr(OIDLldpRemPortID+"."+idx, "Ethernet1"),
		pduStr(OIDLldpRemPortDesc+"."+idx, "to fake-sw01"),
		pduStr(OIDLldpRemSysName+"."+idx, "peer-sw"),
		pduStr(OIDLldpRemSysDesc+"."+idx, "Arista Networks EOS"),
		pduBytes(OIDLldpRemSysCapEnabled+"."+idx, []byte{0x28, 0x00}),
		pduInt(OIDLldpRemManAddrIfSubtype+"."+idx+".1.4.10.0.0.9", 2),
	}
}

func TestWalkNeighbors(t *testing.T) {
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": lldpMIB()})
	got, err := NewClient(agent.config("public", lossTimeout)).WalkNeighbors(context.Background(), agentAddr, map[uint32]string{5: "Ethernet5"})
	if err != nil {
		t.Fatalf("WalkNeighbors: %v", err)
	}
	want := []Neighbor{{
		DiscoveryProto:       "lldp",
		LocalIfIndex:         5,
		LocalPortName:        "Ethernet5",
		RemoteChassisID:      "00:1c:73:aa:bb:cc",
		RemoteSysName:        "peer-sw",
		RemoteSysDesc:        "Arista Networks EOS",
		RemotePortID:         "Ethernet1",
		RemoteCapabilities:   "bridge,router",
		RemoteManagementAddr: "10.0.0.9",
	}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("neighbors = %+v\nwant %+v", got, want)
	}
}

// TestWalkNeighborsFailsWhenATableCannotFinish: neighbor rows missing
// the columns after a failed one would replace complete rows, so a walk
// that cannot finish returns an error and no neighbors.
func TestWalkNeighborsFailsWhenATableCannotFinish(t *testing.T) {
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": lldpMIB()})
	agent.set(func(a *fakeAgent) { a.answerFirst = 2 })
	got, err := NewClient(agent.config("public", lossTimeout)).WalkNeighbors(context.Background(), agentAddr, nil)
	if err == nil || !strings.Contains(err.Error(), "lldp: lldpRemPortIdSubtype") {
		t.Errorf("err = %v; want the LLDP column that failed", err)
	}
	if got != nil {
		t.Errorf("neighbors = %+v; want none", got)
	}
}

// lldpRow is one neighbor on local port number port.
func lldpRow(port int, chassisLast byte) []gosnmp.SnmpPDU {
	idx := fmt.Sprintf("0.%d.1", port)
	return []gosnmp.SnmpPDU{
		pduInt(OIDLldpRemChassisIdSubtype+"."+idx, 4),
		pduBytes(OIDLldpRemChassisID+"."+idx, []byte{0x02, 0x00, 0x00, 0x00, 0x00, chassisLast}),
		pduInt(OIDLldpRemPortIDSubtype+"."+idx, 5),
		pduStr(OIDLldpRemPortID+"."+idx, "Ethernet1"),
		pduStr(OIDLldpRemSysName+"."+idx, fmt.Sprintf("peer-%d", port)),
	}
}

// sortedMIB puts rows from several tables in OID order, as an agent
// serves them.
func sortedMIB(parts ...[]gosnmp.SnmpPDU) []gosnmp.SnmpPDU {
	out := mibOf(parts...)
	sort.Slice(out, func(i, j int) bool { return oidLess(out[i].Name, out[j].Name) })
	return out
}

func oidLess(a, b string) bool {
	as, bs := strings.Split(strings.TrimPrefix(a, "."), "."), strings.Split(strings.TrimPrefix(b, "."), ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		x, _ := strconv.Atoi(as[i])
		y, _ := strconv.Atoi(bs[i])
		if x != y {
			return x < y
		}
	}
	return len(as) < len(bs)
}

func localPorts(got []Neighbor) string {
	parts := make([]string, 0, len(got))
	for _, n := range got {
		parts = append(parts, fmt.Sprintf("%s=%d/%s", n.RemoteSysName, n.LocalIfIndex, n.LocalPortName))
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

// A switch with slot/port numbering gives LLDP port numbers that are
// not ifIndexes (Ethernet33/1 is port 133, ifIndex 33001). The neighbor
// row must carry the ifIndex flows and the interface table use.
func TestWalkNeighborsResolvesLocalPortNumbersToIfIndexes(t *testing.T) {
	ifTable := map[uint32]string{
		5:     "Ethernet5",
		7:     "Ethernet7",
		33001: "Ethernet33/1",
		34001: "Ethernet34/1",
		50:    "Twin",
		51:    "Twin",
		133:   "Ethernet2/5", // an interface that happens to have the port number as its ifIndex
	}
	mib := sortedMIB(
		lldpRow(5, 1), lldpRow(133, 2), lldpRow(137, 3), lldpRow(60, 4), lldpRow(61, 5), lldpRow(7, 6),
		[]gosnmp.SnmpPDU{
			// Port 5 is ifIndex 5 and says so.
			pduStr(OIDLldpLocPortID+".5", "Ethernet5"),
			// Port 133 is Ethernet33/1, not the interface with ifIndex 133.
			pduStr(OIDLldpLocPortID+".133", "Ethernet33/1"),
			// Port 137's ID is a MAC address; its description names it.
			pduBytes(OIDLldpLocPortID+".137", []byte{0x02, 0x00, 0x00, 0x00, 0x01, 0x37}),
			pduStr(OIDLldpLocPortDesc+".137", "Ethernet34/1"),
			// Port 60 names two interfaces, port 61 none: both are left.
			pduStr(OIDLldpLocPortID+".60", "Twin"),
			pduStr(OIDLldpLocPortID+".61", "Management9"),
			pduStr(OIDLldpLocPortDesc+".61", "uplink to core"),
			// Port 7 has no row in the local port table.
			// A port with no neighbor is not looked at.
			pduStr(OIDLldpLocPortID+".33001", "Ethernet5"),
		},
	)
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": mib})
	got, err := NewClient(agent.config("public", lossTimeout)).WalkNeighbors(context.Background(), agentAddr, ifTable)
	if err != nil {
		t.Fatalf("WalkNeighbors: %v", err)
	}
	want := "peer-133=33001/Ethernet33/1 peer-137=34001/Ethernet34/1 peer-5=5/Ethernet5 peer-60=60/ peer-61=61/ peer-7=7/Ethernet7"
	if s := localPorts(got); s != want {
		t.Errorf("local ports:\n got %s\nwant %s", s, want)
	}
}

// The local port table is read last and is not needed for the rows to
// be worth keeping: when it cannot be read the neighbors come back as
// they were before this lookup existed, and the failure is counted.
func TestWalkNeighborsKeepsRowsWhenLocalPortsCannotBeRead(t *testing.T) {
	mib := sortedMIB(lldpRow(133, 2), []gosnmp.SnmpPDU{pduStr(OIDLldpLocPortID+".133", "Ethernet33/1")})
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": mib})
	agent.set(func(a *fakeAgent) {
		a.lose = func(oid string) bool { return strings.HasPrefix(strings.TrimPrefix(oid, "."), OIDLldpLocPortID) }
	})
	failures := obs.SNMPWalkFailuresTotal.WithLabelValues(agentAddr, "lldp_local_port")
	before := testutil.ToFloat64(failures)
	got, err := NewClient(agent.config("public", lossTimeout)).WalkNeighbors(context.Background(), agentAddr, map[uint32]string{33001: "Ethernet33/1"})
	if err != nil {
		t.Fatalf("WalkNeighbors: %v", err)
	}
	if s := localPorts(got); s != "peer-133=133/" {
		t.Errorf("local ports = %s; want the row kept with the device's port number", s)
	}
	if rose := testutil.ToFloat64(failures) - before; rose != 1 {
		t.Errorf("lldp_local_port failure counter rose by %v, want 1", rose)
	}
}

// sysMIB is the system group with the uptime clocks a test names.
func sysMIB(clocks ...gosnmp.SnmpPDU) []gosnmp.SnmpPDU {
	return sortedMIB([]gosnmp.SnmpPDU{pduStr(OIDSysDescr, "fake"), pduStr(OIDSysName, "fake-sw01")}, clocks)
}

// The device's uptime is the largest of the clocks it reports: sysUpTime
// goes back to zero when the SNMP agent restarts and every 497 days.
func TestWalkTakesTheLongestUptimeTheDeviceReports(t *testing.T) {
	const day = 24 * 3600
	cases := []struct {
		name   string
		clocks []gosnmp.SnmpPDU
		wantMs uint64
	}{
		{"sysUpTime alone", []gosnmp.SnmpPDU{pduUint(OIDSysUpTime, gosnmp.TimeTicks, 25*day*100)}, 25 * day * 1000},
		{"the agent restarted: the host clock is longer", []gosnmp.SnmpPDU{
			pduUint(OIDSysUpTime, gosnmp.TimeTicks, 25*day*100),
			pduUint(OIDHrSystemUptime, gosnmp.TimeTicks, 126*day*100),
			pduInt(OIDSnmpEngineTime, 25*day),
		}, 126 * day * 1000},
		{"both tick clocks wrapped at 497 days: the engine clock is longer", []gosnmp.SnmpPDU{
			pduUint(OIDSysUpTime, gosnmp.TimeTicks, 25*day*100),
			pduUint(OIDHrSystemUptime, gosnmp.TimeTicks, 25*day*100),
			pduInt(OIDSnmpEngineTime, 522*day),
		}, 522 * day * 1000},
		{"sysUpTime is the longest", []gosnmp.SnmpPDU{
			pduUint(OIDSysUpTime, gosnmp.TimeTicks, 300*day*100),
			pduUint(OIDHrSystemUptime, gosnmp.TimeTicks, 200*day*100),
			pduInt(OIDSnmpEngineTime, 100*day),
		}, 300 * day * 1000},
		{"a clock of the wrong type is not read", []gosnmp.SnmpPDU{
			pduUint(OIDSysUpTime, gosnmp.TimeTicks, 25*day*100),
			pduStr(OIDHrSystemUptime, "999999999999"),
			pduStr(OIDSnmpEngineTime, "999999999999"),
		}, 25 * day * 1000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": sysMIB(tc.clocks...)})
			inv, err := NewClient(agent.config("public", lossTimeout)).Walk(context.Background(), agentAddr)
			if err != nil {
				t.Fatalf("Walk: %v", err)
			}
			if inv.SysUpTimeMs != tc.wantMs {
				t.Errorf("uptime = %d ms (%.1f days), want %d ms", inv.SysUpTimeMs, float64(inv.SysUpTimeMs)/86400000, tc.wantMs)
			}
			if inv.SysName != "fake-sw01" {
				t.Errorf("sys_name = %q: the extra clocks must not cost the rest of the reply", inv.SysName)
			}
		})
	}
}
