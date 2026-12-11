//go:build integration

// Integration test for QueryNeighbors: an exporter's neighbors are the
// ones its newest neighbor walk found.
//
// Run with:
//
//	go test -tags=integration ./internal/store/...
package store_test

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/test/integration"
)

func TestQueryNeighbors_NewestWalkOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := integration.StartClickHouse(t, ctx)
	t.Cleanup(h.Cleanup)
	h.Truncate(ctx, t)

	nb := func(exporter string, at time.Time, ifindex uint32, chassis, name, port string) neighborFixture {
		return neighborFixture{
			LastSeen: at, LocalExporter: exporter, LocalIfIndex: ifindex,
			LocalPortName: fmt.Sprintf("Ethernet%d", ifindex), Proto: "lldp",
			RemoteChassisID: chassis, RemoteSysName: name, RemotePortID: port,
		}
	}
	const exp = "10.9.0.2"
	t0 := time.Now().UTC().Truncate(time.Millisecond)
	// An old walk that wrote the chassis ID another way, and saw a
	// neighbor on Ethernet3 that has since gone.
	oldAt := t0.Add(-2 * time.Hour)
	insertNeighbors(ctx, t, h.Conn, []neighborFixture{
		nb(exp, oldAt, 1, "28993aa34e71", "sw-a", "Ethernet52"),
		nb(exp, oldAt, 3, "00:38:df:71:39:80", "sw-c", "Te2/1/2"),
	})
	// A complete walk.
	walkAt := t0.Add(-10 * time.Minute)
	insertNeighbors(ctx, t, h.Conn, []neighborFixture{
		nb(exp, walkAt, 1, "28:99:3a:a3:4e:71", "sw-a", "Ethernet52"),
		nb(exp, walkAt, 2, "aa:bb:cc:dd:ee:ff", "sw-b", "Ethernet9"),
	})
	// A newer walk from before incomplete tables stopped being stored:
	// it got the chassis IDs and nothing else.
	junkAt := t0.Add(-5 * time.Minute)
	insertNeighbors(ctx, t, h.Conn, []neighborFixture{
		nb(exp, junkAt, 1, "28:99:3a:a3:4e:71", "", ""),
		nb(exp, junkAt, 2, "aa:bb:cc:dd:ee:ff", "", ""),
	})
	// Another exporter's walk is newer still; it changes nothing here.
	insertNeighbors(ctx, t, h.Conn, []neighborFixture{nb("10.9.0.3", t0, 1, "11:22:33:44:55:66", "sw-d", "Ethernet1")})
	// An exporter whose only walk got chassis IDs alone.
	insertNeighbors(ctx, t, h.Conn, []neighborFixture{nb("10.9.0.4", t0, 1, "28:99:3a:a3:4e:71", "", "")})

	assertNeighbors(t, queryNeighbors(ctx, t, h.Conn, exp), walkAt,
		"1 28:99:3a:a3:4e:71 sw-a Ethernet52",
		"2 aa:bb:cc:dd:ee:ff sw-b Ethernet9",
	)
	if rows := queryNeighbors(ctx, t, h.Conn, "10.9.0.4"); rows == nil || len(rows) != 0 {
		t.Errorf("exporter with chassis IDs alone: got %+v, want an empty list", rows)
	}

	// The next walk no longer sees the neighbor on Ethernet2.
	insertNeighbors(ctx, t, h.Conn, []neighborFixture{nb(exp, t0, 1, "28:99:3a:a3:4e:71", "sw-a", "Ethernet52")})
	assertNeighbors(t, queryNeighbors(ctx, t, h.Conn, exp), t0, "1 28:99:3a:a3:4e:71 sw-a Ethernet52")
}

func queryNeighbors(ctx context.Context, t *testing.T, conn driver.Conn, exporter string) []store.NeighborRow {
	t.Helper()
	rows, err := store.QueryNeighbors(ctx, conn, netip.MustParseAddr(exporter))
	if err != nil {
		t.Fatalf("QueryNeighbors(%s): %v", exporter, err)
	}
	return rows
}

// assertNeighbors checks rows, written "ifindex chassis sys_name port",
// and that each was last seen by the walk at walkAt.
func assertNeighbors(t *testing.T, rows []store.NeighborRow, walkAt time.Time, want ...string) {
	t.Helper()
	got := make([]string, len(rows))
	for i, r := range rows {
		got[i] = fmt.Sprintf("%d %s %s %s", r.LocalIfIndex, r.RemoteChassisID, r.RemoteSysName, r.RemotePortID)
		if !r.LastSeen.Equal(walkAt) {
			t.Errorf("%q last seen %v, want the walk at %v", got[i], r.LastSeen, walkAt)
		}
	}
	if g, w := strings.Join(got, "\n"), strings.Join(want, "\n"); g != w {
		t.Errorf("neighbors:\n%s\nwant:\n%s", g, w)
	}
}
