// Command ingest is the FlowScope flow ingestion service.
//
// It listens for NetFlow v5/v9, IPFIX, and sFlow v5 datagrams on UDP,
// decodes each into canonical record values, and emits them through
// the per-type Emitter fan-out points — Flow records to the in-process
// hot ring + the ClickHouse `flows` batcher; CounterSample records to
// the ClickHouse `iface_counter_samples` batcher.
//
// Today: NetFlow v5, NetFlow v9, IPFIX (v10), and sFlow v5 are wired.
// gNMI subscriptions are Phase 3. See VISION.md and CLAUDE.md for the
// full architecture.
//
// It also receives device syslog on UDP (syslog.go): messages are
// parsed by internal/syslogx and go through their own emitter to the
// ClickHouse `device_logs` batcher.
package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/netflow"
	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/record"
	"github.com/dlambert-xbp/flowscope/internal/seqtrack"
	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/internal/sflow"
	"github.com/dlambert-xbp/flowscope/internal/store"
	"github.com/dlambert-xbp/flowscope/internal/syslogx"
)

// allowlistRefreshInterval is how often the gate re-reads the
// exporter_allowlist table from ClickHouse. Operator-side mutations
// land on ingest within one tick. Tuned per Session C in TASKS.md;
// shared with the alert engine, whose exporter_silent rule allows for it.
const allowlistRefreshInterval = settings.AllowlistRefreshInterval

const ringCapacity = 5000 // VISION.md §3.3

// defaultUDPRcvBuf is the receive buffer each listener asks the kernel
// for (FLOWSCOPE_UDP_RCVBUF_BYTES). Exporters send in bursts — a router
// flushing its flow cache, an sFlow agent batching samples — and the
// usual 208 KiB–1 MiB socket default overflows within a second if ingest
// stalls briefly. The kernel caps the request at net.core.rmem_max.
const defaultUDPRcvBuf = 8 << 20

// udpStatsInterval is how often the kernel's per-socket drop counters
// are sampled into Prometheus.
const udpStatsInterval = 5 * time.Second

// listenerOff disables an optional listener (FLOWSCOPE_IPFIX_ADDR=off,
// FLOWSCOPE_SYSLOG_ADDR=off).
const listenerOff = "off"

// defaultSyslogAddr is where the device syslog listener binds unless
// FLOWSCOPE_SYSLOG_ADDR says otherwise. Devices send to UDP 514, but
// the binary listens on an unprivileged port and the deployment maps
// 514 to it (the compose port mapping, the Helm Service): the image
// runs as a non-root user with no NET_BIND_SERVICE capability, so a
// bind to 514 could be refused, and a listener that cannot bind stops
// the whole process, flows included.
const defaultSyslogAddr = ":5514"

// defaultSyslogRatePerSender is the messages per second accepted from
// one sender (FLOWSCOPE_SYSLOG_RATE_PER_SENDER) once its burst is
// spent. A healthy switch logs well under one line a second; 20 a
// second sustained is a device in debug, held to about 1.7 million
// rows a day.
const defaultSyslogRatePerSender = 20

// batcherCloseTimeout bounds writing out the batchers' buffers at
// shutdown (all close in parallel). Past it they abort, counting what
// they could not write; see store.FlowBatcher.Close.
const batcherCloseTimeout = 5 * time.Second

func main() {
	if err := run(); err != nil {
		slog.Error("ingest exited with error", "err", err)
		os.Exit(1)
	}
}

