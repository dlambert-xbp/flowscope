package snmpx

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

// Neighbor is one entry on the lldp_neighbors table. The walker
// produces these from either LLDP or CDP; downstream code (the
// scheduler's persistTopology + the topology API) treats them
// uniformly via DiscoveryProto.
//
// LocalPortName is best-effort: the walker fills it from the same
// inventory snapshot when ifTable was successfully walked first.
// It stays empty on devices that respond to LLDP/CDP but not
// IF-MIB (vanishingly rare on real gear, but possible in lab
// captures and certainly possible on the mock).
type Neighbor struct {
	DiscoveryProto       string
	LocalIfIndex         uint32
	LocalPortName        string
	RemoteChassisID      string
	RemoteSysName        string
	RemoteSysDesc        string
	RemotePortID         string
	RemoteCapabilities   string
	RemoteManagementAddr string // empty when the TLV didn't carry one
}

// walkLLDPNeighbors returns the LLDP-MIB lldpRemTable rows. Each row's
// LocalIfIndex is lldpRemLocalPortNum as the device gave it, named from
// portName as if it were an ifIndex. It often is, but not always:
// WalkNeighbors corrects the rows afterwards (resolveLLDPLocalPorts).
//
// The walker is forgiving about content: vendors disagree on which
// TLVs they populate, embedded nulls show up in sys_desc, and a device
// without LLDP simply has no rows. We sanitise on the way out. It is
// strict about the walk itself: when a column cannot be walked to its
// end it returns an error and no rows, because a row missing the
// columns after the failed one would replace a complete row in
// lldp_neighbors.
func walkLLDPNeighbors(s *session, portName map[uint32]string) ([]Neighbor, error) {
	type entry struct {
		chassisSubtype int
		chassisRaw     []byte
		portSubtype    int
		portRaw        []byte
		portDesc       string
		sysName        string
		sysDesc        string
		capEnabled     []byte
		mgmtAddr       string
	}
	// key = "timeMark.localPort.remIndex"; the per-port walk yields one
	// entry per (timeMark, localPort, remIndex) triple. Multiple
	// neighbors on one port are common in shared-segment lab setups.
	by := map[string]*entry{}
	ensure := func(k string) *entry {
		if e, ok := by[k]; ok {
			return e
		}
		e := &entry{}
		by[k] = e
		return e
	}

	// LLDP indices are 3-part: (timeMark, localPort, remIndex). We
	// preserve the full suffix as the map key so the relative ordering
	// inside the table is stable across columns.
	parseSuffix := func(name, base string) (key string, localPort uint32, ok bool) {
		// gosnmp prepends a leading dot on the OID; tolerate both.
		n := strings.TrimPrefix(name, ".")
		if !strings.HasPrefix(n, base+".") {
			return "", 0, false
		}
		tail := strings.TrimPrefix(n, base+".")
		parts := strings.SplitN(tail, ".", 3)
		if len(parts) < 3 {
			return "", 0, false
		}
		var lp uint32
		if _, err := fmt.Sscanf(parts[1], "%d", &lp); err != nil {
			return "", 0, false
		}
		return tail, lp, true
	}

	type col struct {
		name string
		oid  string
		fn   func(e *entry, pdu gosnmp.SnmpPDU)
	}
	walk := func(c col) error {
		err := s.walk(c.oid, func(pdu gosnmp.SnmpPDU) error {
			suffix, _, ok := parseSuffix(pdu.Name, c.oid)
			if !ok {
				return nil
			}
			c.fn(ensure(suffix), pdu)
			return nil
		})
		if err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
		return nil
	}

	// Chassis ID first: a row without one is never kept, so when the
	// column is empty (no neighbors, or no LLDP-MIB) there is nothing to
	// walk the other columns for.
	if err := walk(col{"lldpRemChassisId", OIDLldpRemChassisID, func(e *entry, pdu gosnmp.SnmpPDU) {
		e.chassisRaw = octetBytes(pdu)
	}}); err != nil {
		return nil, err
	}
	if len(by) == 0 {
		return nil, nil
	}
	for _, c := range []col{
		{"lldpRemChassisIdSubtype", OIDLldpRemChassisIdSubtype, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.chassisSubtype = integerValue(pdu)
		}},
		{"lldpRemPortIdSubtype", OIDLldpRemPortIDSubtype, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.portSubtype = integerValue(pdu)
		}},
		{"lldpRemPortId", OIDLldpRemPortID, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.portRaw = octetBytes(pdu)
		}},
		{"lldpRemPortDesc", OIDLldpRemPortDesc, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.portDesc = sanitize(octetString(pdu))
		}},
		{"lldpRemSysName", OIDLldpRemSysName, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.sysName = sanitize(octetString(pdu))
		}},
		{"lldpRemSysDesc", OIDLldpRemSysDesc, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.sysDesc = sanitize(octetString(pdu))
		}},
		{"lldpRemSysCapEnabled", OIDLldpRemSysCapEnabled, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.capEnabled = octetBytes(pdu)
		}},
	} {
		if err := walk(c); err != nil {
			return nil, err
		}
	}

	// Management addresses are sparse and tabled separately; index
	// the suffix into the same map. The suffix shape is
	// "timeMark.localPort.remIndex.addrSubtype.addrLen.addr...". We
	// match the first three numeric parts back to the rest of the
	// row, then format the trailing address bytes per addrSubtype
	// (1=ipv4, 2=ipv6).
	err := s.walk(OIDLldpRemManAddrIfSubtype, func(pdu gosnmp.SnmpPDU) error {
		n := strings.TrimPrefix(pdu.Name, ".")
		if !strings.HasPrefix(n, OIDLldpRemManAddrIfSubtype+".") {
			return nil
		}
		tail := strings.TrimPrefix(n, OIDLldpRemManAddrIfSubtype+".")
		parts := strings.Split(tail, ".")
		if len(parts) < 5 {
			return nil
		}
		// Rebuild the (timeMark, localPort, remIndex) key.
		key := parts[0] + "." + parts[1] + "." + parts[2]
		ent, ok := by[key]
		if !ok {
			return nil
		}
		// parts[3] = addrSubtype, parts[4] = addrLen, parts[5..] = bytes
		var subtype, length int
		if _, err := fmt.Sscanf(parts[3], "%d", &subtype); err != nil {
			return nil
		}
		if _, err := fmt.Sscanf(parts[4], "%d", &length); err != nil {
			return nil
		}
		if len(parts) < 5+length {
			return nil
		}
		raw := make([]byte, length)
		for i := 0; i < length; i++ {
			var b int
			if _, err := fmt.Sscanf(parts[5+i], "%d", &b); err != nil {
				return nil
			}
			raw[i] = byte(b)
		}
		ent.mgmtAddr = formatMgmtAddr(subtype, raw)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("lldpRemManAddrIfSubtype: %w", err)
	}

	out := make([]Neighbor, 0, len(by))
	for suffix, e := range by {
		// Suffix: timeMark.localPort.remIndex
		parts := strings.SplitN(suffix, ".", 3)
		if len(parts) < 3 {
			continue
		}
		var lp uint32
		if _, err := fmt.Sscanf(parts[1], "%d", &lp); err != nil {
			continue
		}
		// A row with no chassis ID at all is meaningless to persist.
		if len(e.chassisRaw) == 0 {
			continue
		}
		n := Neighbor{
			DiscoveryProto:       "lldp",
			LocalIfIndex:         lp,
			LocalPortName:        portName[lp],
			RemoteChassisID:      decodeChassisID(e.chassisSubtype, e.chassisRaw),
			RemoteSysName:        e.sysName,
			RemoteSysDesc:        e.sysDesc,
			RemotePortID:         decodePortID(e.portSubtype, e.portRaw, e.portDesc),
			RemoteCapabilities:   decodeLLDPCapabilities(e.capEnabled),
			RemoteManagementAddr: e.mgmtAddr,
		}
		out = append(out, n)
	}
	return out, nil
}

