package store

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestLinkLagMembers(t *testing.T) {
	ifaces := []SNMPInterface{
		{IfIndex: 1, IfDescr: "Ethernet1", LagIfIndex: 1000010},
		{IfIndex: 2, IfDescr: "Ethernet2", LagIfIndex: 1000010},
		{IfIndex: 3, IfDescr: "Ethernet3"},
		// Its port-channel is not among the interfaces: the number is
		// kept, there is no name to give.
		{IfIndex: 4, IfDescr: "Ethernet4", LagIfIndex: 1000020},
		{IfIndex: 1000010, IfDescr: "Port-Channel10"},
	}
	linkLagMembers(ifaces)

	for _, n := range []int{0, 1} {
		if ifaces[n].LagName != "Port-Channel10" || ifaces[n].LagMembers != nil {
			t.Errorf("%s = lag_name %q, members %v; want Port-Channel10 and none", ifaces[n].IfDescr, ifaces[n].LagName, ifaces[n].LagMembers)
		}
	}
	if ifaces[2].LagName != "" || ifaces[2].LagIfIndex != 0 || ifaces[2].LagMembers != nil {
		t.Errorf("Ethernet3 = %+v; want no membership", ifaces[2])
	}
	if ifaces[3].LagName != "" || ifaces[3].LagIfIndex != 1000020 {
		t.Errorf("Ethernet4 = lag %d %q; want 1000020 with no name", ifaces[3].LagIfIndex, ifaces[3].LagName)
	}
	if want := []uint32{1, 2}; !reflect.DeepEqual(ifaces[4].LagMembers, want) {
		t.Errorf("Port-Channel10 members = %v, want %v", ifaces[4].LagMembers, want)
	}
}

// The response always carries lag_ifindex and lag_name, as
// api/openapi.yaml requires, and lag_members only on a port-channel.
func TestSNMPInterfaceLagJSON(t *testing.T) {
	ifaces := []SNMPInterface{
		{IfIndex: 1, IfDescr: "Ethernet1", LagIfIndex: 1000010},
		{IfIndex: 3, IfDescr: "Ethernet3"},
		{IfIndex: 1000010, IfDescr: "Port-Channel10"},
	}
	linkLagMembers(ifaces)
	for n, want := range []struct {
		has, hasNot string
	}{
		{`"lag_ifindex":1000010,"lag_name":"Port-Channel10"`, "lag_members"},
		{`"lag_ifindex":0,"lag_name":""`, "lag_members"},
		{`"lag_ifindex":0,"lag_name":"","lag_members":[1]`, "\x00"},
	} {
		b, err := json.Marshal(ifaces[n])
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(b), want.has) || strings.Contains(string(b), want.hasNot) {
			t.Errorf("%s = %s; want %s and no %q", ifaces[n].IfDescr, b, want.has, want.hasNot)
		}
	}
}
