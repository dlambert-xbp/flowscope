package snmpx

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/gosnmp/gosnmp"
)

// BGPPeer is one entry on the bgp_peers table. The walker produces
// these from RFC 4273 bgpPeerTable; cbgpPeer3Table / jnxBgpM2 walks
// produce the same shape with the Source field set accordingly so
// the read path can prefer the richer vendor MIB when present.
//
// Pre-cbgp / pre-jnxbgp BGP4-MIB only exposes IPv4 peers and only
// the global routing table (VRF = "default"); the walker emits
// PeerAddr in v4 dotted form for those. Storage code converts to
// v4-mapped IPv6 for the IPv6 column. cbgpPeer3 / jnxBgpM2 walkers
// populate VRF from the index so multi-VRF devices show peers
// grouped per routing instance.
type BGPPeer struct {
	PolledAt        time.Time
	Exporter        string
	VRF             string // 'default' for global table; vendor MIB walks fill in non-default VRF names
	PeerAddr        string // dotted v4 or v6 string
	PeerASN         uint32
	LocalASN        uint32
	State           string // 'idle' | 'connect' | 'active' | 'opensent' | 'openconfirm' | 'established' | 'unknown'
	AdminStatus     string // 'start' | 'stop' | ''
	EstablishedAt   time.Time // zero when device didn't supply or peer not Established
	LastChangeAt    time.Time // zero when device didn't supply
	AFI             string // 'ipv4' | 'ipv6' | ''
	SAFI            string // 'unicast' | 'multicast' | 'mpls-vpn' | ''
	PeerDescription string
	Source          string // 'bgp4' | 'cbgp' | 'jnxbgp'
}

// VRFDefault is the canonical name for the global / "no VRF" routing
// table. Used both as the BGP4-MIB walker's hardcoded VRF (since
// that MIB has no VRF concept) and as the default column value in
// the bgp_peers schema.
const VRFDefault = "default"

