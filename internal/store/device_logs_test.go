package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/syslogx"
)

// LogBatcher drop accounting, on the model of the flow and counter
// batcher tests in batch_drop_test.go: each test uses its own table
// label so the process-global counters do not bleed between tests.

func TestLogBatcher_DropsAndCountsAtMaxBuffered(t *testing.T) {
	stats := newBatchStats("test_logs_cap")
	b := &LogBatcher{
		maxSize:     2,
		maxInterval: time.Hour,
		maxBuffered: 3,
		stats:       stats,
		buf:         make([]syslogx.Message, 0),
		flushCh:     make(chan struct{}, 1),
	}
	for i := 0; i < 5; i++ {
		if err := b.Consume(context.Background(), syslogx.Message{Seq: uint64(i)}); err != nil {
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
}

func TestLogBatcher_FlushErrorCountsEveryRow(t *testing.T) {
	stats := newBatchStats("test_logs_flush_err")
	b := &LogBatcher{
		conn:         failConn{},
		maxSize:      100,
		maxInterval:  time.Hour,
		maxBuffered:  1000,
		flushTimeout: time.Second,
		stats:        stats,
		buf:          make([]syslogx.Message, 0),
		flushCh:      make(chan struct{}, 1),
	}
	for i := 0; i < 6; i++ {
		_ = b.Consume(context.Background(), syslogx.Message{})
	}
	if err := b.flush(context.Background()); err == nil {
		t.Fatal("flush succeeded against a failing connection")
	}
	if got := counterValue(t, stats.droppedFlush); got != 6 {
		t.Errorf("flush_error drops = %v, want 6", got)
	}
	if got := gaugeValue(t, stats.buffered); got != 0 {
		t.Errorf("buffered gauge after flush = %v, want 0", got)
	}
}

// The log batcher's memory cap is its own, not 50 flushes' worth: a
// log row can carry 2 KiB of text.
func TestNewLogBatcher_Defaults(t *testing.T) {
	b := NewLogBatcher(nil, LogBatcherOptions{})
	defer func() { _ = b.Close(context.Background()) }()
	if b.maxSize != 2000 || b.maxInterval != time.Second {
		t.Errorf("maxSize = %d, maxInterval = %v; want 2000, 1s", b.maxSize, b.maxInterval)
	}
	if b.MaxBuffered() != 20000 {
		t.Errorf("MaxBuffered = %d, want 20000", b.MaxBuffered())
	}
	if b.flushTimeout != defaultFlushTimeout {
		t.Errorf("flushTimeout = %v, want %v", b.flushTimeout, defaultFlushTimeout)
	}
	if b.stats == nil || b.stats.table != "device_logs" {
		t.Error("constructor did not attach the device_logs metrics")
	}

	small := NewLogBatcher(nil, LogBatcherOptions{MaxSize: 100, MaxBuffered: 10})
	defer func() { _ = small.Close(context.Background()) }()
	if small.MaxBuffered() != 100 {
		t.Errorf("MaxBuffered below MaxSize: got cap %d, want it raised to 100", small.MaxBuffered())
	}
}

// LogBatcher must satisfy the fan-out's sink interface.
var _ syslogx.Sink = (*LogBatcher)(nil)

func TestDeviceLogCursor_RoundTrip(t *testing.T) {
	for _, c := range []DeviceLogCursor{
		{ReceivedMs: 0, Seq: 0},
		{ReceivedMs: 1797502502123, Seq: 1797500000000000042},
		{ReceivedMs: 1<<63 - 1, Seq: 1<<64 - 1},
	} {
		got, err := ParseDeviceLogCursor(c.String())
		if err != nil || got != c {
			t.Errorf("ParseDeviceLogCursor(%q) = %+v, %v; want %+v", c.String(), got, err, c)
		}
	}
	if s := (DeviceLogCursor{ReceivedMs: 1797502502123, Seq: 42}).String(); s != "1797502502123-42" {
		t.Errorf("String() = %q", s)
	}
}

func TestParseDeviceLogCursor_Rejects(t *testing.T) {
	for _, s := range []string{
		"", "abc", "1", "1-", "-1", "-1-2", "1-2-3", "1--2", " 1-2", "1-2 ", "+1-2", "1-+2",
		"1.5-2", "0x10-2", "1-2\n",
		"9223372036854775808-1",  // milliseconds past int64
		"1-18446744073709551616", // seq past uint64
		"1797502502123-1797500000000000042; DROP TABLE device_logs",
	} {
		if c, err := ParseDeviceLogCursor(s); !errors.Is(err, ErrBadDeviceLogCursor) {
			t.Errorf("ParseDeviceLogCursor(%q) = %+v, %v; want ErrBadDeviceLogCursor", s, c, err)
		}
	}
}
