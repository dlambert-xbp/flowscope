package snmpx

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

// Port-Channel10 in the test MIBs. Its members are Ethernet1/1 and
// Ethernet2/1 (ifIndex 1 and 2 of ifMIB).
const lagTestIfIndex = 1000010

// lagIfMIB is ifMIB(n) plus one port-channel interface.
func lagIfMIB(n int) []gosnmp.SnmpPDU {
	idx := fmt.Sprint(lagTestIfIndex)
	return mibOf(ifMIB(n, func(int) string { return "" }), []gosnmp.SnmpPDU{
		pduStr(OIDIfDescr+"."+idx, "Port-Channel10"),
		pduInt(OIDIfType+"."+idx, ifTypeIEEE8023adLag),
		pduInt(OIDIfMtu+"."+idx, 9214),
		pduUint(OIDIfSpeed+"."+idx, gosnmp.Gauge32, 4294967295),
		pduInt(OIDIfAdminStatus+"."+idx, 1),
		pduInt(OIDIfOperStatus+"."+idx, 1),
		pduUint(OIDIfInDiscards+"."+idx, gosnmp.Counter32, 0),
		pduUint(OIDIfInErrors+"."+idx, gosnmp.Counter32, 0),
		pduUint(OIDIfOutDiscards+"."+idx, gosnmp.Counter32, 0),
		pduUint(OIDIfOutErrors+"."+idx, gosnmp.Counter32, 0),
		pduUint(OIDIfHighSpeed+"."+idx, gosnmp.Gauge32, 50000),
		pduStr(OIDIfAlias+"."+idx, "to core"),
	})
}

// attachedRows is dot3adAggPortAttachedAggID for ports 1..n: the ports
// in members are attached to lagTestIfIndex, the rest to nothing.
func attachedRows(n int, members ...int) []gosnmp.SnmpPDU {
	in := map[int]bool{}
	for _, m := range members {
		in[m] = true
	}
	var out []gosnmp.SnmpPDU
	for i := 1; i <= n; i++ {
		agg := 0
		if in[i] {
			agg = lagTestIfIndex
		}
		out = append(out, pduInt(fmt.Sprintf("%s.%d", OIDDot3adAggPortAttachedAggID, i), agg))
	}
	return out
}

func stackRow(higher, lower, status int) gosnmp.SnmpPDU {
	return pduInt(fmt.Sprintf("%s.%d.%d", OIDIfStackStatus, higher, lower), status)
}

// lagOf renders the members a walk found as "member>aggregate".
func lagOf(ifaces []Interface) string {
	var out []string
	for _, i := range ifaces {
		if i.LagIfIndex != 0 {
			out = append(out, fmt.Sprintf("%d>%d", i.IfIndex, i.LagIfIndex))
		}
	}
	return strings.Join(out, " ")
}

func walkLagAgent(t *testing.T, mib []gosnmp.SnmpPDU, tweak func(a *fakeAgent)) (*Inventory, *fakeAgent) {
	t.Helper()
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": mib})
	if tweak != nil {
		agent.set(tweak)
	}
	inv, err := NewClient(agent.config("public", 2*time.Second)).Walk(context.Background(), agentAddr)
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	return inv, agent
}

