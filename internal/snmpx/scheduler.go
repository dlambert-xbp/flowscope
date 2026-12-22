package snmpx

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// Scheduler walks every observed exporter on a configurable cadence
// and persists the resulting Inventory + Interfaces to ClickHouse.
//
// VISION.md §4.2 — per-device interval is configurable, failures
// bypass the interval so flapping devices retry on the next tick,
// and in-flight walks are deduped so a slow device cannot stack
// work on the worker pool.
//
// Credential lookup: for each walk, the scheduler asks creds.Get()
// for the (decrypted) per-exporter binding. If none is configured
// the scheduler falls back to the FallbackClient (the old
// cluster-wide community / mock). This lets the dev loop work with
// no credential setup while real deployments configure per-target.
type Scheduler struct {
	conn        driver.Conn
	creds       CredentialStore
	fallback    Client
	interval    time.Duration
	concurrency int

	// neighborInterval is the per-device cadence for LLDP/CDP walks.
	// Topology is stable, so 5 min is a deliberate slowdown vs the
	// per-device inventory cadence — see VISION.md §3.1 "pollerless-
	// first" and TASKS.md P3 #20.
	neighborInterval time.Duration

	// bgpInterval is the per-device cadence for bgpPeerTable walks.
	// BGP state changes infrequently relative to interface counters
	// (a flapping session is itself the alert signal), so 2 min is
	// chosen as a middle ground: fast enough that BGPNeighborDown
	// doesn't lag a real session drop by long, slow enough that fleet
	// load on real gear stays modest.
	bgpInterval time.Duration

	mu                  sync.Mutex
	inFlight            map[string]bool
	lastWalked          map[string]time.Time
	lastNeighborsWalked map[string]time.Time
	lastBGPWalked       map[string]time.Time

	// autoBindNextAttempt holds the next time we'll try auto-bind for
	// an exporter that has no per-exporter binding and was rejected by
	// every discovery-flagged profile. Without this backoff a
	// flow-discovered-but-uncredentialed exporter burns N SNMP probes
	// (N = discovery profiles) every dispatch tick forever.
	autoBindNextAttempt map[string]time.Time
	// autoBindTried is the fingerprint of the discovery profiles the
	// failed pass tried, per exporter. Guarded by mu.
	autoBindTried map[string]string
	// autoBindProbeTimeout is how long one profile's probe waits for a
	// reply; 0 means autoBindProbeTimeout (the constant). Set by tests.
	autoBindProbeTimeout time.Duration

	// flowExporters caches the exporters discovery found in flows (see
	// flowExportersCached); flowExportersExpires is when that list must
	// be read again. Guarded by mu.
	flowExporters        []string
	flowExportersExpires time.Time

	// hiddenLast is the hidden senders as discovery last read them, and
	// hiddenLastRead says whether it has read them at all. A tick whose
	// read fails leaves these out instead of walking them. Guarded by mu.
	hiddenLast     []string
	hiddenLastRead bool
}

// flowExportersTTL is how long discovery keeps the exporter list read
// from exporter_last_seen. The read is a few rows per exporter, so it
// is repeated every minute: a new flow-only exporter is walked within
// about a minute of its first flows reaching ClickHouse. Exporters with
// a credential binding or an operator walk-request are picked up on the
// next tick either way, because those sources are not cached.
const flowExportersTTL = 1 * time.Minute

// flowExportersFallbackTTL is how long discovery keeps a list it had to
// build by scanning a day of raw flows, after the exporter_last_seen
// read failed. That scan cost ~8 s of ClickHouse time on the production
// appliance, so it runs at most this often.
const flowExportersFallbackTTL = 15 * time.Minute

// autoBindRetryAfter is how long to wait before re-attempting auto-bind
// for an exporter whose every discovery-flagged profile failed. 10 min
// is fast enough that adding a new profile to the library and seeing
// the device come online doesn't feel slow; slow enough that a truly
// uncredentialed device doesn't cost a probe storm.
const autoBindRetryAfter = 10 * time.Minute

// autoBindProbeTimeout is how long one discovery profile's probe waits
// for the device's reply, sent twice. Every profile is probed: silence
// is how a device answers a credential it does not know.
const autoBindProbeTimeout = 2 * time.Second

// NewScheduler returns a Scheduler. creds may be nil; in that case
// every walk uses fallback. fallback may also be nil; without it the
// scheduler logs and skips any exporter without an explicit
// credential binding.
func NewScheduler(conn driver.Conn, creds CredentialStore, fallback Client, interval time.Duration, concurrency int) *Scheduler {
	if interval <= 0 {
		// 60s default — fast enough that CPU/memory/sensor sparklines on
		// the Devices tab feel live, slow enough that the walk load on
		// real gear stays modest. Per-credential interval_sec still
		// wins for operators who need to dial it back on noisier
		// devices.
		interval = 60 * time.Second
	}
	if concurrency <= 0 {
		concurrency = 8
	}
	return &Scheduler{
		conn:                conn,
		creds:               creds,
		fallback:            fallback,
		interval:            interval,
		concurrency:         concurrency,
		neighborInterval:    5 * time.Minute,
		bgpInterval:         2 * time.Minute,
		inFlight:            make(map[string]bool),
		lastWalked:          make(map[string]time.Time),
		lastNeighborsWalked: make(map[string]time.Time),
		lastBGPWalked:       make(map[string]time.Time),
		autoBindNextAttempt: make(map[string]time.Time),
		autoBindTried:       make(map[string]string),
	}
}

