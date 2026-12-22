package snmpx

import (
	"context"
	"errors"
	"fmt"
	"math"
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
	// ResourcesProblem says which resource tables (CPU, memory, storage,
	// sensors, power supplies) could not be read whole, and why. Their
	// samples are left out of Resources; the samples of the tables that
	// were read are kept. It does not change Status. Empty when every
	// table was read or the device does not serve it.
	ResourcesProblem string
	// LagProblem says why port-channel membership could not be read. The
	// interfaces are kept, each with LagIfIndex 0 (unknown), and so are
	// the resource samples, which are walked first. It does not change
	// Status. Empty when membership was read or the device does
	// not report any.
	LagProblem string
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
//	              ValuePercent overloaded to 0/100 for "PSU OK / FAULT" (Unit "state")
//	any sensor  → Unit "fault", ValuePercent 100: the sensor reported itself
//	              nonoperational and there is no reading (SensorFaultUnit)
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
	// IfDescr is the name the interface is shown and matched by. It is
	// ifDescr, except where that is not a usable name and the device
	// gave an ifName (see nameInterfaces).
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
	// LagIfIndex is the ifIndex of the port-channel this interface is a
	// member of. 0 when it is a member of none, or when the device did
	// not say (see walkLagMembership).
	LagIfIndex uint32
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
	return rc.walk(ctx, target, true)
}

// Probe is Walk without the resource tables: the system group and the
// interface table. That is enough to show that a credential works and
// that the interface table can be read whole, in less time than a full
// walk takes on a big device. The credential test uses it.
func (rc *RealClient) Probe(ctx context.Context, target string) (*Inventory, error) {
	return rc.walk(ctx, target, false)
}

// Reach asks the device one question (sysObjectID) and reports whether
// it answered. A device stays silent for a community or a user it does
// not know, so an error means "not with this credential", not "down".
// Auto-bind uses it to pick a discovery profile without walking.
func (rc *RealClient) Reach(ctx context.Context, target string) error {
	s, err := openSession(ctx, target, rc.cfg)
	if err != nil {
		return err
	}
	defer s.close()
	res, err := s.g.Get([]string{OIDSysObjectID})
	if err != nil {
		return fmt.Errorf("snmp get %s: %w", target, err)
	}
	if res.Error != gosnmp.NoError {
		return fmt.Errorf("snmp get %s: %s", target, res.Error)
	}
	return nil
}

func (rc *RealClient) walk(ctx context.Context, target string, resources bool) (*Inventory, error) {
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
		// Optional: a device without them answers noSuchObject for
		// that varbind and the rest of the reply is unaffected.
		OIDHrSystemUptime, OIDSnmpEngineTime,
	}
	var sysUpMs, hostUpMs, engineUpMs uint64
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
			sysUpMs = timeticksToMs(v)
		case "." + OIDHrSystemUptime:
			if v.Type == gosnmp.TimeTicks {
				hostUpMs = timeticksToMs(v)
			}
		case "." + OIDSnmpEngineTime:
			if v.Type == gosnmp.Integer {
				if sec := integerValue(v); sec > 0 {
					engineUpMs = uint64(sec) * 1000
				}
			}
		case "." + OIDSysContact:
			inv.SysContact = octetString(v)
		case "." + OIDSysName:
			inv.SysName = octetString(v)
		case "." + OIDSysLocation:
			inv.SysLocation = octetString(v)
		}
	}

	inv.SysUpTimeMs = bestUptimeMs(sysUpMs, hostUpMs, engineUpMs)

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

	// Resource walks (CPU / memory / storage / sensors / PSUs). All MIBs
	// are optional: one the device does not implement yields no samples
	// and leaves Status alone. A table that cannot be read whole yields
	// none either, and ResourcesProblem says which and why.
	if resources {
		var rerr error
		inv.Resources, rerr = walkResources(s)
		if rerr != nil {
			inv.ResourcesProblem = rerr.Error()
		}
	}

	// Port-channel membership rides on the interface walk. It is extra:
	// a device that does not report it, or a column that fails, leaves
	// the interface table as walked, with membership unknown. The
	// credential test (resources == false) has no use for it.
	//
	// It is the last thing asked on this session, after the resource
	// tables. A session that loses lostInARow replies in a row refuses
	// every request after them, and a walk has one deadline: asked any
	// earlier, a device that does not answer these columns would cost
	// the walk its CPU, memory, storage and sensor samples. For the same
	// reason a session that gave up during the resource tables leaves
	// membership unknown for this walk, and LagProblem says so.
	if resources && len(ifaces) > 0 {
		lag, lerr := walkLagMembership(s, ifaces)
		if lerr != nil {
			inv.LagProblem = lerr.Error()
		}
		applyLagMembership(ifaces, lag)
	}

	inv.PollDurationMs = uint32(time.Since(start).Milliseconds())
	return inv, nil
}

