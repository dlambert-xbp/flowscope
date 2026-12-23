package ringtail

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/record"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// fakeCH is the ClickHouse side of a Tail: a fixed answer and a count
// of calls.
type fakeCH struct {
	mu    sync.Mutex
	rows  []store.RecentFlow
	calls int
	err   error
}

func (f *fakeCH) query(_ context.Context, limit int, _ store.FlowFilter) ([]store.RecentFlow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	out := append([]store.RecentFlow(nil), f.rows...)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeCH) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// replica is one ingest: a ring behind the real handler.
type replica struct {
	ring *record.Ring
	srv  *httptest.Server
}

func newReplica(t *testing.T, capacity int) *replica {
	t.Helper()
	ring := record.NewRing(capacity)
	srv := httptest.NewServer(NewHandler(ring))
	t.Cleanup(srv.Close)
	return &replica{ring: ring, srv: srv}
}

func targetsOf(t *testing.T, rs ...*replica) []Target {
	t.Helper()
	s := ""
	for i, r := range rs {
		if i > 0 {
			s += ","
		}
		s += r.srv.URL + Path
	}
	tg, err := ParseTargets(s)
	if err != nil {
		t.Fatal(err)
	}
	return tg
}

func newTail(t *testing.T, ch *fakeCH, dir store.LiveTailDirectory, rs ...*replica) *Tail {
	t.Helper()
	return New(Config{
		Targets:     targetsOf(t, rs...),
		Query:       ch.query,
		Directory:   func(context.Context) (store.LiveTailDirectory, error) { return dir, nil },
		MinInterval: time.Nanosecond,
	})
}

func emptyDir() store.LiveTailDirectory {
	return store.LiveTailDirectory{Hidden: map[string]bool{}, Names: map[string]string{}}
}

func fallbacks(reason string) float64 {
	return testutil.ToFloat64(obs.StreamRingFallback.WithLabelValues(reason))
}

func dstPorts(rows []store.RecentFlow) []uint16 {
	out := make([]uint16, len(rows))
	for i, r := range rows {
		out[i] = r.DstPort
	}
	return out
}

func samePorts(a []uint16, b ...uint16) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func recent(t *testing.T, tl *Tail, f store.FlowFilter, limit int) ([]store.RecentFlow, string) {
	t.Helper()
	rows, src, err := tl.Recent(context.Background(), f, limit)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	return rows, src
}

// Two replicas' rows come back as one list, newest first by observed,
// and a second call adds only what is new.
func TestTail_MergesReplicasByTime(t *testing.T) {
	a, b := newReplica(t, 64), newReplica(t, 64)
	now := time.Now().UTC()
	a.ring.Push(flow("10.0.0.1", 1, now.Add(-5*time.Second)))
	b.ring.Push(flow("10.0.0.2", 2, now.Add(-4*time.Second)))
	a.ring.Push(flow("10.0.0.1", 3, now.Add(-3*time.Second)))
	ch := &fakeCH{}
	tl := newTail(t, ch, emptyDir(), a, b)

	rows, src := recent(t, tl, store.FlowFilter{}, 10)
	if src != SourceRing || !samePorts(dstPorts(rows), 3, 2, 1) {
		t.Fatalf("first: source %s ports %v", src, dstPorts(rows))
	}
	b.ring.Push(flow("10.0.0.2", 4, now.Add(-1*time.Second)))
	a.ring.Push(flow("10.0.0.1", 5, now.Add(-2*time.Second)))
	rows, src = recent(t, tl, store.FlowFilter{}, 10)
	if src != SourceRing || !samePorts(dstPorts(rows), 4, 5, 3, 2, 1) {
		t.Fatalf("second: source %s ports %v", src, dstPorts(rows))
	}
	if ch.n() != 1 {
		t.Fatalf("ClickHouse queried %d times, want once (the seed)", ch.n())
	}
	// The limit applies to the merged list.
	if rows, _ := recent(t, tl, store.FlowFilter{}, 2); !samePorts(dstPorts(rows), 4, 5) {
		t.Fatalf("limit 2: %v", dstPorts(rows))
	}
}

