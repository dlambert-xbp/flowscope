package snmpx

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

// fakeAgent is an SNMPv2c agent on a loopback UDP port. It answers GET
// and GETBULK from a sorted MIB per community, and can lose replies the
// way a path that drops IP fragments does.
type fakeAgent struct {
	t    *testing.T
	conn *net.UDPConn
	port uint16

	mu sync.Mutex // guards every field below
	// mibs maps a community to its varbinds, sorted by OID. A request
	// with an unknown community gets no reply, as on a real agent.
	mibs map[string][]gosnmp.SnmpPDU
	// maxReply drops replies longer than this many bytes. 0: no limit.
	maxReply int
	// answerFirst answers only the first N requests, then none. 0: all.
	answerFirst int
	// lose, when set, loses the reply to every request whose OID it
	// returns true for.
	lose func(oid string) bool
	// tooBig, when set, makes a GETBULK asking for n rows fail with
	// error-status tooBig.
	tooBig func(n uint32) bool
	// tamper, when set, rewrites the varbinds of every reply.
	tamper func(vars []gosnmp.SnmpPDU) []gosnmp.SnmpPDU
	// bulkErr, when set, is asked for the error-status of every GETBULK
	// reply, with the request's OID and the number of GETBULKs answered
	// before it. An error reply carries the request's varbind back, as
	// RFC 3416 has it.
	bulkErr func(oid string, answered int) gosnmp.SNMPError
	bulks   int // GETBULKs answered
	log     []agentExchange
	errs    []string
}

type agentExchange struct {
	community string
	pduType   gosnmp.PDUType
	oid       string
	maxReps   uint32
	size      int // reply bytes
	dropped   bool
}

func startAgent(t *testing.T, mibs map[string][]gosnmp.SnmpPDU) *fakeAgent {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	for _, mib := range mibs {
		sort.Slice(mib, func(i, j int) bool { return compareOID(mib[i].Name, mib[j].Name) < 0 })
	}
	a := &fakeAgent{t: t, conn: conn, port: uint16(conn.LocalAddr().(*net.UDPAddr).Port), mibs: mibs}
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.serve()
	}()
	t.Cleanup(func() {
		_ = conn.Close()
		<-done
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, e := range a.errs {
			t.Errorf("fake agent: %s", e)
		}
	})
	return a
}

func (a *fakeAgent) serve() {
	buf := make([]byte, 65535)
	dec := &gosnmp.GoSNMP{Version: gosnmp.Version2c}
	for {
		n, from, err := a.conn.ReadFromUDP(buf)
		if err != nil {
			return // closed
		}
		req, err := dec.SnmpDecodePacket(buf[:n])
		if err != nil || len(req.Variables) == 0 {
			a.fail("undecodable request: %v", err)
			continue
		}
		if reply := a.answer(req); reply != nil {
			_, _ = a.conn.WriteToUDP(reply, from)
		}
	}
}

func (a *fakeAgent) fail(format string, args ...any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.errs = append(a.errs, fmt.Sprintf(format, args...))
}

// answer builds the reply to req and logs the exchange. It returns nil
// when the reply is lost.
func (a *fakeAgent) answer(req *gosnmp.SnmpPacket) []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	ex := agentExchange{
		community: req.Community,
		pduType:   req.PDUType,
		oid:       req.Variables[0].Name,
		maxReps:   req.MaxRepetitions,
	}
	mib, known := a.mibs[req.Community]
	resp := &gosnmp.SnmpPacket{
		Version:   gosnmp.Version2c,
		Community: req.Community,
		PDUType:   gosnmp.GetResponse,
		RequestID: req.RequestID,
	}
	switch req.PDUType {
	case gosnmp.GetBulkRequest:
		status := gosnmp.NoError
		if a.bulkErr != nil {
			status = a.bulkErr(ex.oid, a.bulks)
		}
		a.bulks++
		switch {
		case a.tooBig != nil && a.tooBig(req.MaxRepetitions):
			resp.Error = gosnmp.TooBig
			resp.Variables = []gosnmp.SnmpPDU{{Name: ex.oid, Type: gosnmp.Null}}
		case status != gosnmp.NoError:
			resp.Error = status
			resp.ErrorIndex = 1
			resp.Variables = []gosnmp.SnmpPDU{{Name: ex.oid, Type: gosnmp.Null}}
		default:
			resp.Variables = bulkFrom(mib, ex.oid, int(req.MaxRepetitions))
		}
	case gosnmp.GetRequest:
		for _, v := range req.Variables {
			resp.Variables = append(resp.Variables, getFrom(mib, v.Name))
		}
	default:
		a.errs = append(a.errs, fmt.Sprintf("unexpected PDU type %v", req.PDUType))
		return nil
	}
	if a.tamper != nil {
		resp.Variables = a.tamper(resp.Variables)
	}
	out, err := resp.MarshalMsg()
	if err != nil {
		a.errs = append(a.errs, fmt.Sprintf("marshal reply: %v", err))
		return nil
	}
	ex.size = len(out)
	ex.dropped = !known ||
		(a.answerFirst > 0 && len(a.log) >= a.answerFirst) ||
		(a.maxReply > 0 && len(out) > a.maxReply) ||
		(a.lose != nil && a.lose(ex.oid))
	a.log = append(a.log, ex)
	if ex.dropped {
		return nil
	}
	return out
}