// Run blocks until ctx is cancelled. Every tick (a small fraction of
// the interval) it discovers exporters from the flows table, picks
// any whose last walk is older than interval, and dispatches them
// onto the worker pool.
func (s *Scheduler) Run(ctx context.Context) error {
	tick := s.interval / 6
	if tick < 30*time.Second {
		tick = 30 * time.Second
	}
	t := time.NewTicker(tick)
	defer t.Stop()

	// Worker pool — bounded concurrency.
	jobs := make(chan walkJob, jobQueueSize)
	var wg sync.WaitGroup
	for i := 0; i < s.concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				startJob(j, len(jobs), time.Now())
				s.walkOne(ctx, j.target)
			}
		}()
	}

	// Always do an initial pass on startup so the dashboard has
	// inventory data within seconds, not after a full interval.
	s.dispatch(ctx, jobs)

	for {
		select {
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return nil
		case <-t.C:
			s.dispatch(ctx, jobs)
		}
	}
}

// dispatch enqueues every exporter that's overdue for a walk.
//
// Cadence selection: per-binding interval (from snmp_credentials) wins
// when configured; the cluster-wide default is the fallback. The
// per-binding snapshot is taken once per dispatch pass via the
// redacted List query so the lookup is constant per pass and does not
// decrypt secrets. Note that the dispatch tick (configured in Run)
// floors how often we re-evaluate staleness — a per-binding interval
// shorter than that tick will be evaluated only as often as the tick
// fires.
//
// Operator-triggered walks: any exporter with a row in
// snmp_walk_requests whose requested_at post-dates lastWalked bypasses
// the staleness check entirely.
func (s *Scheduler) dispatch(ctx context.Context, jobs chan<- walkJob) {
	intervals := s.snapshotIntervals(ctx)
	forced := s.snapshotForceRequests(ctx)
	exporters, err := s.discoverExporters(ctx, forced)
	if err != nil {
		slog.Warn("snmp: discover exporters", "err", err)
		return
	}
	now := time.Now()
	skipped := 0
	for _, exp := range exporters {
		s.mu.Lock()
		if s.inFlight[exp] {
			s.mu.Unlock()
			continue
		}
		last := s.lastWalked[exp]
		// due is when this walk should have started; see SNMPWalkStartLag.
		// A device not walked since the service started is due from this
		// tick: a walk request older than the start (the requests table
		// keeps them) says nothing about this process's lag.
		due := now
		if s.isForced(exp, last, forced) {
			// "Walk now" is the operator asking: try the discovery
			// profiles again whatever the backoff says.
			delete(s.autoBindNextAttempt, exp)
			if !last.IsZero() {
				due = forced[exp]
			}
		} else {
			eff := s.effectiveInterval(exp, intervals)
			if !last.IsZero() && now.Sub(last) < eff {
				s.mu.Unlock()
				continue
			}
			if !last.IsZero() {
				due = last.Add(eff)
			}
		}
		s.inFlight[exp] = true
		s.mu.Unlock()

		select {
		case jobs <- walkJob{target: exp, due: due}:
		default:
			// Worker pool saturated; clear inFlight so we retry next tick.
			// The walk stays due from the same time, so the lag it starts
			// with counts this tick too.
			s.mu.Lock()
			delete(s.inFlight, exp)
			s.mu.Unlock()
			obs.SNMPJobsSkippedTotal.WithLabelValues("queue_full").Inc()
			skipped++
		}
	}
	obs.SNMPJobQueueDepth.Set(float64(len(jobs)))
	if skipped > 0 {
		slog.Warn("snmp: walk queue full; devices due for a walk were left for the next tick",
			"skipped", skipped, "queue_capacity", cap(jobs), "workers", s.concurrency)
	}
}

// jobQueueSize is how many walks can wait for a worker. A device due
// while the queue is full is counted in flowscope_snmp_jobs_skipped_total
// and offered again on the next tick.
const jobQueueSize = 256

// walkJob is one queued walk: the device, and when its walk became due
// (for flowscope_snmp_walk_start_lag_seconds).
type walkJob struct {
	target string
	due    time.Time
}

