package snmpx

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gosnmp/gosnmp"
)

// Inventory captures one snapshot of an exporter's SNMP state. It is
// what Walk returns and what cmd/snmp persists into ClickHouse.
type Inventory struct {
	PolledAt       time.Time
	Exporter       string
	SysDescr       string
	SysObjectID    string
	SysUpTimeMs    uint64
	SysName        string
	SysContact     string
	SysLocation    string
	Interfaces     []Interface
	Resources      []ResourceSample
	// Neighbors carries the LLDP + CDP rows from the same walk pass.
	// Populated by the scheduler at neighbor-walk cadence (every 5
	// minutes by default — topology changes far less than interface
	// counters). A nil Neighbors slice means "no neighbor walk this
	// pass"; an empty slice means "walked, no neighbors observed".
	Neighbors      []Neighbor
	PollDurationMs uint32
	Status         string // ok | partial | error
	// Problem says why Status is not "ok", e.g. which interface column
	// the walk stopped at and why. Empty when Status is "ok".
	Problem string
	// SNMPVersion is the wire version the walk actually used. Tracked so
	// the device inventory row can surface "snmp · v3" vs "snmp · v2c"
	// without the UI having to re-resolve the credential. Set by
	// RealClient.Walk from rc.cfg.Version.
	SNMPVersion    string // 'v2c' | 'v3' (empty when unknown)
}

// ResourceKind enumerates the metric families surfaced on the Devices
// tab. Keep in lockstep with the LowCardinality(String) `kind` column
// on device_resource_samples.
type ResourceKind string

const (
	ResourceKindCPU         ResourceKind = "cpu"
	ResourceKindMemory      ResourceKind = "memory"
	ResourceKindStorage     ResourceKind = "storage"
	ResourceKindTemperature ResourceKind = "temperature"
	ResourceKindFan         ResourceKind = "fan"
	ResourceKindPower       ResourceKind = "power"
	ResourceKindVoltage     ResourceKind = "voltage"
	ResourceKindCurrent     ResourceKind = "current"
)

// ResourceSource identifies the MIB the sample came from. Mirrors the
// LowCardinality(String) `source` column on device_resource_samples
// and helps the UI explain where a value came from (and lets us pick
// a vendor reading over a generic HRMIB one when both are present).
type ResourceSource string

const (
	ResourceSourceHRMIB           ResourceSource = "hrmib"
	ResourceSourceCiscoProcess    ResourceSource = "cisco-process"
	ResourceSourceCiscoMempool    ResourceSource = "cisco-mempool"
	ResourceSourceCiscoEnhMempool ResourceSource = "cisco-enhmempool"
	ResourceSourceCiscoFRU        ResourceSource = "cisco-fru"
	ResourceSourceEntitySensor    ResourceSource = "entity-sensor"
	ResourceSourceJuniperJnx      ResourceSource = "juniper-jnx"
	ResourceSourceAristaEntity    ResourceSource = "arista-entity"
)

// ResourceSample is one row of device_resource_samples. Pick the
// fields that fit the kind; the read layer prefers ValueNumeric +
// Unit when populated (sensor metrics like °C / RPM / V / W) and
// falls back to ValuePercent for CPU/memory/storage utilization.
//
//	cpu         → ValuePercent (0–100)
//	memory      → ValuePercent + ValueBytes + MaxBytes
//	storage     → ValuePercent + ValueBytes + MaxBytes
//	temperature → ValueNumeric + Unit ("C")
//	fan         → ValueNumeric + Unit ("rpm")
//	power       → ValueNumeric + Unit ("W") when watts known; otherwise
//	              ValuePercent overloaded to 0/100 for "PSU not OK / OK"
type ResourceSample struct {
	Kind         ResourceKind
	Component    string // human-readable, e.g. "Processor 1", "Pool: Processor"
	ValuePercent float32
	ValueBytes   uint64
	MaxBytes     uint64
	ValueNumeric float64
	Unit         string
	Source       ResourceSource
}