// walkBGPPeers fetches the RFC 4273 bgpPeerTable rows. Returns an
// empty slice (no error) on devices that don't implement BGP4-MIB —
// most CPEs and L2 switches won't. When a column or bgpLocalAs cannot
// be fetched it returns an error and no peers: a peer missing the
// columns after the failed one would show a zero ASN and no state times.
//
// The walker is deliberately minimal in phase 2: BGP4-MIB only,
// IPv4-only peers, 16-bit ASN. Vendor extensions (cbgpPeer2 for
// IPv6 + 32-bit ASN, jnxBgpM2) are additive in a follow-up — the
// table schema and the BGPPeer struct are already shaped for them.
func walkBGPPeers(s *session, exporter string) ([]BGPPeer, error) {
	type entry struct {
		state          int
		adminStatus    int
		remoteAS       int
		localAS        uint32
		fsmEstablished uint32 // seconds since last established (Counter32)
		inUpdateAge    uint32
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

	// Index suffix for bgpPeerTable rows is the peer IPv4 address
	// (4 octets, dotted). gosnmp prepends a leading dot; tolerate both.
	parseSuffix := func(name, base string) (suffix string, ok bool) {
		n := strings.TrimPrefix(name, ".")
		if !strings.HasPrefix(n, base+".") {
			return "", false
		}
		return strings.TrimPrefix(n, base+"."), true
	}

	walk := func(name, oid string, fn func(suffix string, pdu gosnmp.SnmpPDU)) error {
		err := s.walk(oid, func(pdu gosnmp.SnmpPDU) error {
			suffix, ok := parseSuffix(pdu.Name, oid)
			if !ok {
				return nil
			}
			fn(suffix, pdu)
			return nil
		})
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	}

	if err := walk("bgpPeerState", OIDBgpPeerState, func(suffix string, pdu gosnmp.SnmpPDU) {
		ensure(suffix).state = integerValue(pdu)
	}); err != nil {
		return nil, err
	}
	if len(by) == 0 {
		// Device doesn't speak BGP4-MIB. Return early so we don't waste
		// round-trips on the rest of the columns.
		return nil, nil
	}
	if err := walk("bgpPeerAdminStatus", OIDBgpPeerAdminStatus, func(suffix string, pdu gosnmp.SnmpPDU) {
		ensure(suffix).adminStatus = integerValue(pdu)
	}); err != nil {
		return nil, err
	}
	if err := walk("bgpPeerRemoteAs", OIDBgpPeerRemoteAS, func(suffix string, pdu gosnmp.SnmpPDU) {
		ensure(suffix).remoteAS = integerValue(pdu)
	}); err != nil {
		return nil, err
	}
	if err := walk("bgpPeerFsmEstablishedTime", OIDBgpPeerFsmEstablishedTime, func(suffix string, pdu gosnmp.SnmpPDU) {
		ensure(suffix).fsmEstablished = uint32Value(pdu)
	}); err != nil {
		return nil, err
	}
	if err := walk("bgpPeerInUpdateElapsedTime", OIDBgpPeerInUpdateElapsedTime, func(suffix string, pdu gosnmp.SnmpPDU) {
		ensure(suffix).inUpdateAge = uint32Value(pdu)
	}); err != nil {
		return nil, err
	}

	// bgpLocalAs is a scalar; one Get is enough. A device that doesn't
	// expose it answers noSuchObject, which leaves the local-ASN column
	// at 0; only a reply that never comes is an error.
	pkt, err := s.get([]string{OIDBgpPeerLocalAS + ".0"})
	if err != nil {
		return nil, fmt.Errorf("bgpLocalAs: %w", err)
	}
	var localAS uint32
	if len(pkt.Variables) == 1 {
		localAS = uint32Value(pkt.Variables[0])
	}

	now := time.Now().UTC()
	out := make([]BGPPeer, 0, len(by))
	for suffix, e := range by {
		peerIP := net.ParseIP(suffix)
		if peerIP == nil {
			continue
		}
		var establishedAt time.Time
		if e.state == 6 && e.fsmEstablished > 0 {
			establishedAt = now.Add(-time.Duration(e.fsmEstablished) * time.Second)
		}
		var lastChangeAt time.Time
		if e.inUpdateAge > 0 {
			lastChangeAt = now.Add(-time.Duration(e.inUpdateAge) * time.Second)
		}
		out = append(out, BGPPeer{
			PolledAt:      now,
			Exporter:      exporter,
			VRF:           VRFDefault, // BGP4-MIB has no VRF concept — global table only
			PeerAddr:      peerIP.String(),
			PeerASN:       uint32(e.remoteAS),
			LocalASN:      localAS,
			State:         BgpPeerStateName(e.state),
			AdminStatus:   BgpAdminStatusName(e.adminStatus),
			EstablishedAt: establishedAt,
			LastChangeAt:  lastChangeAt,
			AFI:           "ipv4", // BGP4-MIB is IPv4-only
			SAFI:          "unicast",
			Source:        "bgp4",
		})
	}
	return out, nil
}

// uint32Value extracts a Counter32 / Unsigned32 value from a PDU.
// Falls back to integerValue's int truncation for INTEGER PDUs that
// gosnmp returned via the type system without coercing.
func uint32Value(pdu gosnmp.SnmpPDU) uint32 {
	switch v := pdu.Value.(type) {
	case uint:
		return uint32(v)
	case uint32:
		return v
	case uint64:
		return uint32(v)
	case int:
		if v < 0 {
			return 0
		}
		return uint32(v)
	case int32:
		if v < 0 {
			return 0
		}
		return uint32(v)
	case int64:
		if v < 0 {
			return 0
		}
		return uint32(v)
	}
	return 0
}

// WalkBGP is the Client-interface entry point: returns the BGP peers
// the device exposes, or an empty slice if it doesn't speak BGP at
// all. Logging the failure mode is the caller's job (so operators
// can correlate with scheduler metrics).
//
// It walks two sources and returns the peers of both:
//
//   - The default VRF, from the first of these that has peers:
//     ARISTA-BGP4V2-MIB (Arista EOS: IPv6 peers, 32-bit ASNs and
//     descriptions), cbgpPeer3Table (Cisco, TODO stub),
//     jnxBgpM2PeerTable (Junos, TODO stub), then RFC 4273 BGP4-MIB
//     (global table only, IPv4 peers, 16-bit ASN; works on any
//     standards-compliant gear that runs BGP).
//   - Every other VRF, through ARISTA-VRF-MIB (Arista EOS): discover
//     the VRFs, then walk BGP4-MIB once per VRF in that VRF's SNMP
//     context (`community@vrfname` for v2c, the context name for v3).
//     This is the only SNMP-accessible source of per-VRF BGP on EOS: no
//     Arista BGP MIB names the VRF, but every VRF has its own context
//     with a complete BGP4-MIB view. aristaVrfTable does not list the
//     default VRF, which is why the default walk always runs.
//
// When part of the walk fails, WalkBGP returns the peers of the VRFs
// that were walked in full together with an error naming what failed.
func (rc *RealClient) WalkBGP(ctx context.Context, target string) ([]BGPPeer, error) {
	global, gerr := walkBGPDefault(ctx, rc.cfg, target)
	if gerr != nil {
		gerr = fmt.Errorf("default vrf: %w", gerr)
	}
	named, vrfs, nerr := walkBGPPerVRFArista(ctx, rc.cfg, target)
	// ARISTA-BGP4V2-MIB's other instances are other VRFs' peers under
	// made-up "vrf-N" names. They are kept only when VRF discovery worked
	// and found none, as on an EOS too old for ARISTA-VRF-MIB: then nothing
	// else shows those peers. When it found VRFs, their walks name the
	// peers. When it failed (vrfs is 0 and nerr set), the walk is tried
	// again next pass, and "vrf-N" rows written now would stand beside the
	// named ones as peers of their own.
	if vrfs > 0 || nerr != nil {
		global = defaultVRFOnly(global)
	}
	return append(global, named...), errors.Join(gerr, nerr)
}

// walkBGPDefault walks the default VRF's peers: the first source in
// WalkBGP's list that has any.
func walkBGPDefault(ctx context.Context, cfg Config, target string) ([]BGPPeer, error) {
	s, err := openSession(ctx, target, cfg)
	if err != nil {
		return nil, err
	}
	defer s.close()
	if peers, err := walkAristaBGPV2(s, target); err != nil || len(peers) > 0 {
		return peers, err
	}
	if peers := walkCiscoBGPPeer3(s, target); len(peers) > 0 {
		return peers, nil
	}
	if peers := walkJuniperBGPM2(s, target); len(peers) > 0 {
		return peers, nil
	}
	return walkBGPPeers(s, target)
}

// defaultVRFOnly drops peers outside the default VRF. ARISTA-BGP4V2-MIB
// numbers routing instances rather than naming them (see
// aristaInstanceToVRF); once the VRFs have been walked by name, its
// other instances would repeat those peers under made-up "vrf-N" names.
func defaultVRFOnly(peers []BGPPeer) []BGPPeer {
	out := peers[:0]
	for _, p := range peers {
		if p.VRF == VRFDefault {
			out = append(out, p)
		}
	}
	return out
}

// walkBGPPerVRFArista is the per-VRF context walker for Arista EOS.
// Two-step:
//
//  1. Open a default-context session and walk aristaVrfTable to get
//     the list of configured VRFs (banctec_bpo, datacenter,
//     exela_cloud, …).
//  2. For each VRF, open a fresh session in that VRF's context and
//     walk RFC 4273 bgpPeerTable. Tag the resulting BGPPeer rows with
//     the real VRF name and Source="bgp4-vrf".
//
// vrfs is how many VRFs discovery found. It is 0 when the device
// doesn't expose ARISTA-VRF-MIB (not an Arista, or EOS too old), has
// no VRFs configured, or discovery failed (then err says so). A VRF
// whose walk fails is left out of peers and named in err; the others
// are still returned.
func walkBGPPerVRFArista(ctx context.Context, cfg Config, target string) (peers []BGPPeer, vrfs int, err error) {
	// Both v2c and v3 are supported. v2c uses community@vrf
	// addressing; v3 uses ContextName on the gosnmp session. Bail
	// only if we don't have credentials of either flavor.
	switch cfg.Version {
	case "", "v2c":
		if cfg.Community == "" {
			slog.Info("snmp: bgp per-vrf skipped (v2c with no community)", "exporter", target)
			return nil, 0, nil
		}
	case "v3":
		if cfg.V3Username == "" {
			slog.Info("snmp: bgp per-vrf skipped (v3 with no username)", "exporter", target)
			return nil, 0, nil
		}
	default:
		slog.Info("snmp: bgp per-vrf skipped (unsupported version)", "exporter", target, "version", cfg.Version)
		return nil, 0, nil
	}
	names, err := discoverAristaVRFs(ctx, cfg, target)
	if err != nil {
		return nil, 0, fmt.Errorf("vrf discovery: %w", err)
	}
	slog.Info("snmp: bgp per-vrf vrf discovery",
		"exporter", target,
		"version", cfg.Version,
		"vrfs_found", len(names),
		"vrfs", names,
	)
	var errs []error
	for _, vrf := range names {
		if vrf == VRFDefault {
			// The default walk covers it.
			continue
		}
		if ctx.Err() != nil {
			errs = append(errs, fmt.Errorf("vrf %s: %w", vrf, ctx.Err()))
			break
		}
		vp, err := walkVRFContextBGP(ctx, cfg, target, vrf)
		if err != nil {
			errs = append(errs, fmt.Errorf("vrf %s: %w", vrf, err))
			continue
		}
		slog.Info("snmp: bgp per-vrf walked",
			"exporter", target,
			"vrf", vrf,
			"peers", len(vp),
		)
		peers = append(peers, vp...)
	}
	return peers, len(names), errors.Join(errs...)
}

// discoverAristaVRFs walks aristaVrfTable in the default context and
// returns the configured VRF names. The OID suffix of any column
// under the entry is the VRF name encoded as a length-prefixed
// SnmpAdminString.
func discoverAristaVRFs(ctx context.Context, cfg Config, target string) ([]string, error) {
	s, err := openSession(ctx, target, cfg)
	if err != nil {
		return nil, err
	}
	defer s.close()
	var names []string
	err = s.walk(OIDAristaVrfRoutingStatus, func(pdu gosnmp.SnmpPDU) error {
		n := strings.TrimPrefix(pdu.Name, ".")
		if !strings.HasPrefix(n, OIDAristaVrfRoutingStatus+".") {
			return nil
		}
		suffix := strings.TrimPrefix(n, OIDAristaVrfRoutingStatus+".")
		name, ok := parseSnmpAdminStringSuffix(suffix)
		if !ok {
			return nil
		}
		names = append(names, name)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return names, nil
}

// parseSnmpAdminStringSuffix decodes an OID-encoded SnmpAdminString:
// the first sub-OID is the byte length, then `length` sub-OIDs each
// representing one ASCII byte of the string. Returns the decoded
// string. Used for aristaVrfTable's vrfName index.
func parseSnmpAdminStringSuffix(suffix string) (string, bool) {
	parts := strings.Split(suffix, ".")
	if len(parts) < 1 {
		return "", false
	}
	n, err := strconv.Atoi(parts[0])
	if err != nil || n < 0 || n > 255 {
		return "", false
	}
	if len(parts) < 1+n {
		return "", false
	}
	bs := make([]byte, n)
	for i := 0; i < n; i++ {
		b, err := strconv.Atoi(parts[1+i])
		if err != nil || b < 0 || b > 255 {
			return "", false
		}
		bs[i] = byte(b)
	}
	return string(bs), true
}

// walkVRFContextBGP opens a fresh SNMP session targeting the named
// VRF context, walks RFC 4273 bgpPeerTable, and tags every returned
// peer with the VRF name. Source is "bgp4-vrf" so reads can
// distinguish these rows from the global-only "bgp4" walker.
//
// Per-VRF addressing depends on SNMP version:
//   - v2c: mutate community to `base@vrfname` (Arista convention).
//   - v3:  set ContextName on the gosnmp session via cfg.V3Context.
//
// Default VRF queries the device's default context (bare community
// for v2c, empty ContextName for v3).
//
// A VRF with no BGP peers has an empty bgpPeerTable, which is not an
// error; a walk that cannot finish is.
func walkVRFContextBGP(ctx context.Context, cfg Config, target, vrf string) ([]BGPPeer, error) {
	scoped := cfg
	if vrf != VRFDefault {
		switch cfg.Version {
		case "", "v2c":
			scoped.Community = cfg.Community + "@" + vrf
		case "v3":
			// buildGoSNMP forwards V3Context → gosnmp.ContextName
			// so the v3 PDU carries the per-VRF context name.
			scoped.V3Context = vrf
		}
	}
	s, err := openSession(ctx, target, scoped)
	if err != nil {
		return nil, err
	}
	defer s.close()
	peers, err := walkBGPPeers(s, target)
	if err != nil {
		return nil, err
	}
	for i := range peers {
		peers[i].VRF = vrf
		peers[i].Source = "bgp4-vrf"
	}
	return peers, nil
}

// walkAristaBGPV2 walks aristaBgp4V2PeerTable + aristaBgp4V2PeerEventTimesTable.
// Index suffix is `<instance>.<addrType>.<addrLen>.<addrBytes...>`
// (Unsigned32 instance + InetAddressType + length-prefixed
// InetAddress). Devices that don't run BGP, or run it without
// exposing the Arista MIB, return zero rows; the caller then falls
// through to BGP4-MIB. A column that cannot be walked to its end is an
// error, and no peers are returned.
//
// Per the MIB, aristaBgp4V2PeerInstance is "1 for single-instance
// impls"; vendors number additional VRFs sequentially. The MIB
// itself doesn't expose names, so we render instance 1 as "default"
// and others as "vrf-<N>". A friendly-name mapping (instance →
// operator-supplied VRF label) is a later UX layer.
func walkAristaBGPV2(s *session, target string) ([]BGPPeer, error) {
	type entry struct {
		instance       uint32
		addrType       int
		peerAddr       string
		state          int
		adminStatus    int
		remoteAS       uint32
		localAS        uint32
		descr          string
		fsmEstablished uint32
		inUpdateAge    uint32
	}
	by := map[string]*entry{}

	parseSuffix := func(name, base string) (string, bool) {
		n := strings.TrimPrefix(name, ".")
		if !strings.HasPrefix(n, base+".") {
			return "", false
		}
		return strings.TrimPrefix(n, base+"."), true
	}

	ensure := func(suffix string) *entry {
		if e, ok := by[suffix]; ok {
			return e
		}
		instance, addrType, addr, parsed := parseAristaBgpV2Index(suffix)
		if !parsed {
			return nil
		}
		e := &entry{instance: instance, addrType: addrType, peerAddr: addr}
		by[suffix] = e
		return e
	}

	// walk calls fn with the row's entry, for rows whose index parses.
	walk := func(name, oid string, fn func(e *entry, pdu gosnmp.SnmpPDU)) error {
		err := s.walk(oid, func(pdu gosnmp.SnmpPDU) error {
			suffix, ok := parseSuffix(pdu.Name, oid)
			if !ok {
				return nil
			}
			if e := ensure(suffix); e != nil {
				fn(e, pdu)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	}

	if err := walk("aristaBgp4V2PeerState", OIDAristaBgp4V2PeerState, func(e *entry, pdu gosnmp.SnmpPDU) {
		e.state = integerValue(pdu)
	}); err != nil {
		return nil, err
	}
	if len(by) == 0 {
		return nil, nil
	}
	cols := []struct {
		name string
		oid  string
		fn   func(e *entry, pdu gosnmp.SnmpPDU)
	}{
		{"aristaBgp4V2PeerAdminStatus", OIDAristaBgp4V2PeerAdminStatus, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.adminStatus = integerValue(pdu)
		}},
		{"aristaBgp4V2PeerRemoteAs", OIDAristaBgp4V2PeerRemoteAs, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.remoteAS = uint32Value(pdu)
		}},
		{"aristaBgp4V2PeerLocalAs", OIDAristaBgp4V2PeerLocalAs, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.localAS = uint32Value(pdu)
		}},
		{"aristaBgp4V2PeerDescription", OIDAristaBgp4V2PeerDescription, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.descr = octetString(pdu)
		}},
		{"aristaBgp4V2PeerFsmEstablishedTime", OIDAristaBgp4V2PeerFsmEstTime, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.fsmEstablished = uint32Value(pdu)
		}},
		{"aristaBgp4V2PeerInUpdatesElapsedTime", OIDAristaBgp4V2PeerInUpdElapsed, func(e *entry, pdu gosnmp.SnmpPDU) {
			e.inUpdateAge = uint32Value(pdu)
		}},
	}
	for _, c := range cols {
		if err := walk(c.name, c.oid, c.fn); err != nil {
			return nil, err
		}
	}

	now := time.Now().UTC()
	out := make([]BGPPeer, 0, len(by))
	for _, e := range by {
		var establishedAt time.Time
		if e.state == 6 && e.fsmEstablished > 0 {
			establishedAt = now.Add(-time.Duration(e.fsmEstablished) * time.Second)
		}
		var lastChangeAt time.Time
		if e.inUpdateAge > 0 {
			lastChangeAt = now.Add(-time.Duration(e.inUpdateAge) * time.Second)
		}
		afi := "ipv4"
		if e.addrType == 2 {
			afi = "ipv6"
		}
		out = append(out, BGPPeer{
			PolledAt:        now,
			Exporter:        target,
			VRF:             aristaInstanceToVRF(e.instance),
			PeerAddr:        e.peerAddr,
			PeerASN:         e.remoteAS,
			LocalASN:        e.localAS,
			State:           BgpPeerStateName(e.state),
			AdminStatus:     BgpAdminStatusName(e.adminStatus),
			EstablishedAt:   establishedAt,
			LastChangeAt:    lastChangeAt,
			AFI:             afi,
			SAFI:            "unicast",
			PeerDescription: e.descr,
			Source:          "aristabgp",
		})
	}
	return out, nil
}

// parseAristaBgpV2Index parses an aristaBgp4V2PeerEntry suffix
// (instance.addrType.addrLen.addrBytes...). Returns instance,
// InetAddressType (1=ipv4, 2=ipv6), and the peer address as a
// dotted-quad / canonical-IPv6 string.
func parseAristaBgpV2Index(suffix string) (instance uint32, addrType int, addr string, ok bool) {
	parts := strings.Split(suffix, ".")
	if len(parts) < 3 {
		return 0, 0, "", false
	}
	inst, err := strconv.ParseUint(parts[0], 10, 32)
	if err != nil {
		return 0, 0, "", false
	}
	at, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, "", false
	}
	alen, err := strconv.Atoi(parts[2])
	if err != nil || alen < 0 {
		return 0, 0, "", false
	}
	if len(parts) < 3+alen {
		return 0, 0, "", false
	}
	addrBytes := make([]byte, alen)
	for i := 0; i < alen; i++ {
		b, err := strconv.Atoi(parts[3+i])
		if err != nil || b < 0 || b > 255 {
			return 0, 0, "", false
		}
		addrBytes[i] = byte(b)
	}
	switch at {
	case 1: // ipv4
		if alen != 4 {
			return 0, 0, "", false
		}
		addr = net.IP(addrBytes).String()
	case 2: // ipv6
		if alen != 16 {
			return 0, 0, "", false
		}
		addr = net.IP(addrBytes).String()
	default:
		return 0, 0, "", false
	}
	return uint32(inst), at, addr, true
}