func TestWalkReadsPortChannelMembership(t *testing.T) {
	const ports = 4
	wantMembers := fmt.Sprintf("1>%d 2>%d", lagTestIfIndex, lagTestIfIndex)

	t.Run("from the LAG MIB", func(t *testing.T) {
		// The stack table disagrees on purpose: it is not read when the
		// LAG MIB names members.
		mib := mibOf(lagIfMIB(ports), attachedRows(ports, 1, 2), []gosnmp.SnmpPDU{stackRow(lagTestIfIndex, 3, 1)})
		inv, agent := walkLagAgent(t, mib, nil)
		if inv.Status != "ok" || inv.LagProblem != "" {
			t.Fatalf("status %q, lag problem %q; want a clean walk", inv.Status, inv.LagProblem)
		}
		if len(inv.Interfaces) != ports+1 {
			t.Fatalf("%d interfaces, want %d", len(inv.Interfaces), ports+1)
		}
		if got := lagOf(inv.Interfaces); got != wantMembers {
			t.Errorf("members = %q, want %q", got, wantMembers)
		}
		if requestedUnder(agent, OIDIfStackStatus) {
			t.Error("ifStackTable was walked although the LAG MIB named members")
		}
	})

	t.Run("an aggregate that is the port itself or no interface is not membership", func(t *testing.T) {
		mib := mibOf(lagIfMIB(ports), []gosnmp.SnmpPDU{
			pduInt(OIDDot3adAggPortAttachedAggID+".1", lagTestIfIndex),
			pduInt(OIDDot3adAggPortAttachedAggID+".2", 2),    // its own aggregator
			pduInt(OIDDot3adAggPortAttachedAggID+".3", 7777), // not in ifTable
			pduInt(OIDDot3adAggPortAttachedAggID+".99", lagTestIfIndex),
		})
		inv, _ := walkLagAgent(t, mib, nil)
		if got, want := lagOf(inv.Interfaces), fmt.Sprintf("1>%d", lagTestIfIndex); got != want {
			t.Errorf("members = %q, want %q", got, want)
		}
		if len(inv.Interfaces) != ports+1 {
			t.Errorf("%d interfaces, want %d: a member row must not add an interface", len(inv.Interfaces), ports+1)
		}
	})

	t.Run("from ifStackTable when the LAG MIB is not served", func(t *testing.T) {
		mib := mibOf(lagIfMIB(ports), []gosnmp.SnmpPDU{
			stackRow(0, lagTestIfIndex, 1), // top of the stack
			stackRow(lagTestIfIndex, 1, 1),
			stackRow(lagTestIfIndex, 2, 1),
			stackRow(lagTestIfIndex, 4, 2), // notInService
			stackRow(1, 0, 1),              // bottom of the stack
			stackRow(3, 4, 1),              // above Ethernet4 is not a port-channel
			stackRow(lagTestIfIndex, 99, 1),
		})
		inv, _ := walkLagAgent(t, mib, nil)
		if inv.LagProblem != "" {
			t.Fatalf("lag problem %q", inv.LagProblem)
		}
		if got := lagOf(inv.Interfaces); got != wantMembers {
			t.Errorf("members = %q, want %q", got, wantMembers)
		}
	})

	t.Run("from ifStackTable when the LAG MIB attaches no port", func(t *testing.T) {
		mib := mibOf(lagIfMIB(ports), attachedRows(ports), []gosnmp.SnmpPDU{
			stackRow(lagTestIfIndex, 1, 1), stackRow(lagTestIfIndex, 2, 1),
		})
		inv, _ := walkLagAgent(t, mib, nil)
		if got := lagOf(inv.Interfaces); got != wantMembers {
			t.Errorf("members = %q, want %q", got, wantMembers)
		}
	})

	t.Run("a device that answers neither", func(t *testing.T) {
		inv, _ := walkLagAgent(t, lagIfMIB(ports), nil)
		if inv.Status != "ok" || inv.LagProblem != "" {
			t.Errorf("status %q, lag problem %q; unknown membership is not a failure", inv.Status, inv.LagProblem)
		}
		if got := lagOf(inv.Interfaces); got != "" {
			t.Errorf("members = %q, want none", got)
		}
		if len(inv.Interfaces) != ports+1 {
			t.Errorf("%d interfaces, want %d", len(inv.Interfaces), ports+1)
		}
	})

	t.Run("no port-channel interface, so ifStackTable is not walked", func(t *testing.T) {
		mib := mibOf(ifMIB(ports, func(int) string { return "" }), []gosnmp.SnmpPDU{stackRow(3, 1, 1)})
		inv, agent := walkLagAgent(t, mib, nil)
		if got := lagOf(inv.Interfaces); got != "" || inv.LagProblem != "" {
			t.Errorf("members = %q, problem %q; want none", got, inv.LagProblem)
		}
		if requestedUnder(agent, OIDIfStackStatus) {
			t.Error("ifStackTable was walked on a device with no port-channel interface")
		}
	})
}