// bulkFrom returns up to n varbinds that sort after oid, and
// endOfMibView when the MIB runs out first.
func bulkFrom(mib []gosnmp.SnmpPDU, oid string, n int) []gosnmp.SnmpPDU {
	i := sort.Search(len(mib), func(i int) bool { return compareOID(mib[i].Name, oid) > 0 })
	var vars []gosnmp.SnmpPDU
	for ; i < len(mib) && len(vars) < n; i++ {
		vars = append(vars, mib[i])
	}
	if len(vars) < n {
		name := oid
		if len(vars) > 0 {
			name = vars[len(vars)-1].Name
		}
		vars = append(vars, gosnmp.SnmpPDU{Name: name, Type: gosnmp.EndOfMibView})
	}
	return vars
}

func getFrom(mib []gosnmp.SnmpPDU, oid string) gosnmp.SnmpPDU {
	i := sort.Search(len(mib), func(i int) bool { return compareOID(mib[i].Name, oid) >= 0 })
	if i < len(mib) && compareOID(mib[i].Name, oid) == 0 {
		return mib[i]
	}
	return gosnmp.SnmpPDU{Name: oid, Type: gosnmp.NoSuchObject}
}

func (a *fakeAgent) exchanges() []agentExchange {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]agentExchange(nil), a.log...)
}

func (a *fakeAgent) dropped() int {
	n := 0
	for _, ex := range a.exchanges() {
		if ex.dropped {
			n++
		}
	}
	return n
}

func (a *fakeAgent) set(fn func(a *fakeAgent)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	fn(a)
}

// config returns a v2c Config for the agent. timeout is the wait for each
// reply: short, so tests that lose replies stay quick.
func (a *fakeAgent) config(community string, timeout time.Duration) Config {
	return Config{Version: "v2c", Community: community, Port: a.port, Timeout: timeout}
}

const agentAddr = "127.0.0.1"

// lossTimeout is the reply wait in tests that lose replies on purpose:
// each lost reply costs one. Long enough that a loaded test machine does
// not lose any others.
const lossTimeout = 300 * time.Millisecond

func pduStr(oid, s string) gosnmp.SnmpPDU {
	return gosnmp.SnmpPDU{Name: "." + oid, Type: gosnmp.OctetString, Value: []byte(s)}
}

func pduBytes(oid string, b []byte) gosnmp.SnmpPDU {
	return gosnmp.SnmpPDU{Name: "." + oid, Type: gosnmp.OctetString, Value: b}
}

func pduOID(oid, value string) gosnmp.SnmpPDU {
	return gosnmp.SnmpPDU{Name: "." + oid, Type: gosnmp.ObjectIdentifier, Value: "." + value}
}

func pduInt(oid string, v int) gosnmp.SnmpPDU {
	return gosnmp.SnmpPDU{Name: "." + oid, Type: gosnmp.Integer, Value: v}
}

func pduUint(oid string, typ gosnmp.Asn1BER, v uint32) gosnmp.SnmpPDU {
	return gosnmp.SnmpPDU{Name: "." + oid, Type: typ, Value: v}
}

