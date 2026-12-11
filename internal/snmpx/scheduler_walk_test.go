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
}

func (c *recordingConn) Exec(_ context.Context, query string, _ ...any) error {
	c.execs = append(c.execs, query)
	return nil
}

func (c *recordingConn) PrepareBatch(_ context.Context, query string, _ ...driver.PrepareBatchOption) (driver.Batch, error) {
	b := &recordingBatch{query: query}
	c.batches = append(c.batches, b)
	return b, nil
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
	query string
	rows  int
	sent  bool
}

func (b *recordingBatch) Append(...any) error { b.rows++; return nil }
func (b *recordingBatch) Send() error         { b.sent = true; return nil }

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