func run() error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: parseLogLevel(os.Getenv("FLOWSCOPE_LOG_LEVEL"))}))
	slog.SetDefault(logger)

	netflowAddr := envOr("FLOWSCOPE_NETFLOW_ADDR", ":2055")
	sflowAddr := envOr("FLOWSCOPE_SFLOW_ADDR", ":6343")
	// IPFIX exporters default to UDP 4739. The NetFlow handler already
	// dispatches IPFIX (version 10), so this socket runs the same code;
	// it exists so exporters left on the standard port aren't silently
	// ignored. "off" disables it.
	ipfixAddr := envOr("FLOWSCOPE_IPFIX_ADDR", ":4739")
	metricsAddr := envOr("FLOWSCOPE_METRICS_ADDR", ":9100")
	// The hot ring, for the api's live tail (ringserver.go). "off" disables.
	ringAddr := envOr("FLOWSCOPE_RING_ADDR", defaultRingAddr)
	chDSN := envOr("FLOWSCOPE_CLICKHOUSE_DSN", "")
	rcvBuf, err := envInt("FLOWSCOPE_UDP_RCVBUF_BYTES", defaultUDPRcvBuf)
	if err != nil {
		return err
	}
	// 0 keeps the batcher default (50 flushes' worth of rows).
	flowBufferRows, err := envInt("FLOWSCOPE_FLOW_BUFFER_MAX_ROWS", 0)
	if err != nil {
		return err
	}
	// Device syslog. "off" disables the listener; see defaultSyslogAddr
	// for why the default is not :514.
	syslogAddr := envOr("FLOWSCOPE_SYSLOG_ADDR", defaultSyslogAddr)
	// 0 = no per-sender limit.
	syslogRate, err := envInt("FLOWSCOPE_SYSLOG_RATE_PER_SENDER", defaultSyslogRatePerSender)
	if err != nil {
		return err
	}
	// Running-total conversion state (Check Point IPFIX); see
	// internal/netflow/cumulative.go. 0 = default.
	cumulativeMax, err := envInt("FLOWSCOPE_NETFLOW_CUMULATIVE_MAX_ENTRIES", 0)
	if err != nil {
		return err
	}
	if cumulativeMax == 0 {
		cumulativeMax = netflow.DefaultCumulativeMaxEntries
	}
	// IDLE is the generation rotation period: a connection is remembered
	// for one to two periods after its last update.
	cumulativePeriod, err := envDuration("FLOWSCOPE_NETFLOW_CUMULATIVE_IDLE", netflow.DefaultCumulativePeriod)
	if err != nil {
		return err
	}
	// 0 remembers every connection, however small.
	cumulativeMinBytes, err := envInt("FLOWSCOPE_NETFLOW_CUMULATIVE_MIN_BYTES", netflow.DefaultCumulativeMinBytes)
	if err != nil {
		return err
	}

	sigCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	// ctx is also cancelled when a listener or the metrics server fails,
	// so one broken component stops the whole process — and the
	// orchestrator restarts it — instead of ingest running half-deaf
	// with nothing but a log line to show for it.
	ctx, cancel := context.WithCancel(sigCtx)
	defer cancel()

	var (
		fatalMu  sync.Mutex
		fatalErr error // first component failure; guarded by fatalMu
	)
	fail := func(component string, err error) {
		slog.Error("component failed; stopping ingest so it is restarted", "component", component, "err", err)
		fatalMu.Lock()
		if fatalErr == nil {
			fatalErr = fmt.Errorf("%s: %w", component, err)
		}
		fatalMu.Unlock()
		cancel()
	}

	// Spine: one ring + one flow Emitter + one counter Emitter for the
	// whole process. Persistence sinks register here.
	ring := record.NewRing(ringCapacity)
	flowSinks := []record.Sink{}
	counterSinks := []record.CounterSink{}
	logSinks := []syslogx.Sink{}

	var (
		flowBatcher    *store.FlowBatcher
		counterBatcher *store.CounterBatcher
		logBatcher     *store.LogBatcher
		chConn         driver.Conn
	)
	if chDSN != "" {
		conn, err := store.Open(ctx, chDSN)
		if err != nil {
			return fmt.Errorf("clickhouse open: %w", err)
		}
		defer conn.Close()
		chConn = conn

		if err := store.Migrate(ctx, conn); err != nil {
			return fmt.Errorf("clickhouse migrate: %w", err)
		}
		slog.Info("clickhouse migrations applied")

		flowBatcher = store.NewFlowBatcher(conn, store.FlowBatcherOptions{
			MaxSize:     5000,
			MaxInterval: 200 * time.Millisecond,
			MaxBuffered: flowBufferRows,
		})
		flowSinks = append(flowSinks, flowBatcher)

		counterBatcher = store.NewCounterBatcher(conn, store.CounterBatcherOptions{
			MaxSize:     500,
			MaxInterval: time.Second,
		})
		counterSinks = append(counterSinks, counterBatcher)

		slog.Info("clickhouse batchers started",
			"flow_max_size", 5000, "flow_max_interval", "200ms",
			"flow_buffer_max_rows", flowBatcher.MaxBuffered(),
			"counter_max_size", 500, "counter_max_interval", "1s",
		)

		// Only with the listener on, so a disabled feature leaves no
		// device_logs series in /metrics or the health snapshot.
		if syslogAddr != listenerOff {
			logBatcher = store.NewLogBatcher(conn, store.LogBatcherOptions{
				MaxSize:     2000,
				MaxInterval: time.Second,
				MaxBuffered: 20000,
			})
			logSinks = append(logSinks, logBatcher)
			slog.Info("clickhouse log batcher started",
				"log_max_size", 2000, "log_max_interval", "1s",
				"log_buffer_max_rows", logBatcher.MaxBuffered(),
			)
		}
	} else {
		slog.Warn("FLOWSCOPE_CLICKHOUSE_DSN not set — running without persistence (ring only)")
	}

	flowEmitter := record.NewEmitter(ring, flowSinks...)
	counterEmitter := record.NewCounterEmitter(counterSinks...)
	// Without ClickHouse there are no log sinks: messages are parsed
	// and counted, then let go.
	logEmitter := syslogx.NewEmitter(logSinks...)
	templateCache := netflow.NewTemplateCache()
	// Shared by the netflow and ipfix listeners, like the template
	// cache, and per replica for the same reason (an exporter stays on
	// one replica).
	cumulative := netflow.NewCumulativeTracker(netflow.CumulativeOptions{
		MaxEntries: cumulativeMax,
		Period:     cumulativePeriod,
		MinBytes:   uint64(cumulativeMinBytes),
	})
	tracker := seqtrack.New()

	// Exporter allowlist gate. Defaults to accept-all so we never
	// drop traffic in standalone (no-ClickHouse) mode and so the
	// gate is permissive during the priming round-trip. The
	// refresher goroutine flips it to deny-by-default once the first
	// non-empty allowlist load completes.
	gate := newAllowlistGate()
	if chConn != nil {
		settingsStore := settings.New(chConn, nil)
		gate.listIgnored = func(ctx context.Context) ([]netip.Addr, error) {
			return store.IgnoredExporters(ctx, chConn)
		}
		go gate.runRefresher(ctx, settingsStore.Allowlist, allowlistRefreshInterval)
	} else {
		slog.Info("allowlist: ClickHouse disabled — gate stays permissive (accept-all)")
	}

	udpStats := newUDPListenerStats()
	var wg sync.WaitGroup
	// startListener binds addr and serves it until ctx ends. Any other
	// way out — a bind failure, a read error — is fatal for the process.
	startListener := func(name, addr string, serve func(context.Context, *net.UDPConn) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := serveUDP(ctx, name, addr, rcvBuf, udpStats, serve)
			if err == nil && ctx.Err() == nil {
				err = errors.New("listener stopped unexpectedly")
			}
			if err != nil {
				fail(name+" listener", err)
			}
		}()
	}
	netflowServe := func(name string) func(context.Context, *net.UDPConn) error {
		return func(ctx context.Context, conn *net.UDPConn) error {
			return serveNetFlow(ctx, name, conn, flowEmitter, templateCache, cumulative, tracker, gate)
		}
	}
	startListener("netflow", netflowAddr, netflowServe("netflow"))
	if ipfixAddr != listenerOff {
		startListener("ipfix", ipfixAddr, netflowServe("ipfix"))
	}
	startListener("sflow", sflowAddr, func(ctx context.Context, conn *net.UDPConn) error {
		return serveSFlow(ctx, conn, flowEmitter, counterEmitter, tracker, gate)
	})
	if syslogAddr != listenerOff {
		// Started like the flow listeners, so it gets the same receive
		// buffer, the same kernel-drop sampling and the same rule that
		// a dead listener stops the process.
		startListener("syslog", syslogAddr, func(ctx context.Context, conn *net.UDPConn) error {
			return serveSyslog(ctx, conn, logEmitter, gate, newSyslogLimiter(syslogRate))
		})
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := obs.ServeMetrics(ctx, metricsAddr); err != nil {
			fail("metrics server", err)
		}
	}()
	if ringAddr != listenerOff {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := serveRing(ctx, ringAddr, ring); err != nil {
				fail("ring server", err)
			}
		}()
	}
	go ringSizeReporter(ctx, ring)
	go udpStats.run(ctx, udpStatsInterval)
	if chConn != nil {
		go runExporterHealthFlusher(ctx, chConn, tracker)
	}

	slog.Info("flowscope ingest started",
		"netflow", netflowAddr,
		"ipfix", ipfixAddr,
		"sflow", sflowAddr,
		"syslog", syslogAddr,
		"syslog_rate_per_sender", syslogRate,
		"metrics", metricsAddr,
		"ring", ringAddr,
		"udp_rcvbuf_bytes", rcvBuf,
		"ring_capacity", ringCapacity,
		"clickhouse", chDSN != "",
		"netflow_cumulative_max_entries", cumulativeMax,
		"netflow_cumulative_period", cumulativePeriod.String(),
		"netflow_cumulative_min_bytes", cumulativeMinBytes,
	)
	<-ctx.Done()
	slog.Info("shutting down")

	wg.Wait()
	// Write what the batchers still hold. They close in parallel under
	// one deadline, which keeps shutdown inside the 10s a container
	// runtime gives a stopping process by default. Past the deadline a
	// batcher aborts its write and counts the rows as dropped, rather
	// than being killed mid-write with them unaccounted for.
	closeCtx, cancelClose := context.WithTimeout(context.Background(), batcherCloseTimeout)
	defer cancelClose()
	var closing sync.WaitGroup
	if flowBatcher != nil {
		closing.Add(1)
		go func() {
			defer closing.Done()
			if err := flowBatcher.Close(closeCtx); err != nil {
				slog.Warn("flow batcher close", "err", err)
			}
		}()
	}
	if counterBatcher != nil {
		closing.Add(1)
		go func() {
			defer closing.Done()
			if err := counterBatcher.Close(closeCtx); err != nil {
				slog.Warn("counter batcher close", "err", err)
			}
		}()
	}
	if logBatcher != nil {
		closing.Add(1)
		go func() {
			defer closing.Done()
			if err := logBatcher.Close(closeCtx); err != nil {
				slog.Warn("log batcher close", "err", err)
			}
		}()
	}
	closing.Wait()
	fatalMu.Lock()
	defer fatalMu.Unlock()
	return fatalErr
}