// Interface mirrors the columns of device_snmp_interfaces. Counter
// values come from the IF-MIB ifTable; rate-of-change is computed
// elsewhere by diffing successive snapshots.
type Interface struct {
	IfIndex      uint32
	IfDescr      string
	IfAlias      string
	IfType       uint32
	IfSpeedBps   uint64
	IfMtu        uint32
	AdminStatus  string
	OperStatus   string
	InErrors     uint64
	OutErrors    uint64
	InDiscards   uint64
	OutDiscards  uint64
}

// Client is the operations FlowScope needs from any SNMP backend.
// Implemented by the gosnmp-backed RealClient and by MockClient.
//
// WalkNeighbors is on the same interface because both real and mock
// clients need to produce neighbors. ifTable is supplied so the
// walker can resolve lldpRemLocalPortNum → human if_descr without a
// second SNMP round-trip; pass nil if you don't have the inventory
// snapshot (the names will just be empty strings).
type Client interface {
	Walk(ctx context.Context, target string) (*Inventory, error)
	WalkNeighbors(ctx context.Context, target string, ifTable map[uint32]string) ([]Neighbor, error)
	WalkBGP(ctx context.Context, target string) ([]BGPPeer, error)
}

// Config configures a real (non-mock) SNMP client. It carries either
// a v2c community OR a v3 user + auth/priv set. Use FromCredential to
// build a Config from a stored Credential (decrypted by the caller).
type Config struct {
	// Version: "v2c" or "v3". Defaults to "v2c" when empty.
	Version string
	// Port defaults to 161.
	Port uint16
	// Timeout per request. Default 2s.
	Timeout time.Duration
	// Retries is how many times gosnmp resends the sys* GET that opens
	// an inventory walk when its reply does not arrive. Default 0.
	// Table walks do not use it: they resend a lost request themselves,
	// asking for fewer rows (see session.walk).
	Retries int

	// v2c
	Community string

	// v3
	V3Username  string
	V3AuthProto string // '' | MD5 | SHA | SHA-224 | SHA-256 | SHA-384 | SHA-512
	V3AuthPass  string
	V3PrivProto string // '' | DES | AES | AES-192 | AES-256
	V3PrivPass  string
	V3Context   string
}

func (c *Config) defaults() {
	if c.Version == "" {
		c.Version = "v2c"
	}
	if c.Version == "v2c" && c.Community == "" {
		c.Community = "public"
	}
	if c.Port == 0 {
		c.Port = 161
	}
	if c.Timeout <= 0 {
		c.Timeout = 2 * time.Second
	}
	if c.Retries < 0 {
		c.Retries = 1
	}
}

// FromCredential builds a Config from a (decrypted) Credential. Used
// by the scheduler at walk time and by the api's /test endpoint.
func FromCredential(c *Credential) Config {
	if c == nil {
		return Config{}
	}
	return Config{
		Version:     c.Version,
		Port:        c.Port,
		Community:   c.Community,
		V3Username:  c.V3Username,
		V3AuthProto: c.V3AuthProto,
		V3AuthPass:  c.V3AuthPass,
		V3PrivProto: c.V3PrivProto,
		V3PrivPass:  c.V3PrivPass,
		V3Context:   c.V3Context,
	}
}

// RealClient wraps gosnmp.GoSNMP for a single (target, credential)
// pair. Each Walk call opens a fresh session — gosnmp is not
// goroutine-safe, and per-target sessions keep failures isolated.
type RealClient struct {
	cfg Config
}

// NewClient returns a real SNMP client configured by c.
func NewClient(c Config) *RealClient {
	c.defaults()
	return &RealClient{cfg: c}
}

