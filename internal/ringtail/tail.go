package ringtail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// Sources of a Tail answer, as /api/flows/recent reports them.
const (
	SourceRing       = "ring"
	SourceClickHouse = "clickhouse"
)

// Fallback reasons (flowscope_api_stream_ring_fallback_total{reason}).
const (
	ReasonUnreachable = "unreachable"
	ReasonGap         = "gap"
	ReasonDirectory   = "directory"
	ReasonCapacity    = "capacity"
)

var fallbackReasons = []string{ReasonUnreachable, ReasonGap, ReasonDirectory, ReasonCapacity}

// Config builds a Tail. Targets, Query and Directory are required.
type Config struct {
	// Targets are the ingest rings to read (ParseTargets).
	Targets []Target
	// Query is the ClickHouse live-tail query (store.QueryRecentFlows):
	// the fallback, and the first fill of a filter's rows.
	Query func(ctx context.Context, limit int, f store.FlowFilter) ([]store.RecentFlow, error)
	// Directory reads the hidden senders and sender names
	// (store.QueryLiveTailDirectory).
	Directory func(ctx context.Context) (store.LiveTailDirectory, error)

	// Client fetches the rings. Default: a client with a 3 s timeout.
	Client *http.Client
	// LookupHost resolves a dns+ target. Default net.DefaultResolver.
	LookupHost func(ctx context.Context, host string) ([]string, error)
	// Now is the clock. Default time.Now.
	Now func() time.Time

	// FetchTimeout bounds one round of ring fetches. Default 2 s.
	FetchTimeout time.Duration
	// MinInterval: a filter's rings are fetched at most this often;
	// a caller inside it gets the rows of the last fetch. Default 500 ms.
	MinInterval time.Duration
	// DirectoryTTL is how long a directory read is used. Default 10 s.
	DirectoryTTL time.Duration
	// DirectoryMaxAge: past this, a directory that could not be read
	// again is not used and the tail falls back. Default 2 min.
	DirectoryMaxAge time.Duration
	// DNSTTL is how long a dns+ target's addresses are used. Default 5 s.
	DNSTTL time.Duration
	// IdleTTL: a filter nobody asked for this long is forgotten.
	// Default 30 s.
	IdleTTL time.Duration
	// MaxFilters caps the filters followed at once. Default 256 (the
	// stream hub's topic cap).
	MaxFilters int
}

func (c Config) withDefaults() Config {
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 3 * time.Second}
	}
	if c.LookupHost == nil {
		c.LookupHost = net.DefaultResolver.LookupHost
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.FetchTimeout <= 0 {
		c.FetchTimeout = 2 * time.Second
	}
	if c.MinInterval <= 0 {
		c.MinInterval = 500 * time.Millisecond
	}
	if c.DirectoryTTL <= 0 {
		c.DirectoryTTL = 10 * time.Second
	}
	if c.DirectoryMaxAge <= 0 {
		c.DirectoryMaxAge = 2 * time.Minute
	}
	if c.DNSTTL <= 0 {
		c.DNSTTL = 5 * time.Second
	}
	if c.IdleTTL <= 0 {
		c.IdleTTL = 30 * time.Second
	}
	if c.MaxFilters <= 0 {
		c.MaxFilters = 256
	}
	return c
}

// Target is one entry of FLOWSCOPE_INGEST_RING_URLS: a ring URL, or
// (DNS) a URL whose host names every ingest replica (a headless
// Service), resolved to one URL per address.
type Target struct {
	URL *url.URL
	DNS bool
}