// ifMIB returns the sys* scalars and the IF-MIB columns Walk reads for n
// interfaces, ifIndex 1..n. alias gives each interface's ifAlias.
func ifMIB(n int, alias func(i int) string) []gosnmp.SnmpPDU {
	vars := []gosnmp.SnmpPDU{
		pduStr(OIDSysDescr, "Arista Networks EOS version 4.26.5M running on an Arista Networks DCS-7050SX3-48YC12"),
		{Name: "." + OIDSysObjectID, Type: gosnmp.ObjectIdentifier, Value: ".1.3.6.1.4.1.30065.1.3011.7050.3741.48"},
		pduUint(OIDSysUpTime, gosnmp.TimeTicks, 123456789),
		pduStr(OIDSysContact, "netops"),
		pduStr(OIDSysName, "fake-sw01"),
		pduStr(OIDSysLocation, "lab"),
	}
	for i := 1; i <= n; i++ {
		idx := fmt.Sprint(i)
		oper := 1
		if i%7 == 0 {
			oper = 2
		}
		vars = append(vars,
			pduStr(OIDIfDescr+"."+idx, fmt.Sprintf("Ethernet%d/1", i)),
			pduInt(OIDIfType+"."+idx, 6),
			pduInt(OIDIfMtu+"."+idx, 9214),
			pduUint(OIDIfSpeed+"."+idx, gosnmp.Gauge32, 4294967295),
			pduInt(OIDIfAdminStatus+"."+idx, 1),
			pduInt(OIDIfOperStatus+"."+idx, oper),
			pduUint(OIDIfInDiscards+"."+idx, gosnmp.Counter32, uint32(i)*1000003),
			pduUint(OIDIfInErrors+"."+idx, gosnmp.Counter32, uint32(i)),
			pduUint(OIDIfOutDiscards+"."+idx, gosnmp.Counter32, 4000000000),
			pduUint(OIDIfOutErrors+"."+idx, gosnmp.Counter32, 0),
			pduUint(OIDIfHighSpeed+"."+idx, gosnmp.Gauge32, 25000),
			pduStr(OIDIfAlias+"."+idx, alias(i)),
		)
	}
	// ifCounterDiscontinuityTime: a column after the last one walked, so
	// the ifAlias walk runs into another column as it would on a device.
	return append(vars, pduUint("1.3.6.1.2.1.31.1.1.1.19.1", gosnmp.TimeTicks, 0))
}

// longAliasesAfter20 leaves the first 20 ports without a description and
// gives the rest 64-character ones: the first pages of ifAlias are tiny,
// the later ones as big as an IF-MIB ifAlias gets.
func longAliasesAfter20(i int) string {
	if i <= 20 {
		return ""
	}
	return fmt.Sprintf("%-64.64s", fmt.Sprintf("uplink %d to core-sw01 Ethernet%d/1 via patch panel B", i, i))
}

// TestWalkRepliesFitInOnePacket walks an interface table whose ifAlias
// pages of 50 rows (gosnmp's BulkWalk) come to over 4 KB, through a
// path that loses every reply over 1,352 bytes, as the on-prem → Azure
// path did. Every reply must stay within the budget, so none is lost.
func TestWalkRepliesFitInOnePacket(t *testing.T) {
	const n = 200
	mib := ifMIB(n, longAliasesAfter20)
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": mib})
	agent.set(func(a *fakeAgent) { a.maxReply = 1352 })

	// The scenario must be one gosnmp's 50-row pages lose.
	page := &gosnmp.SnmpPacket{Version: gosnmp.Version2c, Community: "public", PDUType: gosnmp.GetResponse,
		Variables: bulkFrom(mib, "."+OIDIfAlias+".20", 50)}
	if b, err := page.MarshalMsg(); err != nil || len(b) <= 1352 {
		t.Fatalf("a 50-row ifAlias page is %d bytes (err %v); the test needs one over 1352", len(b), err)
	}

	inv, err := NewClient(agent.config("public", 2*time.Second)).Walk(context.Background(), agentAddr)
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if inv.Status != "ok" || inv.Problem != "" {
		t.Fatalf("status = %q, problem = %q; want ok", inv.Status, inv.Problem)
	}
	if len(inv.Interfaces) != n {
		t.Fatalf("got %d interfaces, want %d", len(inv.Interfaces), n)
	}
	for _, i := range []int{1, 21, 77, n} {
		got := inv.Interfaces[i-1]
		want := Interface{
			IfIndex: uint32(i), IfDescr: fmt.Sprintf("Ethernet%d/1", i), IfAlias: longAliasesAfter20(i),
			IfType: 6, IfSpeedBps: 25_000_000_000, IfMtu: 9214,
			AdminStatus: IfAdminStatusName(1), OperStatus: IfOperStatusName(1),
			InErrors: uint64(i), InDiscards: uint64(i) * 1000003, OutDiscards: 4000000000,
		}
		if i%7 == 0 {
			want.OperStatus = IfOperStatusName(2)
		}
		if got != want {
			t.Errorf("interface %d = %+v\nwant %+v", i, got, want)
		}
	}
	if inv.SysName != "fake-sw01" {
		t.Errorf("sysName = %q", inv.SysName)
	}
	for _, ex := range agent.exchanges() {
		if ex.size > replyBudgetBytes {
			t.Errorf("reply to %v %s (max-repetitions %d) was %d bytes, over the %d-byte budget",
				ex.pduType, ex.oid, ex.maxReps, ex.size, replyBudgetBytes)
		}
	}
	if d := agent.dropped(); d != 0 {
		t.Errorf("%d replies lost, want 0", d)
	}
}