// serveUDP binds one UDP listener, sizes its receive buffer, registers
// it for kernel drop sampling and runs serve on it. flowscope_listener_up
// is 1 for exactly as long as serve runs.
func serveUDP(ctx context.Context, name, addr string, rcvBuf int, stats *udpListenerStats, serve func(context.Context, *net.UDPConn) error) error {
	conn, err := openUDP(ctx, addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	sizeRcvBuf(name, conn, rcvBuf)
	stats.track(name, conn)
	up := obs.ListenerUp.WithLabelValues(name)
	up.Set(1)
	defer up.Set(0)
	slog.Info("udp listener bound", "listener", name, "addr", conn.LocalAddr().String())
	return serve(ctx, conn)
}

// serveNetFlow reads a NetFlow / IPFIX socket. Dispatches by version
// word: 5 → fixed v5 parser, 9 / 10 → template-driven v9 / IPFIX parser
// sharing the supplied TemplateCache. name labels the socket's metrics
// ("netflow" or "ipfix"; both accept every version).
//
// gate enforces the exporter_allowlist BEFORE parse. Drops increment
// flowscope_ingest_dropped_unauthorized_total inside Allow.
func serveNetFlow(ctx context.Context, name string, conn *net.UDPConn, emitter *record.Emitter, cache *netflow.TemplateCache, cumulative *netflow.CumulativeTracker, tracker *seqtrack.Tracker, gate *allowlistGate) error {
	received := obs.UDPPacketsReceived.WithLabelValues(name)
	buf := make([]byte, 65535)
	scratch := make([]record.Flow, 0, 32)

	for {
		n, src, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("read udp: %w", err)
		}
		received.Inc()
		if n < 4 {
			obs.ParseErrorsTotal.WithLabelValues("netflow", "short_packet").Inc()
			continue
		}
		exporter := src.Addr().Unmap()
		// Allowlist gate: drop unauthorized sources before paying
		// the parse cost. Empty allowlist = accept-all.
		if !gate.Allow(exporter) {
			continue
		}
		version := binary.BigEndian.Uint16(buf[0:2])
		scratch = scratch[:0]
		var protocol string
		// decoded: data records read from a v9 / IPFIX datagram, which
		// can be more than len(scratch) when the running-total converter
		// held some back (nothing new since the last update).
		var decoded int
		switch version {
		case 5:
			protocol = "netflow.v5"
			scratch, err = netflow.ParseV5(buf[:n], exporter, scratch)
		case 9:
			protocol = "netflow.v9"
			if seq, ok := netflow.ReadV9Sequence(buf[:n]); ok {
				tracker.Note(exporter, seqtrack.SourceNetFlowV9, seq)
			}
			scratch, _, err = netflow.ParseV9OrIPFIX(cache, cumulative, buf[:n], exporter, scratch)
		case 10:
			protocol = "ipfix"
			scratch, decoded, err = netflow.ParseV9OrIPFIX(cache, cumulative, buf[:n], exporter, scratch)
			// IPFIX seq increments by record count, not per
			// datagram (RFC 7011 §3.1). Call after parsing so we
			// have the record count for an accurate expected-increment:
			// decoded, not len(scratch), which leaves out records the
			// running-total converter held back.
			// Skipped on parse failure — losing the seq for one bad
			// datagram is acceptable; the parse error counter
			// already records the failure.
			if err == nil {
				if seq, ok := netflow.ReadIPFIXSequence(buf[:n]); ok {
					tracker.NoteRecords(exporter, seqtrack.SourceIPFIX, seq, uint32(decoded))
				}
			}
		default:
			obs.ParseErrorsTotal.WithLabelValues("netflow", "unknown_version").Inc()
			slog.Debug("unhandled netflow version", "version", version, "src", src)
			continue
		}
		if err != nil {
			obs.ParseErrorsTotal.WithLabelValues(protocol, parseErrReason(err)).Inc()
			slog.Debug("netflow parse error", "version", version, "err", err, "src", src)
			continue
		}
		obs.ParseRecordsTotal.WithLabelValues(protocol, "flow").Add(float64(len(scratch)))
		for _, f := range scratch {
			if err := emitter.Emit(ctx, f); err != nil {
				obs.EmitErrorsTotal.WithLabelValues("flow").Inc()
				slog.Warn("emit failed", "err", err)
			}
		}
	}
}