// walkResources fans out across HOST-RESOURCES-MIB, ENTITY-SENSOR-MIB
// and a small set of Cisco MIBs. Each family is independent: any one
// missing on the target is fine, the operator just sees fewer rows on
// the resources tile.
//
// A family whose tables cannot be read whole returns no samples, so a
// column that stopped partway cannot write a zero for a value it never
// got: a disk at 0% used, a sensor at 0°C. The samples of the other
// families are returned with an error naming what failed. Once the
// session has given up on the device, or the walk has run out of time,
// the families after it are not walked.
func walkResources(s *session) ([]ResourceSample, error) {
	phys := &entityNames{s: s}
	families := []struct {
		name string
		walk func() ([]ResourceSample, error)
	}{
		{"host processors", func() ([]ResourceSample, error) { return walkHRProcessors(s) }},
		{"host storage", func() ([]ResourceSample, error) { return walkHRStorage(s) }},
		{"cisco cpu", func() ([]ResourceSample, error) { return walkCiscoCPU(s) }},
		{"cisco memory", func() ([]ResourceSample, error) { return walkCiscoMemory(s) }},
		{"entity sensors", func() ([]ResourceSample, error) { return walkEntitySensors(s, phys) }},
		{"cisco power supplies", func() ([]ResourceSample, error) { return walkCiscoPSU(s, phys) }},
	}
	out := make([]ResourceSample, 0, 16)
	var problems []string
	for _, f := range families {
		samples, err := f.walk()
		if err == nil {
			out = append(out, samples...)
			continue
		}
		problems = append(problems, f.name+": "+err.Error())
		if s.err != nil || s.g.Context.Err() != nil {
			// Every walk after this one would fail the same way.
			break
		}
	}
	out = dropDerivedSupplyStates(out)
	if problems != nil {
		return out, errors.New(strings.Join(problems, "; "))
	}
	return out, nil
}

// dropDerivedSupplyStates removes the power-supply states worked out
// from sensors when the device also reported its supplies' status
// itself (Cisco FRU control): the device's own word wins, and a supply
// is not listed twice.
func dropDerivedSupplyStates(samples []ResourceSample) []ResourceSample {
	own := false
	for _, r := range samples {
		if r.Kind == ResourceKindPower && r.Source == ResourceSourceCiscoFRU {
			own = true
			break
		}
	}
	if !own {
		return samples
	}
	out := samples[:0]
	for _, r := range samples {
		if r.Kind == ResourceKindPower && r.Unit == supplyStateUnit && r.Source == ResourceSourceEntitySensor {
			continue
		}
		out = append(out, r)
	}
	return out
}

// entityNames walks the entPhysicalTable labels the first time a family
// needs them and keeps them, so sensors and power supplies share one
// walk and a device with neither does not walk them at all.
type entityNames struct {
	s      *session
	walked bool
	names  map[uint32]string
	err    error

	treeWalked bool
	class      map[uint32]int    // entPhysicalClass
	parent     map[uint32]uint32 // entPhysicalContainedIn
	treeErr    error
}

// entPhysicalClass value of a power supply (ENTITY-MIB PhysicalClass).
const entClassPowerSupply = 6