// TestWalkShrinksAfterLostReply walks through a path that carries only
// 700-byte replies, less than the budget: the walk loses a reply, then
// sends smaller requests and finishes.
func TestWalkShrinksAfterLostReply(t *testing.T) {
	const n = 200
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": ifMIB(n, longAliasesAfter20)})
	agent.set(func(a *fakeAgent) { a.maxReply = 700 })
	lost := obs.SNMPRepliesLostTotal.WithLabelValues(agentAddr)
	before := testutil.ToFloat64(lost)

	inv, err := NewClient(agent.config("public", lossTimeout)).Walk(context.Background(), agentAddr)
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if inv.Status != "ok" || len(inv.Interfaces) != n {
		t.Fatalf("status = %q (%s), %d interfaces; want ok, %d", inv.Status, inv.Problem, len(inv.Interfaces), n)
	}
	d := agent.dropped()
	if d == 0 || d > 5 {
		t.Errorf("%d replies lost; want at least 1 (the path is smaller than the budget) and few", d)
	}
	if got := testutil.ToFloat64(lost) - before; got != float64(d) {
		t.Errorf("lost-reply counter rose by %v, want %d", got, d)
	}
}

// TestWalkGivesUpWhenDeviceGoesSilent: a device that stops answering
// mid-table makes the walk partial, with no interfaces, after three lost
// replies, and the rest of the walk sends nothing more.
func TestWalkGivesUpWhenDeviceGoesSilent(t *testing.T) {
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": ifMIB(200, longAliasesAfter20)})
	// The sys* GET and two ifDescr pages, then silence.
	agent.set(func(a *fakeAgent) { a.answerFirst = 3 })

	start := time.Now()
	inv, err := NewClient(agent.config("public", lossTimeout)).Walk(context.Background(), agentAddr)
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if inv.Status != "partial" || inv.Interfaces != nil {
		t.Fatalf("status = %q, %d interfaces; want partial and none", inv.Status, len(inv.Interfaces))
	}
	if !strings.Contains(inv.Problem, "ifDescr") || !strings.Contains(inv.Problem, "3 replies in a row lost") {
		t.Errorf("problem = %q; want the column and the lost replies named", inv.Problem)
	}
	if inv.SysName != "fake-sw01" {
		t.Errorf("sysName = %q; the sys* fields should still be kept", inv.SysName)
	}
	if got := len(agent.exchanges()); got != 6 {
		t.Errorf("agent saw %d requests, want 6: 3 answered, 3 lost, then none", got)
	}
	if el := time.Since(start); el > 3*lossTimeout+time.Second {
		t.Errorf("walk took %v; a session that has given up should fail the rest fast", el)
	}
}

// smallMIB has a scalar, two rows each of two columns, and nothing after.
func smallMIB() []gosnmp.SnmpPDU {
	return []gosnmp.SnmpPDU{
		pduStr(OIDSysName, "sw"),
		pduStr(OIDIfDescr+".1", "Ethernet1"),
		pduStr(OIDIfDescr+".2", "Ethernet2"),
		pduInt(OIDIfType+".1", 6),
		pduInt(OIDIfType+".2", 24),
	}
}

func openAgentSession(t *testing.T, agent *fakeAgent, community string) *session {
	t.Helper()
	s, err := openSession(context.Background(), agentAddr, agent.config(community, lossTimeout))
	if err != nil {
		t.Fatalf("openSession: %v", err)
	}
	t.Cleanup(s.close)
	return s
}

func walkNames(t *testing.T, s *session, root string) ([]string, error) {
	t.Helper()
	var names []string
	err := s.walk(root, func(pdu gosnmp.SnmpPDU) error {
		names = append(names, fmt.Sprintf("%s=%v", pdu.Name, pdu.Value))
		return nil
	})
	return names, err
}