// aristaInstanceToVRF renders a numeric peer instance as a VRF
// string. Instance 1 is the global table per the MIB convention;
// others are formatted as "vrf-<N>" until an operator-supplied
// instance→name mapping ships.
func aristaInstanceToVRF(instance uint32) string {
	if instance == 0 || instance == 1 {
		return VRFDefault
	}
	return fmt.Sprintf("vrf-%d", instance)
}

// walkCiscoBGPPeer3 walks cbgpPeer3Table from CISCO-BGP4-MIB (the
// VRF-aware extension). The OID index is
// (vrfName.addrType.addrLen.addr...) so a non-trivial parser is
// needed to extract the VRF name (variable-length SnmpAdminString)
// and InetAddress encoding.
//
// TODO(phase 2.5b): implement the real walker. For now this returns
// nil so WalkBGP falls through to BGP4-MIB. Tracked in the design
// doc Phase 2 follow-up section. The mock client emits multi-VRF
// peers so the UI / alert template / scope filter are exercisable
// without this real walker landing first.
func walkCiscoBGPPeer3(s *session, target string) []BGPPeer {
	_ = s
	_ = target
	return nil
}

// walkJuniperBGPM2 walks jnxBgpM2PeerTable. jnxBgpM2PeerRoutingInstance
// carries the VRF name. Same status as walkCiscoBGPPeer3 — TODO for a
// follow-up PR. Returning nil keeps WalkBGP's resolution chain honest:
// fall through to BGP4-MIB on devices we haven't taught yet.
func walkJuniperBGPM2(s *session, target string) []BGPPeer {
	_ = s
	_ = target
	return nil
}
