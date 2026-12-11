package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/record"
)

// CounterBatcher is the ClickHouse-bound implementation of
// record.CounterSink for the iface_counter_samples table. It mirrors
// FlowBatcher: flushes whenever the batch reaches MaxSize OR ages past
// MaxInterval.
//
// Counter samples arrive at much lower rates than flow samples
// (typically 1 row per interface per second), so default sizing is
// correspondingly lower than the flow batcher.
//
// Like FlowBatcher, Consume never waits on ClickHouse: the buffer is
// capped at MaxBuffered rows and a flush is bounded by FlushTimeout, with
// every dropped row counted in flowscope_batch_rows_dropped_total.
type CounterBatcher struct {
	conn         driver.Conn
	maxSize      int
	maxInterval  time.Duration
	maxBuffered  int           // 0 = uncapped (struct literals in tests)
	flushTimeout time.Duration // 0 = no timeout (struct literals in tests)
	stats        *batchStats   // nil = no metrics (struct literals in tests)

	mu      sync.Mutex
	buf     []record.CounterSample // guarded by mu
	flushCh chan struct{}

	// flushCtx / abort: see FlowBatcher. Close cancels flushCtx once its
	// deadline has passed so a hung write's rows are counted, not lost.
	flushCtx context.Context
	abort    context.CancelFunc

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

// CounterBatcherOptions configures a CounterBatcher.
type CounterBatcherOptions struct {
	// MaxSize is the row-count flush threshold. Default: 500.
	MaxSize int
	// MaxInterval is the time-based flush ceiling. Default: 1s.
	MaxInterval time.Duration
	// MaxBuffered caps the rows held in memory while flushes are slow
	// or failing; samples arriving at the cap are dropped and counted.
	// Raised to MaxSize if smaller. Default: 50 × MaxSize.
	MaxBuffered int
	// FlushTimeout bounds one flush; a flush that runs longer is
	// abandoned and its rows counted as dropped. Default: 30s.
	FlushTimeout time.Duration
}

// NewCounterBatcher constructs and starts a CounterBatcher. The
// returned batcher's flush goroutine runs until Close.
func NewCounterBatcher(conn driver.Conn, opts CounterBatcherOptions) *CounterBatcher {
	if opts.MaxSize <= 0 {
		opts.MaxSize = 500
	}
	if opts.MaxInterval <= 0 {
		opts.MaxInterval = time.Second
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
	b := &CounterBatcher{
		conn:         conn,
		maxSize:      opts.MaxSize,
		maxInterval:  opts.MaxInterval,
		maxBuffered:  opts.MaxBuffered,
		flushTimeout: opts.FlushTimeout,
		stats:        newBatchStats("iface_counter_samples"),
		buf:          make([]record.CounterSample, 0, opts.MaxSize),
		flushCh:      make(chan struct{}, 1),
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
	}
	b.flushCtx, b.abort = context.WithCancel(context.Background())
	go b.run()
	return b
}

// Consume implements record.CounterSink. Buffers the sample and signals
// the flusher once a full batch is waiting. At the MaxBuffered cap the
// sample is dropped and counted; Consume still returns nil (see
// FlowBatcher.Consume).
func (b *CounterBatcher) Consume(ctx context.Context, c record.CounterSample) error {
	b.mu.Lock()
	if b.maxBuffered > 0 && len(b.buf) >= b.maxBuffered {
		b.mu.Unlock()
		b.stats.dropFull()
		return nil
	}
	b.buf = append(b.buf, c)
	n := len(b.buf)
	b.stats.setBuffered(n)
	b.mu.Unlock()
	if n >= b.maxSize {
		select {
		case b.flushCh <- struct{}{}:
		default:
		}
	}
	return nil
}

// Close stops the flush loop and writes any pending samples before
// returning. If ctx expires first, the write in progress and the final
// flush are aborted and their rows counted as dropped (see
// FlowBatcher.Close). Safe to call multiple times.
func (b *CounterBatcher) Close(ctx context.Context) error {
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

func (b *CounterBatcher) run() {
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

// flush writes the current buffer to ClickHouse, bounded by
// flushTimeout. A failed batch is counted as dropped and not retried
// (see FlowBatcher.flush).
func (b *CounterBatcher) flush(ctx context.Context) error {
	b.mu.Lock()
	if len(b.buf) == 0 {
		b.mu.Unlock()
		return nil
	}
	batch := b.buf
	b.buf = make([]record.CounterSample, 0, b.maxSize)
	b.stats.setBuffered(0)
	b.mu.Unlock()

	if b.flushTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, b.flushTimeout)
		defer cancel()
	}
	start := time.Now()
	err := b.write(ctx, batch)
	obs.BatchFlushDuration.WithLabelValues("iface_counter_samples").Observe(time.Since(start).Seconds())
	if err != nil {
		obs.BatchFlushesTotal.WithLabelValues("iface_counter_samples", "error").Inc()
		b.stats.flushFailed(len(batch), err)
		return err
	}
	obs.BatchFlushesTotal.WithLabelValues("iface_counter_samples", "ok").Inc()
	obs.BatchRowsTotal.WithLabelValues("iface_counter_samples").Add(float64(len(batch)))
	return nil
}

func (b *CounterBatcher) write(ctx context.Context, batch []record.CounterSample) error {
	if b.conn == nil {
		return errors.New("store: nil ClickHouse connection")
	}
	chBatch, err := b.conn.PrepareBatch(ctx, "INSERT INTO iface_counter_samples")
	if err != nil {
		return fmt.Errorf("store: prepare counter batch: %w", err)
	}
	for _, c := range batch {
		if err := chBatch.Append(
			c.Observed,
			toIPv6(c.Exporter),
			c.IfIndex,
			c.InOctets,
			c.OutOctets,
			c.InPackets,
			c.OutPackets,
			c.InErrors,
			c.OutErrors,
			c.InDiscards,
			c.OutDiscards,
		); err != nil {
			return fmt.Errorf("store: append counter row: %w", err)
		}
	}
	if err := chBatch.Send(); err != nil {
		return fmt.Errorf("store: send counter batch: %w", err)
	}
	return nil
}