// ParseTargets reads FLOWSCOPE_INGEST_RING_URLS: comma-separated
// entries, each http(s)://host:port/path (one ring) or
// dns+http(s)://host:port/path (one ring per address host resolves
// to). "off" is no targets: the tail reads ClickHouse only.
func ParseTargets(s string) ([]Target, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "off") {
		return nil, nil
	}
	var out []Target
	for _, raw := range strings.Split(s, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("ring url %q: %w", raw, err)
		}
		t := Target{URL: u}
		if rest, ok := strings.CutPrefix(u.Scheme, "dns+"); ok {
			t.DNS, u.Scheme = true, rest
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return nil, fmt.Errorf("ring url %q: scheme must be http, https, dns+http or dns+https", raw)
		}
		if u.Hostname() == "" {
			return nil, fmt.Errorf("ring url %q: no host", raw)
		}
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("ring url %q: no user, query or fragment", raw)
		}
		out = append(out, t)
	}
	return out, nil
}

// Tail answers the live tail from the ingest rings. Its state is per
// filter (not per caller): every stream topic and REST poll with the
// same filter shares one set of cursors and one fetch per MinInterval.
type Tail struct {
	cfg Config

	// mu guards entries.
	mu      sync.Mutex
	entries map[string]*entry

	// dirMu guards dir, dirAt, dirOK; held across a directory read so
	// one read serves every caller waiting on it.
	dirMu sync.Mutex
	dir   store.LiveTailDirectory
	dirAt time.Time
	dirOK bool

	// dnsMu guards dnsCache.
	dnsMu    sync.Mutex
	dnsCache map[string]dnsEntry

	// logMu guards logged.
	logMu  sync.Mutex
	logged map[string]time.Time
}

type dnsEntry struct {
	addrs []string
	at    time.Time
}

// entry is one filter's state.
type entry struct {
	// mu guards every field below but used.
	mu      sync.Mutex
	seeded  bool
	want    int                // rows kept: the largest limit asked
	cursors map[string]cursor  // by replica URL
	rows    []store.RecentFlow // newest first, ≤ want, ExporterName empty
	fetched time.Time

	// used is guarded by Tail.mu.
	used time.Time
}

type cursor struct {
	epoch string
	next  uint64
}

// New builds a Tail. It panics without Query or Directory.
func New(cfg Config) *Tail {
	if cfg.Query == nil || cfg.Directory == nil {
		panic("ringtail: Config.Query and Config.Directory are required")
	}
	for _, r := range fallbackReasons {
		obs.StreamRingFallback.WithLabelValues(r).Add(0)
	}
	return &Tail{
		cfg:      cfg.withDefaults(),
		entries:  map[string]*entry{},
		dnsCache: map[string]dnsEntry{},
		logged:   map[string]time.Time{},
	}
}

// Enabled reports whether any ring is configured.
func (t *Tail) Enabled() bool { return t != nil && len(t.cfg.Targets) > 0 }