// walkCDPNeighbors returns the cdpCache table rows. CDP indices are
// 2-part: (cdpCacheIfIndex, cdpCacheDeviceIndex). cdpCacheIfIndex is
// the local ifIndex directly, so we skip the extra map lookup LLDP
// needs.
//
// Many devices don't speak CDP — Arista in default mode, every
// non-Cisco vendor. Their walk finds no rows and this returns an empty
// slice. As with LLDP, a column that cannot be walked to its end is an
// error and no rows are returned.
func walkCDPNeighbors(s *session, portName map[uint32]string) ([]Neighbor, error) {
	type entry struct {
		deviceID     string
		devicePort   string
		platform     string
		version      string
		capabilities []byte
		addrType     int
		addrRaw      []byte
	}
	by := map[string]*entry{}
	ensure := func(k string) *entry {
		if e, ok := by[k]; ok {
			return e
		}
		e := &entry{}
		by[k] = e
		return e
	}

	parseSuffix := func(name, base string) (key string, localIf uint32, ok bool) {
		n := strings.TrimPrefix(name, ".")
		if !strings.HasPrefix(n, base+".") {
			return "", 0, false
		}
		tail := strings.TrimPrefix(n, base+".")
		parts := strings.SplitN(tail, ".", 2)
		if len(parts) < 2 {
			return "", 0, false
		}
		var ifIdx uint32
		if _, err := fmt.Sscanf(parts[0], "%d", &ifIdx); err != nil {
			return "", 0, false
		}
		return tail, ifIdx, true
	}

	type col struct {
		name string
		oid  string
		fn   func(e *entry, pdu gosnmp.SnmpPDU)
	}
	walk := func(c col) error {
		err := s.walk(c.oid, func(pdu gosnmp.SnmpPDU) error {
			suffix, _, ok := parseSuffix(pdu.Name, c.oid)
			if !ok {
				return nil
			}
			c.fn(ensure(suffix), pdu)
			return nil
		})
		if err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
		return nil
	}

	// Device ID first: a row without one is never kept, so when the
	// column is empty there is nothing to walk the other columns for.
	if err := walk(col{"cdpCacheDeviceId", OIDCdpCacheDeviceID, func(e *entry, pdu gosnmp.SnmpPDU) {
		e.deviceID = sanitize(octetString(pdu))
	}}); err != nil {
		return nil, err
	}
	if len(by) == 0 {
		return nil, nil
	}
	for _, c := range []col{
		{"cdpCacheDevicePort", OIDCdpCacheDevicePort, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.devicePort = sanitize(octetString(pdu))
		}},
		{"cdpCachePlatform", OIDCdpCachePlatform, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.platform = sanitize(octetString(pdu))
		}},
		{"cdpCacheVersion", OIDCdpCacheVersion, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.version = sanitize(octetString(pdu))
		}},
		{"cdpCacheCapabilities", OIDCdpCacheCapabilities, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.capabilities = octetBytes(pdu)
		}},
		{"cdpCacheAddressType", OIDCdpCacheAddressType, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.addrType = integerValue(pdu)
		}},
		{"cdpCacheAddress", OIDCdpCacheAddress, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.addrRaw = octetBytes(pdu)
		}},
	} {
		if err := walk(c); err != nil {
			return nil, err
		}
	}

	out := make([]Neighbor, 0, len(by))
	for suffix, e := range by {
		parts := strings.SplitN(suffix, ".", 2)
		if len(parts) < 2 {
			continue
		}
		var lp uint32
		if _, err := fmt.Sscanf(parts[0], "%d", &lp); err != nil {
			continue
		}
		if e.deviceID == "" {
			continue
		}
		// CDP capabilities is a 4-byte big-endian bitmap. Some
		// devices return fewer bytes; pad on the left.
		var capBits uint32
		for _, b := range e.capabilities {
			capBits = (capBits << 8) | uint32(b)
		}
		// Platform is the closest CDP equivalent of LLDP's sys_desc;
		// version adds OS info when present, so concat keeps both
		// signals visible in the topology hover card.
		desc := e.platform
		if e.version != "" {
			if desc != "" {
				desc = desc + " · " + e.version
			} else {
				desc = e.version
			}
		}
		mgmt := ""
		if len(e.addrRaw) > 0 {
			mgmt = formatCDPAddr(e.addrType, e.addrRaw)
		}
		out = append(out, Neighbor{
			DiscoveryProto:       "cdp",
			LocalIfIndex:         lp,
			LocalPortName:        portName[lp],
			RemoteChassisID:      e.deviceID,
			RemoteSysName:        e.deviceID,
			RemoteSysDesc:        desc,
			RemotePortID:         e.devicePort,
			RemoteCapabilities:   decodeCDPCapabilities(capBits),
			RemoteManagementAddr: mgmt,
		})
	}
	return out, nil
}