// startJob records a worker taking job j at now, with queued walks
// still waiting behind it: the queue depth and how late the walk starts
// against when it was due. A due time in the future (a walk-now request
// stamped by a clock ahead of this one) counts as no lag.
func startJob(j walkJob, queued int, now time.Time) {
	obs.SNMPJobQueueDepth.Set(float64(queued))
	lag := now.Sub(j.due)
	if lag < 0 {
		lag = 0
	}
	obs.SNMPWalkStartLag.Observe(lag.Seconds())
}

// snapshotForceRequests returns max(requested_at) per exporter from
// the operator-triggered walk queue. Returns nil when no credential
// store is wired or the listing fails — callers must treat a nil map
// as "no forced walks".
func (s *Scheduler) snapshotForceRequests(ctx context.Context) map[string]time.Time {
	if s.creds == nil {
		return nil
	}
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	reqs, err := s.creds.WalkRequests(listCtx)
	if err != nil {
		slog.Warn("snmp: list walk requests", "err", err)
		return nil
	}
	return reqs
}

// isForced returns true if exporter has a pending walk request that
// post-dates its last completed walk. Request times are stored to the
// whole second (RequestWalk binds the time positionally, which sends it
// to the second), while last is exact. So a request is compared with the
// start of the second the walk ended in: a request made in that second
// gets one more walk rather than none.
func (s *Scheduler) isForced(exp string, last time.Time, forced map[string]time.Time) bool {
	req, ok := forced[exp]
	if !ok {
		return false
	}
	return !req.Before(last.Truncate(time.Second))
}

// snapshotIntervals returns a map of exporter → configured walk
// cadence, populated only for exporters that have a binding row with
// interval_sec > 0. Returns nil when no credential store is wired or
// the listing fails — callers must treat a nil map as "no overrides".
func (s *Scheduler) snapshotIntervals(ctx context.Context) map[string]time.Duration {
	if s.creds == nil {
		return nil
	}
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	creds, err := s.creds.List(listCtx)
	if err != nil {
		slog.Warn("snmp: list credential intervals", "err", err)
		return nil
	}
	out := make(map[string]time.Duration, len(creds))
	for _, c := range creds {
		if c.Interval > 0 {
			out[c.Exporter] = c.Interval
		}
	}
	return out
}

// effectiveInterval returns the walk cadence for exp: the per-binding
// override when present, otherwise the cluster-wide default.
func (s *Scheduler) effectiveInterval(exp string, overrides map[string]time.Duration) time.Duration {
	if d, ok := overrides[exp]; ok && d > 0 {
		return d
	}
	return s.interval
}