// The seed merges ClickHouse's rows under the ring's: a flow in both
// shows once, an older one only ClickHouse has is kept, a hidden
// sender's ring rows are left out, names come from the directory, and
// rows older than the window are not shown.
func TestTail_SeedUnionHiddenNamesWindow(t *testing.T) {
	r := newReplica(t, 64)
	now := time.Now().UTC()
	shared := flow("10.0.0.1", 2, now.Add(-10*time.Second))
	r.ring.Push(shared)
	r.ring.Push(flow("10.0.0.1", 3, now.Add(-5*time.Second)))
	r.ring.Push(flow("10.0.0.9", 99, now.Add(-1*time.Second))) // hidden
	r.ring.Push(flow("10.0.0.1", 7, now.Add(-time.Hour)))      // outside the window

	inCH := Row(&shared)
	inCH.ExporterName = "from-clickhouse"
	// The same instant, another *Location: still the same row.
	inCH.Observed = inCH.Observed.In(time.FixedZone("UTC", 0))
	older := inCH
	older.DstPort = 1
	older.Observed = now.Add(-20 * time.Second).Truncate(time.Millisecond)
	ch := &fakeCH{rows: []store.RecentFlow{inCH, older}}
	dir := store.LiveTailDirectory{
		Hidden: map[string]bool{"10.0.0.9": true},
		Names:  map[string]string{"10.0.0.1": "leaf1"},
	}
	tl := newTail(t, ch, dir, r)

	rows, src := recent(t, tl, store.FlowFilter{}, 10)
	if src != SourceRing || !samePorts(dstPorts(rows), 3, 2, 1) {
		t.Fatalf("source %s ports %v, want ring 3 2 1", src, dstPorts(rows))
	}
	for _, row := range rows {
		if row.ExporterName != "leaf1" {
			t.Fatalf("exporter_name %q, want leaf1", row.ExporterName)
		}
	}
}

// A ring that overwrote flows the tail had not read, and cannot fill
// the tail by itself, sends the tail back to ClickHouse (counted as a
// gap); one that can fill it does not.
func TestTail_GapFallsBackOnlyWhenShort(t *testing.T) {
	r := newReplica(t, 4)
	now := time.Now().UTC()
	ch := &fakeCH{}
	tl := newTail(t, ch, emptyDir(), r)
	r.ring.Push(flow("10.0.0.1", 1, now.Add(-9*time.Second)))
	recent(t, tl, store.FlowFilter{}, 10) // seed

	// Overwrite: 6 flows into a ring of 4. Only 4 visible < 10 wanted.
	for i := 0; i < 6; i++ {
		r.ring.Push(flow("10.0.0.1", uint16(10+i), now.Add(time.Duration(i-8)*time.Second)))
	}
	before := fallbacks(ReasonGap)
	rows, src := recent(t, tl, store.FlowFilter{}, 10)
	if got := fallbacks(ReasonGap) - before; got != 1 {
		t.Fatalf("gap fallbacks +%v, want +1", got)
	}
	if ch.n() != 2 {
		t.Fatalf("ClickHouse queried %d times, want 2 (seed, refill after the gap)", ch.n())
	}
	if src != SourceRing || len(rows) != 4 {
		t.Fatalf("after refill: source %s, %d rows", src, len(rows))
	}

	// A small limit the ring can fill: a gap is not a fallback.
	r2 := newReplica(t, 8)
	ch2 := &fakeCH{}
	tl2 := newTail(t, ch2, emptyDir(), r2)
	r2.ring.Push(flow("10.0.0.1", 1, now.Add(-9*time.Second)))
	recent(t, tl2, store.FlowFilter{}, 2)
	for i := 0; i < 20; i++ {
		r2.ring.Push(flow("10.0.0.1", uint16(100+i), now.Add(-time.Second)))
	}
	before = fallbacks(ReasonGap)
	rows, src = recent(t, tl2, store.FlowFilter{}, 2)
	if fallbacks(ReasonGap) != before || ch2.n() != 1 {
		t.Fatalf("gap with a full ring fell back (CH calls %d)", ch2.n())
	}
	if src != SourceRing || !samePorts(dstPorts(rows), 119, 118) {
		t.Fatalf("source %s ports %v", src, dstPorts(rows))
	}
}

