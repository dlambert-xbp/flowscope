package snmpx

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/gosnmp/gosnmp"
)

// resourceMIB has two processors, RAM and a flash disk, and n temperature
// sensors labelled from entPhysicalTable. It has no Cisco MIBs, no
// system group and no interfaces. Its last row, snmpEngineTime, sorts
// after every table walked, so a walk of a table it does not have runs
// into that row, as on a device, rather than off the end of the MIB.
func resourceMIB(sensors int) []gosnmp.SnmpPDU {
	mib := []gosnmp.SnmpPDU{
		pduInt("1.3.6.1.6.3.10.2.1.3.0", 86400),
		pduStr(OIDHrDeviceDescr+".1", "CPU0"),
		pduStr(OIDHrDeviceDescr+".2", "CPU1"),
		pduInt(OIDHrProcessorLoad+".1", 12),
		pduInt(OIDHrProcessorLoad+".2", 34),
		pduOID(OIDHrStorageType+".1", OIDHrStorageRAM),
		pduOID(OIDHrStorageType+".2", OIDHrStorageFixedDisk),
		pduStr(OIDHrStorageDescr+".1", "RAM"),
		pduStr(OIDHrStorageDescr+".2", "/mnt/flash"),
		pduInt(OIDHrStorageAllocationUnits+".1", 1024),
		pduInt(OIDHrStorageAllocationUnits+".2", 4096),
		pduInt(OIDHrStorageSize+".1", 1000),
		pduInt(OIDHrStorageSize+".2", 2000),
		pduInt(OIDHrStorageUsed+".1", 250),
		pduInt(OIDHrStorageUsed+".2", 1500),
	}
	for i := 1; i <= sensors; i++ {
		idx := fmt.Sprint(100000 + i)
		mib = append(mib,
			pduStr(OIDEntPhysicalName+"."+idx, fmt.Sprintf("Temp %d", i)),
			pduInt(OIDEntPhySensorType+"."+idx, 8), // celsius
			pduInt(OIDEntPhySensorScale+"."+idx, 9),
			pduInt(OIDEntPhySensorPrecision+"."+idx, 1),
			pduInt(OIDEntPhySensorValue+"."+idx, 400+i),
			pduInt(OIDEntPhySensorOperStatus+"."+idx, 1),
			pduStr(OIDEntPhySensorUnitsDisplay+"."+idx, "C"),
		)
	}
	return mib
}

// sampleKeys renders samples as "kind/component=value" for comparison.
func sampleKeys(samples []ResourceSample) []string {
	var out []string
	for _, r := range samples {
		v := fmt.Sprintf("%g%%", r.ValuePercent)
		if r.Kind == ResourceKindTemperature {
			v = fmt.Sprintf("%.1f%s", r.ValueNumeric, r.Unit)
		}
		out = append(out, string(r.Kind)+"/"+r.Component+"="+v)
	}
	sort.Strings(out)
	return out
}

// requestedUnder reports whether the agent was asked for anything under
// root.
func requestedUnder(agent *fakeAgent, root string) bool {
	for _, ex := range agent.exchanges() {
		if strings.HasPrefix(ex.oid, "."+root) {
			return true
		}
	}
	return false
}

