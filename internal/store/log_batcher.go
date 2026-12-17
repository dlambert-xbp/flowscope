package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/syslogx"
)

// deviceLogsTable is the table LogBatcher writes and the label its
// metrics carry.
const deviceLogsTable = "device_logs"

// LogBatcher is the ClickHouse-bound implementation of syslogx.Sink
// for the device_logs table. It is CounterBatcher for log messages:
// it flushes whenever the batch reaches MaxSize or ages past
// MaxInterval.
//
// Like the flow and counter batchers, Consume never waits on
// ClickHouse: the buffer is capped at MaxBuffered rows and a flush is
// bounded by FlushTimeout, with every dropped row counted in
// flowscope_batch_rows_dropped_total{table="device_logs"}.
type LogBatcher struct {
	conn         driver.Conn
	maxSize      int
	maxInterval  time.Duration
	maxBuffered  int           // 0 = uncapped (struct literals in tests)
	flushTimeout time.Duration // 0 = no timeout (struct literals in tests)
	stats        *batchStats   // nil = no metrics (struct literals in tests)

	mu      sync.Mutex
	buf     []syslogx.Message // guarded by mu
	flushCh chan struct{}

	// flushCtx / abort: see FlowBatcher. Close cancels flushCtx once its
	// deadline has passed so a hung write's rows are counted, not lost.
	flushCtx context.Context
	abort    context.CancelFunc

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

// Default sizing of a LogBatcher.
const (
	defaultLogBatchSize = 2000
	// defaultLogBuffered is deliberately not the 50 x MaxSize the other
	// batchers default to. A log row can carry 2 KiB of text where a
	// flow row is a few dozen bytes, so 100 000 buffered rows could be
	// 200 MB. 20 000 rows is at most about 40 MB, and at the per-sender
	// rate limit still rides out several seconds of a slow ClickHouse.
	defaultLogBuffered = 20000
)

// LogBatcherOptions configures a LogBatcher.
type LogBatcherOptions struct {
	// MaxSize is the row-count flush threshold. Default: 2000.
	MaxSize int
	// MaxInterval is the time-based flush ceiling. Default: 1s.
	MaxInterval time.Duration
	// MaxBuffered caps the rows held in memory while flushes are slow
	// or failing; messages arriving at the cap are dropped and counted.
	// Raised to MaxSize if smaller. Default: 20 000 (see
	// defaultLogBuffered for why it is not 50 x MaxSize).
	MaxBuffered int
	// FlushTimeout bounds one flush; a flush that runs longer is
	// abandoned and its rows counted as dropped. Default: 30s.
	FlushTimeout time.Duration
}

// NewLogBatcher constructs and starts a LogBatcher. The returned
// batcher's flush goroutine runs until Close.
func NewLogBatcher(conn driver.Conn, opts LogBatcherOptions) *LogBatcher {
	if opts.MaxSize <= 0 {
		opts.MaxSize = defaultLogBatchSize
	}
	if opts.MaxInterval <= 0 {
		opts.MaxInterval = time.Second
	}
	if opts.MaxBuffered <= 0 {
		opts.MaxBuffered = defaultLogBuffered
	}
	if opts.MaxBuffered < opts.MaxSize {
		opts.MaxBuffered = opts.MaxSize
	}
	if opts.FlushTimeout <= 0 {
		opts.FlushTimeout = defaultFlushTimeout
	}
	b := &LogBatcher{
		conn:         conn,
		maxSize:      opts.MaxSize,
		maxInterval:  opts.MaxInterval,
		maxBuffered:  opts.MaxBuffered,
		flushTimeout: opts.FlushTimeout,
		stats:        newBatchStats(deviceLogsTable),
		buf:          make([]syslogx.Message, 0, opts.MaxSize),
		flushCh:      make(chan struct{}, 1),
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
	}
	b.flushCtx, b.abort = context.WithCancel(context.Background())
	go b.run()
	return b
}

// MaxBuffered returns the row cap in effect, for the startup log line.
func (b *LogBatcher) MaxBuffered() int { return b.maxBuffered }

// Consume implements syslogx.Sink. Buffers the message and signals the
// flusher once a full batch is waiting. At the MaxBuffered cap the
// message is dropped and counted; Consume still returns nil (see
// FlowBatcher.Consume).
func (b *LogBatcher) Consume(ctx context.Context, m syslogx.Message) error {
	b.mu.Lock()
	if b.maxBuffered > 0 && len(b.buf) >= b.maxBuffered {
		b.mu.Unlock()
		b.stats.dropFull()
		return nil
	}
	b.buf = append(b.buf, m)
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

// Close stops the flush loop and writes any pending messages before
// returning. If ctx expires first, the write in progress and the final
// flush are aborted and their rows counted as dropped (see
// FlowBatcher.Close). Safe to call multiple times.
func (b *LogBatcher) Close(ctx context.Context) error {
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

func (b *LogBatcher) run() {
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
func (b *LogBatcher) flush(ctx context.Context) error {
	b.mu.Lock()
	if len(b.buf) == 0 {
		b.mu.Unlock()
		return nil
	}
	batch := b.buf
	b.buf = make([]syslogx.Message, 0, b.maxSize)
	b.stats.setBuffered(0)
	b.mu.Unlock()

	if b.flushTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, b.flushTimeout)
		defer cancel()
	}
	start := time.Now()
	err := b.write(ctx, batch)
	obs.BatchFlushDuration.WithLabelValues(deviceLogsTable).Observe(time.Since(start).Seconds())
	if err != nil {
		obs.BatchFlushesTotal.WithLabelValues(deviceLogsTable, "error").Inc()
		b.stats.flushFailed(len(batch), err)
		return err
	}
	obs.BatchFlushesTotal.WithLabelValues(deviceLogsTable, "ok").Inc()
	obs.BatchRowsTotal.WithLabelValues(deviceLogsTable).Add(float64(len(batch)))
	return nil
}

// write inserts one batch. The columns are named so the insert does
// not depend on the table's column order.
func (b *LogBatcher) write(ctx context.Context, batch []syslogx.Message) error {
	if b.conn == nil {
		return errors.New("store: nil ClickHouse connection")
	}
	chBatch, err := b.conn.PrepareBatch(ctx, `INSERT INTO device_logs
(received_at, exporter, seq, facility, severity, hostname, app, procid, msgid, message, device_ts, truncated, format)`)
	if err != nil {
		return fmt.Errorf("store: prepare log batch: %w", err)
	}
	for _, m := range batch {
		// device_ts is Nullable: a message with no readable stamp of
		// its own stores NULL, not the epoch.
		var deviceTS *time.Time
		if !m.DeviceTime.IsZero() {
			t := m.DeviceTime.UTC()
			deviceTS = &t
		}
		var truncated uint8
		if m.Truncated {
			truncated = 1
		}
		if err := chBatch.Append(
			m.ReceivedAt.UTC(),
			toIPv6(m.Exporter),
			m.Seq,
			m.Facility,
			m.Severity,
			m.Hostname,
			m.App,
			m.ProcID,
			m.MsgID,
			m.Text,
			deviceTS,
			truncated,
			m.Format,
		); err != nil {
			return fmt.Errorf("store: append log row: %w", err)
		}
	}
	if err := chBatch.Send(); err != nil {
		return fmt.Errorf("store: send log batch: %w", err)
	}
	return nil
}
