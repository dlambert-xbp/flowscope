package main

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/settings"
)

// fakeIgnored is the gate's listIgnored source: a list a test can swap
// while listeners are reading the gate.
type fakeIgnored struct {
	mu    sync.Mutex
	addrs []netip.Addr
	err   error
}

func (f *fakeIgnored) set(addrs ...string) {
	next := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		next = append(next, netip.MustParseAddr(a))
	}
	f.mu.Lock()
	f.addrs, f.err = next, nil
	f.mu.Unlock()
}

func (f *fakeIgnored) fail(err error) {
	f.mu.Lock()
	f.err = err
	f.mu.Unlock()
}

func (f *fakeIgnored) list(context.Context) ([]netip.Addr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return append([]netip.Addr(nil), f.addrs...), nil
}

func ignoredDrops(exporter string) float64 {
	return testutil.ToFloat64(obs.IngestDroppedIgnored.WithLabelValues(exporter))
}

// An ignored sender is dropped and counted under its own reason,
// whether the allowlist is empty (accept-all) or lists it as enabled.
// Un-ignoring it takes effect on the next refresh, with no restart.
func TestAllowlistGate_DropsIgnoredSenders(t *testing.T) {
	ctx := context.Background()
	allow := &fakeAllowlistStore{}
	ign := &fakeIgnored{}
	// The IPv4-mapped form is what ClickHouse's IPv6 column hands back.
	ign.set("::ffff:192.0.2.9", "2001:db8::9")
	g := newAllowlistGate()
	g.listIgnored = ign.list

	// Before the first refresh nothing is ignored.
	if !g.Allow(mustAddr(t, "192.0.2.9")) {
		t.Fatal("before the first refresh the gate must accept every source")
	}
	if err := g.refreshOnce(ctx, allow); err != nil {
		t.Fatalf("refreshOnce: %v", err)
	}

	before := ignoredDrops("192.0.2.9")
	unauthorized := testutil.ToFloat64(obs.IngestDroppedUnauthorized.WithLabelValues("192.0.2.9"))
	if g.Allow(mustAddr(t, "192.0.2.9")) || g.Allow(mustAddr(t, "2001:db8::9")) {
		t.Fatal("ignored senders must be dropped while the allowlist is empty")
	}
	if !g.Allow(mustAddr(t, "192.0.2.1")) {
		t.Fatal("a sender that is not ignored must be accepted while the allowlist is empty")
	}
	if d := ignoredDrops("192.0.2.9") - before; d != 1 {
		t.Fatalf("ignored drops for .9 rose by %v, want 1", d)
	}

	// Listed and enabled on the allowlist: still dropped, and counted
	// as ignored, not as unauthorized.
	allow.setRows([]settings.ExporterEntry{{Exporter: "192.0.2.9", Enabled: true}, {Exporter: "192.0.2.1", Enabled: true}})
	if err := g.refreshOnce(ctx, allow); err != nil {
		t.Fatalf("refreshOnce: %v", err)
	}
	if g.Allow(mustAddr(t, "192.0.2.9")) {
		t.Fatal("an ignored sender must be dropped even when the allowlist admits it")
	}
	if d := ignoredDrops("192.0.2.9") - before; d != 2 {
		t.Fatalf("ignored drops for .9 rose by %v, want 2", d)
	}
	if d := testutil.ToFloat64(obs.IngestDroppedUnauthorized.WithLabelValues("192.0.2.9")) - unauthorized; d != 0 {
		t.Fatalf("unauthorized drops for .9 rose by %v, want 0", d)
	}
	if got := obs.SnapshotIngestHealth().DroppedIgnored; got < 3 {
		t.Fatalf("/health/ingest dropped_ignored_total = %d, want at least the 3 drops above", got)
	}

	// An sFlow agent whose address differs from its UDP source.
	if g.AllowAgent(mustAddr(t, "2001:db8::9")) {
		t.Fatal("a datagram from an ignored sFlow agent must be dropped")
	}
	if !g.AllowAgent(mustAddr(t, "192.0.2.50")) {
		t.Fatal("AllowAgent consults only the ignored set, not the allowlist")
	}

	// Stop ignoring .9: accepted after the next refresh.
	ign.set("2001:db8::9")
	if err := g.refreshOnce(ctx, allow); err != nil {
		t.Fatalf("refreshOnce: %v", err)
	}
	if !g.Allow(mustAddr(t, "192.0.2.9")) {
		t.Fatal("a sender that is no longer ignored must be accepted after a refresh")
	}
}

// A failed read of the ignored senders keeps the previous set, is
// counted, is reported by refreshOnce, and does not stop the allowlist
// from refreshing.
func TestAllowlistGate_IgnoredReadFailureKeepsPreviousSet(t *testing.T) {
	ctx := context.Background()
	allow := &fakeAllowlistStore{}
	ign := &fakeIgnored{}
	ign.set("192.0.2.9")
	g := newAllowlistGate()
	g.listIgnored = ign.list
	if err := g.refreshOnce(ctx, allow); err != nil {
		t.Fatalf("refreshOnce: %v", err)
	}

	ign.fail(errors.New("clickhouse down"))
	allow.setRows([]settings.ExporterEntry{{Exporter: "192.0.2.1", Enabled: true}})
	before := testutil.ToFloat64(obs.IngestIgnoredRefreshFailures)
	if err := g.refreshOnce(ctx, allow); err == nil {
		t.Fatal("refreshOnce must report the failed ignored read")
	}
	if d := testutil.ToFloat64(obs.IngestIgnoredRefreshFailures) - before; d != 1 {
		t.Fatalf("ignored refresh failures rose by %v, want 1", d)
	}
	if g.Allow(mustAddr(t, "192.0.2.9")) {
		t.Fatal("after a failed read the previously ignored sender must still be dropped")
	}
	// The allowlist read in the same refresh still applied.
	if !g.Allow(mustAddr(t, "192.0.2.1")) || g.Allow(mustAddr(t, "192.0.2.2")) {
		t.Fatal("the allowlist must still refresh when the ignored read fails")
	}
}

// Listeners call Allow and AllowAgent while the refresher swaps both
// sets. Run under -race.
func TestAllowlistGate_IgnoredRefreshIsRaceSafe(t *testing.T) {
	ctx := context.Background()
	allow := &fakeAllowlistStore{}
	ign := &fakeIgnored{}
	g := newAllowlistGate()
	g.listIgnored = ign.list

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			src := netip.MustParseAddr("192.0.2.9")
			for {
				select {
				case <-stop:
					return
				default:
					g.Allow(src)
					g.AllowAgent(src)
				}
			}
		}()
	}
	for i := 0; i < 200; i++ {
		if i%2 == 0 {
			ign.set("192.0.2.9")
		} else {
			ign.set()
		}
		if err := g.refreshOnce(ctx, allow); err != nil {
			t.Fatalf("refreshOnce: %v", err)
		}
	}
	close(stop)
	wg.Wait()
	// The last refresh read an empty set.
	if !g.Allow(netip.MustParseAddr("192.0.2.9")) {
		t.Fatal("after the last refresh nothing is ignored")
	}
}