func (s *Scheduler) walkOne(ctx context.Context, target string) {
	defer func() {
		s.mu.Lock()
		delete(s.inFlight, target)
		s.lastWalked[target] = time.Now()
		s.mu.Unlock()
	}()

	walkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	client, err := s.clientFor(walkCtx, target)
	if err != nil {
		slog.Warn("snmp: no credential for exporter and no fallback configured", "exporter", target, "err", err)
		return
	}
	inv, err := client.Walk(walkCtx, target)
	if err != nil {
		obs.SNMPWalkFailuresTotal.WithLabelValues(target, "inventory").Inc()
		slog.Warn("snmp: walk failed", "exporter", target, "err", err)
		return
	}
	if inv.Status != "ok" {
		// The walk carries no interfaces, so persist writes none and the
		// last complete interface table stays current.
		obs.SNMPWalkFailuresTotal.WithLabelValues(target, "interfaces").Inc()
		slog.Warn("snmp: interface walk incomplete; interface rows not updated",
			"exporter", target, "status", inv.Status, "problem", inv.Problem)
	}
	if inv.ResourcesProblem != "" {
		// The tables named have no samples in this walk; the device's
		// resource tiles and rules keep their last reading.
		obs.SNMPWalkFailuresTotal.WithLabelValues(target, "resources").Inc()
		slog.Warn("snmp: resource walk incomplete; samples of the tables named not written",
			"exporter", target, "problem", inv.ResourcesProblem)
	}
	if inv.LagProblem != "" {
		// The interfaces are written; which port-channel each is a member
		// of is written as unknown until a walk reads it.
		obs.SNMPWalkFailuresTotal.WithLabelValues(target, "lag_membership").Inc()
		slog.Warn("snmp: port-channel membership not read; written as unknown for this walk",
			"exporter", target, "problem", inv.LagProblem)
	}
	if err := s.persist(ctx, inv); err != nil {
		obs.SNMPWalkFailuresTotal.WithLabelValues(target, "persist").Inc()
		slog.Warn("snmp: persist failed", "exporter", target, "err", err)
		return
	}

	// Neighbor walk runs on its own slower cadence (5 min by default).
	// Topology is stable so we don't burn LLDP TLVs every 60s. The
	// neighbor walker reuses the ifTable we just walked so it can
	// label local ports without a second pass, so it waits for a walk
	// that has the table: without it every neighbor row would be written
	// with no local port name.
	if inv.Status == "ok" && s.shouldWalkNeighbors(target) {
		ifTable := make(map[uint32]string, len(inv.Interfaces))
		for _, i := range inv.Interfaces {
			if i.IfDescr != "" {
				ifTable[i.IfIndex] = i.IfDescr
			}
		}
		neighbors, nerr := client.WalkNeighbors(walkCtx, target, ifTable)
		if nerr != nil {
			obs.SNMPLLDPWalkFailuresTotal.WithLabelValues(target).Inc()
			slog.Warn("snmp: neighbor walk failed", "exporter", target, "err", nerr)
		} else {
			if perr := s.persistNeighbors(ctx, target, neighbors); perr != nil {
				obs.SNMPLLDPWalkFailuresTotal.WithLabelValues(target).Inc()
				slog.Warn("snmp: persist neighbors failed", "exporter", target, "err", perr)
			} else {
				obs.SNMPLLDPNeighborsTotal.WithLabelValues(target).Add(float64(len(neighbors)))
				s.mu.Lock()
				s.lastNeighborsWalked[target] = time.Now()
				s.mu.Unlock()
				slog.Info("snmp: neighbors walked",
					"exporter", target,
					"neighbors", len(neighbors),
				)
			}
		}
	}

	// BGP walk runs on its own cadence (2 min by default). We always
	// attempt the walk on first poll so the BGPNeighborDown rule can
	// see freshly-walked devices immediately. Devices that don't speak
	// BGP4-MIB return an empty slice — the walker logs nothing in that
	// path so an L2 switch in the fleet doesn't spam the logs every
	// few minutes.
	//
	// A walk that failed in part still returns the peers of the VRFs it
	// walked in full; those are written. It is not marked as walked, so
	// the next pass tries again rather than waiting out the cadence.
	if s.shouldWalkBGP(target) {
		peers, berr := client.WalkBGP(walkCtx, target)
		if berr != nil {
			obs.SNMPBGPWalkFailuresTotal.WithLabelValues(target, "walk").Inc()
			slog.Warn("snmp: bgp walk failed", "exporter", target, "peers_kept", len(peers), "err", berr)
		}
		persisted := true
		if len(peers) > 0 {
			if perr := s.persistBGPPeers(ctx, peers); perr != nil {
				persisted = false
				obs.SNMPBGPWalkFailuresTotal.WithLabelValues(target, "persist").Inc()
				slog.Warn("snmp: persist bgp peers failed", "exporter", target, "err", perr)
			} else {
				slog.Info("snmp: bgp peers walked",
					"exporter", target,
					"peers", len(peers),
				)
			}
		}
		if berr == nil && persisted {
			// Also when there were no peers, so a device without BGP is not
			// walked again every tick.
			s.mu.Lock()
			s.lastBGPWalked[target] = time.Now()
			s.mu.Unlock()
		}
	}

	slog.Info("snmp: walked",
		"exporter", target,
		"sys_name", inv.SysName,
		"interfaces", len(inv.Interfaces),
		"duration_ms", inv.PollDurationMs,
		"status", inv.Status,
	)
}

// shouldWalkBGP returns true if target hasn't had a BGP walk in the
// past bgpInterval. First walk always runs.
func (s *Scheduler) shouldWalkBGP(target string) bool {
	s.mu.Lock()
	last := s.lastBGPWalked[target]
	s.mu.Unlock()
	if last.IsZero() {
		return true
	}
	return time.Since(last) >= s.bgpInterval
}