// An ingest that cannot be reached: ClickHouse answers, counted.
func TestTail_UnreachableFallsBack(t *testing.T) {
	up := newReplica(t, 16)
	down := newReplica(t, 16)
	now := time.Now().UTC()
	up.ring.Push(flow("10.0.0.1", 1, now))
	ch := &fakeCH{rows: []store.RecentFlow{{Exporter: "10.0.0.1", DstPort: 42, Observed: now, ExporterName: "n"}}}
	tl := newTail(t, ch, emptyDir(), up, down)
	down.srv.Close()

	before := fallbacks(ReasonUnreachable)
	rows, src := recent(t, tl, store.FlowFilter{}, 10)
	if src != SourceClickHouse || !samePorts(dstPorts(rows), 42) {
		t.Fatalf("seed with a replica down: source %s ports %v", src, dstPorts(rows))
	}
	if fallbacks(ReasonUnreachable)-before != 1 {
		t.Fatal("unreachable not counted on the seed")
	}

	// Seeded, then a replica goes away.
	a, b := newReplica(t, 16), newReplica(t, 16)
	a.ring.Push(flow("10.0.0.1", 1, now))
	tl = newTail(t, ch, emptyDir(), a, b)
	if _, src := recent(t, tl, store.FlowFilter{}, 10); src != SourceRing {
		t.Fatalf("seed: %s", src)
	}
	b.srv.Close()
	before = fallbacks(ReasonUnreachable)
	if _, src := recent(t, tl, store.FlowFilter{}, 10); src != SourceClickHouse {
		t.Fatalf("after a replica went away: %s", src)
	}
	if fallbacks(ReasonUnreachable)-before != 1 {
		t.Fatal("unreachable not counted after the seed")
	}
}

func TestTail_DirectoryAndCapacityFallBack(t *testing.T) {
	r := newReplica(t, 16)
	ch := &fakeCH{}
	tl := New(Config{
		Targets: targetsOf(t, r),
		Query:   ch.query,
		Directory: func(context.Context) (store.LiveTailDirectory, error) {
			return store.LiveTailDirectory{}, errors.New("down")
		},
	})
	before := fallbacks(ReasonDirectory)
	if _, src := recent(t, tl, store.FlowFilter{}, 10); src != SourceClickHouse {
		t.Fatalf("no directory: %s", src)
	}
	if fallbacks(ReasonDirectory)-before != 1 {
		t.Fatal("directory fallback not counted")
	}

	tl = New(Config{
		Targets:    targetsOf(t, r),
		Query:      ch.query,
		Directory:  func(context.Context) (store.LiveTailDirectory, error) { return emptyDir(), nil },
		MaxFilters: 1,
	})
	recent(t, tl, store.FlowFilter{DstPort: 1}, 10)
	before = fallbacks(ReasonCapacity)
	if _, src := recent(t, tl, store.FlowFilter{DstPort: 2}, 10); src != SourceClickHouse {
		t.Fatalf("second filter over the cap: %s", src)
	}
	if fallbacks(ReasonCapacity)-before != 1 {
		t.Fatal("capacity fallback not counted")
	}
}

