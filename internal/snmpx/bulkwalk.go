package snmpx

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/gosnmp/gosnmp"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

// Table walks size each GETBULK request so that its reply fits in one
// packet.
//
// A reply bigger than the path MTU leaves the device as IP fragments,
// and some networks lose fragments: from the on-prem Arista switches to
// the Azure appliance, most UDP 5-tuples lost every fragmented reply
// while replies that fit in one packet always arrived. gosnmp's
// BulkWalk asks for 50 rows a request and gives up at the first reply
// that does not arrive, so walks stopped part-way whenever a page of 50
// rows came to more than about 1,350 bytes.
//
// session.walk replaces BulkWalk. It asks for as many rows as fit in the
// session's reply budget, judging row size from the rows the column has
// already returned. When a reply still does not arrive it asks again for
// fewer rows, and shrinks the budget if the lost reply was a big one,
// instead of failing the walk.
const (
	// replyBudgetBytes is the reply size, in bytes of UDP payload, a
	// session aims for at first. It fits a 1,280-byte path MTU with room
	// for the IP and UDP headers and for estimation error (the DNS flag
	// day chose 1,232 bytes for the same reason).
	replyBudgetBytes = 1200
	// minReplyBudgetBytes is the smallest budget a session shrinks to:
	// the message size every SNMP engine must accept (RFC 3417 §3.2).
	minReplyBudgetBytes = 484
	// maxPageRows caps the rows one request asks for, whatever the
	// budget allows. It is gosnmp's default.
	maxPageRows = 50
	// firstRowBytes is the size assumed for each row of a column's first
	// page, before the column has returned any rows.
	firstRowBytes = 100
	// stringRowBytes is the smallest size assumed for each row of a column
	// of strings. Strings vary in length from row to row: rows seen so
	// far can be short and the next page long (a run of ports with no
	// description, then a run with long ones). 100 bytes covers an
	// IF-MIB DisplayString of up to 64 characters (ifAlias) under any
	// index, so such a column cannot outgrow its pages.
	stringRowBytes = 100
	// lostInARow is how many replies in a row may be lost before a
	// session gives up: a lost request is sent twice more, asking for a
	// quarter of the rows each time.
	lostInARow = 3
)

// session is one UDP conversation with an agent: one gosnmp client, so
// one source port. It is not safe for concurrent use; every walk runs
// its requests one after another.
type session struct {
	g      *gosnmp.GoSNMP
	target string
	// overhead is the estimated size of a reply apart from its varbinds:
	// the message header, community or USM parameters, and PDU header.
	overhead int
	// budget is the reply size the session aims for. It shrinks when a
	// big reply is lost.
	budget int
	// lost counts replies lost since the last one that arrived.
	lost int
	// err is set once lostInARow replies in a row are lost. Every later
	// request returns it at once instead of waiting out more timeouts.
	err error
}

// openSession connects to target with cfg. The caller closes it.
func openSession(ctx context.Context, target string, cfg Config) (*session, error) {
	g, err := buildGoSNMP(target, cfg, ctx)
	if err != nil {
		return nil, err
	}
	if err := g.Connect(); err != nil {
		return nil, fmt.Errorf("snmp connect %s: %w", target, err)
	}
	return &session{
		g:        g,
		target:   target,
		overhead: replyOverhead(cfg),
		budget:   replyBudgetBytes,
	}, nil
}

func (s *session) close() {
	_ = s.g.Conn.Close()
}

// replyOverhead estimates the bytes of a reply that are not varbinds.
// v2c: message and PDU headers (29 bytes with a 4-byte request ID) plus
// the community. v3: headers, USM parameters with the longest
// authentication digest (SHA-512) and the scoped-PDU header, plus the
// user and context names.
func replyOverhead(cfg Config) int {
	if cfg.Version == "v3" {
		return 220 + len(cfg.V3Username) + len(cfg.V3Context)
	}
	return 32 + len(cfg.Community)
}

// column tracks what one walk has seen of a column so far.
type column struct {
	rows    int  // rows returned
	largest int  // largest varbind returned, in bytes
	strings bool // the column holds strings
	// penalty divides the page size. A lost reply multiplies it by 4,
	// each reply that arrives halves it again.
	penalty int
}

func (c *column) observe(pdu gosnmp.SnmpPDU) {
	c.rows++
	if n := varbindBytes(pdu); n > c.largest {
		c.largest = n
	}
	switch pdu.Type {
	case gosnmp.OctetString, gosnmp.Opaque, gosnmp.BitString:
		c.strings = true
	}
}

// rowBytes is the size to plan on for each row of the next page.
func (c *column) rowBytes() int {
	if c.rows == 0 {
		return firstRowBytes
	}
	b := c.largest
	if c.strings && b < stringRowBytes {
		b = stringRowBytes
	}
	// Headroom: counters and indexes grow a byte now and then, and an
	// agent may encode lengths in more bytes than it needs to.
	return b + b/8 + 2
}