// Walk fetches the standard inventory snapshot for target.
func (rc *RealClient) Walk(ctx context.Context, target string) (*Inventory, error) {
	start := time.Now()

	s, err := openSession(ctx, target, rc.cfg)
	if err != nil {
		return nil, err
	}
	defer s.close()

	inv := &Inventory{
		PolledAt:    time.Now().UTC(),
		Exporter:    target,
		Status:      "ok",
		SNMPVersion: rc.cfg.Version,
	}

	// Scalar gets — pack into one Get for efficiency.
	scalars := []string{
		OIDSysDescr, OIDSysObjectID, OIDSysUpTime,
		OIDSysContact, OIDSysName, OIDSysLocation,
	}
	// One small reply, so the session's resend-smaller logic has nothing
	// to offer: gosnmp sends it with the configured retries, as before.
	res, err := s.g.Get(scalars)
	if err != nil {
		// Inventory is mandatory; without sys* there is nothing useful
		// to write. Treat as a hard failure.
		return nil, fmt.Errorf("snmp get %s: %w", target, err)
	}
	for _, v := range res.Variables {
		switch v.Name {
		case "." + OIDSysDescr:
			inv.SysDescr = octetString(v)
		case "." + OIDSysObjectID:
			inv.SysObjectID = oidString(v)
		case "." + OIDSysUpTime:
			inv.SysUpTimeMs = uint64(timeticksToMs(v))
		case "." + OIDSysContact:
			inv.SysContact = octetString(v)
		case "." + OIDSysName:
			inv.SysName = octetString(v)
		case "." + OIDSysLocation:
			inv.SysLocation = octetString(v)
		}
	}

	// ifTable / ifXTable bulk walks. Failures here are non-fatal —
	// a device that answers sys* but not ifTable still produces a
	// useful row, and we mark Status accordingly.
	//
	// The columns are walked one after another, so a walk that stops
	// part-way leaves every interface without the columns after the one
	// that failed (and the failed column itself only part-filled).
	// Writing those rows would blank out aliases, statuses and counters
	// until the next walk, on the Devices page and in what the alert
	// rules read. A walk keeps the whole table or none of it.
	ifaces, err := walkInterfaces(s)
	if err != nil {
		inv.Status = "partial"
		inv.Problem = "interfaces: " + err.Error()
	}
	inv.Interfaces = ifaces // nil when err != nil

	// Resource walks (CPU / memory / storage). All MIBs are optional —
	// HRMIB on a switch that doesn't implement it just returns nothing,
	// and CISCO-PROCESS-MIB on a non-Cisco device 404s. Each helper
	// returns an empty slice on error so a missing MIB never demotes
	// the walk to "partial".
	inv.Resources = walkResources(s)

	inv.PollDurationMs = uint32(time.Since(start).Milliseconds())
	return inv, nil
}

// walkResources fans out across HOST-RESOURCES-MIB and a small set of
// vendor MIBs (Cisco classic today; Juniper / Arista are stubs). Each
// branch is independent — any one MIB missing on the target is fine,
// the operator just sees fewer rows on the resources tile. Errors are
// swallowed and logged via the gosnmp client's own logging since this
// is enrichment, not a hard requirement.
func walkResources(s *session) []ResourceSample {
	out := make([]ResourceSample, 0, 16)
	out = append(out, walkHRMIB(s)...)
	out = append(out, walkCiscoCPU(s)...)
	out = append(out, walkCiscoMemory(s)...)
	// entPhysicalName is needed by both walkEntitySensors and
	// walkCiscoPSU, so we resolve once and pass the map in.
	physName := walkEntPhysicalNames(s)
	out = append(out, walkEntitySensors(s, physName)...)
	out = append(out, walkCiscoPSU(s, physName)...)
	return out
}

// walkEntPhysicalNames builds a physIndex → human label map from
// entPhysicalName, falling back to entPhysicalDescr when name is
// empty. Used to label sensors and PSUs.
func walkEntPhysicalNames(s *session) map[uint32]string {
	out := map[uint32]string{}
	_ = s.walk(OIDEntPhysicalName, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDEntPhysicalName); ok {
			if s := octetString(pdu); s != "" {
				out[idx] = s
			}
		}
		return nil
	})
	_ = s.walk(OIDEntPhysicalDescr, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDEntPhysicalDescr); ok {
			if _, has := out[idx]; !has {
				if s := octetString(pdu); s != "" {
					out[idx] = s
				}
			}
		}
		return nil
	})
	return out
}

