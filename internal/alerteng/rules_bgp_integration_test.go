//go:build integration

// Integration tests for the bgp_neighbor_down rule against bgp_peers
// (migrations 000018 and 000019).
package alerteng

import (
	"context"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// bgpWalk writes one walk of one routing instance on one device: every
// peer the device listed at that moment, all stamped with the walk's
// time, as the snmp service does.
func bgpWalk(ctx context.Context, t *testing.T, conn driver.Conn, at time.Time, exporter, vrf string, peers map[string]string) {
	t.Helper()
	for peer, state := range peers {
		insertOne(ctx, t, conn,
			`INSERT INTO bgp_peers (polled_at, exporter, peer_addr, peer_asn, local_asn, state, admin_status, source, vrf)`,
			at, toIPv6Bytes(exporter), toIPv6Bytes(peer), uint32(64512), uint32(64513), state, "start", "bgp4-vrf", vrf)
	}
}

func bgpDown(ctx context.Context, t *testing.T, conn driver.Conn, scope ScopeSelector) []Violation {
	t.Helper()
	rule := BGPNeighborDown{EstablishedMinSeconds: 60, LookbackSeconds: 3600}
	vs, err := rule.EvaluateScoped(ctx, conn, scope, rule.DefaultParams())
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	return vs
}

// A peer that is still in the device's newest walk and not established
// fires; an established one does not.
func TestEvaluator_BGPNeighborDown_FiresForPeerStillListed(t *testing.T) {
	ctx, h := startSilentCH(t)
	now := time.Now().UTC()
	for _, ago := range []time.Duration{12 * time.Minute, 7 * time.Minute, 2 * time.Minute} {
		bgpWalk(ctx, t, h.Conn, now.Add(-ago), "192.0.2.1", "blue", map[string]string{
			"198.51.100.1": "established",
			"198.51.100.2": "active",
		})
	}
	wantSilent(t, bgpDown(ctx, t, h.Conn, ScopeSelector{}), "192.0.2.1 · blue · 198.51.100.2")
}

// The operator removes a down neighbor from the device: later walks of
// that routing instance no longer list it. Its last row, still inside
// the lookback, must not keep the alert alive. The same holds when the
// rule is scoped to that one peer.
func TestEvaluator_BGPNeighborDown_QuietOncePeerLeavesTheWalk(t *testing.T) {
	ctx, h := startSilentCH(t)
	now := time.Now().UTC()
	bgpWalk(ctx, t, h.Conn, now.Add(-12*time.Minute), "192.0.2.1", "blue", map[string]string{
		"198.51.100.1": "established",
		"198.51.100.2": "idle",
	})
	bgpWalk(ctx, t, h.Conn, now.Add(-7*time.Minute), "192.0.2.1", "blue", map[string]string{
		"198.51.100.1": "established",
	})
	bgpWalk(ctx, t, h.Conn, now.Add(-2*time.Minute), "192.0.2.1", "blue", map[string]string{
		"198.51.100.1": "established",
	})
	wantSilent(t, bgpDown(ctx, t, h.Conn, ScopeSelector{}))
	wantSilent(t, bgpDown(ctx, t, h.Conn, ScopeSelector{BGPPeers: []string{"198.51.100.2"}}))
}

// Walks are judged per routing instance and per device: a newer walk
// of another instance, or of another device, says nothing about a peer
// that was not in it. A routing instance whose walks stopped (the
// device stopped answering for it) keeps its down peer until the
// lookback runs out.
func TestEvaluator_BGPNeighborDown_OtherWalksDoNotClearAPeer(t *testing.T) {
	ctx, h := startSilentCH(t)
	now := time.Now().UTC()
	bgpWalk(ctx, t, h.Conn, now.Add(-12*time.Minute), "192.0.2.1", "blue", map[string]string{
		"198.51.100.2": "idle",
	})
	bgpWalk(ctx, t, h.Conn, now.Add(-2*time.Minute), "192.0.2.1", "red", map[string]string{
		"198.51.100.1": "established",
	})
	bgpWalk(ctx, t, h.Conn, now.Add(-2*time.Minute), "192.0.2.2", "blue", map[string]string{
		"198.51.100.1": "established",
	})
	wantSilent(t, bgpDown(ctx, t, h.Conn, ScopeSelector{}), "192.0.2.1 · blue · 198.51.100.2")
}