// serveSFlow reads the sFlow v5 socket. Each datagram can contain both
// flow_samples and counters_samples; the parser produces both in one
// call and the listener routes each through its emitter.
//
// gate enforces the exporter_allowlist BEFORE parse. We gate on the
// UDP source address (not the post-parse sFlow agent_address) so the
// drop happens before we touch the payload — agent_address is
// declared inside the datagram itself and could be spoofed
// independent of the underlying source.
func serveSFlow(ctx context.Context, conn *net.UDPConn, flowEmitter *record.Emitter, counterEmitter *record.CounterEmitter, tracker *seqtrack.Tracker, gate *allowlistGate) error {
	received := obs.UDPPacketsReceived.WithLabelValues("sflow")
	buf := make([]byte, 65535)
	flowScratch := make([]record.Flow, 0, 32)
	counterScratch := make([]record.CounterSample, 0, 8)

	for {
		n, src, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("read udp: %w", err)
		}
		received.Inc()
		if n < 28 {
			obs.ParseErrorsTotal.WithLabelValues("sflow.v5", "short_packet").Inc()
			continue
		}
		fallback := src.Addr().Unmap()
		// Allowlist gate: drop unauthorized sources before parse.
		// Empty allowlist = accept-all. We deliberately gate on the
		// UDP source rather than the parsed sFlow agent_address —
		// see the function comment for why.
		if !gate.Allow(fallback) {
			continue
		}
		// Note datagram seq before parse; agent_address override (per
		// VISION.md §4.1) means the post-parse exporter may differ from
		// the UDP source. Use the UDP source for tracking — parsing-time
		// agent address is best-effort and may be 0.0.0.0.
		if seq, ok := sflow.ReadSequence(buf[:n]); ok {
			tracker.Note(fallback, seqtrack.SourceSFlow, seq)
		}
		flowScratch = flowScratch[:0]
		counterScratch = counterScratch[:0]
		flowScratch, counterScratch, err = sflow.Parse(buf[:n], fallback, flowScratch, counterScratch)
		if err != nil {
			obs.ParseErrorsTotal.WithLabelValues("sflow.v5", parseErrReason(err)).Inc()
			slog.Debug("sflow parse error", "err", err, "src", src)
			continue
		}
		// The records carry the sFlow agent address, which is what an
		// operator ignores. When it differs from the UDP source the gate
		// above did not see it, so ask again now that it is known.
		agent := fallback
		if len(flowScratch) > 0 {
			agent = flowScratch[0].Exporter
		} else if len(counterScratch) > 0 {
			agent = counterScratch[0].Exporter
		}
		if agent != fallback && !gate.AllowAgent(agent) {
			continue
		}
		if len(flowScratch) > 0 {
			obs.ParseRecordsTotal.WithLabelValues("sflow.v5", "flow").Add(float64(len(flowScratch)))
		}
		if len(counterScratch) > 0 {
			obs.ParseRecordsTotal.WithLabelValues("sflow.v5", "counter").Add(float64(len(counterScratch)))
		}
		for _, f := range flowScratch {
			if err := flowEmitter.Emit(ctx, f); err != nil {
				obs.EmitErrorsTotal.WithLabelValues("flow").Inc()
				slog.Warn("flow emit failed", "err", err)
			}
		}
		for _, c := range counterScratch {
			if err := counterEmitter.Emit(ctx, c); err != nil {
				obs.EmitErrorsTotal.WithLabelValues("counter").Inc()
				slog.Warn("counter emit failed", "err", err)
			}
		}
	}
}

