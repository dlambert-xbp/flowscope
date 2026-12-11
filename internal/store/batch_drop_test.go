package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/dlambert-xbp/flowscope/internal/record"
)

// Drop accounting: every row that cannot reach ClickHouse must land in
// flowscope_batch_rows_dropped_total. Each test uses its own table label
// so the process-global counters don't bleed between tests.

// failConn fails PrepareBatch immediately. Only PrepareBatch is called by
// the batchers' write path; the embedded nil interface panics on anything
// else, which would flag an unexpected call.
type failConn struct{ driver.Conn }

func (failConn) PrepareBatch(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
	return nil, errors.New("connection refused")
}

// hangConn blocks PrepareBatch until the flush context expires, like a
// ClickHouse that accepted the connection and then stopped responding.
type hangConn struct{ driver.Conn }

func (hangConn) PrepareBatch(ctx context.Context, _ string, _ ...driver.PrepareBatchOption) (driver.Batch, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func gaugeValue(t *testing.T, g prometheus.Gauge) float64 {
	t.Helper()
	var m dto.Metric
	if err := g.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetGauge().GetValue()
}

func TestFlowBatcher_DropsAndCountsAtMaxBuffered(t *testing.T) {
	stats := newBatchStats("test_flows_cap")
	b := &FlowBatcher{
		maxSize:     2,
		maxInterval: time.Hour,
		maxBuffered: 3,
		stats:       stats,
		buf:         make([]record.Flow, 0),
		flushCh:     make(chan struct{}, 1),
	}
	for i := 0; i < 5; i++ {
		if err := b.Consume(context.Background(), record.Flow{Bytes: uint64(i)}); err != nil {
			t.Fatalf("Consume returned %v; drops must be counted, not returned", err)
		}
	}
	b.mu.Lock()
	n := len(b.buf)
	b.mu.Unlock()
	if n != 3 {
		t.Errorf("buffered = %d, want 3 (the cap)", n)
	}
	if got := counterValue(t, stats.droppedFull); got != 2 {
		t.Errorf("buffer_full drops = %v, want 2", got)
	}
	if got := gaugeValue(t, stats.buffered); got != 3 {
		t.Errorf("buffered gauge = %v, want 3", got)
	}
	if got := stats.fullDrops.Load(); got != 2 {
		t.Errorf("unreported drops = %d, want 2", got)
	}
	// The report drains the pending count so the next warning only
	// covers new drops.
	stats.report(time.Now(), true)
	if got := stats.fullDrops.Load(); got != 0 {
		t.Errorf("unreported drops after report = %d, want 0", got)
	}
}

func TestFlowBatcher_FlushErrorCountsEveryRow(t *testing.T) {
	stats := newBatchStats("test_flows_flush_err")
	b := &FlowBatcher{
		conn:         failConn{},
		maxSize:      100,
		maxInterval:  time.Hour,
		maxBuffered:  1000,
		flushTimeout: time.Second,
		stats:        stats,
		buf:          make([]record.Flow, 0),
		flushCh:      make(chan struct{}, 1),
	}
	for i := 0; i < 4; i++ {
		_ = b.Consume(context.Background(), record.Flow{})
	}
	if err := b.flush(context.Background()); err == nil {
		t.Fatal("flush succeeded against a failing connection")
	}
	if got := counterValue(t, stats.droppedFlush); got != 4 {
		t.Errorf("flush_error drops = %v, want 4", got)
	}
	if got := gaugeValue(t, stats.buffered); got != 0 {
		t.Errorf("buffered gauge after flush = %v, want 0", got)
	}
	if stats.failedRows != 4 || stats.failedFlushes != 1 || stats.lastErr == nil {
		t.Errorf("pending report = rows %d flushes %d err %v, want 4 / 1 / non-nil",
			stats.failedRows, stats.failedFlushes, stats.lastErr)
	}
	stats.report(time.Now(), true)
	if stats.failedRows != 0 || stats.failedFlushes != 0 || stats.lastErr != nil {
		t.Error("report did not reset the pending flush-failure summary")
	}
}

func TestFlowBatcher_FlushTimesOutOnHungClickHouse(t *testing.T) {
	stats := newBatchStats("test_flows_flush_timeout")
	b := &FlowBatcher{
		conn:         hangConn{},
		maxSize:      100,
		maxInterval:  time.Hour,
		maxBuffered:  1000,
		flushTimeout: 50 * time.Millisecond,
		stats:        stats,
		buf:          make([]record.Flow, 0),
		flushCh:      make(chan struct{}, 1),
	}
	for i := 0; i < 3; i++ {
		_ = b.Consume(context.Background(), record.Flow{})
	}
	done := make(chan error, 1)
	go func() { done <- b.flush(context.Background()) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("flush err = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("flush did not honour FlushTimeout")
	}
	if got := counterValue(t, stats.droppedFlush); got != 3 {
		t.Errorf("flush_error drops = %v, want 3", got)
	}
}

func TestNewFlowBatcher_DefaultCapAndTimeout(t *testing.T) {
	b := NewFlowBatcher(nil, FlowBatcherOptions{})
	defer func() { _ = b.Close(context.Background()) }()
	if b.maxBuffered != defaultBufferedFlushes*5000 {
		t.Errorf("maxBuffered = %d, want %d", b.maxBuffered, defaultBufferedFlushes*5000)
	}
	if b.flushTimeout != defaultFlushTimeout {
		t.Errorf("flushTimeout = %v, want %v", b.flushTimeout, defaultFlushTimeout)
	}
	if b.stats == nil {
		t.Error("constructor did not attach metrics")
	}

	small := NewFlowBatcher(nil, FlowBatcherOptions{MaxSize: 100, MaxBuffered: 10})
	defer func() { _ = small.Close(context.Background()) }()
	if small.maxBuffered != 100 {
		t.Errorf("MaxBuffered below MaxSize: got cap %d, want it raised to 100", small.maxBuffered)
	}
}

func TestCounterBatcher_DropsAndCountsAtMaxBuffered(t *testing.T) {
	stats := newBatchStats("test_counters_cap")
	b := &CounterBatcher{
		maxSize:     2,
		maxInterval: time.Hour,
		maxBuffered: 2,
		stats:       stats,
		buf:         make([]record.CounterSample, 0),
		flushCh:     make(chan struct{}, 1),
	}
	for i := 0; i < 5; i++ {
		if err := b.Consume(context.Background(), record.CounterSample{IfIndex: uint32(i)}); err != nil {
			t.Fatal(err)
		}
	}
	b.mu.Lock()
	n := len(b.buf)
	b.mu.Unlock()
	if n != 2 {
		t.Errorf("buffered = %d, want 2", n)
	}
	if got := counterValue(t, stats.droppedFull); got != 3 {
		t.Errorf("buffer_full drops = %v, want 3", got)
	}
}

func TestCounterBatcher_FlushErrorCountsEveryRow(t *testing.T) {
	stats := newBatchStats("test_counters_flush_err")
	b := &CounterBatcher{
		conn:         failConn{},
		maxSize:      100,
		maxInterval:  time.Hour,
		maxBuffered:  1000,
		flushTimeout: time.Second,
		stats:        stats,
		buf:          make([]record.CounterSample, 0),
		flushCh:      make(chan struct{}, 1),
	}
	for i := 0; i < 7; i++ {
		_ = b.Consume(context.Background(), record.CounterSample{})
	}
	if err := b.flush(context.Background()); err == nil {
		t.Fatal("flush succeeded against a failing connection")
	}
	if got := counterValue(t, stats.droppedFlush); got != 7 {
		t.Errorf("flush_error drops = %v, want 7", got)
	}
}

// A nil *batchStats (struct-literal batchers in older tests) must be a
// no-op, not a panic.
func TestBatchStats_NilIsNoop(t *testing.T) {
	var s *batchStats
	s.setBuffered(3)
	s.dropFull()
	s.flushFailed(2, errors.New("x"))
	s.report(time.Now(), true)
}

// The run loop reports through the same path under -race: concurrent
// Consume calls (two listeners) racing the flusher goroutine.
func TestFlowBatcher_ConcurrentConsumeWithFailingFlushes(t *testing.T) {
	b := NewFlowBatcher(failConn{}, FlowBatcherOptions{
		MaxSize:      10,
		MaxInterval:  time.Millisecond,
		MaxBuffered:  50,
		FlushTimeout: 100 * time.Millisecond,
	})
	// The constructor's stats use the shared "flows" label, so measure
	// the change rather than the absolute value.
	before := counterValue(t, b.stats.droppedFull) + counterValue(t, b.stats.droppedFlush)
	ctx := context.Background()
	stop := make(chan struct{})
	doneA, doneB := make(chan struct{}), make(chan struct{})
	for _, done := range []chan struct{}{doneA, doneB} {
		go func(done chan struct{}) {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				default:
					_ = b.Consume(ctx, record.Flow{})
				}
			}
		}(done)
	}
	time.Sleep(50 * time.Millisecond)
	close(stop)
	<-doneA
	<-doneB
	if err := b.Close(ctx); err != nil {
		t.Fatal(err)
	}
	after := counterValue(t, b.stats.droppedFull) + counterValue(t, b.stats.droppedFlush)
	if after <= before {
		t.Error("no drops recorded although every flush failed")
	}
}