func TestSessionWalkKeepsBulkWalkSemantics(t *testing.T) {
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": smallMIB()})
	s := openAgentSession(t, agent, "public")

	cases := []struct {
		name string
		root string
		want []string
	}{
		{"column", OIDIfDescr, []string{"." + OIDIfDescr + ".1=[69 116 104 101 114 110 101 116 49]", "." + OIDIfDescr + ".2=[69 116 104 101 114 110 101 116 50]"}},
		{"last column, then end of MIB", OIDIfType, []string{"." + OIDIfType + ".1=6", "." + OIDIfType + ".2=24"}},
		{"root with a leading dot", "." + OIDIfType, []string{"." + OIDIfType + ".1=6", "." + OIDIfType + ".2=24"}},
		{"empty subtree before other rows", "1.3.6.1.2.1.2.2.1.1", nil},
		{"past the end of the MIB", OIDIfMtu, nil},
		{"scalar", OIDSysName, []string{"." + OIDSysName + "=[115 119]"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := walkNames(t, s, tc.root)
			if err != nil {
				t.Fatalf("walk: %v", err)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("got %v\nwant %v", got, tc.want)
			}
		})
	}

	// The empty subtree and the scalar were settled with a GET of the root.
	gets := map[string]bool{}
	for _, ex := range agent.exchanges() {
		if ex.pduType == gosnmp.GetRequest {
			gets[ex.oid] = true
		}
	}
	for _, root := range []string{".1.3.6.1.2.1.2.2.1.1", "." + OIDSysName} {
		if !gets[root] {
			t.Errorf("no GET of %s; requests: %+v", root, agent.exchanges())
		}
	}

	stop := errors.New("stop")
	calls := 0
	err := s.walk(OIDIfDescr, func(gosnmp.SnmpPDU) error { calls++; return stop })
	if !errors.Is(err, stop) || calls != 1 {
		t.Errorf("walk with a failing callback = %v after %d calls; want the callback's error after 1", err, calls)
	}
}

func TestSessionWalkRejectsOIDsThatDoNotIncrease(t *testing.T) {
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": smallMIB()})
	// Every reply holds the same first row, so the second page does not
	// move past the first.
	agent.set(func(a *fakeAgent) {
		a.tamper = func([]gosnmp.SnmpPDU) []gosnmp.SnmpPDU {
			return []gosnmp.SnmpPDU{pduStr(OIDIfDescr+".1", "Ethernet1")}
		}
	})
	// Without the check this walk would never end; the deadline turns
	// that into a failure.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := openSession(ctx, agentAddr, agent.config("public", lossTimeout))
	if err != nil {
		t.Fatalf("openSession: %v", err)
	}
	defer s.close()
	names, err := walkNames(t, s, OIDIfDescr)
	if err == nil || !strings.Contains(err.Error(), "OID not increasing") {
		t.Fatalf("walk returned %d rows, err %v; want an OID not increasing error", len(names), err)
	}
	if len(names) != 1 {
		t.Errorf("got %d rows before the error, want 1", len(names))
	}
}

func TestSessionWalkShrinksOnTooBig(t *testing.T) {
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": ifMIB(60, longAliasesAfter20)})
	agent.set(func(a *fakeAgent) { a.tooBig = func(n uint32) bool { return n > 5 } })
	s := openAgentSession(t, agent, "public")
	names, err := walkNames(t, s, OIDIfDescr)
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	if len(names) != 60 {
		t.Errorf("got %d rows, want 60", len(names))
	}

	// An agent that will not send even one row: an error, not a silent end.
	agent.set(func(a *fakeAgent) { a.tooBig = func(uint32) bool { return true } })
	if _, err := walkNames(t, s, OIDIfType); err == nil || !strings.Contains(err.Error(), "too big") {
		t.Errorf("walk = %v; want a too-big error", err)
	}
}