// tree walks entPhysicalClass and entPhysicalContainedIn the first
// time it is asked. A device that serves neither yields empty maps.
func (e *entityNames) tree() error {
	if e.treeWalked {
		return e.treeErr
	}
	e.treeWalked = true
	e.class = map[uint32]int{}
	e.parent = map[uint32]uint32{}
	err := e.s.walk(OIDEntPhysicalClass, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDEntPhysicalClass); ok {
			e.class[idx] = integerValue(pdu)
		}
		return nil
	})
	if err != nil {
		e.treeErr = fmt.Errorf("entPhysicalClass: %w", err)
		return e.treeErr
	}
	err = e.s.walk(OIDEntPhysicalContainedIn, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDEntPhysicalContainedIn); ok {
			if p := integerValue(pdu); p > 0 {
				e.parent[idx] = uint32(p)
			}
		}
		return nil
	})
	if err != nil {
		e.treeErr = fmt.Errorf("entPhysicalContainedIn: %w", err)
	}
	return e.treeErr
}

// supplyOf returns the power supply an entity sits in (itself
// excluded), following entPhysicalContainedIn upward. The depth bound
// stops a table that loops.
func (e *entityNames) supplyOf(idx uint32) (uint32, bool) {
	for depth := 0; depth < 16; depth++ {
		p, ok := e.parent[idx]
		if !ok {
			return 0, false
		}
		if e.class[p] == entClassPowerSupply {
			return p, true
		}
		idx = p
	}
	return 0, false
}

func (e *entityNames) get() (map[uint32]string, error) {
	if !e.walked {
		e.names, e.err = walkEntPhysicalNames(e.s)
		e.walked = true
	}
	return e.names, e.err
}