// A membership column that stops partway keeps the interface table and
// the resource walk, leaves membership unknown and says why.
func TestWalkKeepsInterfacesWhenMembershipFails(t *testing.T) {
	const ports = 60 // more than one page, so the column can fail partway
	all := make([]int, ports)
	for i := range all {
		all[i] = i + 1
	}
	for _, tc := range []struct {
		name, column string
		mib          []gosnmp.SnmpPDU
	}{
		{"LAG MIB", OIDDot3adAggPortAttachedAggID, mibOf(lagIfMIB(ports), attachedRows(ports, all...))},
		{"ifStackTable", OIDIfStackStatus, func() []gosnmp.SnmpPDU {
			mib := lagIfMIB(ports)
			for _, p := range all {
				mib = append(mib, stackRow(lagTestIfIndex, p, 1))
			}
			return mib
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mib := mibOf(tc.mib, []gosnmp.SnmpPDU{pduStr(OIDHrDeviceDescr+".1", "CPU0"), pduInt(OIDHrProcessorLoad+".1", 12)})
			inv, _ := walkLagAgent(t, mib, func(a *fakeAgent) {
				a.bulkErr = func(oid string, _ int) gosnmp.SNMPError {
					if strings.HasPrefix(oid, "."+tc.column+".") {
						return gosnmp.GenErr
					}
					return gosnmp.NoError
				}
			})
			if inv.Status != "ok" || inv.Problem != "" {
				t.Errorf("status %q (%s); a membership failure must leave the walk complete", inv.Status, inv.Problem)
			}
			if len(inv.Interfaces) != ports+1 {
				t.Fatalf("%d interfaces, want all %d", len(inv.Interfaces), ports+1)
			}
			if inv.Interfaces[0].IfDescr != "Ethernet1/1" || inv.Interfaces[ports].IfDescr != "Port-Channel10" {
				t.Errorf("interface names lost: %q … %q", inv.Interfaces[0].IfDescr, inv.Interfaces[ports].IfDescr)
			}
			if got := lagOf(inv.Interfaces); got != "" {
				t.Errorf("members = %q; a column cut short must leave membership unknown", got)
			}
			if !strings.Contains(inv.LagProblem, "partway") {
				t.Errorf("lag problem = %q; want the column that failed and why", inv.LagProblem)
			}
			if len(inv.Resources) != 1 {
				t.Errorf("%d resource samples, want the CPU; a membership failure must not cost them", len(inv.Resources))
			}
		})
	}
}

// A device that never answers under a membership table (it, or a
// filter in front of it, drops the request) makes the session give up
// after three lost replies and refuse everything after. Membership is
// asked last, so that costs the walk nothing else.
func TestWalkKeepsResourcesWhenMembershipRepliesAreLost(t *testing.T) {
	for _, tc := range []struct {
		name, column, want string
	}{
		{"LAG MIB", OIDDot3adAggPortAttachedAggID, "dot3adAggPortAttachedAggID"},
		{"ifStackTable", OIDIfStackStatus, "ifStackStatus"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// No LAG MIB rows, so the ifStackTable case reaches that table.
			mib := mibOf(lagIfMIB(2), []gosnmp.SnmpPDU{
				stackRow(lagTestIfIndex, 1, 1),
				pduStr(OIDHrDeviceDescr+".1", "CPU0"), pduInt(OIDHrProcessorLoad+".1", 12),
			})
			agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": mib})
			agent.set(func(a *fakeAgent) {
				a.lose = func(oid string) bool { return strings.HasPrefix(oid, "."+tc.column) }
			})
			inv, err := NewClient(agent.config("public", lossTimeout)).Walk(context.Background(), agentAddr)
			if err != nil {
				t.Fatalf("Walk: %v", err)
			}
			if inv.Status != "ok" || inv.Problem != "" {
				t.Errorf("status %q (%s); a membership failure must leave the walk complete", inv.Status, inv.Problem)
			}
			if len(inv.Interfaces) != 3 {
				t.Errorf("%d interfaces, want 3", len(inv.Interfaces))
			}
			if got := lagOf(inv.Interfaces); got != "" {
				t.Errorf("members = %q; a column that was not read must leave membership unknown", got)
			}
			if !strings.Contains(inv.LagProblem, tc.want) || !strings.Contains(inv.LagProblem, "replies in a row lost") {
				t.Errorf("lag problem = %q; want the column and the lost replies", inv.LagProblem)
			}
			if inv.ResourcesProblem != "" || len(inv.Resources) != 1 {
				t.Errorf("%d resource samples (problem %q), want the CPU and no problem",
					len(inv.Resources), inv.ResourcesProblem)
			}
		})
	}
}

// The other way round: a session that gave up during the resource
// tables asks nothing more, so membership is unknown for that walk and
// the walk says so instead of reporting no port-channels.
func TestWalkSaysMembershipWasNotReadWhenTheSessionGaveUp(t *testing.T) {
	mib := mibOf(lagIfMIB(2), attachedRows(2, 1, 2), []gosnmp.SnmpPDU{
		pduStr(OIDHrDeviceDescr+".1", "CPU0"), pduInt(OIDHrProcessorLoad+".1", 12),
	})
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": mib})
	agent.set(func(a *fakeAgent) {
		a.lose = func(oid string) bool { return strings.HasPrefix(oid, "."+OIDHrProcessorLoad) }
	})
	inv, err := NewClient(agent.config("public", lossTimeout)).Walk(context.Background(), agentAddr)
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if len(inv.Interfaces) != 3 || inv.Status != "ok" {
		t.Errorf("%d interfaces, status %q; want 3 and ok", len(inv.Interfaces), inv.Status)
	}
	if inv.ResourcesProblem == "" {
		t.Error("no resources problem; the test did not make the session give up")
	}
	if !strings.Contains(inv.LagProblem, "replies in a row lost") {
		t.Errorf("lag problem = %q; want it to say membership was not read", inv.LagProblem)
	}
	if got := lagOf(inv.Interfaces); got != "" {
		t.Errorf("members = %q, want none", got)
	}
	if requestedUnder(agent, OIDDot3adAggPortAttachedAggID) {
		t.Error("membership was asked for after the session gave up")
	}
}