// pageRows returns how many rows to ask for next, and the reply size
// that many rows are expected to come to.
func (s *session) pageRows(c *column) (rows, expect int) {
	per := c.rowBytes() * c.penalty
	rows = (s.budget - s.overhead) / per
	if rows < 1 {
		rows = 1
	}
	if rows > maxPageRows {
		rows = maxPageRows
	}
	return rows, s.overhead + rows*c.rowBytes()
}

// isLostReply reports whether err means the agent's reply never came:
// gosnmp gave up waiting with time left on the context. An expired or
// cancelled context, a refused connection, or a reply that could not be
// decoded or authenticated is a different failure that a smaller
// request would not fix.
func isLostReply(err error) bool {
	if err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	return strings.Contains(err.Error(), "request timeout")
}

// noteLost records a lost reply. It returns an error once lostInARow
// replies in a row are lost, and from then on the session refuses every
// request with that error.
func (s *session) noteLost(err error) error {
	s.lost++
	obs.SNMPRepliesLostTotal.WithLabelValues(s.target).Inc()
	if s.lost >= lostInARow {
		s.err = fmt.Errorf("snmp %s: %d replies in a row lost: %w", s.target, s.lost, err)
		return s.err
	}
	return nil
}

// send makes one request with gosnmp's own retries turned off: they
// would send the same request again, and a reply too big for the path
// is lost every time. The walker resends lost requests itself, smaller.
func (s *session) send(req func() (*gosnmp.SnmpPacket, error)) (*gosnmp.SnmpPacket, error) {
	saved := s.g.Retries
	s.g.Retries = 0
	defer func() { s.g.Retries = saved }()
	return req()
}

// get fetches oids with a GET, resending it if the reply is lost.
func (s *session) get(oids []string) (*gosnmp.SnmpPacket, error) {
	for {
		if s.err != nil {
			return nil, s.err
		}
		resp, err := s.send(func() (*gosnmp.SnmpPacket, error) { return s.g.Get(oids) })
		if err == nil {
			s.lost = 0
			return resp, nil
		}
		if !isLostReply(err) {
			return nil, err
		}
		if err := s.noteLost(err); err != nil {
			return nil, err
		}
	}
}

// walk calls fn for every varbind under root, in order. It keeps the
// semantics of gosnmp's BulkWalk, which it replaces:
//
//   - When the first varbind of the first reply is already outside root,
//     root is a scalar or an empty subtree, and a GET of root itself
//     decides which.
//   - endOfMibView, noSuchObject or noSuchInstance ends the walk, as
//     does the first varbind outside root.
//   - An error-status in the reply to the first request ends the walk
//     without an error, as does noSuchName at any point. tooBig makes
//     walk ask again for fewer rows.
//   - A varbind that does not sort after the OID requested is an error:
//     a walk must move forward or it never ends.
//
// What differs is the page size; that a lost reply is resent smaller
// rather than ending the walk (see replyBudgetBytes); and that any other
// error-status after rows have come back is an error, because the table
// stopped partway and a caller must not take it as whole.
func (s *session) walk(root string, fn gosnmp.WalkFunc) error {
	if !strings.HasPrefix(root, ".") {
		root = "." + root
	}
	col := column{penalty: 1}
	oid := root
	first := true
	for {
		if s.err != nil {
			return s.err
		}
		rows, expect := s.pageRows(&col)
		resp, err := s.send(func() (*gosnmp.SnmpPacket, error) {
			return s.g.GetBulk([]string{oid}, 0, uint32(rows))
		})
		if err != nil {
			if !isLostReply(err) {
				return err
			}
			if err := s.noteLost(err); err != nil {
				return err
			}
			col.penalty = min(col.penalty*4, 1<<10)
			// A reply expected to come close to the budget may have been lost
			// because the budget is more than the path carries in one packet.
			// Aim lower for the rest of the session. A small lost reply says
			// nothing about the path, so the budget stays.
			if expect >= s.budget/2 {
				s.budget = max(minReplyBudgetBytes, min(s.budget, expect*3/4))
			}
			continue
		}
		s.lost = 0
		if col.penalty > 1 {
			col.penalty /= 2
		}

		switch resp.Error {
		case gosnmp.NoError:
		case gosnmp.TooBig:
			if rows == 1 {
				return fmt.Errorf("snmp %s: walk %s: agent says one row is too big to send", s.target, root)
			}
			col.penalty = min(col.penalty*4, 1<<10)
			continue
		case gosnmp.NoSuchName:
			// How an SNMPv1-style agent says the walk has left its view.
			return nil
		default:
			// Before any row, an error is how some agents answer for a
			// subtree they cannot serve, and the walk ends with no rows, as
			// gosnmp's BulkWalk ends it. After rows, it means the agent
			// failed partway, for example an AgentX subagent that stopped
			// answering, and the table is not whole.
			if first {
				return nil
			}
			return fmt.Errorf("snmp %s: walk %s: agent answered %v partway through", s.target, root, resp.Error)
		}
		if len(resp.Variables) == 0 {
			return nil
		}

		for i, pdu := range resp.Variables {
			switch pdu.Type {
			case gosnmp.EndOfMibView, gosnmp.NoSuchObject, gosnmp.NoSuchInstance:
				return nil
			}
			if !strings.HasPrefix(pdu.Name, root+".") {
				if first && i == 0 {
					return s.getRoot(root, fn)
				}
				return nil
			}
			if compareOID(oid, pdu.Name) >= 0 {
				return fmt.Errorf("snmp %s: walk %s: OID not increasing: %s >= %s", s.target, root, oid, pdu.Name)
			}
			col.observe(pdu)
			if err := fn(pdu); err != nil {
				return err
			}
		}
		oid = resp.Variables[len(resp.Variables)-1].Name
		first = false
	}
}