// An agent that fails partway through a table answers with an
// error-status, as an AgentX master does when a subagent stops answering.
// The walk must say so rather than end as if the table were whole. An
// error to the first request, before any row, ends the walk with no rows
// instead, as gosnmp's BulkWalk ends it, and noSuchName, an SNMPv1
// agent's end of its view, ends it at any point.
func TestSessionWalkFailsOnAnErrorPartway(t *testing.T) {
	agent := startAgent(t, map[string][]gosnmp.SnmpPDU{"public": ifMIB(60, longAliasesAfter20)})
	s := openAgentSession(t, agent, "public")
	cases := []struct {
		name    string
		status  gosnmp.SNMPError
		after   int // GETBULKs answered in full before the error
		wantErr bool
	}{
		{"genErr partway", gosnmp.GenErr, 1, true},
		{"authorizationError partway", gosnmp.AuthorizationError, 2, true},
		{"genErr to the first request", gosnmp.GenErr, 0, false},
		{"noSuchName partway", gosnmp.NoSuchName, 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent.set(func(a *fakeAgent) {
				start := a.bulks
				a.bulkErr = func(_ string, answered int) gosnmp.SNMPError {
					if answered-start >= tc.after {
						return tc.status
					}
					return gosnmp.NoError
				}
			})
			names, err := walkNames(t, s, OIDIfDescr)
			switch {
			case tc.wantErr && (err == nil || !strings.Contains(err.Error(), tc.status.String())):
				t.Errorf("walk returned %d rows, err %v; want an error naming %v", len(names), err, tc.status)
			case !tc.wantErr && err != nil:
				t.Errorf("walk: %v; want it to end without an error", err)
			}
			if tc.after == 0 && len(names) != 0 {
				t.Errorf("got %d rows; want none", len(names))
			}
			if tc.after > 0 && (len(names) == 0 || len(names) >= 60) {
				t.Errorf("got %d of the 60 rows; want the ones before the error", len(names))
			}
		})
	}
}

func TestCompareOID(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.3.6.1", "1.3.6.1", 0},
		{".1.3.6.1", "1.3.6.1", 0},
		{"1.3.6.1.2.1.2.2.1.2.9", "1.3.6.1.2.1.2.2.1.2.10", -1},
		{"1.3.6.1.2.1.2.2.1.2.10", "1.3.6.1.2.1.2.2.1.2.9", 1},
		{"1.3.6.1.2.1.2.2.1.2", "1.3.6.1.2.1.2.2.1.2.1", -1},
		{"1.3.6.1.2.1.2.2.1.3", "1.3.6.1.2.1.2.2.1.2.1", 1},
		{"1.3.6.1.4.1.30065", "1.3.6.1.4.1.9", 1},
	}
	for _, c := range cases {
		if got := compareOID(c.a, c.b); got != c.want {
			t.Errorf("compareOID(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// TestReplySizeEstimate checks the size estimate against what gosnmp
// encodes: never under (pages would outgrow the budget), and only a few
// bytes over.
func TestReplySizeEstimate(t *testing.T) {
	long := strings.Repeat("y", 300)
	vars := []gosnmp.SnmpPDU{
		pduStr(OIDIfDescr+".1", ""),
		pduStr(OIDIfDescr+".2", "Ethernet1/1"),
		pduStr(OIDIfAlias+".1000001", strings.Repeat("x", 127)),
		pduStr(OIDIfAlias+".1000002", strings.Repeat("x", 128)),
		pduStr(OIDLldpRemSysDesc+".0.5.1", long),
		pduInt(OIDIfType+".3", 6),
		pduInt(OIDIfMtu+".4", 9214),
		pduInt(OIDIfOperStatus+".5", -129),
		pduUint(OIDIfSpeed+".6", gosnmp.Gauge32, 4294967295),
		pduUint(OIDIfInErrors+".7", gosnmp.Counter32, 128),
		pduUint(OIDSysUpTime, gosnmp.TimeTicks, 255),
		{Name: "." + OIDSysObjectID, Type: gosnmp.ObjectIdentifier, Value: ".1.3.6.1.4.1.30065.1.3011.7050.3741.48"},
		{Name: ".1.3.6.1.2.1.4.20.1.1.10.0.0.1", Type: gosnmp.IPAddress, Value: "10.0.0.1"},
		{Name: "." + OIDIfAlias + ".9", Type: gosnmp.NoSuchInstance},
		{Name: "." + OIDIfAlias + ".10", Type: gosnmp.EndOfMibView},
	}
	for _, community := range []string{"public", "a-much-longer-community@datacenter"} {
		pkt := &gosnmp.SnmpPacket{Version: gosnmp.Version2c, Community: community, PDUType: gosnmp.GetResponse,
			RequestID: 0x7fffffff, Variables: vars}
		wire, err := pkt.MarshalMsg()
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		decoded, err := (&gosnmp.GoSNMP{Version: gosnmp.Version2c}).SnmpDecodePacket(wire)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		est := replyOverhead(Config{Version: "v2c", Community: community})
		for _, v := range decoded.Variables {
			est += varbindBytes(v)
		}
		if est < len(wire) || est > len(wire)+8 {
			t.Errorf("community %q: estimated %d bytes for a %d-byte reply; want at least it and at most 8 over",
				community, est, len(wire))
		}
	}
}