func TestWalkResources(t *testing.T) {
	const sensors = 30 // more than one page, so a column can fail partway
	wantCPUAndDisks := []string{
		"cpu/CPU0=12%", "cpu/CPU1=34%", "memory/RAM=25%", "storage//mnt/flash=75%",
	}

	t.Run("every table read", func(t *testing.T) {
		agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": resourceMIB(sensors)})
		got, err := walkResources(openAgentSession(t, agent, "public"))
		if err != nil {
			t.Fatalf("walkResources: %v", err)
		}
		keys := sampleKeys(got)
		if len(keys) != len(wantCPUAndDisks)+sensors {
			t.Fatalf("got %d samples, want %d: %v", len(keys), len(wantCPUAndDisks)+sensors, keys)
		}
		for _, k := range append(wantCPUAndDisks, "temperature/Temp 1=40.1C", "temperature/Temp 30=43.0C") {
			if !contains(keys, k) {
				t.Errorf("no sample %s in %v", k, keys)
			}
		}
	})

	// A sensor column that stops partway would leave the sensors after
	// that point at 0°C. The family is left out; the others are kept, and
	// the families after it are still walked.
	t.Run("a table that fails partway", func(t *testing.T) {
		agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": resourceMIB(sensors)})
		agent.set(func(a *fakeAgent) {
			a.bulkErr = func(oid string, _ int) gosnmp.SNMPError {
				if strings.HasPrefix(oid, "."+OIDEntPhySensorValue+".") {
					return gosnmp.GenErr
				}
				return gosnmp.NoError
			}
		})
		got, err := walkResources(openAgentSession(t, agent, "public"))
		if err == nil || !strings.Contains(err.Error(), "entity sensors: entPhySensorValue") {
			t.Fatalf("err = %v; want the sensor column that failed", err)
		}
		if keys := sampleKeys(got); fmt.Sprint(keys) != fmt.Sprint(wantCPUAndDisks) {
			t.Errorf("samples = %v\nwant %v", keys, wantCPUAndDisks)
		}
		if !requestedUnder(agent, OIDCefcFRUPowerOperStatus) {
			t.Error("the power supplies, walked after the sensors, were not walked")
		}
	})

	// Once the session gives up, every later walk would fail at once.
	t.Run("a device that stops answering", func(t *testing.T) {
		agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": resourceMIB(sensors)})
		agent.set(func(a *fakeAgent) {
			a.lose = func(oid string) bool { return strings.HasPrefix(oid, "."+OIDHrStorageUsed) }
		})
		got, err := walkResources(openAgentSession(t, agent, "public"))
		if err == nil || !strings.Contains(err.Error(), "host storage: hrStorageUsed") ||
			!strings.Contains(err.Error(), "3 replies in a row lost") {
			t.Fatalf("err = %v; want the storage column and the lost replies", err)
		}
		if strings.Contains(err.Error(), "sensors") {
			t.Errorf("err = %v; the families after the storage should not be tried", err)
		}
		want := []string{"cpu/CPU0=12%", "cpu/CPU1=34%"}
		if keys := sampleKeys(got); fmt.Sprint(keys) != fmt.Sprint(want) {
			t.Errorf("samples = %v, want %v", keys, want)
		}
		if requestedUnder(agent, OIDEntPhySensorType) {
			t.Error("sensors were walked after the session gave up")
		}
	})

	// A device without a family's MIB answers with a row from outside it:
	// no samples and no error, and only the family's first column walked.
	t.Run("MIBs the device does not have", func(t *testing.T) {
		agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": resourceMIB(0)})
		got, err := walkResources(openAgentSession(t, agent, "public"))
		if err != nil {
			t.Fatalf("walkResources: %v", err)
		}
		if keys := sampleKeys(got); fmt.Sprint(keys) != fmt.Sprint(wantCPUAndDisks) {
			t.Errorf("samples = %v, want %v", keys, wantCPUAndDisks)
		}
		for _, oid := range []string{OIDCpmCPUTotalPhysicalIndex, OIDCiscoMemoryPoolFree, OIDEntPhySensorValue, OIDEntPhysicalName} {
			if requestedUnder(agent, oid) {
				t.Errorf("walked %s for a table the device does not have", oid)
			}
		}
	})
}

// TestWalkReportsResourceProblemsWithoutChangingStatus: a resource table
// that fails is reported on its own, and Probe walks no resource table.
func TestWalkReportsResourceProblemsWithoutChangingStatus(t *testing.T) {
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": mibOf(ifMIB(4, longAliasesAfter20), resourceMIB(30))})
	agent.set(func(a *fakeAgent) {
		a.bulkErr = func(oid string, _ int) gosnmp.SNMPError {
			if strings.HasPrefix(oid, "."+OIDEntPhySensorValue+".") {
				return gosnmp.GenErr
			}
			return gosnmp.NoError
		}
	})
	client := NewClient(agent.config("public", lossTimeout))

	inv, err := client.Walk(context.Background(), agentAddr)
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if inv.Status != "ok" || inv.Problem != "" || len(inv.Interfaces) != 4 {
		t.Errorf("status = %q (%s), %d interfaces; want ok and 4", inv.Status, inv.Problem, len(inv.Interfaces))
	}
	if !strings.Contains(inv.ResourcesProblem, "entity sensors: entPhySensorValue") {
		t.Errorf("resources problem = %q; want the sensor column that failed", inv.ResourcesProblem)
	}
	if len(inv.Resources) != 4 {
		t.Errorf("got %d resource samples, want the 4 from host resources", len(inv.Resources))
	}

	agent.set(func(a *fakeAgent) { a.log = nil })
	inv, err = client.Probe(context.Background(), agentAddr)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if inv.Status != "ok" || len(inv.Interfaces) != 4 || inv.Resources != nil || inv.ResourcesProblem != "" {
		t.Errorf("probe: status %q, %d interfaces, %d samples, resources problem %q; want ok, 4, none, none",
			inv.Status, len(inv.Interfaces), len(inv.Resources), inv.ResourcesProblem)
	}
	if requestedUnder(agent, "1.3.6.1.2.1.25") || requestedUnder(agent, "1.3.6.1.2.1.99") {
		t.Error("Probe walked resource tables")
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
