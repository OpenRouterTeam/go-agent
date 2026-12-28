package agent

import (
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
)

func turnEvents(turns ...int) []ToolStreamEvent {
	out := []ToolStreamEvent{}
	for _, turn := range turns {
		out = append(out, ToolStreamEvent{Type: "event", Turn: turn})
	}
	return out
}

func broadcast(b *ToolEventBroadcaster, turns ...int) {
	for _, e := range turnEvents(turns...) {
		b.Push(e)
	}
}

func wantTurns(t *testing.T, label string, got []ToolStreamEvent, turns ...int) {
	t.Helper()
	if want := turnEvents(turns...); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %+v, want turns %v", label, got, turns)
	}
}

func wantTurn(t *testing.T, ch <-chan ToolStreamEvent, turn int) {
	t.Helper()
	if e, ok := <-ch; !ok || e.Turn != turn {
		t.Fatalf("next = %+v (open=%v), want turn %d", e, ok, turn)
	}
}

func TestToolEventBroadcasterFullReplayAfterCompletion(t *testing.T) {
	b := NewToolEventBroadcaster()
	first, stopFirst := b.Subscribe()
	defer stopFirst()
	broadcast(b, 1)
	b.Complete()
	broadcast(b, 2) // ignored after completion
	wantTurns(t, "first", drain(first), 1)

	second, stopSecond := b.Subscribe()
	defer stopSecond()
	wantTurns(t, "second", drain(second), 1)
	wantTurns(t, "Snapshot", b.Snapshot(), 1)
}

func TestToolEventBroadcasterCompactsAtWatermark(t *testing.T) {
	b := NewToolEventBroadcaster(WithStreamReplay(StreamReplayActiveConsumers))
	first, stopFirst := b.Subscribe()
	defer stopFirst()
	broadcast(b, 1, 2)
	b.Complete()
	wantTurn(t, first, 1)
	second, stopSecond := b.Subscribe()
	defer stopSecond()
	wantTurns(t, "first", drain(first), 2)
	wantTurns(t, "second", drain(second), 2)
	wantTurns(t, "Snapshot", b.Snapshot())
}

func TestToolEventBroadcasterEmptyStream(t *testing.T) {
	b := NewToolEventBroadcaster()
	ch, stop := b.Subscribe()
	b.Complete()
	wantTurns(t, "events", drain(ch))
	if err := stop(); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestToolEventBroadcasterStopEndsConsumer(t *testing.T) {
	b := NewToolEventBroadcaster()
	ch, stop := b.Subscribe()
	broadcast(b, 1, 2)
	wantTurn(t, ch, 1)
	stop()
	wantClosed(t, ch)
}

func TestToolEventBroadcasterIndependentPositions(t *testing.T) {
	b := NewToolEventBroadcaster()
	first, stopFirst := b.Subscribe()
	defer stopFirst()
	broadcast(b, 1, 2)
	wantTurn(t, first, 1)
	second, stopSecond := b.Subscribe()
	defer stopSecond()
	broadcast(b, 3)
	b.Complete()
	wantTurns(t, "first", drain(first), 2, 3)
	wantTurns(t, "second", drain(second), 1, 2, 3)
}

func TestToolEventBroadcasterWaitingConsumer(t *testing.T) {
	boom := errors.New("Async error")
	for name, finish := range map[string]error{"complete": nil, "error": boom} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := NewToolEventBroadcaster()
				ch, stop := b.Subscribe()
				got := make(chan []ToolStreamEvent, 1)
				go func() { got <- drain(ch) }()
				for turn := range 10 {
					synctest.Wait() // the consumer is parked, ahead of the buffer
					broadcast(b, turn)
				}
				synctest.Wait()
				if finish != nil {
					b.Error(finish)
				} else {
					b.Complete()
				}
				wantTurns(t, "events", <-got, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
				if err := stop(); err != finish {
					t.Fatalf("err = %v, want %v", err, finish)
				}
			})
		})
	}
}

func TestToolEventBroadcasterErrorFollowsBufferedEvents(t *testing.T) {
	b := NewToolEventBroadcaster()
	boom := errors.New("Test error")
	first, stopFirst := b.Subscribe()
	second, stopSecond := b.Subscribe()
	broadcast(b, 1)
	b.Error(boom)
	wantTurns(t, "first", drain(first), 1)
	wantTurns(t, "second", drain(second), 1)
	if a, b := stopFirst(), stopSecond(); a != boom || b != boom {
		t.Fatalf("errs = %v, %v; want %v from both", a, b, boom)
	}
}

func TestToolEventBroadcasterCompletionBetweenReads(t *testing.T) {
	b := NewToolEventBroadcaster()
	ch, stop := b.Subscribe()
	defer stop()
	broadcast(b, 1, 2, 3)
	wantTurn(t, ch, 1)
	b.Complete()
	wantTurn(t, ch, 2)
	wantTurn(t, ch, 3)
	wantClosed(t, ch)
}

func TestToolEventBroadcasterPreservesEventFields(t *testing.T) {
	b := NewToolEventBroadcaster()
	ch, stop := b.Subscribe()
	defer stop()
	want := []ToolStreamEvent{
		{Type: "delta", Event: "test"},
		{Type: "preliminary_result", CallID: "call_123", Result: map[string]any{"progress": 50}},
	}
	for _, e := range want {
		b.Push(e)
	}
	b.Complete()
	if got := drain(ch); !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %+v, want %+v", got, want)
	}
}

func TestToolEventBroadcasterActiveConsumersLifecycle(t *testing.T) {
	t.Run("late joiner starts at watermark", func(t *testing.T) {
		b := NewToolEventBroadcaster(WithStreamReplay(StreamReplayActiveConsumers))
		only, stop := b.Subscribe()
		broadcast(b, 1, 2)
		wantTurn(t, only, 1)
		wantTurn(t, only, 2)
		stop()
		broadcast(b, 3)
		b.Complete()
		late, stopLate := b.Subscribe()
		defer stopLate()
		wantTurns(t, "late", drain(late), 3)
	})
	t.Run("backlog survives for remaining consumer", func(t *testing.T) {
		b := NewToolEventBroadcaster(WithStreamReplay(StreamReplayActiveConsumers))
		fast, stopFast := b.Subscribe()
		slow, stopSlow := b.Subscribe()
		defer stopSlow()
		broadcast(b, 1, 2)
		wantTurn(t, fast, 1)
		wantTurn(t, fast, 2)
		stopFast()
		wantTurns(t, "Snapshot", b.Snapshot(), 1, 2)
		wantTurn(t, slow, 1)
		wantTurn(t, slow, 2)
		b.Complete()
		wantClosed(t, slow)
	})
}