// The credential test's probe has no use for membership.
func TestProbeDoesNotWalkMembership(t *testing.T) {
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": mibOf(lagIfMIB(2), attachedRows(2, 1, 2))})
	inv, err := NewClient(agent.config("public", 2*time.Second)).Probe(context.Background(), agentAddr)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if len(inv.Interfaces) != 3 {
		t.Errorf("%d interfaces, want 3", len(inv.Interfaces))
	}
	if requestedUnder(agent, OIDDot3adAggPortAttachedAggID) {
		t.Error("the probe walked port-channel membership")
	}
}

func TestStackIndexFromOID(t *testing.T) {
	for _, tc := range []struct {
		oid           string
		higher, lower uint32
		ok            bool
	}{
		{"." + OIDIfStackStatus + ".1000010.1", 1000010, 1, true},
		{OIDIfStackStatus + ".0.5", 0, 5, true},
		{"." + OIDIfStackStatus + ".5", 0, 0, false},
		{"." + OIDIfStackStatus + ".5.6.7", 0, 0, false},
		{"." + OIDIfStackStatus + ".x.6", 0, 0, false},
		{"." + OIDIfAlias + ".5.6", 0, 0, false},
	} {
		h, l, ok := stackIndexFromOID(tc.oid)
		if h != tc.higher || l != tc.lower || ok != tc.ok {
			t.Errorf("stackIndexFromOID(%q) = %d, %d, %v; want %d, %d, %v", tc.oid, h, l, ok, tc.higher, tc.lower, tc.ok)
		}
	}
}

// TestWalkOneCountsMembershipItCouldNotRead: the interface rows are
// written, the failure is counted, and the walk stays complete.
func TestWalkOneCountsMembershipItCouldNotRead(t *testing.T) {
	const target = "192.0.2.44"
	failures := obs.SNMPWalkFailuresTotal.WithLabelValues(target, "lag_membership")
	ifaceFailures := obs.SNMPWalkFailuresTotal.WithLabelValues(target, "interfaces")
	before, ifaceBefore := testutil.ToFloat64(failures), testutil.ToFloat64(ifaceFailures)
	client := &stubClient{inv: Inventory{
		Exporter: target, Status: "ok",
		Interfaces: []Interface{{IfIndex: 1, IfDescr: "Ethernet1"}, {IfIndex: 1000010, IfDescr: "Port-Channel10"}},
		LagProblem: "dot3adAggPortAttachedAggID: agent answered genErr partway through",
	}}
	conn := &recordingConn{}
	s := NewScheduler(conn, nil, client, time.Minute, 1)

	s.walkOne(context.Background(), target)
	if got := testutil.ToFloat64(failures) - before; got != 1 {
		t.Errorf("lag_membership failure counter rose by %v, want 1", got)
	}
	if got := testutil.ToFloat64(ifaceFailures) - ifaceBefore; got != 0 {
		t.Errorf("interfaces failure counter rose by %v, want 0", got)
	}
	if n := conn.rowsSent("device_snmp_interfaces"); n != 2 {
		t.Errorf("%d interface rows written, want 2", n)
	}
	if client.neighborWalks != 1 {
		t.Errorf("neighbors walked %d times, want 1: a membership failure leaves the walk complete", client.neighborWalks)
	}
}

// The mock device has a port-channel with members, so a stack running
// the mock client has membership to show.
func TestMockWalkHasAPortChannelWithMembers(t *testing.T) {
	inv, err := NewMock().Walk(context.Background(), "192.0.2.7")
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	byIndex := map[uint32]Interface{}
	members := 0
	for _, i := range inv.Interfaces {
		byIndex[i.IfIndex] = i
	}
	for _, i := range inv.Interfaces {
		if i.LagIfIndex == 0 {
			continue
		}
		members++
		if agg, ok := byIndex[i.LagIfIndex]; !ok || agg.IfType != ifTypeIEEE8023adLag {
			t.Errorf("%s is a member of ifIndex %d, which is not a port-channel of the walk", i.IfDescr, i.LagIfIndex)
		}
	}
	if members != 2 {
		t.Errorf("%d member ports, want 2", members)
	}
}
