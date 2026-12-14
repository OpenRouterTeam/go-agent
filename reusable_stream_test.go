package agent

import (
	"errors"
	"reflect"
	"sync"
	"testing"
)

func replayDrain[T any](ch <-chan T) []T {
	out := []T{}
	for v := range ch {
		out = append(out, v)
	}
	return out
}

func replayRecvN[T any](t *testing.T, ch <-chan T, n int) []T {
	t.Helper()
	out := make([]T, 0, n)
	for i := 0; i < n; i++ {
		v, ok := <-ch
		if !ok {
			t.Fatalf("channel closed after %d of %d values", i, n)
		}
		out = append(out, v)
	}
	return out
}

func TestReusableStreamReplayFullDefault(t *testing.T) {
	for name, s := range map[string]*ReusableStream[int]{
		"default":  NewReusableStream[int](),
		"explicit": NewReusableStreamWithOptions[int](ReusableStreamOptions{Replay: StreamReplayFull}),
		"empty":    NewReusableStreamWithOptions[int](ReusableStreamOptions{}),
	} {
		t.Run(name, func(t *testing.T) {
			if s.Replay() != StreamReplayFull {
				t.Fatalf("replay = %q", s.Replay())
			}
			ch, cancel := s.Subscribe(0)
			s.Push(1)
			s.Push(2)
			s.Push(3)
			s.Complete(nil)
			if got := replayDrain(ch); !reflect.DeepEqual(got, []int{1, 2, 3}) {
				t.Fatalf("first = %v", got)
			}
			_ = cancel()
			// Sequential and post-completion subscribers replay everything.
			ch2, _ := s.Subscribe(0)
			if got := replayDrain(ch2); !reflect.DeepEqual(got, []int{1, 2, 3}) {
				t.Fatalf("late = %v", got)
			}
			if got := s.Snapshot(); !reflect.DeepEqual(got, []int{1, 2, 3}) {
				t.Fatalf("snapshot = %v", got)
			}
		})
	}
}

func TestReusableStreamReplayActiveConsumersRetainsBeforeFirstSubscriber(t *testing.T) {
	s := NewReusableStreamWithOptions[int](ReusableStreamOptions{Replay: StreamReplayActiveConsumers})
	s.Push(1)
	s.Push(2)
	if n := s.retainedLen(); n != 2 {
		t.Fatalf("retained = %d, want 2", n)
	}
	ch, _ := s.Subscribe(0)
	s.Complete(nil)
	if got := replayDrain(ch); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Fatalf("got %v", got)
	}
}

func TestReusableStreamReplayActiveConsumersCaughtUpLeavesNothing(t *testing.T) {
	s := NewReusableStreamWithOptions[int](ReusableStreamOptions{Replay: StreamReplayActiveConsumers})
	ch, _ := s.Subscribe(0)
	s.Push(1)
	s.Push(2)
	s.Complete(nil)
	if got := replayDrain(ch); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Fatalf("got %v", got)
	}
	if n := s.retainedLen(); n != 0 {
		t.Fatalf("retained = %d, want 0", n)
	}
	late, cancel := s.Subscribe(0)
	if got := replayDrain(late); len(got) != 0 {
		t.Fatalf("late = %v, want empty", got)
	}
	if err := cancel(); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestReusableStreamReplayActiveConsumersLateSubscriberStartsAtWatermark(t *testing.T) {
	s := NewReusableStreamWithOptions[int](ReusableStreamOptions{Replay: StreamReplayActiveConsumers})
	first, _ := s.Subscribe(0)
	s.Push(1)
	s.Push(2)
	replayRecvN(t, first, 2)
	if n := s.retainedLen(); n != 0 {
		t.Fatalf("retained = %d, want 0", n)
	}
	second, _ := s.Subscribe(0)
	s.Push(3)
	s.Push(4)
	s.Complete(nil)
	if got := replayDrain(first); !reflect.DeepEqual(got, []int{3, 4}) {
		t.Fatalf("first = %v", got)
	}
	if got := replayDrain(second); !reflect.DeepEqual(got, []int{3, 4}) {
		t.Fatalf("second = %v", got)
	}
}