// Recent answers the live tail: the newest limit flows matching f,
// newest first by observed, within store.RecentFlowsWindowSeconds,
// hidden senders left out, as QueryRecentFlows answers it. source is
// SourceRing or SourceClickHouse. An error is the caller's 400, as for
// QueryRecentFlows (a bad address, or the ClickHouse query failing).
func (t *Tail) Recent(ctx context.Context, f store.FlowFilter, limit int) (rows []store.RecentFlow, source string, err error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > MaxRows {
		limit = MaxRows
	}
	if !t.Enabled() {
		rows, err = t.cfg.Query(ctx, limit, f)
		return rows, SourceClickHouse, err
	}
	if _, err := Compile(f); err != nil {
		return nil, "", fmt.Errorf("store: recent flows: %w", err)
	}
	dir, ok := t.directory(ctx)
	if !ok {
		return t.fallback(ctx, ReasonDirectory, limit, f, nil)
	}
	e := t.entry(f.Values().Encode())
	if e == nil {
		return t.fallback(ctx, ReasonCapacity, limit, f, nil)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	now := t.cfg.Now()
	if limit > e.want {
		// Rows were kept for a smaller limit: fill again.
		e.want, e.seeded = limit, false
	}
	if e.seeded && now.Sub(e.fetched) < t.cfg.MinInterval {
		return t.answer(e.rows, limit, dir, now), SourceRing, nil
	}
	if e.seeded {
		complete, err := t.advance(ctx, e, f, dir)
		if err != nil {
			e.reset()
			return t.fallback(ctx, ReasonUnreachable, limit, f, err)
		}
		if complete {
			e.fetched = now
			return t.answer(e.rows, limit, dir, now), SourceRing, nil
		}
		obs.StreamRingFallback.WithLabelValues(ReasonGap).Inc()
		e.reset()
		e.want = max(e.want, limit)
	}
	// Seed: ClickHouse first, then every ring from its oldest flow. In
	// this order a flow pushed after the ring read cannot already be in
	// the ClickHouse rows, so later reads (since the cursor) never
	// repeat a row the seed holds; the seed's own overlap (flows both
	// flushed and still in a ring) is merged away in union.
	chRows, err := t.cfg.Query(ctx, e.want, f)
	if err != nil {
		return nil, "", err
	}
	pages, err := t.fetch(ctx, f, nil)
	if err != nil {
		t.warn(ReasonUnreachable, "live tail: ingest ring unreachable, reading ClickHouse", "err", err)
		obs.StreamRingFallback.WithLabelValues(ReasonUnreachable).Inc()
		return t.answer(clearNames(chRows), limit, dir, now), SourceClickHouse, nil
	}
	var ringRows []store.RecentFlow
	e.cursors = map[string]cursor{}
	for u, p := range pages {
		ringRows = append(ringRows, visible(p.Flows, dir)...)
		e.cursors[u] = cursor{epoch: p.Epoch, next: p.Next}
	}
	e.rows = trim(union(clearNames(chRows), ringRows), e.want, now)
	e.seeded, e.fetched = true, now
	return t.answer(e.rows, limit, dir, now), SourceRing, nil
}

// advance reads every ring since its cursor and merges the new rows.
// complete is false when a ring cannot vouch for the rows it skipped:
// it reported a gap (or truncated its answer) and returned fewer
// visible rows than the tail keeps, so a row the tail should show may
// have been overwritten unseen. A replica with no cursor (new, or a
// new address) reads from its oldest flow and is judged the same way.
func (t *Tail) advance(ctx context.Context, e *entry, f store.FlowFilter, dir store.LiveTailDirectory) (complete bool, err error) {
	pages, err := t.fetch(ctx, f, e.cursors)
	if err != nil {
		return false, err
	}
	complete = true
	var fresh []store.RecentFlow
	cursors := make(map[string]cursor, len(pages))
	for u, p := range pages {
		rows := visible(p.Flows, dir)
		if (p.Gap || p.Truncated) && len(rows) < e.want {
			complete = false
		}
		fresh = append(fresh, rows...)
		cursors[u] = cursor{epoch: p.Epoch, next: p.Next}
	}
	if !complete {
		return false, nil
	}
	// A replica that is gone takes its cursor with it; its rows stay.
	e.cursors = cursors
	e.rows = trim(append(fresh, e.rows...), e.want, t.cfg.Now())
	return true, nil
}

func (e *entry) reset() {
	e.seeded = false
	e.cursors = nil
	e.rows = nil
}

// fallback counts reason and answers from ClickHouse.
func (t *Tail) fallback(ctx context.Context, reason string, limit int, f store.FlowFilter, cause error) ([]store.RecentFlow, string, error) {
	obs.StreamRingFallback.WithLabelValues(reason).Inc()
	if cause != nil {
		t.warn(reason, "live tail: reading ClickHouse instead of the ingest rings", "reason", reason, "err", cause)
	}
	rows, err := t.cfg.Query(ctx, limit, f)
	return rows, SourceClickHouse, err
}

// warn logs at most once a minute per key.
func (t *Tail) warn(key, msg string, args ...any) {
	t.logMu.Lock()
	now := t.cfg.Now()
	if last, ok := t.logged[key]; ok && now.Sub(last) < time.Minute {
		t.logMu.Unlock()
		return
	}
	t.logged[key] = now
	t.logMu.Unlock()
	slog.Warn(msg, args...)
}

// entry returns the filter's state, creating it, and forgets filters
// idle past IdleTTL. nil: MaxFilters are live.
func (t *Tail) entry(key string) *entry {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.cfg.Now()
	for k, e := range t.entries {
		if now.Sub(e.used) > t.cfg.IdleTTL {
			delete(t.entries, k)
		}
	}
	e := t.entries[key]
	if e == nil {
		if len(t.entries) >= t.cfg.MaxFilters {
			return nil
		}
		e = &entry{}
		t.entries[key] = e
	}
	e.used = now
	return e
}

// directory returns the hidden senders and names, read again every
// DirectoryTTL. A failed read keeps the last good one for up to
// DirectoryMaxAge. ok false: none usable.
func (t *Tail) directory(ctx context.Context) (store.LiveTailDirectory, bool) {
	t.dirMu.Lock()
	defer t.dirMu.Unlock()
	now := t.cfg.Now()
	if t.dirOK && now.Sub(t.dirAt) < t.cfg.DirectoryTTL {
		return t.dir, true
	}
	d, err := t.cfg.Directory(ctx)
	if err == nil {
		t.dir, t.dirAt, t.dirOK = d, now, true
		return d, true
	}
	t.warn(ReasonDirectory, "live tail: cannot read hidden senders", "err", err)
	if t.dirOK && now.Sub(t.dirAt) < t.cfg.DirectoryMaxAge {
		return t.dir, true
	}
	return store.LiveTailDirectory{}, false
}

// replicas lists the ring URLs to read now.
func (t *Tail) replicas(ctx context.Context) ([]string, error) {
	var out []string
	for _, tg := range t.cfg.Targets {
		if !tg.DNS {
			out = append(out, tg.URL.String())
			continue
		}
		addrs, err := t.resolve(ctx, tg.URL.Hostname())
		if err != nil {
			return nil, err
		}
		for _, a := range addrs {
			u := *tg.URL
			if p := tg.URL.Port(); p != "" {
				u.Host = net.JoinHostPort(a, p)
			} else if strings.Contains(a, ":") {
				u.Host = "[" + a + "]"
			} else {
				u.Host = a
			}
			out = append(out, u.String())
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no ingest replica to read")
	}
	sort.Strings(out)
	return out, nil
}

func (t *Tail) resolve(ctx context.Context, host string) ([]string, error) {
	now := t.cfg.Now()
	t.dnsMu.Lock()
	if c, ok := t.dnsCache[host]; ok && now.Sub(c.at) < t.cfg.DNSTTL {
		t.dnsMu.Unlock()
		return c.addrs, nil
	}
	t.dnsMu.Unlock()
	addrs, err := t.cfg.LookupHost(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", host, err)
	}
	sort.Strings(addrs)
	t.dnsMu.Lock()
	t.dnsCache[host] = dnsEntry{addrs: addrs, at: now}
	t.dnsMu.Unlock()
	return addrs, nil
}

// maxPageBytes bounds one ring answer read: MaxRows rows are well
// under 1 MiB.
const maxPageBytes = 8 << 20

// fetch reads every replica's ring in parallel, each from its cursor
// in cursors (from its oldest flow when it has none). Any replica that
// fails fails the round: a tail missing one replica's flows would look
// complete and not be.
func (t *Tail) fetch(ctx context.Context, f store.FlowFilter, cursors map[string]cursor) (map[string]Page, error) {
	ctx, cancel := context.WithTimeout(ctx, t.cfg.FetchTimeout)
	defer cancel()
	urls, err := t.replicas(ctx)
	if err != nil {
		return nil, err
	}
	base := f.Values()
	base.Set("limit", strconv.Itoa(MaxRows))
	type result struct {
		url  string
		page Page
		err  error
	}
	results := make(chan result, len(urls))
	for _, u := range urls {
		q := url.Values{}
		for k, v := range base {
			q[k] = v
		}
		if c, ok := cursors[u]; ok {
			q.Set("epoch", c.epoch)
			q.Set("since", strconv.FormatUint(c.next, 10))
		}
		go func(u, rawQuery string) {
			p, err := t.get(ctx, u, rawQuery)
			results <- result{u, p, err}
		}(u, q.Encode())
	}
	pages := make(map[string]Page, len(urls))
	var firstErr error
	for range urls {
		r := <-results
		if r.err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", r.url, r.err)
			}
			continue
		}
		pages[r.url] = r.page
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return pages, nil
}

func (t *Tail) get(ctx context.Context, u, rawQuery string) (Page, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u+"?"+rawQuery, nil)
	if err != nil {
		return Page{}, err
	}
	resp, err := t.cfg.Client.Do(req)
	if err != nil {
		return Page{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return Page{}, fmt.Errorf("status %d", resp.StatusCode)
	}
	var p Page
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxPageBytes)).Decode(&p); err != nil {
		return Page{}, fmt.Errorf("decode: %w", err)
	}
	if p.Epoch == "" {
		return Page{}, errors.New("answer has no epoch")
	}
	return p, nil
}

