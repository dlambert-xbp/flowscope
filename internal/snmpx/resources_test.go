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

// supplyMIB is a device with two power supplies, as an Arista reports
// them: each supply is an entity of class powerSupply holding sensors
// that carry the same names in both supplies, one level down (a sensor
// sits in a container inside the supply). There is also a board
// temperature sensor outside any supply. volts2 is the second supply's
// output voltage; status2 the operational status of its current sensor.
func supplyMIB(volts2, status2 int) []gosnmp.SnmpPDU {
	mib := []gosnmp.SnmpPDU{pduInt("1.3.6.1.6.3.10.2.1.3.0", 86400)}
	entity := func(idx int, name, descr string, class, parent int) {
		i := fmt.Sprint(idx)
		if name != "" {
			mib = append(mib, pduStr(OIDEntPhysicalName+"."+i, name))
		}
		mib = append(mib,
			pduStr(OIDEntPhysicalDescr+"."+i, descr),
			pduInt(OIDEntPhysicalClass+"."+i, class),
			pduInt(OIDEntPhysicalContainedIn+"."+i, parent),
		)
	}
	sensor := func(idx, typ, value, status int, units string) {
		i := fmt.Sprint(idx)
		mib = append(mib,
			pduInt(OIDEntPhySensorType+"."+i, typ),
			pduInt(OIDEntPhySensorScale+"."+i, 9),
			pduInt(OIDEntPhySensorPrecision+"."+i, 1),
			pduInt(OIDEntPhySensorValue+"."+i, value),
			pduInt(OIDEntPhySensorOperStatus+"."+i, status),
			pduStr(OIDEntPhySensorUnitsDisplay+"."+i, units),
		)
	}
	entity(1, "Chassis", "chassis", 3, 0)
	entity(10, "Board sensor", "board", 8, 1)
	sensor(10, 8, 400, 1, "Celsius")
	for n, supply := range []int{100, 200} {
		entity(supply, fmt.Sprintf("PowerSupply%d", n+1), "power supply", 6, 1)
		entity(supply+1, "", "sensor container", 5, supply)
		entity(supply+11, "", "Output voltage sensor", 8, supply+1)
		entity(supply+12, "", "Output current sensor", 8, supply+1)
		// Already carries the supply's name: not prefixed again.
		entity(supply+13, fmt.Sprintf("PowerSupply%d Fan 1 Sensor 1", n+1), "fan", 8, supply+1)
		volts, status := 120, 1
		if n == 1 {
			volts, status = volts2, status2
		}
		sensor(supply+11, 4, volts, 1, "Volts")
		sensor(supply+12, 5, 85, status, "Amperes")
		sensor(supply+13, 10, 90000, 1, "RPM")
	}
	return mib
}

// supplyKeys renders the samples that matter for power supplies.
func supplyKeys(samples []ResourceSample) []string {
	var out []string
	for _, r := range samples {
		v := fmt.Sprintf("%g%s", r.ValueNumeric, r.Unit)
		if r.Unit == supplyStateUnit {
			v = fmt.Sprintf("%g%%/%g", r.ValuePercent, r.ValueNumeric)
		}
		out = append(out, string(r.Kind)+"/"+r.Component+"="+v)
	}
	sort.Strings(out)
	return out
}

func TestWalkResourcesPowerSupplies(t *testing.T) {
	walk := func(t *testing.T, mib []gosnmp.SnmpPDU) []string {
		t.Helper()
		agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": mib})
		got, err := walkResources(openAgentSession(t, agent, "public"))
		if err != nil {
			t.Fatalf("walkResources: %v", err)
		}
		return supplyKeys(got)
	}

	// Each supply's sensors are stored under the supply's name, so the
	// two supplies do not share a component, and each supply has a state.
	t.Run("two healthy supplies", func(t *testing.T) {
		want := []string{
			"current/PowerSupply1 Output current sensor=8.5Amperes",
			"current/PowerSupply2 Output current sensor=8.5Amperes",
			"fan/PowerSupply1 Fan 1 Sensor 1=9000RPM",
			"fan/PowerSupply2 Fan 1 Sensor 1=9000RPM",
			"power/PowerSupply1=0%/1",
			"power/PowerSupply2=0%/1",
			"temperature/Board sensor=40Celsius",
			"voltage/PowerSupply1 Output voltage sensor=12Volts",
			"voltage/PowerSupply2 Output voltage sensor=12Volts",
		}
		if got := walk(t, supplyMIB(120, 1)); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("samples = %v\nwant %v", got, want)
		}
	})

	t.Run("a supply with no output voltage is a fault", func(t *testing.T) {
		got := walk(t, supplyMIB(0, 1))
		for _, k := range []string{"power/PowerSupply1=0%/1", "power/PowerSupply2=100%/0"} {
			if !contains(got, k) {
				t.Errorf("no sample %s in %v", k, got)
			}
		}
	})

	// The sensor's reading is left out, as any sensor's that is not
	// operational is; the supply it belongs to is a fault.
	t.Run("a supply with a sensor that is not operational is a fault", func(t *testing.T) {
		got := walk(t, supplyMIB(120, 3))
		for _, k := range []string{"power/PowerSupply1=0%/1", "power/PowerSupply2=100%/0"} {
			if !contains(got, k) {
				t.Errorf("no sample %s in %v", k, got)
			}
		}
		if contains(got, "current/PowerSupply2 Output current sensor=8.5Amperes") {
			t.Errorf("the reading of a sensor that is not operational was kept: %v", got)
		}
	})

	// A device that says how its supplies are (Cisco FRU control) is
	// taken at its word; the supply is not listed a second time.
	t.Run("the device's own supply status wins", func(t *testing.T) {
		mib := append(supplyMIB(0, 1),
			pduInt(OIDCefcFRUPowerOperStatus+".100", 2),
			pduInt(OIDCefcFRUPowerOperStatus+".200", 2),
		)
		var states []string
		for _, k := range walk(t, mib) {
			if strings.HasPrefix(k, "power/") {
				states = append(states, k)
			}
		}
		want := []string{"power/PowerSupply1=0%/2", "power/PowerSupply2=0%/2"}
		if fmt.Sprint(states) != fmt.Sprint(want) {
			t.Errorf("supply states = %v, want %v", states, want)
		}
	})
}

