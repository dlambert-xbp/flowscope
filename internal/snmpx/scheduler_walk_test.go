package snmpx

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

// stubClient returns canned walk results and counts the walks.
type stubClient struct {
	inv           Inventory
	peers         []BGPPeer
	bgpErr        error
	neighborWalks int
	bgpWalks      int
}

func (c *stubClient) Walk(context.Context, string) (*Inventory, error) {
	inv := c.inv
	inv.PolledAt = time.Now().UTC()
	return &inv, nil
}

func (c *stubClient) WalkNeighbors(context.Context, string, map[uint32]string) ([]Neighbor, error) {
	c.neighborWalks++
	return nil, nil
}

func (c *stubClient) WalkBGP(context.Context, string) ([]BGPPeer, error) {
	c.bgpWalks++
	return c.peers, c.bgpErr
}

// recordingConn is a driver.Conn that accepts every insert and records
// it. Any other method panics via the nil embedded interface.
type recordingConn struct {
	driver.Conn
	execs   []string
	batches []*recordingBatch
	// events lists the inserts in the order they went in: "exec <table>"
	// for a statement, "send <table>" for a batch.
	events []string
	// sendErr fails the batch insert into a table.
	sendErr map[string]error
}

func (c *recordingConn) Exec(_ context.Context, query string, _ ...any) error {
	c.execs = append(c.execs, query)
	c.events = append(c.events, "exec "+insertTable(query))
	return nil
}

func (c *recordingConn) PrepareBatch(_ context.Context, query string, _ ...driver.PrepareBatchOption) (driver.Batch, error) {
	b := &recordingBatch{conn: c, query: query}
	c.batches = append(c.batches, b)
	return b, nil
}

// insertTable returns the table an INSERT statement writes to.
func insertTable(query string) string {
	_, after, _ := strings.Cut(query, "INSERT INTO")
	if f := strings.Fields(after); len(f) > 0 {
		return f[0]
	}
	return query
}

// rowsSent counts the rows sent to table.
func (c *recordingConn) rowsSent(table string) int {
	n := 0
	for _, b := range c.batches {
		if b.sent && strings.Contains(b.query, "INSERT INTO "+table) {
			n += b.rows
		}
	}
	return n
}

type recordingBatch struct {
	driver.Batch
	conn  *recordingConn
	query string
	rows  int
	sent  bool
}

func (b *recordingBatch) Append(...any) error { b.rows++; return nil }

func (b *recordingBatch) Send() error {
	table := insertTable(b.query)
	if err := b.conn.sendErr[table]; err != nil {
		return err
	}
	b.sent = true
	b.conn.events = append(b.conn.events, "send "+table)
	return nil
}

func TestPersistWritesInterfacesBeforeTheirInventoryRow(t *testing.T) {
	inv := &Inventory{
		Exporter: "10.250.0.3", Status: "ok", PolledAt: time.Now().UTC(),
		Interfaces: []Interface{{IfIndex: 1, IfDescr: "Ethernet1"}},
		Resources:  []ResourceSample{{Kind: ResourceKindCPU, Component: "Processor 1", ValuePercent: 5}},
	}
	conn := &recordingConn{}
	s := NewScheduler(conn, nil, &stubClient{}, time.Minute, 1)
	if err := s.persist(context.Background(), inv); err != nil {
		t.Fatalf("persist: %v", err)
	}
	want := "send device_snmp_interfaces, exec device_inventory, send device_resource_samples"
	if got := strings.Join(conn.events, ", "); got != want {
		t.Errorf("inserts: %s\nwant:    %s", got, want)
	}

	// When the interface rows cannot be written, neither is the inventory
	// row that would make them the device's current ones.
	conn = &recordingConn{sendErr: map[string]error{"device_snmp_interfaces": errors.New("insert failed")}}
	s = NewScheduler(conn, nil, &stubClient{}, time.Minute, 1)
	if err := s.persist(context.Background(), inv); err == nil {
		t.Error("persist succeeded with the interface insert failing")
	}
	if len(conn.execs) != 0 {
		t.Errorf("device_inventory written after the interface rows failed: %v", conn.execs)
	}
}