// visible drops hidden senders' rows (QueryRecentFlows leaves them out).
func visible(rows []store.RecentFlow, dir store.LiveTailDirectory) []store.RecentFlow {
	out := rows[:0:0]
	for _, r := range rows {
		if !dir.Hidden[r.Exporter] {
			r.ExporterName = ""
			out = append(out, r)
		}
	}
	return out
}

func clearNames(rows []store.RecentFlow) []store.RecentFlow {
	out := make([]store.RecentFlow, len(rows))
	for i, r := range rows {
		r.ExporterName = ""
		out[i] = r
	}
	return out
}

// union merges ClickHouse rows with ring rows read just after them.
// A flow both flushed and still in a ring is in both; identical flows
// are not rare (sFlow samples of one bulk transfer), so rows are
// merged as multisets, keeping for each distinct row the larger of
// its two counts.
func union(ch, ring []store.RecentFlow) []store.RecentFlow {
	inRing := make(map[rowKey]int, len(ring))
	for _, r := range ring {
		inRing[keyOf(r)]++
	}
	out := append([]store.RecentFlow(nil), ring...)
	for _, r := range ch {
		if k := keyOf(r); inRing[k] > 0 {
			inRing[k]--
			continue
		}
		out = append(out, r)
	}
	return out
}

// trim sorts newest first by observed, drops rows older than the live
// tail's window and keeps n.
func trim(rows []store.RecentFlow, n int, now time.Time) []store.RecentFlow {
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Observed.After(rows[j].Observed) })
	cut := now.Add(-store.RecentFlowsWindowSeconds * time.Second)
	end := len(rows)
	for end > 0 && rows[end-1].Observed.Before(cut) {
		end--
	}
	if end > n {
		end = n
	}
	return rows[:end:end]
}

