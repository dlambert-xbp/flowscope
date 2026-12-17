package snmpx

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"
)

func TestNameInterfaces(t *testing.T) {
	byIndex := map[uint32]*Interface{
		// Two ports of one card: ifDescr is the card's model.
		1: {IfIndex: 1, IfDescr: "Example Networks XG2 25GbE"},
		2: {IfIndex: 2, IfDescr: "Example Networks XG2 25GbE"},
		// A usable ifDescr stays, whatever ifName says.
		3: {IfIndex: 3, IfDescr: "GigabitEthernet1/0/3"},
		4: {IfIndex: 4, IfDescr: "bond0.3000"},
		// Unique, but a product name all the same.
		5: {IfIndex: 5, IfDescr: "Example Corp 10G Controller"},
		// No ifDescr at all.
		6: {IfIndex: 6},
		// Not a usable name, and no ifName to replace it.
		7: {IfIndex: 7, IfDescr: "Example Corp management port"},
		8: {IfIndex: 8, IfDescr: "Example Corp sync port"},
		// The same ifDescr twice with no space in it.
		9:  {IfIndex: 9, IfDescr: "port"},
		10: {IfIndex: 10, IfDescr: "port"},
	}
	nameInterfaces(byIndex, map[uint32]string{
		1: "eth1-01", 2: "eth1-02", 3: "Gi1/0/3", 4: "bond0.3000", 5: " eth2-01 ", 6: "lo",
		8: "not a name", 9: "p9", 10: "p10",
		// An ifName for an interface ifTable did not list adds nothing.
		99: "ghost",
	})
	want := map[uint32]string{
		1: "eth1-01", 2: "eth1-02", 3: "GigabitEthernet1/0/3", 4: "bond0.3000", 5: "eth2-01", 6: "lo",
		7: "Example Corp management port", 8: "Example Corp sync port", 9: "p9", 10: "p10",
	}
	if len(byIndex) != len(want) {
		t.Fatalf("%d interfaces after naming, want %d", len(byIndex), len(want))
	}
	for idx, name := range want {
		if got := byIndex[idx].IfDescr; got != name {
			t.Errorf("ifIndex %d is named %q, want %q", idx, got, name)
		}
	}
}

// A walk of an agent that names its ports after their hardware: the
// interfaces come back under their ifName, and a sub-interface whose
// ifDescr is already its name keeps it.
func TestWalkInterfacesTakesIfNameForHardwareDescr(t *testing.T) {
	mib := ifMIB(2, func(int) string { return "" })
	// ifMIB ends with a column that sorts after ifAlias; ifName rows
	// sort before ifHighSpeed. The agent sorts its rows.
	extra := []gosnmp.SnmpPDU{
		pduStr(OIDIfName+".1", "eth1-01"),
		pduStr(OIDIfName+".2", "eth1-02"),
		pduStr(OIDIfName+".3", "bond0.3000"),
		pduStr(OIDIfDescr+".3", "bond0.3000"),
		pduInt(OIDIfType+".3", 135),
		pduInt(OIDIfMtu+".3", 1500),
		pduUint(OIDIfSpeed+".3", gosnmp.Gauge32, 4294967295),
		pduInt(OIDIfAdminStatus+".3", 1),
		pduInt(OIDIfOperStatus+".3", 1),
		pduUint(OIDIfInDiscards+".3", gosnmp.Counter32, 0),
		pduUint(OIDIfInErrors+".3", gosnmp.Counter32, 0),
		pduUint(OIDIfOutDiscards+".3", gosnmp.Counter32, 0),
		pduUint(OIDIfOutErrors+".3", gosnmp.Counter32, 0),
		pduUint(OIDIfHighSpeed+".3", gosnmp.Gauge32, 25000),
		pduStr(OIDIfAlias+".3", "transit"),
	}
	for i := range mib {
		for n := 1; n <= 2; n++ {
			if mib[i].Name == "."+OIDIfDescr+"."+fmt.Sprint(n) {
				mib[i].Value = []byte("Example Networks XG2 25GbE")
			}
		}
	}
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": mibOf(mib, extra)})
	inv, err := NewClient(agent.config("public", 2*time.Second)).Walk(context.Background(), agentAddr)
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if len(inv.Interfaces) != 3 {
		t.Fatalf("got %d interfaces, want 3: %+v", len(inv.Interfaces), inv.Interfaces)
	}
	for n, want := range []string{"eth1-01", "eth1-02", "bond0.3000"} {
		if got := inv.Interfaces[n].IfDescr; got != want {
			t.Errorf("interface %d is named %q, want %q", n+1, got, want)
		}
	}
	if got := inv.Interfaces[2].IfAlias; got != "transit" {
		t.Errorf("bond0.3000 description = %q, want transit", got)
	}
}