// A device with sensors but no entPhysicalClass or
// entPhysicalContainedIn keeps its sensors as they were, with no
// supply states.
func TestWalkResourcesSensorsWithoutAnEntityTree(t *testing.T) {
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": resourceMIB(2)})
	got, err := walkResources(openAgentSession(t, agent, "public"))
	if err != nil {
		t.Fatalf("walkResources: %v", err)
	}
	keys := sampleKeys(got)
	for _, k := range []string{"temperature/Temp 1=40.1C", "temperature/Temp 2=40.2C"} {
		if !contains(keys, k) {
			t.Errorf("no sample %s in %v", k, keys)
		}
	}
	for _, r := range got {
		if r.Kind == ResourceKindPower {
			t.Errorf("a power sample with no power supply: %+v", r)
		}
	}
}

// chassisSensors adds sensors outside any power supply to a MIB: a fan
// for each entPhySensorOperStatus given, named "Fan <n>", and an optic's
// power sensor, nonoperational.
func chassisSensors(mib []gosnmp.SnmpPDU, fanStatus ...int) []gosnmp.SnmpPDU {
	add := func(idx int, name string, class, typ, value, status int, units string) {
		i := fmt.Sprint(idx)
		mib = append(mib,
			pduStr(OIDEntPhysicalName+"."+i, name),
			pduStr(OIDEntPhysicalDescr+"."+i, name),
			pduInt(OIDEntPhysicalClass+"."+i, class),
			pduInt(OIDEntPhysicalContainedIn+"."+i, 1),
			pduInt(OIDEntPhySensorType+"."+i, typ),
			pduInt(OIDEntPhySensorScale+"."+i, 9),
			pduInt(OIDEntPhySensorPrecision+"."+i, 0),
			pduInt(OIDEntPhySensorValue+"."+i, value),
			pduInt(OIDEntPhySensorOperStatus+"."+i, status),
			pduStr(OIDEntPhySensorUnitsDisplay+"."+i, units),
		)
	}
	for n, status := range fanStatus {
		add(30+n, fmt.Sprintf("Fan %d", n+1), 8, 10, 7000, status, "RPM")
	}
	add(50, "DOM Tx Power for Ethernet1", 8, 6, 0, 3, "mW")
	return mib
}

// A sensor outside a supply that reports itself nonoperational is kept
// as a fault row (no reading, 100%); one that is unavailable is still
// left out; a sensor inside a supply never gets one (the supply's state
// says FAULT).
func TestWalkResourcesFaultedSensors(t *testing.T) {
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": chassisSensors(supplyMIB(120, 3), 1, 3, 2)})
	got, err := walkResources(openAgentSession(t, agent, "public"))
	if err != nil {
		t.Fatalf("walkResources: %v", err)
	}
	byComp := map[string]ResourceSample{}
	for _, r := range got {
		byComp[string(r.Kind)+"/"+r.Component] = r
	}
	if r, ok := byComp["fan/Fan 1"]; !ok || r.Unit != "RPM" || r.ValueNumeric != 7000 {
		t.Errorf("healthy fan = %+v (found %v), want 7000 RPM", r, ok)
	}
	r, ok := byComp["fan/Fan 2"]
	if !ok || r.Unit != SensorFaultUnit || r.ValuePercent != 100 || r.ValueNumeric != 0 || r.Source != ResourceSourceEntitySensor {
		t.Errorf("nonoperational fan = %+v (found %v), want a fault row: unit %q, 100%%, no reading", r, ok, SensorFaultUnit)
	}
	if r, ok := byComp["fan/Fan 3"]; ok {
		t.Errorf("an unavailable fan was written: %+v", r)
	}
	// The optic's sensor is written like any other; the SPA and the
	// hardware-fault rule leave optics out by name.
	if r := byComp["power/DOM Tx Power for Ethernet1"]; r.Unit != SensorFaultUnit {
		t.Errorf("optic sensor = %+v, want a fault row", r)
	}
	if r := byComp["power/PowerSupply2"]; r.Unit != supplyStateUnit || r.ValuePercent != 100 {
		t.Errorf("supply 2 = %+v, want state FAULT", r)
	}
	for k, r := range byComp {
		if r.Unit == SensorFaultUnit && strings.Contains(k, "PowerSupply") {
			t.Errorf("a fault row for a sensor inside a supply: %s", k)
		}
	}
}