// A filter narrows the ring read, and a bad address is the store's
// error wording.
func TestTail_FilterAndBadAddress(t *testing.T) {
	r := newReplica(t, 16)
	now := time.Now().UTC()
	r.ring.Push(flow("10.0.0.1", 1, now))
	r.ring.Push(flow("10.0.0.2", 2, now))
	tl := newTail(t, &fakeCH{}, emptyDir(), r)
	rows, _ := recent(t, tl, store.FlowFilter{Exporter: "10.0.0.2"}, 10)
	if !samePorts(dstPorts(rows), 2) {
		t.Fatalf("exporter filter: %v", dstPorts(rows))
	}
	if _, _, err := tl.Recent(context.Background(), store.FlowFilter{DstAddr: "x"}, 10); err == nil ||
		!strings.Contains(err.Error(), "filter.dst_addr") {
		t.Fatalf("bad address: %v", err)
	}
}

// Concurrent callers on one filter and on several, for the race
// detector, while the rings are written.
func TestTail_Concurrent(t *testing.T) {
	a, b := newReplica(t, 128), newReplica(t, 128)
	tl := newTail(t, &fakeCH{}, emptyDir(), a, b)
	stop := make(chan struct{})
	var writers sync.WaitGroup
	for _, r := range []*replica{a, b} {
		writers.Add(1)
		go func(r *replica) {
			defer writers.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				r.ring.Push(flow("10.0.0.1", uint16(i%4), time.Now()))
				time.Sleep(50 * time.Microsecond)
			}
		}(r)
	}
	var readers sync.WaitGroup
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func(i int) {
			defer readers.Done()
			for j := 0; j < 10; j++ {
				if _, _, err := tl.Recent(context.Background(), store.FlowFilter{DstPort: uint16(i % 3)}, 50); err != nil {
					t.Error(err)
					return
				}
			}
		}(i)
	}
	readers.Wait()
	close(stop)
	writers.Wait()
}

func TestParseTargets(t *testing.T) {
	for _, s := range []string{"", "off", " OFF "} {
		if tg, err := ParseTargets(s); err != nil || tg != nil {
			t.Fatalf("%q: %v %v", s, tg, err)
		}
	}
	tg, err := ParseTargets("http://a:9110/ring/flows, dns+http://b-ring:9110/ring/flows")
	if err != nil || len(tg) != 2 || tg[0].DNS || !tg[1].DNS || tg[1].URL.Scheme != "http" {
		t.Fatalf("two targets: %+v %v", tg, err)
	}
	for _, bad := range []string{"ftp://a/x", "http:///x", "http://u:p@a/x", "http://a/x?y=1", "dns+gopher://a/x"} {
		if _, err := ParseTargets(bad); err == nil {
			t.Fatalf("%q: want an error", bad)
		}
	}
}

// A dns+ target becomes one URL per address, IPv6 bracketed.
func TestTail_DNSReplicas(t *testing.T) {
	tg, err := ParseTargets("dns+http://ingest-ring:9110/ring/flows")
	if err != nil {
		t.Fatal(err)
	}
	lookups := 0
	tl := New(Config{
		Targets:   tg,
		Query:     (&fakeCH{}).query,
		Directory: func(context.Context) (store.LiveTailDirectory, error) { return emptyDir(), nil },
		LookupHost: func(_ context.Context, host string) ([]string, error) {
			lookups++
			if host != "ingest-ring" {
				t.Errorf("looked up %q", host)
			}
			return []string{"10.1.0.7", "fd00::7"}, nil
		},
	})
	urls, err := tl.replicas(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"http://10.1.0.7:9110/ring/flows", "http://[fd00::7]:9110/ring/flows"}
	if len(urls) != 2 || urls[0] != want[0] || urls[1] != want[1] {
		t.Fatalf("urls %v, want %v", urls, want)
	}
	if _, err := tl.replicas(context.Background()); err != nil || lookups != 1 {
		t.Fatalf("second resolve inside the TTL looked up again (%d)", lookups)
	}
}