func TestReusableStreamReplayActiveConsumersCompaction(t *testing.T) {
	s := NewReusableStreamWithOptions[int](ReusableStreamOptions{Replay: StreamReplayActiveConsumers})
	ch, cancel := s.Subscribe(1)
	const n = 2500
	maxRetained := 0
	for i := 0; i < n; i++ {
		s.Push(i)
		if v := <-ch; v != i {
			t.Fatalf("got %d, want %d", v, i)
		}
		// Once the consumer has received i, the stream has accounted for it
		// as delivered; at most nothing remains.
		if r := s.retainedLen(); r > maxRetained {
			maxRetained = r
		}
	}
	if maxRetained != 0 {
		t.Fatalf("max retained = %d, want 0 while consumer keeps up", maxRetained)
	}
	s.Complete(nil)
	if rest := replayDrain(ch); len(rest) != 0 {
		t.Fatalf("rest = %v", rest)
	}
	_ = cancel()

	// Bulk push then consume: exercises the amortized slice compaction path.
	s2 := NewReusableStreamWithOptions[int](ReusableStreamOptions{Replay: StreamReplayActiveConsumers})
	ch2, _ := s2.Subscribe(0)
	want := make([]int, n)
	for i := range want {
		want[i] = i
		s2.Push(i)
	}
	s2.Complete(nil)
	if got := replayDrain(ch2); !reflect.DeepEqual(got, want) {
		t.Fatalf("bulk replay mismatch (len %d)", len(got))
	}
	if r := s2.retainedLen(); r != 0 {
		t.Fatalf("retained = %d", r)
	}
	late, _ := s2.Subscribe(0)
	if got := replayDrain(late); len(got) != 0 {
		t.Fatalf("late len = %d, want 0", len(got))
	}
}

func TestReusableStreamReplayActiveConsumersFollowsSlowest(t *testing.T) {
	s := NewReusableStreamWithOptions[int](ReusableStreamOptions{Replay: StreamReplayActiveConsumers})
	fast, cancelFast := s.Subscribe(0)
	slow, cancelSlow := s.Subscribe(0)
	s.Push(1)
	s.Push(2)
	if got := replayRecvN(t, fast, 2); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Fatalf("fast = %v", got)
	}
	_ = cancelFast()
	if got := replayRecvN(t, slow, 2); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Fatalf("slow = %v", got)
	}
	s.Complete(nil)
	if got := replayDrain(slow); len(got) != 0 {
		t.Fatalf("slow rest = %v", got)
	}
	_ = cancelSlow()
}

func TestReusableStreamReplayCancelReleasesBacklog(t *testing.T) {
	s := NewReusableStreamWithOptions[int](ReusableStreamOptions{Replay: StreamReplayActiveConsumers})
	ch, cancel := s.Subscribe(1)
	// The consumer never reads: its backlog accumulates in the shared buffer.
	for i := 0; i < 100; i++ {
		s.Push(i)
	}
	if r := s.retainedLen(); r < 90 {
		t.Fatalf("retained = %d, want backlog held for the stalled consumer", r)
	}
	if err := cancel(); err != nil {
		t.Fatalf("err = %v", err)
	}
	if r := s.retainedLen(); r != 0 {
		t.Fatalf("retained after cancel = %d, want 0", r)
	}
	// The cancelled subscriber's channel is closed (possibly after one
	// in-flight value), never left hanging.
	for range ch {
	}

	// A late subscriber starts at the watermark.
	s.Push(100)
	late, _ := s.Subscribe(0)
	s.Complete(nil)
	if got := replayDrain(late); !reflect.DeepEqual(got, []int{100}) {
		t.Fatalf("late = %v, want [100]", got)
	}

	// Full mode keeps history even after cancel.
	f := NewReusableStream[int]()
	_, fc := f.Subscribe(1)
	f.Push(1)
	f.Push(2)
	_ = fc()
	if got := f.Snapshot(); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Fatalf("full snapshot = %v", got)
	}
}

func TestReusableStreamReplayCancelWakesBlockedSubscriber(t *testing.T) {
	for _, mode := range []StreamReplay{StreamReplayFull, StreamReplayActiveConsumers} {
		s := NewReusableStreamWithOptions[int](ReusableStreamOptions{Replay: mode})
		ch, cancel := s.Subscribe(0)
		s.Push(1)
		replayRecvN(t, ch, 1)
		_ = cancel()
		if _, ok := <-ch; ok {
			t.Fatalf("%s: expected closed channel after cancel", mode)
		}
	}
}

func TestReusableStreamReplayErrorReachesAllConsumers(t *testing.T) {
	boom := errors.New("boom")
	for _, mode := range []StreamReplay{StreamReplayFull, StreamReplayActiveConsumers} {
		t.Run(string(mode), func(t *testing.T) {
			s := NewReusableStreamWithOptions[int](ReusableStreamOptions{Replay: mode})
			type sub struct {
				ch     <-chan int
				cancel func() error
			}
			subs := []sub{}
			for i := 0; i < 3; i++ {
				ch, c := s.Subscribe(0)
				subs = append(subs, sub{ch, c})
			}
			s.Push(1)
			s.Complete(boom)
			for i, sb := range subs {
				if got := replayDrain(sb.ch); !reflect.DeepEqual(got, []int{1}) {
					t.Fatalf("sub %d got %v", i, got)
				}
				if err := sb.cancel(); !errors.Is(err, boom) {
					t.Fatalf("sub %d err = %v", i, err)
				}
			}
			late, c := s.Subscribe(0)
			replayDrain(late)
			if err := c(); !errors.Is(err, boom) {
				t.Fatalf("late err = %v", err)
			}
			if !errors.Is(s.Err(), boom) || !s.IsComplete() {
				t.Fatalf("Err=%v IsComplete=%v", s.Err(), s.IsComplete())
			}
		})
	}
}

