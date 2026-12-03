package agent

import (
	"errors"
	"reflect"
	"sync"
	"testing"
)

// Ports tests/unit/tool-event-broadcaster.test.ts.

func ev(n int) ToolStreamEvent { return ToolStreamEvent{Type: "tool.preliminary_result", Turn: n} }

func turns(events []ToolStreamEvent) []int {
	out := []int{}
	for _, e := range events {
		out = append(out, e.Turn)
	}
	return out
}

func TestToolEventBroadcasterRetainsFullReplayByDefault(t *testing.T) {
	b := NewToolEventBroadcaster()
	if b.Replay() != StreamReplayFull {
		t.Fatalf("default replay = %q", b.Replay())
	}
	ch, wait := b.Subscribe()
	b.Push(ev(1))
	b.Complete()
	if got, err := drainChannel(ch, wait); err != nil || !reflect.DeepEqual(turns(got), []int{1}) {
		t.Fatalf("first = %v, %v", turns(got), err)
	}
	if got, err := drainChannel(b.Subscribe()); err != nil || !reflect.DeepEqual(turns(got), []int{1}) {
		t.Fatalf("second = %v, %v", turns(got), err)
	}
}

func TestToolEventBroadcasterCompactsActiveConsumerHistory(t *testing.T) {
	b := NewToolEventBroadcasterWithReplay(StreamReplayActiveConsumers)
	first := b.stream.newConsumer()
	b.Push(ev(1))
	b.Push(ev(2))
	b.Complete()
	mustNext(t, first, ev(1))
	second := b.stream.newConsumer()
	if got := turns(drainConsumer(first)); !reflect.DeepEqual(got, []int{2}) {
		t.Fatalf("first = %v", got)
	}
	if got := turns(drainConsumer(second)); !reflect.DeepEqual(got, []int{2}) {
		t.Fatalf("second = %v, want [2]", got)
	}
}

func TestToolEventBroadcasterSingleConsumer(t *testing.T) {
	b := NewToolEventBroadcaster()
	ch, wait := b.Subscribe()
	b.Push(ev(1))
	b.Push(ev(2))
	b.Push(ev(3))
	b.Complete()
	if got, err := drainChannel(ch, wait); err != nil || !reflect.DeepEqual(turns(got), []int{1, 2, 3}) {
		t.Fatalf("got %v, %v", turns(got), err)
	}

	empty := NewToolEventBroadcaster()
	ch, wait = empty.Subscribe()
	empty.Complete()
	if got, err := drainChannel(ch, wait); err != nil || len(got) != 0 {
		t.Fatalf("empty stream = %v, %v", got, err)
	}
}

func TestToolEventBroadcasterConsumerCancellation(t *testing.T) {
	b := NewToolEventBroadcaster()
	ch, wait := b.Subscribe()
	b.Push(ev(1))
	b.Push(ev(2))
	if got := <-ch; got.Turn != 1 {
		t.Fatalf("first = %d", got.Turn)
	}
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	// The channel must close after cancellation (at most the read-ahead value
	// is still buffered), never hang.
	for range ch {
	}
}

func TestToolEventBroadcasterMultipleConsumersAndPositions(t *testing.T) {
	b := NewToolEventBroadcaster()
	c1 := b.stream.newConsumer()
	b.Push(ev(1))
	b.Push(ev(2))
	mustNext(t, c1, ev(1))
	c2 := b.stream.newConsumer()
	b.Push(ev(3))
	b.Complete()
	var wg sync.WaitGroup
	var r1, r2 []ToolStreamEvent
	wg.Add(2)
	go func() { defer wg.Done(); r1 = drainConsumer(c1) }()
	go func() { defer wg.Done(); r2 = drainConsumer(c2) }()
	wg.Wait()
	if !reflect.DeepEqual(turns(r1), []int{2, 3}) {
		t.Fatalf("consumer 1 continues from its position, got %v", turns(r1))
	}
	if !reflect.DeepEqual(turns(r2), []int{1, 2, 3}) {
		t.Fatalf("consumer 2 replays from position 0, got %v", turns(r2))
	}
}