// decodeChassisID maps lldpRemChassisIdSubtype + raw bytes into a
// printable canonical string. Subtypes 1/2/3/6/7 are already
// printable strings; subtype 4 is a 6-byte MAC; subtype 5 is a
// (1-byte address family) + N-byte network address.
//
// Unknown subtypes fall back to lowercase-hex so the row still
// carries a stable key — the alternative is dropping the neighbor
// which is worse for an operator trying to debug a topology gap.
func decodeChassisID(subtype int, raw []byte) string {
	switch subtype {
	case 4:
		if len(raw) == 6 {
			return formatMAC(raw)
		}
	case 5:
		if len(raw) >= 2 {
			af := int(raw[0])
			body := raw[1:]
			switch af {
			case 1: // IPv4
				if len(body) == 4 {
					return net.IP(body).String()
				}
			case 2: // IPv6
				if len(body) == 16 {
					return net.IP(body).String()
				}
			}
		}
	case 1, 2, 3, 6, 7:
		return sanitize(string(raw))
	}
	// Subtype 4 with non-MAC length, subtype 5 with weird address — and
	// any subtype we don't recognise — fall through to hex.
	return strings.ToLower(hex.EncodeToString(raw))
}

// decodePortID renders the remote port identifier. Subtypes 1/2/3/5/6/7
// are printable; subtype 4 is a network address; subtype 7 is "local"
// (e.g. "Te1/0/47"). When the row is empty but portDesc is populated
// (some vendors only set the desc), fall back to the desc so the UI
// still shows an interface label.
func decodePortID(subtype int, raw []byte, portDesc string) string {
	// Subtype meanings (RFC 7042 / IEEE 802.1AB §8.5.3.3):
	//   1=interfaceAlias, 2=portComponent, 3=macAddress, 4=networkAddress,
	//   5=interfaceName, 6=agentCircuitId, 7=local
	switch subtype {
	case 3:
		if len(raw) == 6 {
			return formatMAC(raw)
		}
	case 4:
		if len(raw) >= 2 {
			af := int(raw[0])
			body := raw[1:]
			switch af {
			case 1:
				if len(body) == 4 {
					return net.IP(body).String()
				}
			case 2:
				if len(body) == 16 {
					return net.IP(body).String()
				}
			}
		}
	}
	if s := sanitize(string(raw)); s != "" {
		return s
	}
	return portDesc
}

