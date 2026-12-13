package store

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/record"
)

// FlowBatcher is the ClickHouse-bound implementation of record.Sink for
// the `flows` table. It accumulates rows in memory and flushes whenever
// the batch reaches MaxSize OR ages past MaxInterval, whichever first.
//
// Consume never waits on ClickHouse: a slow listener would only move
// the loss into the kernel socket buffer and stall the live ring too.
// Instead the buffer is capped at MaxBuffered rows. When ClickHouse
// cannot keep up, records beyond the cap are dropped and counted in
// flowscope_batch_rows_dropped_total{reason="buffer_full"}, and a flush
// that fails or exceeds FlushTimeout drops its batch under
// reason="flush_error". Memory stays bounded and no loss is silent.
type FlowBatcher struct {
	conn         driver.Conn
	maxSize      int
	maxInterval  time.Duration
	maxBuffered  int           // 0 = uncapped (struct literals in tests)
	flushTimeout time.Duration // 0 = no timeout (struct literals in tests)
	stats        *batchStats   // nil = no metrics (struct literals in tests)

	mu      sync.Mutex
	buf     []record.Flow // guarded by mu
	flushCh chan struct{}

	// flushCtx parents every flush the run loop makes; abort cancels it.
	// Close aborts once its own deadline has passed, so a write stuck on
	// an unresponsive ClickHouse fails at once and its rows are counted
	// as dropped, instead of the process exiting mid-write with them
	// unaccounted for. nil in struct literals (tests): flushes then use
	// context.Background().
	flushCtx context.Context
	abort    context.CancelFunc

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

// FlowBatcherOptions configures a FlowBatcher.
type FlowBatcherOptions struct {
	// MaxSize is the row-count threshold that triggers a flush.
	// Sensible values: 1000–10000. Default: 5000.
	MaxSize int
	// MaxInterval is the time-based flush ceiling. Default: 200ms.
	MaxInterval time.Duration
	// MaxBuffered caps the rows held in memory while flushes are slow
	// or failing; records arriving at the cap are dropped and counted.
	// Raised to MaxSize if smaller. Default: 50 × MaxSize.
	MaxBuffered int
	// FlushTimeout bounds one flush (prepare + append + send); a flush
	// that runs longer is abandoned and its rows counted as dropped.
	// Default: 30s.
	FlushTimeout time.Duration
}

// NewFlowBatcher constructs and starts a FlowBatcher. The returned
// batcher's Run goroutine flushes until Close is called.
func NewFlowBatcher(conn driver.Conn, opts FlowBatcherOptions) *FlowBatcher {
	if opts.MaxSize <= 0 {
		opts.MaxSize = 5000
	}
	if opts.MaxInterval <= 0 {
		opts.MaxInterval = 200 * time.Millisecond
	}
	if opts.MaxBuffered <= 0 {
		opts.MaxBuffered = defaultBufferedFlushes * opts.MaxSize
	}
	if opts.MaxBuffered < opts.MaxSize {
		opts.MaxBuffered = opts.MaxSize
	}
	if opts.FlushTimeout <= 0 {
		opts.FlushTimeout = defaultFlushTimeout
	}
	b := &FlowBatcher{
		conn:         conn,
		maxSize:      opts.MaxSize,
		maxInterval:  opts.MaxInterval,
		maxBuffered:  opts.MaxBuffered,
		flushTimeout: opts.FlushTimeout,
		stats:        newBatchStats("flows"),
		buf:          make([]record.Flow, 0, opts.MaxSize),
		flushCh:      make(chan struct{}, 1),
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
	}
	b.flushCtx, b.abort = context.WithCancel(context.Background())
	go b.run()
	return b
}

// Consume implements record.Sink. It buffers the flow and signals the
// flusher once a full batch is waiting. At the MaxBuffered cap the flow
// is dropped and counted instead; Consume still returns nil because the
// drop is already accounted for and an error would only make every
// listener log one warning per record.
func (b *FlowBatcher) Consume(ctx context.Context, f record.Flow) error {
	b.mu.Lock()
	if b.maxBuffered > 0 && len(b.buf) >= b.maxBuffered {
		b.mu.Unlock()
		b.stats.dropFull()
		return nil
	}
	b.buf = append(b.buf, f)
	n := len(b.buf)
	b.stats.setBuffered(n)
	b.mu.Unlock()

	if n >= b.maxSize {
		select {
		case b.flushCh <- struct{}{}:
		default:
			// already pending; flusher will drain
		}
	}
	return nil
}

// MaxBuffered returns the row cap beyond which Consume drops records.
func (b *FlowBatcher) MaxBuffered() int { return b.maxBuffered }

// Close stops the flush loop and writes any pending records before
// returning. If ctx expires first, Close aborts the write in progress
// and the final flush: their rows are counted as dropped and the
// shutdown summary is logged before Close returns ctx's error. It is
// safe to call multiple times.
func (b *FlowBatcher) Close(ctx context.Context) error {
	b.stopOnce.Do(func() { close(b.stop) })
	select {
	case <-b.done:
		return nil
	case <-ctx.Done():
	}
	if b.abort != nil {
		b.abort()
	}
	select {
	case <-b.done:
	case <-time.After(closeAbortGrace):
	}
	return ctx.Err()
}

func (b *FlowBatcher) run() {
	defer close(b.done)
	ctx := b.flushCtx
	if ctx == nil {
		ctx = context.Background()
	}
	ticker := time.NewTicker(b.maxInterval)
	defer ticker.Stop()

	for {
		select {
		case <-b.stop:
			_ = b.flush(ctx)
			b.stats.report(time.Now(), true)
			return
		case <-ticker.C:
			_ = b.flush(ctx)
		case <-b.flushCh:
			_ = b.flush(ctx)
		}
		b.stats.report(time.Now(), false)
	}
}

// flush writes the current buffer to ClickHouse. It atomically swaps
// the buffer for a fresh one before doing IO, so Consume callers never
// wait on the network. The write is bounded by flushTimeout; a failed or
// timed-out batch is counted as dropped and not retried (a retry could
// double-write an insert that committed before the error surfaced).
func (b *FlowBatcher) flush(ctx context.Context) error {
	b.mu.Lock()
	if len(b.buf) == 0 {
		b.mu.Unlock()
		return nil
	}
	batch := b.buf
	b.buf = make([]record.Flow, 0, b.maxSize)
	b.stats.setBuffered(0)
	b.mu.Unlock()

	if b.flushTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, b.flushTimeout)
		defer cancel()
	}
	start := time.Now()
	err := b.write(ctx, batch)
	obs.BatchFlushDuration.WithLabelValues("flows").Observe(time.Since(start).Seconds())
	if err != nil {
		obs.BatchFlushesTotal.WithLabelValues("flows", "error").Inc()
		b.stats.flushFailed(len(batch), err)
		return err
	}
	obs.BatchFlushesTotal.WithLabelValues("flows", "ok").Inc()
	obs.BatchRowsTotal.WithLabelValues("flows").Add(float64(len(batch)))
	return nil
}