// ringSizeReporter periodically samples the hot ring size and updates
// the obs.RingSize gauge. Ring.Push is on the hot path and shouldn't
// pay for a metrics call per record; sampling at 1 Hz is plenty for
// the dashboard.
func ringSizeReporter(ctx context.Context, ring *record.Ring) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			obs.RingSize.Set(float64(ring.Len()))
		}
	}
}

// runExporterHealthFlusher drains the seqtrack tracker every 10s
// and writes accumulated per-(exporter, source) datagram and gap
// counts to the exporter_health table. The api service queries
// this table to render the per-exporter accuracy panel on Overview.
//
// Skips writes when the snapshot is empty so silent exporters
// don't bloat the table.
func runExporterHealthFlusher(ctx context.Context, conn driver.Conn, tracker *seqtrack.Tracker) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			snapshots := tracker.Drain()
			if len(snapshots) == 0 {
				continue
			}
			writeExporterHealth(ctx, conn, snapshots)
		}
	}
}

// writeExporterHealth writes one drained set of snapshots. The tracker
// has already been drained, so a failed write loses those rows: they
// are counted with the other rows dropped on the way to ClickHouse and
// show on Overview. exporter_silent reads NetFlow/IPFIX liveness from
// this table (through exporter_last_seen), so lost rows can make a
// quiet exporter look silent.
func writeExporterHealth(ctx context.Context, conn driver.Conn, snapshots []seqtrack.Snapshot) {
	if err := flushExporterHealth(ctx, conn, snapshots); err != nil {
		obs.BatchRowsDropped.WithLabelValues("exporter_health", "flush_error").Add(float64(len(snapshots)))
		slog.Warn("exporter health flush failed", "err", err, "rows", len(snapshots))
	}
}