// walkHRMIB pulls CPU load per processor (hrProcessorLoad) and the
// hrStorage table for memory + storage breakdown. Device labels come
// from hrDeviceDescr for CPUs and hrStorageDescr for storage entries.
// hrStorageType discriminates RAM (.2 / .3) vs disk (.4 / .5 / .7) —
// RAM rows land under "memory", disks under "storage".
func walkHRMIB(s *session) []ResourceSample {
	out := make([]ResourceSample, 0, 4)

	// CPU: hrProcessorLoad indexed by hrDeviceIndex. Resolve the label
	// from hrDeviceDescr for the same index.
	descrByIdx := map[uint32]string{}
	_ = s.walk(OIDHrDeviceDescr, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDHrDeviceDescr); ok {
			descrByIdx[idx] = octetString(pdu)
		}
		return nil
	})
	_ = s.walk(OIDHrProcessorLoad, func(pdu gosnmp.SnmpPDU) error {
		idx, ok := indexFromOID(pdu.Name, OIDHrProcessorLoad)
		if !ok {
			return nil
		}
		load := float32(integerValue(pdu))
		comp := descrByIdx[idx]
		if comp == "" {
			comp = fmt.Sprintf("CPU %d", idx)
		}
		out = append(out, ResourceSample{
			Kind:         ResourceKindCPU,
			Component:    comp,
			ValuePercent: load,
			Source:       ResourceSourceHRMIB,
		})
		return nil
	})

	// Storage: collect type / descr / alloc / size / used per index,
	// classify, emit.
	type stor struct {
		descr string
		typ   string
		alloc uint64
		size  uint64
		used  uint64
	}
	st := map[uint32]*stor{}
	ensureSt := func(i uint32) *stor {
		if s, ok := st[i]; ok {
			return s
		}
		s := &stor{}
		st[i] = s
		return s
	}
	_ = s.walk(OIDHrStorageType, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDHrStorageType); ok {
			ensureSt(idx).typ = oidString(pdu)
		}
		return nil
	})
	_ = s.walk(OIDHrStorageDescr, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDHrStorageDescr); ok {
			ensureSt(idx).descr = octetString(pdu)
		}
		return nil
	})
	_ = s.walk(OIDHrStorageAllocationUnits, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDHrStorageAllocationUnits); ok {
			ensureSt(idx).alloc = uint64(integerValue(pdu))
		}
		return nil
	})
	_ = s.walk(OIDHrStorageSize, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDHrStorageSize); ok {
			ensureSt(idx).size = uint64(integerValue(pdu))
		}
		return nil
	})
	_ = s.walk(OIDHrStorageUsed, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDHrStorageUsed); ok {
			ensureSt(idx).used = uint64(integerValue(pdu))
		}
		return nil
	})
	for _, s := range st {
		if s.alloc == 0 || s.size == 0 {
			continue
		}
		totalBytes := s.alloc * s.size
		usedBytes := s.alloc * s.used
		var pct float32
		if totalBytes > 0 {
			pct = float32(float64(usedBytes) / float64(totalBytes) * 100)
		}
		kind := classifyHRStorage(s.typ)
		if kind == "" {
			continue
		}
		out = append(out, ResourceSample{
			Kind:         kind,
			Component:    s.descr,
			ValuePercent: pct,
			ValueBytes:   usedBytes,
			MaxBytes:     totalBytes,
			Source:       ResourceSourceHRMIB,
		})
	}
	return out
}

// classifyHRStorage maps an hrStorageType OID to a ResourceKind, or
// returns "" for types we deliberately skip (virtual memory, network
// disk, etc. — useful in theory, noisy on dashboards in practice).
func classifyHRStorage(typeOID string) ResourceKind {
	// Strip a leading dot if gosnmp included one.
	typeOID = strings.TrimPrefix(typeOID, ".")
	switch typeOID {
	case OIDHrStorageRAM:
		return ResourceKindMemory
	case OIDHrStorageFixedDisk:
		return ResourceKindStorage
	default:
		return ""
	}
}

