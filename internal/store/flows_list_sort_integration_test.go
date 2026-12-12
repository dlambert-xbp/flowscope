//go:build integration

// Integration test for the Investigate table's server-side sorts: each
// column's key orders the rows as the column reads, both ways, and rows
// that tie on it come newest first.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

// sortFixture is one flow row, named by id; it is stamped age seconds
// before the test's reference time.
type sortFixture struct {
	id       string
	age      int
	exporter string
	src      string
	srcPort  uint16
	dst      string
	dstPort  uint16
	proto    uint8
	bytes    uint64
	packets  uint64
}

func insertSortFixtures(ctx context.Context, t *testing.T, conn driver.Conn, t0 time.Time, rows []sortFixture) {
	t.Helper()
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO flows
		(observed, exporter, src_addr, dst_addr, src_port, dst_port, proto, bytes, packets, source)`)
	if err != nil {
		t.Fatalf("prepare flows batch: %v", err)
	}
	for _, r := range rows {
		if err := batch.Append(t0.Add(-time.Duration(r.age)*time.Second), toIPv6BytesT(r.exporter),
			toIPv6BytesT(r.src), toIPv6BytesT(r.dst), r.srcPort, r.dstPort, r.proto,
			r.bytes, r.packets, "sflow.v5"); err != nil {
			t.Fatalf("append flow row %s: %v", r.id, err)
		}
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("send flows batch: %v", err)
	}
}

func TestQueryFlowsList_SortsByEveryColumn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	t0 := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	rows := []sortFixture{
		{"A", 1, "192.0.2.2", "10.0.0.9", 500, "10.0.1.1", 443, 6, 100, 1},
		{"B", 2, "192.0.2.1", "10.0.0.10", 80, "10.0.0.255", 53, 17, 300, 3},
		{"C", 3, "192.0.2.3", "10.0.0.9", 400, "10.0.1.1", 22, 6, 200, 5},
		{"D", 4, "192.0.2.1", "10.0.0.2", 1, "10.0.0.3", 53, 17, 300, 2},
		{"E", 5, "192.0.2.2", "10.0.0.9", 500, "10.0.2.1", 443, 1, 50, 4},
	}
	insertSortFixtures(ctx, t, h.Conn, t0, rows)
	// 192.0.2.3 has no SNMP name.
	insertInventoryT(ctx, t, h.Conn, "192.0.2.1", "core-a", "")
	insertInventoryT(ctx, t, h.Conn, "192.0.2.2", "core-b", "")
	idAt := map[int64]string{}
	for _, r := range rows {
		idAt[t0.Add(-time.Duration(r.age)*time.Second).UnixMilli()] = r.id
	}
	tr := store.AbsoluteRange(t0.Add(-time.Minute), t0.Add(time.Minute))

	order := func(sort string, dir store.FlowsListDir) string {
		t.Helper()
		got, err := store.QueryFlowsList(ctx, h.Conn, tr, 50, 0, store.ParseFlowsListSort(sort), dir, store.FlowFilter{})
		if err != nil {
			t.Fatalf("sort %s %s: %v", sort, dir, err)
		}
		var b strings.Builder
		for _, rf := range got {
			id, ok := idAt[rf.Observed.UnixMilli()]
			if !ok {
				t.Fatalf("sort %s %s: unexpected row at %s", sort, dir, rf.Observed)
			}
			b.WriteString(id)
		}
		return b.String()
	}

	for _, c := range []struct {
		sort      string
		asc, desc string
	}{
		{"observed", "EDCBA", "ABCDE"},
		// B and D tie on 300 bytes: newest first both ways.
		{"bytes", "EACBD", "BDCAE"},
		{"packets", "ADBEC", "CEBDA"},
		// C's exporter has no name; B and D share core-a, A and E core-b.
		{"exporter", "CBDAE", "AEBDC"},
		// A and E share 10.0.0.9:500; addresses compare as numbers.
		{"src", "DCAEB", "BAECD"},
		{"dst", "DBCAE", "EACBD"},
		{"proto", "EACBD", "BDACE"},
		// Protocol, then destination port; B and D share udp/53.
		{"service", "ECABD", "BDACE"},
		// Anything else is observed.
		{"src_addr; DROP TABLE flows", "EDCBA", "ABCDE"},
	} {
		if got := order(c.sort, store.FlowsListDirAsc); got != c.asc {
			t.Errorf("sort %q asc = %s, want %s", c.sort, got, c.asc)
		}
		if got := order(c.sort, store.FlowsListDirDesc); got != c.desc {
			t.Errorf("sort %q desc = %s, want %s", c.sort, got, c.desc)
		}
	}
}