// answer is the first limit rows, in the window as of now, with names,
// leaving out senders hidden since their rows were kept.
func (t *Tail) answer(rows []store.RecentFlow, limit int, dir store.LiveTailDirectory, now time.Time) []store.RecentFlow {
	cut := now.Add(-store.RecentFlowsWindowSeconds * time.Second)
	out := make([]store.RecentFlow, 0, min(limit, len(rows)))
	for _, r := range rows {
		if len(out) == limit {
			break
		}
		if r.Observed.Before(cut) {
			break // newest first: the rest are older
		}
		if dir.Hidden[r.Exporter] {
			continue // hidden since the row was kept
		}
		r.ExporterName = dir.Names[r.Exporter]
		out = append(out, r)
	}
	return out
}

// rowKey is a row's identity for union. Observed is compared as Unix
// milliseconds: a time.Time read from ClickHouse and one decoded from
// JSON can be the same instant with different *Location values, and
// == on time.Time compares those too.
type rowKey struct {
	observed int64
	row      store.RecentFlow // Observed and ExporterName zeroed
}

func keyOf(r store.RecentFlow) rowKey {
	k := rowKey{observed: r.Observed.UnixMilli(), row: r}
	k.row.Observed = time.Time{}
	k.row.ExporterName = ""
	return k
}