// decodeLLDPCapabilities turns the 2-byte lldpRemSysCapEnabled bitmap
// (RFC 4363, lldpV2 §11.5.6) into a stable lowercase CSV. Bit order
// matches the IETF/IEEE spec.
//
//	bit 0 = other
//	bit 1 = repeater
//	bit 2 = bridge (switch)
//	bit 3 = wlan-ap
//	bit 4 = router
//	bit 5 = telephone
//	bit 6 = docsis (cable device)
//	bit 7 = station-only
//	bit 8 = c-vlan-bridge
//	bit 9 = s-vlan-bridge
//	bit 10 = two-port-mac-relay
func decodeLLDPCapabilities(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var bits uint16
	for _, b := range raw {
		bits = (bits << 8) | uint16(b)
	}
	labels := []struct {
		bit  uint16
		name string
	}{
		{1 << 15, "other"},
		{1 << 14, "repeater"},
		{1 << 13, "bridge"},
		{1 << 12, "wlan-ap"},
		{1 << 11, "router"},
		{1 << 10, "telephone"},
		{1 << 9, "docsis"},
		{1 << 8, "station-only"},
		{1 << 7, "c-vlan-bridge"},
		{1 << 6, "s-vlan-bridge"},
		{1 << 5, "two-port-mac-relay"},
	}
	parts := make([]string, 0, 4)
	for _, l := range labels {
		if bits&l.bit != 0 {
			parts = append(parts, l.name)
		}
	}
	return strings.Join(parts, ",")
}

// decodeCDPCapabilities translates the 32-bit cdpCacheCapabilities
// bitmap into the same shared label set LLDP uses, so the API and
// UI can render either uniformly. Cisco's bitmap is denser:
//
//	bit 0 = router
//	bit 1 = transparent-bridge
//	bit 2 = source-route-bridge
//	bit 3 = switch
//	bit 4 = host
//	bit 5 = igmp-router
//	bit 6 = repeater
//	bit 7 = phone
//	bit 8 = remote-mgmt
//	bit 9 = wireless-ap (CAPWAP)
//	bit 10 = two-port-mac-relay
//	bit 11 = sta-only
//
// We collapse "transparent-bridge" + "switch" → "bridge" so the
// label set lines up with LLDP.
func decodeCDPCapabilities(bits uint32) string {
	labels := []struct {
		bit  uint32
		name string
	}{
		{1 << 0, "router"},
		{1 << 1, "bridge"},
		{1 << 2, "source-route-bridge"},
		{1 << 3, "bridge"},
		{1 << 4, "host"},
		{1 << 5, "igmp"},
		{1 << 6, "repeater"},
		{1 << 7, "telephone"},
		{1 << 8, "remote-mgmt"},
		{1 << 9, "wlan-ap"},
		{1 << 10, "two-port-mac-relay"},
		{1 << 11, "station-only"},
	}
	seen := map[string]bool{}
	parts := make([]string, 0, 4)
	for _, l := range labels {
		if bits&l.bit != 0 && !seen[l.name] {
			parts = append(parts, l.name)
			seen[l.name] = true
		}
	}
	return strings.Join(parts, ",")
}