// walkEntitySensors walks ENTITY-SENSOR-MIB and emits one sample per
// sensor whose entPhySensorType maps to one of our resource kinds.
// Reading = raw * 10^(scale - 9) / 10^precision, per RFC 3433. Sensors
// in nonoperational state are skipped — the value is meaningless there.
// physName labels rows by their entPhysicalIndex (sensors share that
// index space with PSUs, CPUs, etc.).
func walkEntitySensors(s *session, physName map[uint32]string) []ResourceSample {
	type sensor struct {
		typ        int
		scale      int
		precision  int
		value      int64
		operStatus int
		unitsDispl string
	}
	by := map[uint32]*sensor{}
	ensure := func(i uint32) *sensor {
		if s, ok := by[i]; ok {
			return s
		}
		s := &sensor{scale: 9, operStatus: 1} // sensible defaults
		by[i] = s
		return s
	}
	_ = s.walk(OIDEntPhySensorType, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDEntPhySensorType); ok {
			ensure(idx).typ = integerValue(pdu)
		}
		return nil
	})
	_ = s.walk(OIDEntPhySensorScale, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDEntPhySensorScale); ok {
			ensure(idx).scale = integerValue(pdu)
		}
		return nil
	})
	_ = s.walk(OIDEntPhySensorPrecision, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDEntPhySensorPrecision); ok {
			ensure(idx).precision = integerValue(pdu)
		}
		return nil
	})
	_ = s.walk(OIDEntPhySensorValue, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDEntPhySensorValue); ok {
			ensure(idx).value = int64(integerValue(pdu))
		}
		return nil
	})
	_ = s.walk(OIDEntPhySensorOperStatus, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDEntPhySensorOperStatus); ok {
			ensure(idx).operStatus = integerValue(pdu)
		}
		return nil
	})
	_ = s.walk(OIDEntPhySensorUnitsDisplay, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDEntPhySensorUnitsDisplay); ok {
			ensure(idx).unitsDispl = octetString(pdu)
		}
		return nil
	})

	out := make([]ResourceSample, 0, len(by))
	for idx, s := range by {
		if s.operStatus != 1 { // 1 = ok
			continue
		}
		kind, unit := sensorKindAndUnit(s.typ)
		if kind == "" {
			continue
		}
		// RFC 3433: actual = raw * 10^(scale - 9) / 10^precision
		actual := float64(s.value)
		exp := s.scale - 9 - s.precision
		switch {
		case exp > 0:
			for i := 0; i < exp; i++ {
				actual *= 10
			}
		case exp < 0:
			for i := 0; i < -exp; i++ {
				actual /= 10
			}
		}
		// Prefer the device-supplied unit string when present, fall
		// back to the canonical one from the type table.
		if s.unitsDispl != "" {
			unit = s.unitsDispl
		}
		comp := physName[idx]
		if comp == "" {
			comp = fmt.Sprintf("Sensor %d", idx)
		}
		out = append(out, ResourceSample{
			Kind:         kind,
			Component:    comp,
			ValueNumeric: actual,
			Unit:         unit,
			Source:       ResourceSourceEntitySensor,
		})
	}
	return out
}

// sensorKindAndUnit maps an entPhySensorType enum to one of our
// ResourceKind values plus a canonical unit string. Returns ("", "")
// for sensor types we deliberately skip (other / unknown / hertz /
// percentRH / cmm / truthvalue) — the dashboard tile aesthetic only
// has room for a handful of headline metrics.
func sensorKindAndUnit(typ int) (ResourceKind, string) {
	switch typ {
	case 3, 4: // voltsAC / voltsDC
		return ResourceKindVoltage, "V"
	case 5:
		return ResourceKindCurrent, "A"
	case 6:
		return ResourceKindPower, "W"
	case 8:
		return ResourceKindTemperature, "C"
	case 10:
		return ResourceKindFan, "rpm"
	default:
		return "", ""
	}
}

// walkCiscoPSU reports per-PSU operational health. cefcFRUPowerOperStatus
// is 1–12; only "2" (on) is healthy. We project to a 0/100 percent so
// the standard tile colouring (warn/crit on high values) shows a
// failed PSU as crit-red, and keep the numeric status code in
// ValueNumeric for ops-eyes that want the raw enum.
func walkCiscoPSU(s *session, physName map[uint32]string) []ResourceSample {
	out := make([]ResourceSample, 0, 4)
	_ = s.walk(OIDCefcFRUPowerOperStatus, func(pdu gosnmp.SnmpPDU) error {
		idx, ok := indexFromOID(pdu.Name, OIDCefcFRUPowerOperStatus)
		if !ok {
			return nil
		}
		status := integerValue(pdu)
		comp := physName[idx]
		if comp == "" {
			comp = fmt.Sprintf("PSU %d", idx)
		}
		// Health score: 0 (ok) so the tile reads cool, 100 (fault) so
		// the warn/crit thresholding lights up bright. Operators see
		// the raw status enum in the tooltip via ValueNumeric.
		var pct float32
		if status != 2 {
			pct = 100
		}
		out = append(out, ResourceSample{
			Kind:         ResourceKindPower,
			Component:    comp,
			ValuePercent: pct,
			ValueNumeric: float64(status),
			Unit:         "state",
			Source:       ResourceSourceCiscoFRU,
		})
		return nil
	})
	return out
}