func (b *FlowBatcher) write(ctx context.Context, batch []record.Flow) error {
	if b.conn == nil {
		return errors.New("store: nil ClickHouse connection")
	}
	chBatch, err := b.conn.PrepareBatch(ctx, `INSERT INTO flows (
        observed, exporter, src_addr, dst_addr,
        src_port, dst_port, proto, bytes, packets,
        input_ifindex, output_ifindex, vlan_id, tos, tcp_flags, source,
        src_as, dst_as, sampling_rate
    )`)
	if err != nil {
		return fmt.Errorf("store: prepare batch: %w", err)
	}
	for _, f := range batch {
		if err := chBatch.Append(
			f.Observed,
			toIPv6(f.Exporter),
			toIPv6(f.SrcAddr),
			toIPv6(f.DstAddr),
			f.SrcPort,
			f.DstPort,
			f.Proto,
			f.Bytes,
			f.Packets,
			f.InputIfIndex,
			f.OutputIfIndex,
			f.VlanID,
			f.Tos,
			f.TCPFlags,
			f.Source.String(),
			f.SrcAS,
			f.DstAS,
			f.SamplingRate,
		); err != nil {
			return fmt.Errorf("store: append row: %w", err)
		}
	}
	if err := chBatch.Send(); err != nil {
		return fmt.Errorf("store: send batch: %w", err)
	}
	return nil
}

// toIPv6 returns a 16-byte big-endian net.IP suitable for the
// ClickHouse IPv6 column type. IPv4 inputs are mapped via the
// 4-in-6 form so the schema can hold both families uniformly.
func toIPv6(addr netip.Addr) net.IP {
	a := addr.As16()
	return a[:]
}