// formatMAC formats 6 raw bytes as colon-separated lowercase hex.
// This is the canonical chassis-ID form anywhere FlowScope shows
// MACs to humans.
func formatMAC(raw []byte) string {
	if len(raw) != 6 {
		return strings.ToLower(hex.EncodeToString(raw))
	}
	return fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x",
		raw[0], raw[1], raw[2], raw[3], raw[4], raw[5])
}

// formatMgmtAddr renders an LLDP management address: subtype 1=ipv4,
// 2=ipv6. Other subtypes (per IANA address family numbers — appletalk,
// decnet, etc.) return empty string; FlowScope ignores them.
func formatMgmtAddr(subtype int, raw []byte) string {
	switch subtype {
	case 1:
		if len(raw) == 4 {
			return net.IP(raw).String()
		}
	case 2:
		if len(raw) == 16 {
			return net.IP(raw).String()
		}
	}
	return ""
}

// formatCDPAddr renders a CDP management address. Type 1 is IP; we
// then infer v4 vs v6 from the byte length. Anything else is dropped
// — we don't surface DECnet management addresses on a 2026 topology
// dashboard.
func formatCDPAddr(addrType int, raw []byte) string {
	if addrType != 1 {
		return ""
	}
	switch len(raw) {
	case 4, 16:
		return net.IP(raw).String()
	}
	return ""
}

// sanitize strips control characters (incl. embedded nulls) from a
// vendor-supplied string. Some switches return trailing nulls in the
// TLV; others embed `\r\n` from a hostname's banner field. We keep
// printable ASCII + non-ASCII letters / digits, drop everything
// else.
func sanitize(s string) string {
	if s == "" {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == 0 {
			continue
		}
		// Allow printable ASCII (0x20..0x7e) plus any byte ≥ 0x80
		// (so UTF-8 multibyte sequences survive). Drop ASCII
		// control bytes.
		if c < 0x20 || c == 0x7f {
			continue
		}
		out = append(out, c)
	}
	return strings.TrimSpace(string(out))
}

// octetBytes returns the raw byte slice from a gosnmp PDU. Where
// octetString would coerce to UTF-8, this keeps binary MAC / chassis
// bytes intact.
func octetBytes(p gosnmp.SnmpPDU) []byte {
	switch v := p.Value.(type) {
	case []byte:
		return v
	case string:
		return []byte(v)
	default:
		return nil
	}
}

// ErrNoLLDP / ErrNoCDP are returned by the walker when the device
// answered SNMP but didn't return any neighbor rows. They aren't
// errors per se — they just let the caller increment the right
// counter and skip the persist step.
var (
	ErrNoLLDP = errors.New("snmpx: no LLDP table")
	ErrNoCDP  = errors.New("snmpx: no CDP table")
)

// WalkNeighbors fetches LLDP first, falls back to CDP for empty
// returns, and combines the two. Real devices typically have one or
// the other; a few Cisco devices have both. The dedup happens at the
// API layer (bidirectional edges A↔B collapse), not here — the
// walker writes everything it sees and lets the read path sort it
// out.
//
// When either table cannot be walked to its end it returns an error
// and no neighbors, so the scheduler keeps the rows it already has
// rather than overwrite them with incomplete ones.
//
// Returns immediately with ctx.Err() if cancelled, so the scheduler's
// 30s walk timeout still applies cleanly.
func (rc *RealClient) WalkNeighbors(ctx context.Context, target string, ifTable map[uint32]string) ([]Neighbor, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s, err := openSession(ctx, target, rc.cfg)
	if err != nil {
		return nil, err
	}
	defer s.close()

	lldp, err := walkLLDPNeighbors(s, ifTable)
	if err != nil {
		return nil, fmt.Errorf("lldp: %w", err)
	}
	cdp, err := walkCDPNeighbors(s, ifTable)
	if err != nil {
		return nil, fmt.Errorf("cdp: %w", err)
	}
	// Last, so a device that does not answer it has cost the neighbor
	// tables nothing: the rows are already read.
	if len(lldp) > 0 && len(ifTable) > 0 {
		if err := resolveLLDPLocalPorts(s, lldp, ifTable); err != nil {
			obs.SNMPWalkFailuresTotal.WithLabelValues(target, "lldp_local_port").Inc()
			slog.Warn("snmp: LLDP local ports not read; neighbors keep the port number the device gave",
				"exporter", target, "err", err)
		}
	}
	out := make([]Neighbor, 0, len(lldp)+len(cdp))
	out = append(out, lldp...)
	return append(out, cdp...), nil
}