func TestReusableStreamReplayConcurrent(t *testing.T) {
	boom := errors.New("producer failed")
	for _, mode := range []StreamReplay{StreamReplayFull, StreamReplayActiveConsumers} {
		t.Run(string(mode), func(t *testing.T) {
			s := NewReusableStreamWithOptions[int](ReusableStreamOptions{Replay: mode})
			const n = 2000
			const consumers = 8
			ready := make(chan struct{})
			var wg sync.WaitGroup
			errs := make(chan error, consumers*2)
			for c := 0; c < consumers; c++ {
				ch, cancel := s.Subscribe(c % 3)
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-ready
					got := replayDrain(ch)
					if len(got) != n {
						errs <- errors.New("short read")
					}
					for i, v := range got {
						if v != i {
							errs <- errors.New("out of order")
							break
						}
					}
					if err := cancel(); !errors.Is(err, boom) {
						errs <- errors.New("missing terminal error")
					}
				}()
			}
			// Early-cancelling consumers race with the producer.
			for c := 0; c < 4; c++ {
				ch, cancel := s.Subscribe(1)
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-ready
					for i := 0; i < 10; i++ {
						if _, ok := <-ch; !ok {
							break
						}
					}
					_ = cancel()
					for range ch {
					}
				}()
			}
			// Snapshots race with everything else.
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-ready
				for i := 0; i < 100; i++ {
					_ = s.Snapshot()
					_ = s.retainedLen()
				}
			}()
			close(ready)
			for i := 0; i < n; i++ {
				s.Push(i)
			}
			s.Complete(boom)
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Fatal(err)
			}
			if mode == StreamReplayActiveConsumers {
				if r := s.retainedLen(); r != 0 {
					t.Fatalf("retained = %d after all consumers drained", r)
				}
			} else if r := s.retainedLen(); r != n {
				t.Fatalf("retained = %d, want %d", r, n)
			}
		})
	}
}

func TestToolEventBroadcasterReplay(t *testing.T) {
	ev := func(id string) ToolStreamEvent { return ToolStreamEvent{Type: "preliminary_result", CallID: id} }
	ids := func(evs []ToolStreamEvent) []string {
		out := []string{}
		for _, e := range evs {
			out = append(out, e.CallID)
		}
		return out
	}

	t.Run("full default", func(t *testing.T) {
		b := NewToolEventBroadcaster()
		first, _ := b.Subscribe()
		b.Push(ev("1"))
		b.Complete()
		if got := ids(replayDrain(first)); !reflect.DeepEqual(got, []string{"1"}) {
			t.Fatalf("first = %v", got)
		}
		second, _ := b.Subscribe()
		if got := ids(replayDrain(second)); !reflect.DeepEqual(got, []string{"1"}) {
			t.Fatalf("second = %v", got)
		}
	})

	t.Run("active-consumers drops backlog after departure", func(t *testing.T) {
		b := NewToolEventBroadcasterWithOptions(ToolEventBroadcasterOptions{Replay: StreamReplayActiveConsumers})
		only, cancel := b.Subscribe()
		b.Push(ev("1"))
		b.Push(ev("2"))
		replayRecvN(t, only, 2)
		_ = cancel()
		if got := b.Snapshot(); len(got) != 0 {
			t.Fatalf("snapshot = %v", got)
		}
		b.Push(ev("3"))
		b.Complete()
		late, _ := b.Subscribe()
		if got := ids(replayDrain(late)); !reflect.DeepEqual(got, []string{"3"}) {
			t.Fatalf("late = %v", got)
		}
	})

	t.Run("active-consumers backlog survives while one consumer remains", func(t *testing.T) {
		b := NewToolEventBroadcasterWithOptions(ToolEventBroadcasterOptions{Replay: StreamReplayActiveConsumers})
		fast, cancelFast := b.Subscribe()
		slow, _ := b.Subscribe()
		b.Push(ev("1"))
		b.Push(ev("2"))
		replayRecvN(t, fast, 2)
		_ = cancelFast()
		if got := ids(replayRecvN(t, slow, 2)); !reflect.DeepEqual(got, []string{"1", "2"}) {
			t.Fatalf("slow = %v", got)
		}
		b.Complete()
		if got := replayDrain(slow); len(got) != 0 {
			t.Fatalf("slow rest = %v", got)
		}
	})

	t.Run("error reaches every consumer", func(t *testing.T) {
		boom := errors.New("tool failed")
		b := NewToolEventBroadcasterWithOptions(ToolEventBroadcasterOptions{Replay: StreamReplayActiveConsumers})
		a, ca := b.Subscribe()
		c, cc := b.Subscribe()
		b.Push(ev("1"))
		b.Error(boom)
		replayDrain(a)
		replayDrain(c)
		if !errors.Is(ca(), boom) || !errors.Is(cc(), boom) {
			t.Fatal("terminal error not delivered to every consumer")
		}
	})
}