func TestWalkOneHoldsNeighborsUntilAWalkHasTheInterfaces(t *testing.T) {
	const target = "10.250.0.1"
	partials := obs.SNMPWalkFailuresTotal.WithLabelValues(target, "interfaces")
	before := testutil.ToFloat64(partials)
	client := &stubClient{inv: Inventory{Exporter: target, Status: "partial", Problem: "interfaces: ifAlias: lost"}}
	conn := &recordingConn{}
	s := NewScheduler(conn, nil, client, time.Minute, 1)

	s.walkOne(context.Background(), target)
	if got := testutil.ToFloat64(partials) - before; got != 1 {
		t.Errorf("interfaces failure counter rose by %v, want 1", got)
	}
	if len(conn.execs) != 1 || !strings.Contains(conn.execs[0], "INSERT INTO device_inventory") {
		t.Errorf("execs = %v; want the device_inventory row", conn.execs)
	}
	if n := conn.rowsSent("device_snmp_interfaces"); n != 0 {
		t.Errorf("%d interface rows written for a partial walk, want 0", n)
	}
	if client.neighborWalks != 0 {
		t.Errorf("neighbors walked %d times after a partial walk, want 0", client.neighborWalks)
	}

	client.inv = Inventory{Exporter: target, Status: "ok", Interfaces: []Interface{{IfIndex: 1, IfDescr: "Ethernet1"}}}
	s.walkOne(context.Background(), target)
	if client.neighborWalks != 1 {
		t.Errorf("neighbors walked %d times after a complete walk, want 1", client.neighborWalks)
	}
	if n := conn.rowsSent("device_snmp_interfaces"); n != 1 {
		t.Errorf("%d interface rows written, want 1", n)
	}
	if got := testutil.ToFloat64(partials) - before; got != 1 {
		t.Errorf("interfaces failure counter rose by %v in all, want 1", got)
	}
}

func TestWalkOneKeepsBGPPeersFromAWalkThatFailedInPart(t *testing.T) {
	const target = "10.250.0.2"
	failures := obs.SNMPBGPWalkFailuresTotal.WithLabelValues(target, "walk")
	before := testutil.ToFloat64(failures)
	client := &stubClient{
		inv: Inventory{Exporter: target, Status: "ok"},
		peers: []BGPPeer{{PolledAt: time.Now().UTC(), Exporter: target, VRF: VRFDefault,
			PeerAddr: "10.0.0.1", State: "established", Source: "bgp4"}},
		bgpErr: errors.New("vrf red: 3 replies in a row lost"),
	}
	conn := &recordingConn{}
	s := NewScheduler(conn, nil, client, time.Minute, 1)

	s.walkOne(context.Background(), target)
	if n := conn.rowsSent("bgp_peers"); n != 1 {
		t.Errorf("%d bgp_peers rows written, want the 1 peer that was walked", n)
	}
	if got := testutil.ToFloat64(failures) - before; got != 1 {
		t.Errorf("bgp failure counter rose by %v, want 1", got)
	}
	if !s.shouldWalkBGP(target) {
		t.Error("a BGP walk that failed in part should be tried again on the next pass")
	}

	client.bgpErr = nil
	s.walkOne(context.Background(), target)
	if client.bgpWalks != 2 {
		t.Errorf("BGP walked %d times, want 2", client.bgpWalks)
	}
	if s.shouldWalkBGP(target) {
		t.Error("a complete BGP walk should wait out the BGP interval")
	}
}

// TestWalkOneCountsResourceTablesItCouldNotRead: the samples of the
// tables that were read are written, the failure is counted, and the
// walk stays complete.
func TestWalkOneCountsResourceTablesItCouldNotRead(t *testing.T) {
	const target = "10.250.0.4"
	failures := obs.SNMPWalkFailuresTotal.WithLabelValues(target, "resources")
	before := testutil.ToFloat64(failures)
	client := &stubClient{inv: Inventory{
		Exporter: target, Status: "ok",
		Interfaces:       []Interface{{IfIndex: 1, IfDescr: "Ethernet1"}},
		Resources:        []ResourceSample{{Kind: ResourceKindCPU, Component: "CPU0", ValuePercent: 5}},
		ResourcesProblem: "entity sensors: entPhySensorValue: agent answered genErr partway through",
	}}
	conn := &recordingConn{}
	s := NewScheduler(conn, nil, client, time.Minute, 1)

	s.walkOne(context.Background(), target)
	if got := testutil.ToFloat64(failures) - before; got != 1 {
		t.Errorf("resources failure counter rose by %v, want 1", got)
	}
	if n := conn.rowsSent("device_resource_samples"); n != 1 {
		t.Errorf("%d resource rows written, want the 1 that was read", n)
	}
	if n := conn.rowsSent("device_snmp_interfaces"); n != 1 {
		t.Errorf("%d interface rows written, want 1", n)
	}
	if client.neighborWalks != 1 {
		t.Errorf("neighbors walked %d times, want 1: a resource failure leaves the walk complete", client.neighborWalks)
	}
}