// persistBGPPeers writes one row per peer to bgp_peers. Each walk
// produces a fresh sample (MergeTree append-only, partitioned by day,
// 30-day TTL) so the alert engine reads argMax(state, polled_at) for
// the latest known state per (exporter, peer_addr).
func (s *Scheduler) persistBGPPeers(ctx context.Context, peers []BGPPeer) error {
	if len(peers) == 0 {
		return nil
	}
	batch, err := s.conn.PrepareBatch(ctx,
		`INSERT INTO bgp_peers
		   (polled_at, exporter, peer_addr, peer_asn, local_asn,
		    state, admin_status, established_at, last_change_at,
		    afi, safi, peer_description, source, vrf)`,
	)
	if err != nil {
		return fmt.Errorf("prepare bgp batch: %w", err)
	}
	for _, p := range peers {
		exp16, eerr := ipv6Bytes(p.Exporter)
		if eerr != nil {
			continue
		}
		peer16, perr := ipv6Bytes(p.PeerAddr)
		if perr != nil {
			continue
		}
		// Zero-time established/last-change land as the schema default
		// (epoch). The read path treats epoch as "unknown" so the UI
		// renders an em-dash rather than 1970.
		est := p.EstablishedAt
		if est.IsZero() {
			est = time.Unix(0, 0).UTC()
		}
		chg := p.LastChangeAt
		if chg.IsZero() {
			chg = time.Unix(0, 0).UTC()
		}
		// Empty VRF means "global table"; normalize to the canonical
		// 'default' name so the read path never has to coalesce.
		vrf := p.VRF
		if vrf == "" {
			vrf = VRFDefault
		}
		if err := batch.Append(
			p.PolledAt, exp16, peer16, p.PeerASN, p.LocalASN,
			p.State, p.AdminStatus, est, chg,
			p.AFI, p.SAFI, p.PeerDescription, p.Source, vrf,
		); err != nil {
			return fmt.Errorf("append bgp peer: %w", err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("send bgp batch: %w", err)
	}
	return nil
}

// shouldWalkNeighbors returns true if target hasn't had a neighbor
// walk in the past neighborInterval. First walk always runs (zero
// time is older than any positive interval).
func (s *Scheduler) shouldWalkNeighbors(target string) bool {
	s.mu.Lock()
	last := s.lastNeighborsWalked[target]
	s.mu.Unlock()
	if last.IsZero() {
		return true
	}
	return time.Since(last) >= s.neighborInterval
}

// clientFor returns the SNMP Client to use for target. Resolution
// order:
//
//  1. Per-exporter binding (snmp_credentials)
//     - ProfileID == "":  use the inline community / v3 fields on the row.
//     - ProfileID != "":  resolve to that Profile and build from there.
//                         The binding's Port still wins when non-zero,
//                         so per-device port overrides keep working.
//  2. Auto-bind: try each discovery-flagged Profile in priority order.
//     Each is probed with one small GET (RealClient.Reach); a profile
//     the device does not answer is skipped, never taken to mean the
//     device is down. On success we
//     persist a new binding row so this work happens once per exporter,
//     not every walk, and the operator sees the auto-bound profile in
//     the UI.
//  3. The env-var fallback client (legacy FLOWSCOPE_SNMP_COMMUNITY).
//
// A binding that points at a missing/deleted profile is treated as
// "no binding" and the auto-bind path runs — better than failing the
// walk silently when the operator deletes a profile someone was using.
func (s *Scheduler) clientFor(ctx context.Context, target string) (Client, error) {
	if s.creds != nil {
		c, err := s.creds.Get(ctx, target)
		if err == nil {
			if !c.UsesProfile() {
				return NewClient(FromCredential(c)), nil
			}
			p, perr := s.creds.GetProfile(ctx, c.ProfileID)
			if perr == nil {
				return NewClient(FromProfile(p, c.Port, c.Interval)), nil
			}
			slog.Warn("snmp: binding references missing profile, falling back to auto-bind",
				"exporter", target, "profile_id", c.ProfileID, "err", perr)
			// Fall through to auto-bind.
		} else if err != ErrCredNotFound {
			slog.Warn("snmp: credential lookup failed", "exporter", target, "err", err)
		}

		// No usable binding — try auto-bind against discovery profiles.
		if cl := s.autoBind(ctx, target); cl != nil {
			return cl, nil
		}
	}
	if s.fallback != nil {
		return s.fallback, nil
	}
	return nil, fmt.Errorf("no credential and no fallback")
}

// autoBind probes target with each discovery-flagged Profile in
// priority order. On the first successful probe (sysDescr Get) it
// persists a Credential binding pointing at the winning profile and
// returns a fresh Client. Returns nil if no profile matched, no
// profiles are flagged for discovery, or the device answered none of
// them (counted in flowscope_snmp_auto_bind_failures_total).
//
// Backoff: after a full failed pass, target gets pinned in
// autoBindNextAttempt so we don't re-probe every dispatch tick.
func (s *Scheduler) autoBind(ctx context.Context, target string) Client {
	if s.creds == nil {
		return nil
	}
	// Never bind a hidden sender (forgotten, ignored, or pending
	// approval). For a forgotten device the binding would be newer than
	// the forget and bring the device back. discoverExporters already
	// leaves hidden senders out, but a walk queued before the forget
	// landed, or forgotten since the last good read on a tick whose
	// hidden read failed, gets here with the binding just deleted. If
	// this read fails, do not
	// bind either: skipping one auto-bind costs a tick, a wrong bind
	// undoes the operator's forget for good.
	hidden, err := s.hiddenExporters(ctx)
	if err != nil {
		obs.SNMPDiscoveryReadFailuresTotal.WithLabelValues("forgotten").Inc()
		slog.Warn("snmp: read hidden senders; not auto-binding", "exporter", target, "err", err)
		return nil
	}
	if slices.Contains(hidden, target) {
		return nil
	}
	profiles, err := s.creds.DiscoveryProfiles(ctx)
	if err != nil {
		slog.Warn("snmp: discovery profile list failed", "err", err)
		return nil
	}
	if len(profiles) == 0 {
		return nil
	}
	// The backoff holds only for the profiles that were tried: a
	// profile added or edited since is a reason to try again now.
	tried := profilesFingerprint(profiles)
	s.mu.Lock()
	next, waiting := s.autoBindNextAttempt[target]
	sameProfiles := s.autoBindTried[target] == tried
	s.mu.Unlock()
	if waiting && sameProfiles && time.Now().Before(next) {
		return nil
	}

	timeout := s.autoBindProbeTimeout
	if timeout <= 0 {
		timeout = autoBindProbeTimeout
	}
	// Every profile is tried. A device does not answer a community or
	// a user it does not know, so a profile that gets no reply says
	// nothing about whether the next one will.
	for i := range profiles {
		p := &profiles[i]
		cfg := FromProfile(p, 0, 0)
		cfg.Timeout = timeout
		cfg.Retries = 1
		probeCtx, cancel := context.WithTimeout(ctx, 2*timeout+500*time.Millisecond)
		err := NewClient(cfg).Reach(probeCtx, target)
		cancel()
		if err != nil {
			slog.Debug("snmp: auto-bind profile did not answer", "exporter", target, "profile_name", p.Name, "err", err)
			continue
		}
		// Persist the binding and log so the operator sees it.
		binding := Credential{
			Exporter:    target,
			ProfileID:   p.ID,
			Port:        p.Port,
			IntervalSec: p.IntervalSec,
		}
		if perr := s.creds.Set(ctx, binding, "auto-discovery"); perr != nil {
			slog.Warn("snmp: auto-bind set failed", "exporter", target, "profile_id", p.ID, "err", perr)
		} else {
			slog.Info("snmp: auto-bound exporter", "exporter", target, "profile_id", p.ID, "profile_name", p.Name)
		}
		s.mu.Lock()
		delete(s.autoBindNextAttempt, target)
		delete(s.autoBindTried, target)
		s.mu.Unlock()
		// The walk itself runs with the profile's own timeout.
		return NewClient(FromProfile(p, 0, 0))
	}

	obs.SNMPAutoBindFailuresTotal.Inc()
	slog.Info("snmp: auto-bind found no discovery profile the device answers; trying again later or when the profiles change",
		"exporter", target, "profiles_tried", len(profiles), "retry_after", autoBindRetryAfter.String())
	s.mu.Lock()
	s.autoBindNextAttempt[target] = time.Now().Add(autoBindRetryAfter)
	s.autoBindTried[target] = tried
	s.mu.Unlock()
	return nil
}

// profilesFingerprint identifies a set of discovery profiles and their
// versions: it changes when one is added, removed or edited.
func profilesFingerprint(profiles []Profile) string {
	parts := make([]string, 0, len(profiles))
	for i := range profiles {
		parts = append(parts, profiles[i].ID+"@"+profiles[i].UpdatedAt.UTC().Format(time.RFC3339Nano))
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

// discoverExporters returns the union of:
//   - exporters whose flows reached ClickHouse in the last 24 hours
//     (cached; see flowExportersCached)
//   - exporters configured in the credential store (so a brand-new
//     binding gets walked on the next tick rather than waiting for
//     the device to also start sending flows)
//   - exporters with an outstanding operator walk-request
//
// Order is not meaningful; duplicates are collapsed via a set.
func (s *Scheduler) discoverExporters(ctx context.Context, forced map[string]time.Time) ([]string, error) {
	seen := make(map[string]struct{}, 32)
	flowExps, err := s.flowExportersCached(ctx)
	if err != nil {
		return nil, err
	}
	for _, exp := range flowExps {
		seen[exp] = struct{}{}
	}

	if s.creds != nil {
		listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		creds, err := s.creds.List(listCtx)
		cancel()
		if err != nil {
			slog.Warn("snmp: list credentials for discovery", "err", err)
		} else {
			for _, c := range creds {
				seen[c.Exporter] = struct{}{}
			}
		}
	}
	for exp := range forced {
		seen[exp] = struct{}{}
	}

	// Hidden senders are not walked, whatever found them: devices an
	// operator has forgotten, ignored senders (their credential binding
	// is kept, so this is what stops their walks), and senders pending
	// approval. If the read fails, the failure is counted and the tick
	// leaves out the senders that were hidden at the last good read: an
	// ignored sender still has its binding, so walking the full list
	// would walk it with its real credentials. A failed read before any
	// good one fails the tick, which walks nothing and retries on the
	// next. autoBind checks for itself and never binds a hidden sender.
	hidden, err := s.hiddenExporters(ctx)
	s.mu.Lock()
	if err == nil {
		s.hiddenLast, s.hiddenLastRead = hidden, true
	}
	hidden, known := s.hiddenLast, s.hiddenLastRead
	s.mu.Unlock()
	if err != nil {
		obs.SNMPDiscoveryReadFailuresTotal.WithLabelValues("forgotten").Inc()
		if !known {
			return nil, fmt.Errorf("read hidden senders: %w", err)
		}
		slog.Warn("snmp: read hidden senders; leaving out the ones hidden at the last read", "err", err)
	}
	for _, exp := range hidden {
		delete(seen, exp)
	}

	out := make([]string, 0, len(seen))
	for exp := range seen {
		out = append(out, exp)
	}
	return out, nil
}

// flowExportersCached returns the distinct exporters that reached the
// flows table in the last 24 h, re-reading at most once per cache period.
//
// The list comes from exporter_last_seen (migration 000022), which a
// materialized view on flows fills with one row per exporter per insert,
// keyed by the same address the flows table uses (the sFlow agent
// address, not the UDP source). It is a few rows per exporter, so the
// read is cheap and is repeated every flowExportersTTL. Its rows carry
// the insert time rather than the exporter's clock, so an exporter whose
// clock runs behind is still found.
//
// If that read fails, the old scan of a day of raw flows runs instead,
// and its result is kept for flowExportersFallbackTTL because the scan
// is expensive (~8 s of ClickHouse time on a large install). Each failed
// read is counted in flowscope_snmp_discovery_read_failures_total. When
// both fail the error is returned and nothing is cached, so the next
// tick retries. The returned slice is shared with the cache and must be
// treated as read-only.
func (s *Scheduler) flowExportersCached(ctx context.Context) ([]string, error) {
	now := time.Now()
	s.mu.Lock()
	if !s.flowExportersExpires.IsZero() && now.Before(s.flowExportersExpires) {
		cached := s.flowExporters
		s.mu.Unlock()
		return cached, nil
	}
	s.mu.Unlock()

	const lastSeenQ = `
SELECT DISTINCT IPv6NumToString(exporter)
FROM exporter_last_seen
WHERE source = 'flows' AND last_seen >= now64(3, 'UTC') - INTERVAL 1 DAY`
	ttl := flowExportersTTL
	out, err := s.queryExporterList(ctx, lastSeenQ)
	if err != nil {
		obs.SNMPDiscoveryReadFailuresTotal.WithLabelValues("last_seen").Inc()
		slog.Warn("snmp: discovery read of exporter_last_seen failed; scanning flows instead", "err", err)
		const flowsQ = `
SELECT DISTINCT IPv6NumToString(exporter)
FROM flows
WHERE observed >= now() - INTERVAL 1 DAY`
		out, err = s.queryExporterList(ctx, flowsQ)
		if err != nil {
			obs.SNMPDiscoveryReadFailuresTotal.WithLabelValues("flows").Inc()
			return nil, fmt.Errorf("snmp: discover query: %w", err)
		}
		ttl = flowExportersFallbackTTL
	}

	s.mu.Lock()
	s.flowExporters = out
	s.flowExportersExpires = now.Add(ttl)
	s.mu.Unlock()
	return out, nil
}

// hiddenExporters returns the senders that are not devices right now
// (store.SQLHiddenExporters): forgotten, ignored, or pending approval.
// Read on every tick: the tables behind it are a few rows per device,
// and a forget or an ignore should stop walks at once.
func (s *Scheduler) hiddenExporters(ctx context.Context) ([]string, error) {
	return s.queryExporterList(ctx, "SELECT IPv6NumToString(exporter) FROM ("+store.SQLHiddenExporters+")")
}

// queryExporterList runs q, which must return one IPv6NumToString
// column, and returns the addresses with IPv4-mapped ones unmapped.
func (s *Scheduler) queryExporterList(ctx context.Context, q string) ([]string, error) {
	rows, err := s.conn.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		out = append(out, unmap4in6(raw))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// persist writes one snmp-interfaces row per interface, then the
// inventory row, then the resource samples. The tables are append-only;
// latest snapshot wins via argMax at query time. The device inventory
// endpoint takes a device's interfaces from its newest complete walk, so
// the inventory row goes in after the interface rows: written first, it
// would name a complete walk whose interfaces are not there yet, or never
// will be if their insert fails, and hide the previous walk's.
func (s *Scheduler) persist(ctx context.Context, inv *Inventory) error {
	exp16, err := ipv6Bytes(inv.Exporter)
	if err != nil {
		return err
	}

	if len(inv.Interfaces) > 0 {
		// The columns are named so a column added to the table later
		// cannot break this insert.
		batch, err := s.conn.PrepareBatch(ctx, `INSERT INTO device_snmp_interfaces
			(polled_at, exporter, ifindex, if_descr, if_alias, if_type, if_speed_bps, if_mtu,
			 if_admin_status, if_oper_status, if_in_errors, if_out_errors, if_in_discards, if_out_discards,
			 lag_ifindex)`)
		if err != nil {
			return fmt.Errorf("prepare iface batch: %w", err)
		}
		for _, i := range inv.Interfaces {
			if err := batch.Append(
				inv.PolledAt, exp16, i.IfIndex,
				i.IfDescr, i.IfAlias, i.IfType, i.IfSpeedBps, i.IfMtu,
				i.AdminStatus, i.OperStatus,
				i.InErrors, i.OutErrors, i.InDiscards, i.OutDiscards,
				i.LagIfIndex,
			); err != nil {
				return fmt.Errorf("append iface: %w", err)
			}
		}
		if err := batch.Send(); err != nil {
			return fmt.Errorf("send iface batch: %w", err)
		}
	}

	if err := s.conn.Exec(ctx,
		`INSERT INTO device_inventory
		   (polled_at, exporter, sys_descr, sys_object_id, sys_uptime_ms,
		    sys_name, sys_location, sys_contact, iface_count,
		    poll_duration_ms, poll_status, snmp_version)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		inv.PolledAt, exp16, inv.SysDescr, inv.SysObjectID, inv.SysUpTimeMs,
		inv.SysName, inv.SysLocation, inv.SysContact, uint32(len(inv.Interfaces)),
		inv.PollDurationMs, inv.Status, inv.SNMPVersion,
	); err != nil {
		return fmt.Errorf("insert device_inventory: %w", err)
	}

	if len(inv.Resources) > 0 {
		batch, err := s.conn.PrepareBatch(ctx,
			`INSERT INTO device_resource_samples
			   (polled_at, exporter, kind, component,
			    value_percent, value_bytes, max_bytes, value_numeric, unit, source)`,
		)
		if err != nil {
			return fmt.Errorf("prepare resource batch: %w", err)
		}
		for _, r := range inv.Resources {
			if err := batch.Append(
				inv.PolledAt, exp16, string(r.Kind), r.Component,
				r.ValuePercent, r.ValueBytes, r.MaxBytes,
				r.ValueNumeric, r.Unit, string(r.Source),
			); err != nil {
				return fmt.Errorf("append resource: %w", err)
			}
		}
		if err := batch.Send(); err != nil {
			return fmt.Errorf("send resource batch: %w", err)
		}
	}
	return nil
}

// persistNeighbors writes one row per neighbor to lldp_neighbors. The
// table is a ReplacingMergeTree on last_seen so repeated walks
// "overwrite" the previous snapshot at merge time. first_seen is
// populated from the existing row when present (so we preserve the
// original discovery timestamp), defaulting to last_seen on insert.
//
// Empty neighbors slice is fine — we still write zero rows and
// touch nothing. The caller has already incremented the metric.
func (s *Scheduler) persistNeighbors(ctx context.Context, exporter string, neighbors []Neighbor) error {
	if len(neighbors) == 0 {
		return nil
	}
	exp16, err := ipv6Bytes(exporter)
	if err != nil {
		return err
	}
	now := time.Now().UTC()

	// Fetch existing first_seen per (local_ifindex, discovery_proto,
	// remote_chassis_id, remote_port_id) so a re-discovered neighbor
	// keeps its original "first seen" timestamp. A single query is
	// cheap on the small per-device key set.
	type fsKey struct {
		ifIdx   uint32
		proto   string
		chassis string
		portID  string
	}
	existing := make(map[fsKey]time.Time, len(neighbors))
	rows, err := s.conn.Query(ctx,
		`SELECT local_ifindex, discovery_proto, remote_chassis_id, remote_port_id, min(first_seen)
		 FROM lldp_neighbors FINAL
		 WHERE local_exporter = ?
		 GROUP BY local_ifindex, discovery_proto, remote_chassis_id, remote_port_id`,
		exp16,
	)
	if err == nil {
		for rows.Next() {
			var k fsKey
			var fs time.Time
			if err := rows.Scan(&k.ifIdx, &k.proto, &k.chassis, &k.portID, &fs); err == nil {
				existing[k] = fs
			}
		}
		rows.Close()
	}

	batch, err := s.conn.PrepareBatch(ctx,
		`INSERT INTO lldp_neighbors
		   (last_seen, first_seen, local_exporter, local_ifindex, local_port_name,
		    discovery_proto, remote_chassis_id, remote_sys_name, remote_sys_desc,
		    remote_port_id, remote_capabilities, remote_management_addr)`,
	)
	if err != nil {
		return fmt.Errorf("prepare neighbor batch: %w", err)
	}
	for _, n := range neighbors {
		fs := now
		k := fsKey{ifIdx: n.LocalIfIndex, proto: n.DiscoveryProto, chassis: n.RemoteChassisID, portID: n.RemotePortID}
		if prev, ok := existing[k]; ok && !prev.IsZero() {
			fs = prev
		}
		// Nullable(IPv6) wants a *net.IP. Empty string means "no
		// management address known"; pass nil so the column lands as
		// NULL rather than the v4-mapped zero address.
		var mgmt any
		if n.RemoteManagementAddr != "" {
			if ip, e2 := ipv6Bytes(n.RemoteManagementAddr); e2 == nil {
				mgmt = ip
			}
		}
		if err := batch.Append(
			now, fs, exp16, n.LocalIfIndex, n.LocalPortName,
			n.DiscoveryProto, n.RemoteChassisID, n.RemoteSysName, n.RemoteSysDesc,
			n.RemotePortID, n.RemoteCapabilities, mgmt,
		); err != nil {
			return fmt.Errorf("append neighbor: %w", err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("send neighbor batch: %w", err)
	}
	return nil
}
