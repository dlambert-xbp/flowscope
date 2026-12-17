package syslogx

import "context"

// Sink consumes parsed messages. Implementations must be safe for
// concurrent calls and must not block: the caller is the listener's
// read loop.
type Sink interface {
	Consume(ctx context.Context, m Message) error
}

// SinkFunc adapts a function to Sink.
type SinkFunc func(ctx context.Context, m Message) error

// Consume implements Sink.
func (fn SinkFunc) Consume(ctx context.Context, m Message) error { return fn(ctx, m) }

// Emitter is the single fan-out point for device log messages, as
// record.Emitter is for flows and record.CounterEmitter for counter
// samples. Anything that wants every received message (the ClickHouse
// batcher today) registers here instead of being called from the
// listener.
type Emitter struct {
	sinks []Sink
}

// NewEmitter constructs an Emitter that writes to each sink in
// registration order. With no sinks (ingest running without
// ClickHouse) Emit does nothing.
func NewEmitter(sinks ...Sink) *Emitter {
	return &Emitter{sinks: sinks}
}

// Emit hands a message to every sink. The first sink error stops the
// fan-out and is returned.
func (e *Emitter) Emit(ctx context.Context, m Message) error {
	for _, s := range e.sinks {
		if err := s.Consume(ctx, m); err != nil {
			return err
		}
	}
	return nil
}
