package store

import (
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

// Defaults shared by FlowBatcher and CounterBatcher.
const (
	// defaultFlushTimeout bounds one flush (prepare + append + send).
	// Healthy flushes take tens of milliseconds; one that runs this long
	// means ClickHouse is hung, and holding the batch any longer only
	// grows memory. clickhouse-go closes the connection when the context
	// expires mid-Send, so the timeout really does end the flush.
	defaultFlushTimeout = 30 * time.Second

	// defaultBufferedFlushes sets the default memory cap of a batcher as
	// a multiple of its MaxSize.
	defaultBufferedFlushes = 50

	// dropLogEvery rate-limits the "rows dropped" warning so an outage
	// logs a summary every few seconds rather than a line per flush.
	dropLogEvery = 10 * time.Second

	// closeAbortGrace is how long Close waits, after its own deadline
	// has passed and it has aborted the flush in progress, for the run
	// loop to count the rows it could not write and log the summary.
	// Aborting is immediate (the write's context is cancelled), so this
	// is only a backstop.
	closeAbortGrace = time.Second
)

// batchStats holds one batcher's metric handles and its drop-report
// state. Metric handles are resolved once so the per-record Consume path
// doesn't pay for a label lookup. A nil *batchStats (a batcher built as a
// struct literal in tests) records nothing.
//
// Concurrency: fullDrops is atomic because Consume runs on every
// listener goroutine. lastLog, failedRows, failedFlushes and lastErr are
// touched only by the batcher's run goroutine (the sole caller of flush
// and report), so they need no lock.
type batchStats struct {
	table        string
	buffered     prometheus.Gauge
	droppedFull  prometheus.Counter
	droppedFlush prometheus.Counter

	fullDrops atomic.Int64 // buffer_full drops not yet reported in a log line

	lastLog       time.Time
	failedRows    int
	failedFlushes int
	lastErr       error
}

func newBatchStats(table string) *batchStats {
	return &batchStats{
		table:        table,
		buffered:     obs.BatchBufferedRows.WithLabelValues(table),
		droppedFull:  obs.BatchRowsDropped.WithLabelValues(table, "buffer_full"),
		droppedFlush: obs.BatchRowsDropped.WithLabelValues(table, "flush_error"),
	}
}

// setBuffered records the current buffer depth. Callers hold the
// batcher's mu so successive values land in order.
func (s *batchStats) setBuffered(n int) {
	if s == nil {
		return
	}
	s.buffered.Set(float64(n))
}

// dropFull counts one record refused because the buffer is at its cap.
func (s *batchStats) dropFull() {
	if s == nil {
		return
	}
	s.droppedFull.Inc()
	s.fullDrops.Add(1)
}

// flushFailed counts every row of a failed batch as dropped. Run
// goroutine only.
func (s *batchStats) flushFailed(rows int, err error) {
	if s == nil {
		return
	}
	s.droppedFlush.Add(float64(rows))
	s.failedRows += rows
	s.failedFlushes++
	s.lastErr = err
}

// report logs one warning summarising the rows dropped since the last
// warning, at most once per dropLogEvery unless force is set (shutdown).
// The batcher's run goroutine calls it on every loop iteration, so drops
// are reported within one interval even after they stop. Run goroutine
// only.
func (s *batchStats) report(now time.Time, force bool) {
	if s == nil || (!force && now.Sub(s.lastLog) < dropLogEvery) {
		return
	}
	full := s.fullDrops.Swap(0)
	if full == 0 && s.failedRows == 0 {
		return
	}
	attrs := []any{
		"table", s.table,
		"buffer_full_rows", full,
		"flush_error_rows", s.failedRows,
		"failed_flushes", s.failedFlushes,
	}
	if s.lastErr != nil {
		attrs = append(attrs, "last_err", s.lastErr.Error())
	}
	slog.Warn("clickhouse batcher dropped rows", attrs...)
	s.lastLog = now
	s.failedRows = 0
	s.failedFlushes = 0
	s.lastErr = nil
}