// walkCiscoCPU pulls cpmCPUTotal5minRev (5-min CPU utilization, the
// most stable read) and resolves a human component name via the
// cpmCPUTotalPhysicalIndex pointer back into entPhysicalName.
func walkCiscoCPU(s *session) []ResourceSample {
	// Index → physical index ptr.
	physIdx := map[uint32]uint32{}
	_ = s.walk(OIDCpmCPUTotalPhysicalIndex, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDCpmCPUTotalPhysicalIndex); ok {
			physIdx[idx] = uint32(integerValue(pdu))
		}
		return nil
	})
	// physIndex → human name.
	physName := map[uint32]string{}
	if len(physIdx) > 0 {
		_ = s.walk(OIDEntPhysicalName, func(pdu gosnmp.SnmpPDU) error {
			if idx, ok := indexFromOID(pdu.Name, OIDEntPhysicalName); ok {
				physName[idx] = octetString(pdu)
			}
			return nil
		})
	}
	out := make([]ResourceSample, 0, 2)
	_ = s.walk(OIDCpmCPUTotal5minRev, func(pdu gosnmp.SnmpPDU) error {
		idx, ok := indexFromOID(pdu.Name, OIDCpmCPUTotal5minRev)
		if !ok {
			return nil
		}
		comp := physName[physIdx[idx]]
		if comp == "" {
			comp = fmt.Sprintf("CPU %d", idx)
		}
		out = append(out, ResourceSample{
			Kind:         ResourceKindCPU,
			Component:    comp,
			ValuePercent: float32(integerValue(pdu)),
			Source:       ResourceSourceCiscoProcess,
		})
		return nil
	})
	return out
}

// walkCiscoMemory pulls each named memory pool's used + free bytes.
// Pool name comes from ciscoMemoryPoolName; total bytes = used + free.
func walkCiscoMemory(s *session) []ResourceSample {
	type pool struct {
		name string
		used uint64
		free uint64
	}
	pools := map[uint32]*pool{}
	ensure := func(i uint32) *pool {
		if p, ok := pools[i]; ok {
			return p
		}
		p := &pool{}
		pools[i] = p
		return p
	}
	_ = s.walk(OIDCiscoMemoryPoolName, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDCiscoMemoryPoolName); ok {
			ensure(idx).name = octetString(pdu)
		}
		return nil
	})
	_ = s.walk(OIDCiscoMemoryPoolUsed, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDCiscoMemoryPoolUsed); ok {
			ensure(idx).used = uint64(integerValue(pdu))
		}
		return nil
	})
	_ = s.walk(OIDCiscoMemoryPoolFree, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDCiscoMemoryPoolFree); ok {
			ensure(idx).free = uint64(integerValue(pdu))
		}
		return nil
	})
	out := make([]ResourceSample, 0, len(pools))
	for _, p := range pools {
		total := p.used + p.free
		if total == 0 {
			continue
		}
		pct := float32(float64(p.used) / float64(total) * 100)
		name := p.name
		if name == "" {
			name = "Pool"
		}
		out = append(out, ResourceSample{
			Kind:         ResourceKindMemory,
			Component:    "Pool: " + name,
			ValuePercent: pct,
			ValueBytes:   p.used,
			MaxBytes:     total,
			Source:       ResourceSourceCiscoMempool,
		})
	}
	return out
}