func TestToolEventBroadcasterWaitsForEvents(t *testing.T) {
	b := NewToolEventBroadcaster()
	ch, wait := b.Subscribe()
	done := make(chan []ToolStreamEvent)
	go func() {
		got, _ := drainChannel(ch, wait)
		done <- got
	}()
	for i := 0; i < 10; i++ {
		b.Push(ev(i))
	}
	b.Complete()
	if got := turns(<-done); !reflect.DeepEqual(got, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}) {
		t.Fatalf("got %v", got)
	}
}

func TestToolEventBroadcasterPropagatesErrors(t *testing.T) {
	b := NewToolEventBroadcaster()
	ch, wait := b.Subscribe()
	b.Push(ev(1))
	b.Error(errors.New("Test error"))
	got, err := drainChannel(ch, wait)
	if !reflect.DeepEqual(turns(got), []int{1}) || err == nil || err.Error() != "Test error" {
		t.Fatalf("got %v, %v", turns(got), err)
	}

	// A consumer already waiting when the error lands.
	waiting := NewToolEventBroadcasterWithReplay(StreamReplayActiveConsumers)
	c := waiting.stream.newConsumer()
	result := make(chan bool)
	go func() {
		_, ok := c.next(nil)
		result <- ok
	}()
	waiting.Error(errors.New("Async error"))
	if ok := <-result; ok {
		t.Fatalf("waiting consumer received a value")
	}
	if err := waiting.stream.Err(); err == nil || err.Error() != "Async error" {
		t.Fatalf("err = %v", err)
	}
}

func TestToolEventBroadcasterIgnoresPushAfterComplete(t *testing.T) {
	b := NewToolEventBroadcaster()
	ch, wait := b.Subscribe()
	b.Push(ev(1))
	b.Complete()
	b.Push(ev(2))
	if got, _ := drainChannel(ch, wait); !reflect.DeepEqual(turns(got), []int{1}) {
		t.Fatalf("got %v", turns(got))
	}
}

func TestToolEventBroadcasterCompletionWithRemainingEvents(t *testing.T) {
	b := NewToolEventBroadcaster()
	c := b.stream.newConsumer()
	b.Push(ev(1))
	mustNext(t, c, ev(1))
	b.Push(ev(2))
	b.Push(ev(3))
	b.Complete()
	mustNext(t, c, ev(2))
	mustNext(t, c, ev(3))
	if _, ok := c.next(nil); ok {
		t.Fatalf("expected done after remaining events")
	}
}

func TestToolEventBroadcasterLifecycleCompaction(t *testing.T) {
	t.Run("drops backlog once every consumer departs", func(t *testing.T) {
		b := NewToolEventBroadcasterWithReplay(StreamReplayActiveConsumers)
		only := b.stream.newConsumer()
		b.Push(ev(1))
		b.Push(ev(2))
		mustNext(t, only, ev(1))
		mustNext(t, only, ev(2))
		only.cancel()
		b.Push(ev(3))
		b.Complete()
		if got, _ := drainChannel(b.Subscribe()); !reflect.DeepEqual(turns(got), []int{3}) {
			t.Fatalf("late = %v, want [3]", turns(got))
		}
	})
	t.Run("backlog survives while one consumer remains", func(t *testing.T) {
		b := NewToolEventBroadcasterWithReplay(StreamReplayActiveConsumers)
		fast, slow := b.stream.newConsumer(), b.stream.newConsumer()
		b.Push(ev(1))
		b.Push(ev(2))
		mustNext(t, fast, ev(1))
		mustNext(t, fast, ev(2))
		fast.cancel()
		mustNext(t, slow, ev(1))
		mustNext(t, slow, ev(2))
		b.Complete()
		if _, ok := slow.next(nil); ok {
			t.Fatalf("slow should be done")
		}
		if got := b.Snapshot(); len(got) != 0 {
			t.Fatalf("fully consumed history still retained: %v", turns(got))
		}
	})
	t.Run("cancel wakes a pending next", func(t *testing.T) {
		b := NewToolEventBroadcasterWithReplay(StreamReplayActiveConsumers)
		c := b.stream.newConsumer()
		b.Push(ev(1))
		mustNext(t, c, ev(1))
		result := make(chan bool)
		go func() {
			_, ok := c.next(nil)
			result <- ok
		}()
		c.cancel()
		if <-result {
			t.Fatalf("pending next returned a value after cancel")
		}
	})
}