// getRoot finishes a walk whose root names a scalar or an empty
// subtree: it reports root itself if the agent has a value for it.
func (s *session) getRoot(root string, fn gosnmp.WalkFunc) error {
	resp, err := s.get([]string{root})
	if err != nil {
		return err
	}
	if resp.Error != gosnmp.NoError || len(resp.Variables) == 0 {
		return nil
	}
	pdu := resp.Variables[0]
	switch pdu.Type {
	case gosnmp.EndOfMibView, gosnmp.NoSuchObject, gosnmp.NoSuchInstance:
		return nil
	}
	if pdu.Name != root {
		return nil
	}
	return fn(pdu)
}

// compareOID orders two dotted OIDs by their sub-identifiers as
// numbers, as agents order them. An OID sorts before any OID it is a
// prefix of. Sub-identifiers are decimal without leading zeros, so a
// shorter one is the smaller number.
func compareOID(a, b string) int {
	a = strings.TrimPrefix(a, ".")
	b = strings.TrimPrefix(b, ".")
	for {
		switch {
		case a == "" && b == "":
			return 0
		case a == "":
			return -1
		case b == "":
			return 1
		}
		var x, y string
		x, a, _ = strings.Cut(a, ".")
		y, b, _ = strings.Cut(b, ".")
		if x == y {
			continue
		}
		if len(x) != len(y) {
			if len(x) < len(y) {
				return -1
			}
			return 1
		}
		if x < y {
			return -1
		}
		return 1
	}
}

// varbindBytes estimates a varbind's size as an agent encodes it:
// SEQUENCE { name OBJECT IDENTIFIER, value }, with the shortest BER
// length fields.
func varbindBytes(pdu gosnmp.SnmpPDU) int {
	return tlvBytes(tlvBytes(oidBytes(pdu.Name)) + tlvBytes(valueBytes(pdu)))
}

// tlvBytes is the size of a BER tag-length-value holding content bytes.
func tlvBytes(content int) int {
	switch {
	case content < 0x80:
		return 2 + content
	case content <= 0xff:
		return 3 + content
	case content <= 0xffff:
		return 4 + content
	default:
		return 5 + content
	}
}

// oidBytes is the size of an OID's BER content: the first two
// sub-identifiers share one base-128 number, the rest take one each.
func oidBytes(oid string) int {
	parts := strings.Split(strings.TrimPrefix(oid, "."), ".")
	if len(parts) < 2 {
		return 1
	}
	a, _ := strconv.ParseUint(parts[0], 10, 64)
	b, _ := strconv.ParseUint(parts[1], 10, 64)
	n := base128Bytes(a*40 + b)
	for _, p := range parts[2:] {
		v, _ := strconv.ParseUint(p, 10, 64)
		n += base128Bytes(v)
	}
	return n
}

func base128Bytes(v uint64) int {
	n := 1
	for v >= 0x80 {
		v >>= 7
		n++
	}
	return n
}

// valueBytes is the size of a varbind value's BER content, from the Go
// value gosnmp decoded it into.
func valueBytes(pdu gosnmp.SnmpPDU) int {
	switch v := pdu.Value.(type) {
	case nil:
		return 0
	case []byte:
		return len(v)
	case string:
		switch pdu.Type {
		case gosnmp.ObjectIdentifier:
			return oidBytes(v)
		case gosnmp.IPAddress:
			if strings.Contains(v, ":") {
				return 16
			}
			return 4
		}
		return len(v)
	case int:
		return signedBytes(int64(v))
	case int32:
		return signedBytes(int64(v))
	case int64:
		return signedBytes(v)
	case uint:
		return unsignedBytes(uint64(v))
	case uint32:
		return unsignedBytes(uint64(v))
	case uint64:
		return unsignedBytes(v)
	case *big.Int:
		return len(v.Bytes()) + 1
	default:
		return 9
	}
}

// signedBytes is the size of a two's-complement BER INTEGER.
func signedBytes(v int64) int {
	n := 1
	for v > 127 || v < -128 {
		v >>= 8
		n++
	}
	return n
}

// unsignedBytes is the size of a BER-encoded unsigned value, which takes
// a leading zero byte when its top bit is set.
func unsignedBytes(v uint64) int {
	n := 1
	for v > 127 {
		v >>= 8
		n++
	}
	return n
}