// walkInterfaces fetches every column we care about from ifTable +
// ifXTable, indexed by ifIndex. It returns the whole table or, when any
// column cannot be walked to its end, nil and an error naming that
// column.
func walkInterfaces(s *session) ([]Interface, error) {
	cols := []struct {
		name string
		oid  string
		fn   func(byIndex map[uint32]*Interface, idx uint32, pdu gosnmp.SnmpPDU)
	}{
		{"ifDescr", OIDIfDescr, func(m map[uint32]*Interface, i uint32, p gosnmp.SnmpPDU) { ensure(m, i).IfDescr = octetString(p) }},
		{"ifType", OIDIfType, func(m map[uint32]*Interface, i uint32, p gosnmp.SnmpPDU) { ensure(m, i).IfType = uint32(integerValue(p)) }},
		{"ifMtu", OIDIfMtu, func(m map[uint32]*Interface, i uint32, p gosnmp.SnmpPDU) { ensure(m, i).IfMtu = uint32(integerValue(p)) }},
		{"ifSpeed", OIDIfSpeed, func(m map[uint32]*Interface, i uint32, p gosnmp.SnmpPDU) {
			bps := uint64(integerValue(p))
			// Only set if ifHighSpeed didn't already populate.
			if e := ensure(m, i); e.IfSpeedBps == 0 {
				e.IfSpeedBps = bps
			}
		}},
		{"ifHighSpeed", OIDIfHighSpeed, func(m map[uint32]*Interface, i uint32, p gosnmp.SnmpPDU) {
			ensure(m, i).IfSpeedBps = uint64(integerValue(p)) * 1_000_000
		}},
		{"ifAlias", OIDIfAlias, func(m map[uint32]*Interface, i uint32, p gosnmp.SnmpPDU) { ensure(m, i).IfAlias = octetString(p) }},
		{"ifAdminStatus", OIDIfAdminStatus, func(m map[uint32]*Interface, i uint32, p gosnmp.SnmpPDU) {
			ensure(m, i).AdminStatus = IfAdminStatusName(integerValue(p))
		}},
		{"ifOperStatus", OIDIfOperStatus, func(m map[uint32]*Interface, i uint32, p gosnmp.SnmpPDU) {
			ensure(m, i).OperStatus = IfOperStatusName(integerValue(p))
		}},
		{"ifInErrors", OIDIfInErrors, func(m map[uint32]*Interface, i uint32, p gosnmp.SnmpPDU) { ensure(m, i).InErrors = uint64(integerValue(p)) }},
		{"ifOutErrors", OIDIfOutErrors, func(m map[uint32]*Interface, i uint32, p gosnmp.SnmpPDU) { ensure(m, i).OutErrors = uint64(integerValue(p)) }},
		{"ifInDiscards", OIDIfInDiscards, func(m map[uint32]*Interface, i uint32, p gosnmp.SnmpPDU) { ensure(m, i).InDiscards = uint64(integerValue(p)) }},
		{"ifOutDiscards", OIDIfOutDiscards, func(m map[uint32]*Interface, i uint32, p gosnmp.SnmpPDU) { ensure(m, i).OutDiscards = uint64(integerValue(p)) }},
	}

	byIndex := make(map[uint32]*Interface)
	for _, c := range cols {
		err := s.walk(c.oid, func(pdu gosnmp.SnmpPDU) error {
			idx, ok := indexFromOID(pdu.Name, c.oid)
			if !ok {
				return nil
			}
			c.fn(byIndex, idx, pdu)
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}
	}
	return interfacesSorted(byIndex), nil
}

func ensure(m map[uint32]*Interface, idx uint32) *Interface {
	if e, ok := m[idx]; ok {
		return e
	}
	e := &Interface{IfIndex: idx}
	m[idx] = e
	return e
}

func interfacesSorted(m map[uint32]*Interface) []Interface {
	out := make([]Interface, 0, len(m))
	for _, e := range m {
		out = append(out, *e)
	}
	// Stable order by ifindex for diff-friendliness.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1].IfIndex > out[j].IfIndex; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// indexFromOID extracts the trailing instance index from a tabular
// OID. e.g. ".1.3.6.1.2.1.2.2.1.2.5" with table = "1.3.6.1.2.1.2.2.1.2"
// yields 5.
func indexFromOID(full, table string) (uint32, bool) {
	dot := "."
	full = strings.TrimPrefix(full, dot)
	if !strings.HasPrefix(full, table+dot) {
		return 0, false
	}
	tail := strings.TrimPrefix(full, table+dot)
	// Multi-segment indices (rare for ifTable) collapse to the first
	// segment; full multi-instance support arrives if we ever hit a
	// table that uses it.
	first := strings.SplitN(tail, ".", 2)[0]
	n, err := strconv.ParseUint(first, 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(n), true
}

func octetString(p gosnmp.SnmpPDU) string {
	switch v := p.Value.(type) {
	case []byte:
		return string(v)
	case string:
		return v
	default:
		return ""
	}
}

func integerValue(p gosnmp.SnmpPDU) int {
	switch v := p.Value.(type) {
	case int:
		return v
	case uint:
		return int(v)
	case uint32:
		return int(v)
	case int64:
		return int(v)
	case uint64:
		return int(v)
	default:
		return 0
	}
}

func oidString(p gosnmp.SnmpPDU) string {
	if s, ok := p.Value.(string); ok {
		return s
	}
	return ""
}

func timeticksToMs(p gosnmp.SnmpPDU) uint64 {
	// SNMP TimeTicks are hundredths of seconds.
	return uint64(integerValue(p)) * 10
}

// buildGoSNMP constructs a gosnmp.GoSNMP from a Config. The v3 path
// pulls in the SNMPv3 user-based security model (USM) parameters
// supported by gosnmp; FromCredential ensures we pass plaintext
// passphrases (the store decrypts on the way in).
func buildGoSNMP(target string, cfg Config, ctx context.Context) (*gosnmp.GoSNMP, error) {
	g := &gosnmp.GoSNMP{
		Target:  target,
		Port:    cfg.Port,
		Timeout: cfg.Timeout,
		Retries: cfg.Retries,
		Context: ctx,
	}
	switch cfg.Version {
	case "", "v2c":
		g.Version = gosnmp.Version2c
		g.Community = cfg.Community
	case "v3":
		g.Version = gosnmp.Version3
		g.SecurityModel = gosnmp.UserSecurityModel
		g.MsgFlags = v3MsgFlagsFor(cfg)
		g.SecurityParameters = &gosnmp.UsmSecurityParameters{
			UserName:                 cfg.V3Username,
			AuthenticationProtocol:   v3AuthProto(cfg.V3AuthProto),
			AuthenticationPassphrase: cfg.V3AuthPass,
			PrivacyProtocol:          v3PrivProto(cfg.V3PrivProto),
			PrivacyPassphrase:        cfg.V3PrivPass,
		}
		g.ContextName = cfg.V3Context
	default:
		return nil, fmt.Errorf("snmpx: unsupported version %q", cfg.Version)
	}
	return g, nil
}

// v3MsgFlagsFor picks the gosnmp message flags by what passphrases
// are present. authPriv (sign + encrypt) is the default when both
// are configured; authNoPriv when only auth; noAuthNoPriv otherwise.
func v3MsgFlagsFor(cfg Config) gosnmp.SnmpV3MsgFlags {
	switch {
	case cfg.V3AuthPass != "" && cfg.V3PrivPass != "":
		return gosnmp.AuthPriv
	case cfg.V3AuthPass != "":
		return gosnmp.AuthNoPriv
	default:
		return gosnmp.NoAuthNoPriv
	}
}

func v3AuthProto(p string) gosnmp.SnmpV3AuthProtocol {
	switch p {
	case "MD5":
		return gosnmp.MD5
	case "SHA":
		return gosnmp.SHA
	case "SHA-224":
		return gosnmp.SHA224
	case "SHA-256":
		return gosnmp.SHA256
	case "SHA-384":
		return gosnmp.SHA384
	case "SHA-512":
		return gosnmp.SHA512
	default:
		return gosnmp.NoAuth
	}
}

func v3PrivProto(p string) gosnmp.SnmpV3PrivProtocol {
	switch p {
	case "DES":
		return gosnmp.DES
	case "AES":
		return gosnmp.AES
	case "AES-192":
		return gosnmp.AES192
	case "AES-256":
		return gosnmp.AES256
	default:
		return gosnmp.NoPriv
	}
}