// walkEntPhysicalNames builds a physIndex → human label map from
// entPhysicalName, falling back to entPhysicalDescr when name is
// empty. Used to label sensors and PSUs. A device without
// ENTITY-MIB yields an empty map; a table that stops partway is an
// error, since labels missing from part of it would file samples
// under made-up component names.
func walkEntPhysicalNames(s *session) (map[uint32]string, error) {
	out := map[uint32]string{}
	err := s.walk(OIDEntPhysicalName, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDEntPhysicalName); ok {
			if s := octetString(pdu); s != "" {
				out[idx] = s
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("entPhysicalName: %w", err)
	}
	err = s.walk(OIDEntPhysicalDescr, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDEntPhysicalDescr); ok {
			if _, has := out[idx]; !has {
				if s := octetString(pdu); s != "" {
					out[idx] = s
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("entPhysicalDescr: %w", err)
	}
	return out, nil
}

// walkHRProcessors pulls CPU load per processor (hrProcessorLoad),
// labelled from hrDeviceDescr for the same index.
func walkHRProcessors(s *session) ([]ResourceSample, error) {
	type cpu struct {
		idx  uint32
		load int
	}
	var cpus []cpu
	err := s.walk(OIDHrProcessorLoad, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDHrProcessorLoad); ok {
			cpus = append(cpus, cpu{idx, integerValue(pdu)})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("hrProcessorLoad: %w", err)
	}
	if len(cpus) == 0 {
		return nil, nil
	}
	// hrDeviceTable is a table of its own: a device without it still
	// has its processors, labelled by index.
	descr := map[uint32]string{}
	err = s.walk(OIDHrDeviceDescr, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDHrDeviceDescr); ok {
			descr[idx] = octetString(pdu)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("hrDeviceDescr: %w", err)
	}
	out := make([]ResourceSample, 0, len(cpus))
	for _, c := range cpus {
		comp := descr[c.idx]
		if comp == "" {
			comp = fmt.Sprintf("CPU %d", c.idx)
		}
		out = append(out, ResourceSample{
			Kind:         ResourceKindCPU,
			Component:    comp,
			ValuePercent: float32(c.load),
			Source:       ResourceSourceHRMIB,
		})
	}
	return out, nil
}

// walkHRStorage reads the hrStorage table for the memory and storage
// breakdown, labelled by hrStorageDescr. hrStorageType discriminates
// RAM from fixed disks: RAM rows land under "memory", disks under
// "storage", other types are skipped.
func walkHRStorage(s *session) ([]ResourceSample, error) {
	type stor struct {
		idx   uint32
		descr string
		typ   string
		alloc uint64
		size  uint64
		used  uint64
	}
	// The type column comes first: a row is kept only by its type, so
	// without types there is nothing to walk the other columns for.
	var rows []*stor
	byIdx := map[uint32]*stor{}
	err := s.walk(OIDHrStorageType, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDHrStorageType); ok {
			r := &stor{idx: idx, typ: oidString(pdu)}
			rows = append(rows, r)
			byIdx[idx] = r
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("hrStorageType: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	cols := []struct {
		name string
		oid  string
		fn   func(r *stor, pdu gosnmp.SnmpPDU)
	}{
		{"hrStorageDescr", OIDHrStorageDescr, func(r *stor, pdu gosnmp.SnmpPDU) { r.descr = octetString(pdu) }},
		{"hrStorageAllocationUnits", OIDHrStorageAllocationUnits, func(r *stor, pdu gosnmp.SnmpPDU) { r.alloc = uint64(integerValue(pdu)) }},
		{"hrStorageSize", OIDHrStorageSize, func(r *stor, pdu gosnmp.SnmpPDU) { r.size = uint64(integerValue(pdu)) }},
		{"hrStorageUsed", OIDHrStorageUsed, func(r *stor, pdu gosnmp.SnmpPDU) { r.used = uint64(integerValue(pdu)) }},
	}
	for _, c := range cols {
		err := s.walk(c.oid, func(pdu gosnmp.SnmpPDU) error {
			if idx, ok := indexFromOID(pdu.Name, c.oid); ok {
				if r := byIdx[idx]; r != nil {
					c.fn(r, pdu)
				}
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}
	}

	out := make([]ResourceSample, 0, len(rows))
	for _, r := range rows {
		if r.alloc == 0 || r.size == 0 {
			continue
		}
		kind := classifyHRStorage(r.typ)
		if kind == "" {
			continue
		}
		totalBytes := r.alloc * r.size
		usedBytes := r.alloc * r.used
		out = append(out, ResourceSample{
			Kind:         kind,
			Component:    r.descr,
			ValuePercent: float32(float64(usedBytes) / float64(totalBytes) * 100),
			ValueBytes:   usedBytes,
			MaxBytes:     totalBytes,
			Source:       ResourceSourceHRMIB,
		})
	}
	return out, nil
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
// Reading = raw * 10^(scale - 9) / 10^precision, per RFC 3433. A sensor
// that is not ok has no meaningful value: one that reports itself
// nonoperational is written as a fault row (Unit SensorFaultUnit), one
// that is unavailable is skipped.
// Rows are labelled from entPhysicalTable by their entPhysicalIndex
// (sensors share that index space with PSUs, CPUs, etc.).
//
// A sensor that sits inside a power supply (entPhysicalContainedIn, up
// to an entity of class powerSupply) is labelled with that supply's
// name: a device names both supplies' sensors alike ("Output current
// sensor"), and without it they would be stored as one component. Each
// such supply also gets one "power" state sample, 0 (OK) or 100
// (FAULT), in the form walkCiscoPSU writes: a fault is a sensor of the
// supply that is not operational, or an input or output voltage under
// supplyDeadVolts. A supply with no sensors gets no state: nothing
// says how it is.
func walkEntitySensors(s *session, phys *entityNames) ([]ResourceSample, error) {
	type sensor struct {
		idx        uint32
		typ        int
		scale      int
		precision  int
		value      int64
		operStatus int
		unitsDispl string
	}
	// The type column comes first: a sensor is kept only by its type, so
	// without types there is nothing to walk the other columns for.
	var rows []*sensor
	byIdx := map[uint32]*sensor{}
	err := s.walk(OIDEntPhySensorType, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDEntPhySensorType); ok {
			r := &sensor{idx: idx, typ: integerValue(pdu), scale: 9, operStatus: 1} // sensible defaults
			rows = append(rows, r)
			byIdx[idx] = r
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("entPhySensorType: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	cols := []struct {
		name string
		oid  string
		fn   func(r *sensor, pdu gosnmp.SnmpPDU)
	}{
		{"entPhySensorScale", OIDEntPhySensorScale, func(r *sensor, pdu gosnmp.SnmpPDU) { r.scale = integerValue(pdu) }},
		{"entPhySensorPrecision", OIDEntPhySensorPrecision, func(r *sensor, pdu gosnmp.SnmpPDU) { r.precision = integerValue(pdu) }},
		{"entPhySensorValue", OIDEntPhySensorValue, func(r *sensor, pdu gosnmp.SnmpPDU) { r.value = int64(integerValue(pdu)) }},
		{"entPhySensorOperStatus", OIDEntPhySensorOperStatus, func(r *sensor, pdu gosnmp.SnmpPDU) { r.operStatus = integerValue(pdu) }},
		{"entPhySensorUnitsDisplay", OIDEntPhySensorUnitsDisplay, func(r *sensor, pdu gosnmp.SnmpPDU) { r.unitsDispl = octetString(pdu) }},
	}
	for _, c := range cols {
		err := s.walk(c.oid, func(pdu gosnmp.SnmpPDU) error {
			if idx, ok := indexFromOID(pdu.Name, c.oid); ok {
				if r := byIdx[idx]; r != nil {
					c.fn(r, pdu)
				}
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}
	}
	physName, err := phys.get()
	if err != nil {
		return nil, err
	}
	if err := phys.tree(); err != nil {
		return nil, err
	}
	// Supplies in the order their first sensor appears, and whether
	// any of their sensors says the supply is not delivering.
	var supplies []uint32
	supplyFault := map[uint32]bool{}

	out := make([]ResourceSample, 0, len(rows))
	for _, r := range rows {
		supply, inSupply := phys.supplyOf(r.idx)
		if inSupply {
			if _, seen := supplyFault[supply]; !seen {
				supplies = append(supplies, supply)
				supplyFault[supply] = false
			}
		}
		if r.operStatus != sensorStatusOK {
			if inSupply {
				// The supply's state row says it; the sensor is not
				// written.
				supplyFault[supply] = true
				continue
			}
			// A sensor that reports itself broken is written as a fault
			// row, so a failed fan shows as failed instead of vanishing.
			// unavailable (2) is not a fault: the agent just has no
			// reading now, and nothing is written, as before.
			if kind, _ := sensorKindAndUnit(r.typ); kind != "" && r.operStatus == sensorStatusNonoperational {
				out = append(out, ResourceSample{
					Kind:         kind,
					Component:    sensorName(physName, r.idx),
					ValuePercent: 100,
					Unit:         SensorFaultUnit,
					Source:       ResourceSourceEntitySensor,
				})
			}
			continue
		}
		kind, unit := sensorKindAndUnit(r.typ)
		if kind == "" {
			continue
		}
		// RFC 3433: actual = raw * 10^(scale - 9) / 10^precision
		actual := float64(r.value)
		exp := r.scale - 9 - r.precision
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
		if r.unitsDispl != "" {
			unit = r.unitsDispl
		}
		comp := sensorName(physName, r.idx)
		if inSupply {
			if kind == ResourceKindVoltage && actual < supplyDeadVolts {
				supplyFault[supply] = true
			}
			name := supplyName(physName, supply)
			if !strings.HasPrefix(strings.ToLower(comp), strings.ToLower(name)) {
				comp = name + " " + comp
			}
		}
		out = append(out, ResourceSample{
			Kind:         kind,
			Component:    comp,
			ValueNumeric: actual,
			Unit:         unit,
			Source:       ResourceSourceEntitySensor,
		})
	}
	for _, supply := range supplies {
		// ValueNumeric is 1 while the supply delivers and 0 when it
		// does not, so the chart of a supply reads as up or down.
		var pct float32
		delivering := 1.0
		if supplyFault[supply] {
			pct, delivering = 100, 0
		}
		out = append(out, ResourceSample{
			Kind:         ResourceKindPower,
			Component:    supplyName(physName, supply),
			ValuePercent: pct,
			ValueNumeric: delivering,
			Unit:         supplyStateUnit,
			Source:       ResourceSourceEntitySensor,
		})
	}
	return out, nil
}

// supplyStateUnit marks a "power" sample as a power supply's state (0
// OK, 100 FAULT in ValuePercent), not a measured power.
const supplyStateUnit = "state"

// SensorFaultUnit marks a sensor sample (temperature, fan, voltage,
// current or measured power) whose sensor reported itself
// nonoperational: ValuePercent is 100, as for a supply in FAULT, and
// there is no reading (ValueNumeric 0, which is not a value). A sensor
// inside a power supply never gets one: its supply's state row says
// FAULT instead. The SPA (web/src/lib/sensorRows.ts) and the
// device_hardware_fault rule read this marker.
const SensorFaultUnit = "fault"

// entPhySensorOperStatus values (RFC 3433).
const (
	sensorStatusOK             = 1
	sensorStatusNonoperational = 3 // the agent believes the sensor is broken
)

// sensorName is a sensor's component label: its entPhysicalName, or
// "Sensor <index>" when it has none.
func sensorName(physName map[uint32]string, idx uint32) string {
	if n := physName[idx]; n != "" {
		return n
	}
	return fmt.Sprintf("Sensor %d", idx)
}

// supplyDeadVolts: a power supply whose input or output voltage reads
// under this is not delivering (no feed, or switched off).
const supplyDeadVolts = 1.0

func supplyName(physName map[uint32]string, idx uint32) string {
	if n := physName[idx]; n != "" {
		return n
	}
	return fmt.Sprintf("Power supply %d", idx)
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
func walkCiscoPSU(s *session, phys *entityNames) ([]ResourceSample, error) {
	type psu struct {
		idx    uint32
		status int
	}
	var psus []psu
	err := s.walk(OIDCefcFRUPowerOperStatus, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDCefcFRUPowerOperStatus); ok {
			psus = append(psus, psu{idx, integerValue(pdu)})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("cefcFRUPowerOperStatus: %w", err)
	}
	if len(psus) == 0 {
		return nil, nil
	}
	physName, err := phys.get()
	if err != nil {
		return nil, err
	}
	out := make([]ResourceSample, 0, len(psus))
	for _, p := range psus {
		comp := physName[p.idx]
		if comp == "" {
			comp = fmt.Sprintf("PSU %d", p.idx)
		}
		// Health score: 0 (ok) so the tile reads cool, 100 (fault) so
		// the warn/crit thresholding lights up bright. Operators see
		// the raw status enum in the tooltip via ValueNumeric.
		var pct float32
		if p.status != 2 {
			pct = 100
		}
		out = append(out, ResourceSample{
			Kind:         ResourceKindPower,
			Component:    comp,
			ValuePercent: pct,
			ValueNumeric: float64(p.status),
			Unit:         supplyStateUnit,
			Source:       ResourceSourceCiscoFRU,
		})
	}
	return out, nil
}

// walkCiscoCPU pulls cpmCPUTotal5minRev (5-min CPU utilization, the
// most stable read) and resolves a human component name via the
// cpmCPUTotalPhysicalIndex pointer back into entPhysicalName.
func walkCiscoCPU(s *session) ([]ResourceSample, error) {
	type cpu struct {
		idx  uint32
		load int
	}
	var cpus []cpu
	err := s.walk(OIDCpmCPUTotal5minRev, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDCpmCPUTotal5minRev); ok {
			cpus = append(cpus, cpu{idx, integerValue(pdu)})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("cpmCPUTotal5minRev: %w", err)
	}
	if len(cpus) == 0 {
		return nil, nil
	}
	// Index → physical index ptr.
	physIdx := map[uint32]uint32{}
	err = s.walk(OIDCpmCPUTotalPhysicalIndex, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDCpmCPUTotalPhysicalIndex); ok {
			physIdx[idx] = uint32(integerValue(pdu))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("cpmCPUTotalPhysicalIndex: %w", err)
	}
	// physIndex → human name.
	physName := map[uint32]string{}
	if len(physIdx) > 0 {
		err = s.walk(OIDEntPhysicalName, func(pdu gosnmp.SnmpPDU) error {
			if idx, ok := indexFromOID(pdu.Name, OIDEntPhysicalName); ok {
				physName[idx] = octetString(pdu)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("entPhysicalName: %w", err)
		}
	}
	out := make([]ResourceSample, 0, len(cpus))
	for _, c := range cpus {
		comp := physName[physIdx[c.idx]]
		if comp == "" {
			comp = fmt.Sprintf("CPU %d", c.idx)
		}
		out = append(out, ResourceSample{
			Kind:         ResourceKindCPU,
			Component:    comp,
			ValuePercent: float32(c.load),
			Source:       ResourceSourceCiscoProcess,
		})
	}
	return out, nil
}

// walkCiscoMemory pulls each named memory pool's used + free bytes.
// Pool name comes from ciscoMemoryPoolName; total bytes = used + free.
func walkCiscoMemory(s *session) ([]ResourceSample, error) {
	type pool struct {
		idx  uint32
		name string
		used uint64
		free uint64
	}
	// The used column comes first: without it there is no sample to
	// make, so nothing to walk the other columns for.
	var pools []*pool
	byIdx := map[uint32]*pool{}
	err := s.walk(OIDCiscoMemoryPoolUsed, func(pdu gosnmp.SnmpPDU) error {
		if idx, ok := indexFromOID(pdu.Name, OIDCiscoMemoryPoolUsed); ok {
			p := &pool{idx: idx, used: uint64(integerValue(pdu))}
			pools = append(pools, p)
			byIdx[idx] = p
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("ciscoMemoryPoolUsed: %w", err)
	}
	if len(pools) == 0 {
		return nil, nil
	}
	cols := []struct {
		name string
		oid  string
		fn   func(p *pool, pdu gosnmp.SnmpPDU)
	}{
		{"ciscoMemoryPoolFree", OIDCiscoMemoryPoolFree, func(p *pool, pdu gosnmp.SnmpPDU) { p.free = uint64(integerValue(pdu)) }},
		{"ciscoMemoryPoolName", OIDCiscoMemoryPoolName, func(p *pool, pdu gosnmp.SnmpPDU) { p.name = octetString(pdu) }},
	}
	for _, c := range cols {
		err := s.walk(c.oid, func(pdu gosnmp.SnmpPDU) error {
			if idx, ok := indexFromOID(pdu.Name, c.oid); ok {
				if p := byIdx[idx]; p != nil {
					c.fn(p, pdu)
				}
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}
	}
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
	return out, nil
}

// walkInterfaces fetches every column we care about from ifTable +
// ifXTable, indexed by ifIndex. It returns the whole table or, when any
// column cannot be walked to its end, nil and an error naming that
// column.
func walkInterfaces(s *session) ([]Interface, error) {
	byIndex := make(map[uint32]*Interface)
	ifNames := make(map[uint32]string)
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
		{"ifName", OIDIfName, func(_ map[uint32]*Interface, i uint32, p gosnmp.SnmpPDU) { ifNames[i] = octetString(p) }},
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
	nameInterfaces(byIndex, ifNames)
	return interfacesSorted(byIndex), nil
}

// nameInterfaces replaces an interface's ifDescr with its ifName where
// ifDescr is not a usable name: it is empty, it has a space in it, or
// another interface of the device has the same one. Some agents put
// the hardware's product name there (Check Point Gaia gives every port
// of one card the card's model), and a name shared by four ports
// names none of them.
//
// ifDescr stays wherever it is usable, so a device whose ifName is a
// short form of it (Cisco IOS: Gi1/0/1 for GigabitEthernet1/0/1) keeps
// the name its flows, alert rules and neighbours already use. An
// ifName that is empty or has a space in it is not taken.
func nameInterfaces(byIndex map[uint32]*Interface, ifNames map[uint32]string) {
	seen := make(map[string]int, len(byIndex))
	for _, e := range byIndex {
		seen[e.IfDescr]++
	}
	for idx, e := range byIndex {
		name := strings.TrimSpace(ifNames[idx])
		if name == "" || strings.ContainsAny(name, " \t") {
			continue
		}
		if e.IfDescr == "" || strings.ContainsAny(e.IfDescr, " \t") || seen[e.IfDescr] > 1 {
			e.IfDescr = name
		}
	}
}

// ifTypeIEEE8023adLag is the IANAifType of a link aggregate: a
// port-channel, bond or aggregated-ethernet interface.
const ifTypeIEEE8023adLag = 161

// walkLagMembership reads which port-channel each interface is a member
// of and returns member ifIndex → aggregate ifIndex. A port that is in
// no port-channel is not in the map.
//
// The LAG MIB (dot3adAggPortAttachedAggID) is read first. When it names
// no member, and the device has an interface of type ieee8023adLag,
// ifStackTable is read instead: a member is the layer below such an
// interface. A device that answers neither returns an empty map and no
// error: membership is unknown, which is normal.
//
// A column that cannot be walked to its end returns nil and an error
// naming it. A column cut short would show some members and not
// others, so nothing is kept from it.
//
// An aggregate is kept only when it is an interface of this walk's
// ifTable and is not the port itself: some agents give a port that is
// in no port-channel an aggregator of its own, and a number that names
// no interface is nothing an operator can pick.
func walkLagMembership(s *session, ifaces []Interface) (map[uint32]uint32, error) {
	ifType := make(map[uint32]uint32, len(ifaces))
	hasLag := false
	for _, i := range ifaces {
		ifType[i.IfIndex] = i.IfType
		if i.IfType == ifTypeIEEE8023adLag {
			hasLag = true
		}
	}

	out := make(map[uint32]uint32)
	err := s.walk(OIDDot3adAggPortAttachedAggID, func(pdu gosnmp.SnmpPDU) error {
		member, ok := indexFromOID(pdu.Name, OIDDot3adAggPortAttachedAggID)
		if !ok {
			return nil
		}
		agg := integerValue(pdu)
		if agg <= 0 || int64(agg) > math.MaxUint32 || uint32(agg) == member {
			return nil
		}
		_, memberKnown := ifType[member]
		_, aggKnown := ifType[uint32(agg)]
		if memberKnown && aggKnown {
			out[member] = uint32(agg)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("dot3adAggPortAttachedAggID: %w", err)
	}
	if len(out) > 0 || !hasLag {
		return out, nil
	}

	err = s.walk(OIDIfStackStatus, func(pdu gosnmp.SnmpPDU) error {
		higher, lower, ok := stackIndexFromOID(pdu.Name)
		// 0 on either side marks the top or bottom of a stack, not a
		// pair of interfaces. Only an active row (RowStatus 1) counts.
		if !ok || higher == 0 || lower == 0 || higher == lower || integerValue(pdu) != 1 {
			return nil
		}
		if ifType[higher] != ifTypeIEEE8023adLag {
			return nil
		}
		if _, known := ifType[lower]; !known {
			return nil
		}
		// A port under two aggregates is not something a device should
		// report; the lower ifIndex wins so the answer does not change
		// from walk to walk.
		if cur, dup := out[lower]; !dup || higher < cur {
			out[lower] = higher
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("ifStackStatus: %w", err)
	}
	return out, nil
}

// applyLagMembership sets LagIfIndex on each interface from lag (member
// ifIndex → aggregate ifIndex). A nil map leaves every interface at 0.
func applyLagMembership(ifaces []Interface, lag map[uint32]uint32) {
	for i := range ifaces {
		ifaces[i].LagIfIndex = lag[ifaces[i].IfIndex]
	}
}

// stackIndexFromOID extracts (ifStackHigherLayer, ifStackLowerLayer)
// from an ifStackStatus instance OID.
func stackIndexFromOID(full string) (higher, lower uint32, ok bool) {
	tail, found := strings.CutPrefix(strings.TrimPrefix(full, "."), OIDIfStackStatus+".")
	if !found {
		return 0, 0, false
	}
	parts := strings.Split(tail, ".")
	if len(parts) != 2 {
		return 0, 0, false
	}
	h, err := strconv.ParseUint(parts[0], 10, 32)
	if err != nil {
		return 0, 0, false
	}
	l, err := strconv.ParseUint(parts[1], 10, 32)
	if err != nil {
		return 0, 0, false
	}
	return uint32(h), uint32(l), true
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

// bestUptimeMs picks the device's uptime from the three clocks it may
// report. Each can only read low, never high:
//
//   - sysUpTime counts from when the SNMP agent started, so an agent
//     restart sets it back to zero on a device that has been up for
//     months, and as 32-bit TimeTicks it wraps to zero every 497 days;
//   - hrSystemUptime counts from when the host booted, and wraps the
//     same way;
//   - snmpEngineTime counts from when the SNMP engine started, in
//     seconds, and does not wrap in practice.
//
// So the largest is the closest to the truth. It is still short for a
// device that has been up more than 497 days and whose agent restarted
// since: nothing it reports says so.
func bestUptimeMs(sysUpMs, hostUpMs, engineUpMs uint64) uint64 {
	return max(sysUpMs, hostUpMs, engineUpMs)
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