func flushExporterHealth(ctx context.Context, conn driver.Conn, snapshots []seqtrack.Snapshot) error {
	batch, err := conn.PrepareBatch(ctx, "INSERT INTO exporter_health (ts, exporter, source, datagrams, seq_gaps, last_seq)")
	if err != nil {
		return fmt.Errorf("prepare batch: %w", err)
	}
	now := time.Now().UTC()
	for _, s := range snapshots {
		exp := s.Exporter
		if !exp.Is6() {
			exp = netip.AddrFrom16(exp.As16())
		}
		if err := batch.Append(now, exp.As16(), s.Source, s.Datagrams, s.SeqGaps, s.LastSeq); err != nil {
			return fmt.Errorf("append: %w", err)
		}
	}
	return batch.Send()
}

// parseErrReason classifies parse errors into stable Prometheus label
// values. Unknown errors fall back to "other" so the cardinality stays
// bounded.
func parseErrReason(err error) string {
	switch {
	case errors.Is(err, netflow.ErrShortPacket), errors.Is(err, sflow.ErrShortPacket):
		return "short_packet"
	case errors.Is(err, netflow.ErrBadVersion), errors.Is(err, sflow.ErrBadVersion):
		return "bad_version"
	case errors.Is(err, netflow.ErrBadCount):
		return "bad_count"
	case errors.Is(err, netflow.ErrTruncated), errors.Is(err, sflow.ErrTruncated):
		return "truncated"
	case errors.Is(err, netflow.ErrV9BadHeader):
		return "bad_header"
	case errors.Is(err, netflow.ErrV9BadFlowsetLen):
		return "bad_flowset_len"
	case errors.Is(err, sflow.ErrAddressKind):
		return "bad_agent_addr"
	default:
		return "other"
	}
}

// openUDP resolves and binds a UDP listener that closes when ctx is
// cancelled.
func openUDP(ctx context.Context, addr string) (*net.UDPConn, error) {
	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", addr, err)
	}
	conn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", addr, err)
	}
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()
	return conn, nil
}

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// envInt reads a non-negative integer from key, returning def when the
// variable is unset or empty. A malformed value is an error rather than
// a silent fallback, so a typo can't quietly run with the default.
func envInt(key string, def int) (int, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s=%q: want a non-negative integer", key, v)
	}
	return n, nil
}

func parseLogLevel(s string) slog.Level {
	switch s {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// envDuration reads a positive Go duration (e.g. "15m") from key,
// returning def when the variable is unset or empty. A malformed or
// non-positive value is an error, like envInt.
func envDuration(key string, def time.Duration) (time.Duration, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s=%q: want a positive duration such as 15m", key, v)
	}
	return d, nil
}