// resolveLLDPLocalPorts replaces each row's local port number with the
// interface's ifIndex and name.
//
// lldpRemTable names the local port by lldpLocPortNum. The standard
// does not make that the ifIndex, and on an Arista switch with
// slot/port numbering it is not: Ethernet33/1 is port number 133 and
// ifIndex 33001. Flows and the interface table use the ifIndex, so a
// neighbor row left on the port number names no interface, or the
// wrong one. lldpLocPortTable gives each port number's own ID, which
// on such devices is the interface name; a name found exactly once in
// ifTable decides the ifIndex. lldpLocPortDesc is asked only when the
// ID settled nothing for some row (a device whose port ID is a MAC
// address or a bare number).
//
// A row whose port matches no interface name is left as it was: where
// the port number is the ifIndex that was already right. On an error
// rows resolved before it stay resolved and the rest are left alone.
func resolveLLDPLocalPorts(s *session, rows []Neighbor, ifTable map[uint32]string) error {
	byName := make(map[string]uint32, len(ifTable))
	for idx, name := range ifTable {
		if name == "" {
			continue
		}
		if _, twice := byName[name]; twice {
			byName[name] = 0 // two interfaces share the name: it decides nothing
			continue
		}
		byName[name] = idx
	}
	wanted := map[uint32]bool{}
	for _, r := range rows {
		wanted[r.LocalIfIndex] = true
	}
	resolved := map[uint32]uint32{} // port number -> ifIndex
	column := func(oid string) error {
		return s.walk(oid, func(pdu gosnmp.SnmpPDU) error {
			n := strings.TrimPrefix(pdu.Name, ".")
			if !strings.HasPrefix(n, oid+".") {
				return nil
			}
			port, err := strconv.ParseUint(strings.TrimPrefix(n, oid+"."), 10, 32)
			if err != nil || !wanted[uint32(port)] {
				return nil
			}
			if _, seen := resolved[uint32(port)]; seen {
				return nil
			}
			raw, _ := pdu.Value.([]byte)
			if idx := byName[sanitize(string(raw))]; idx != 0 {
				resolved[uint32(port)] = idx
			}
			return nil
		})
	}
	// done marks the rows already given an ifIndex, so a later pass
	// cannot read that ifIndex as a port number.
	done := make([]bool, len(rows))
	apply := func() {
		for i := range rows {
			if done[i] {
				continue
			}
			if idx, ok := resolved[rows[i].LocalIfIndex]; ok {
				rows[i].LocalIfIndex = idx
				rows[i].LocalPortName = ifTable[idx]
				done[i] = true
			}
		}
		for port := range resolved {
			delete(wanted, port)
		}
		resolved = map[uint32]uint32{}
	}
	if err := column(OIDLldpLocPortID); err != nil {
		apply()
		return fmt.Errorf("lldpLocPortId: %w", err)
	}
	apply()
	if len(wanted) == 0 {
		return nil
	}
	err := column(OIDLldpLocPortDesc)
	apply()
	if err != nil {
		return fmt.Errorf("lldpLocPortDesc: %w", err)
	}
	return nil
}

// WalkNeighbors is the Client interface extension. The MockClient
// implementation lives in mock.go.
type NeighborWalker interface {
	WalkNeighbors(ctx context.Context, target string, ifTable map[uint32]string) ([]Neighbor, error)
}

// neighborWalkDeadline is used by the scheduler to bound the
// neighbor walk; LLDP/CDP walks are usually <2s on real gear, but
// a slow switch could stall. 20s leaves room without colliding
// with the 30s walk budget.
const neighborWalkDeadline = 20 * time.Second
