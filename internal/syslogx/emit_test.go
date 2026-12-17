package syslogx

import (
	"context"
	"errors"
	"testing"
)

func TestEmitter_FansOutInOrderAndStopsAtTheFirstError(t *testing.T) {
	var calls []string
	sink := func(name string, err error) Sink {
		return SinkFunc(func(_ context.Context, m Message) error {
			calls = append(calls, name+":"+m.Text)
			return err
		})
	}
	boom := errors.New("boom")

	e := NewEmitter(sink("a", nil), sink("b", nil))
	if err := e.Emit(context.Background(), Message{Text: "x"}); err != nil {
		t.Fatalf("Emit = %v", err)
	}
	if len(calls) != 2 || calls[0] != "a:x" || calls[1] != "b:x" {
		t.Errorf("calls = %v, want [a:x b:x]", calls)
	}

	calls = nil
	e = NewEmitter(sink("a", boom), sink("b", nil))
	if err := e.Emit(context.Background(), Message{Text: "y"}); !errors.Is(err, boom) {
		t.Errorf("Emit = %v, want the first sink's error", err)
	}
	if len(calls) != 1 {
		t.Errorf("calls = %v; the sink after a failing one must not run", calls)
	}
}

// Ingest without ClickHouse has no sinks; messages are counted and let
// go.
func TestEmitter_NoSinks(t *testing.T) {
	if err := NewEmitter().Emit(context.Background(), Message{}); err != nil {
		t.Errorf("Emit with no sinks = %v, want nil", err)
	}
}
