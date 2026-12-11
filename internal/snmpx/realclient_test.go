package snmpx

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/gosnmp/gosnmp"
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
