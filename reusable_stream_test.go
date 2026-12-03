package agent

import (
	"errors"
	"reflect"
	"sync"
	"testing"
)

// Ports tests/unit/reusable-stream.test.ts and
// tests/unit/replay-buffer-compaction.test.ts. Upstream asserts on
// createConsumer() iterators; the pull consumer (newConsumer/next) is their
// exact analogue, while Subscribe-based cases assert the public channel API.

// drainConsumer reads a pull consumer to the end.
func drainConsumer[T any](c *streamConsumer[T]) []T {
	out := []T{}
	for {
		v, ok := c.next(nil)
		if !ok {
			return out
		}
		out = append(out, v)
	}
}

// drainChannel reads a subscription to the end and returns the terminal error.
func drainChannel[T any](ch <-chan T, wait func() error) ([]T, error) {
	out := []T{}
	for v := range ch {
		out = append(out, v)
	}
	return out, wait()
}

func mustNext[T comparable](t *testing.T, c *streamConsumer[T], want T) {
	t.Helper()
	got, ok := c.next(nil)
	if !ok || got != want {
		t.Fatalf("next = %v, %v; want %v, true", got, ok, want)
	}
}

func streamOf[T any](replay StreamReplay, values ...T) *ReusableStream[T] {
	s := NewReusableStreamWithReplay[T](replay)
	for _, v := range values {
		s.Push(v)
	}
	s.Complete(nil)
	return s
}

func TestReusableStreamDefaultReplaysFullHistoryToSequentialConsumers(t *testing.T) {
	s := NewReusableStream[int]()
	if s.Replay() != StreamReplayFull {
		t.Fatalf("default replay = %q", s.Replay())
	}
	s.Push(1)
	s.Push(2)
	s.Push(3)
	s.Complete(nil)
	for i := 0; i < 2; i++ {
		got, err := drainChannel(s.Subscribe(1))
		if err != nil || !reflect.DeepEqual(got, []int{1, 2, 3}) {
			t.Fatalf("consumer %d = %v, %v; want [1 2 3]", i, got, err)
		}
	}
	if got := s.Snapshot(); !reflect.DeepEqual(got, []int{1, 2, 3}) {
		t.Fatalf("full replay must retain history, Snapshot = %v", got)
	}
}

func TestReusableStreamZeroReplayIsFull(t *testing.T) {
	if got := NewReusableStreamWithReplay[int]("").Replay(); got != StreamReplayFull {
		t.Fatalf("zero replay = %q, want full", got)
	}
}

func TestReusableStreamActiveConsumersStartAtWatermark(t *testing.T) {
	s := streamOf(StreamReplayActiveConsumers, 1, 2, 3)
	first := s.newConsumer()
	mustNext(t, first, 1)
	second := s.newConsumer()
	if got := drainConsumer(first); !reflect.DeepEqual(got, []int{2, 3}) {
		t.Fatalf("first = %v", got)
	}
	if got := drainConsumer(second); !reflect.DeepEqual(got, []int{2, 3}) {
		t.Fatalf("second = %v, want [2 3] (starts at watermark)", got)
	}
}

func TestReusableStreamActiveConsumersRepeatedCompaction(t *testing.T) {
	values := make([]int, 2500)
	for i := range values {
		values[i] = i
	}
	s := streamOf(StreamReplayActiveConsumers, values...)
	c := s.newConsumer()
	var got []int
	for i := 0; i < 1500; i++ {
		v, ok := c.next(nil)
		if !ok {
			t.Fatalf("ended early at %d", i)
		}
		got = append(got, v)
	}
	if n := len(s.Snapshot()); n != 1000 {
		t.Fatalf("retained %d values after consuming 1500 of 2500, want 1000", n)
	}
	got = append(got, drainConsumer(c)...)
	if !reflect.DeepEqual(got, values) {
		t.Fatalf("consumer lost or reordered values across compaction (len %d)", len(got))
	}
	if late := drainConsumer(s.newConsumer()); len(late) != 0 {
		t.Fatalf("late consumer replayed %d compacted values", len(late))
	}
}

func TestReusableStreamActiveBacklogFollowsSlowestConsumer(t *testing.T) {
	s := NewReusableStreamWithReplay[int](StreamReplayActiveConsumers)
	fast, slow := s.newConsumer(), s.newConsumer()
	s.Push(1)
	s.Push(2)
	mustNext(t, fast, 1)
	mustNext(t, fast, 2)
	fast.cancel()
	mustNext(t, slow, 1)
	mustNext(t, slow, 2)
	s.Complete(nil)
	if _, ok := slow.next(nil); ok {
		t.Fatalf("slow consumer should be done")
	}
}

func TestReusableStreamActiveBacklogDroppedWhenEveryConsumerDeparts(t *testing.T) {
	s := NewReusableStreamWithReplay[int](StreamReplayActiveConsumers)
	only := s.newConsumer()
	s.Push(1)
	s.Push(2)
	mustNext(t, only, 1)
	mustNext(t, only, 2)
	only.cancel()
	if _, ok := s.FindLastBuffered(func(int) bool { return true }); ok {
		t.Fatalf("backlog still retained after every consumer departed")
	}
	s.Push(3)
	late := s.newConsumer()
	mustNext(t, late, 3)
	s.Complete(nil)
}

func TestReusableStreamActiveBacklogRetainedBeforeFirstConsumer(t *testing.T) {
	// Before anyone attaches the backlog is the catch-up history.
	s := streamOf(StreamReplayActiveConsumers, 1, 2)
	got, err := drainChannel(s.Subscribe(1))
	if err != nil || !reflect.DeepEqual(got, []int{1, 2}) {
		t.Fatalf("first subscriber = %v, %v", got, err)
	}
	// A fully caught-up consumer leaves nothing for later joiners.
	if got, _ := drainChannel(s.Subscribe(1)); len(got) != 0 {
		t.Fatalf("late subscriber replayed %v under active-consumers", got)
	}
}

func TestReusableStreamConsumerCancelWakesPendingNext(t *testing.T) {
	for _, replay := range []StreamReplay{StreamReplayFull, StreamReplayActiveConsumers} {
		s := NewReusableStreamWithReplay[int](replay)
		c := s.newConsumer()
		s.Push(1)
		mustNext(t, c, 1)
		result := make(chan bool)
		go func() {
			_, ok := c.next(nil)
			result <- ok
		}()
		c.cancel()
		if ok := <-result; ok {
			t.Fatalf("%s: pending next after cancel returned a value", replay)
		}
		s.Complete(nil)
	}
}

func TestReusableStreamCancelSettlesConsumersAndDropsBacklog(t *testing.T) {
	s := NewReusableStream[int]()
	ch, wait := s.Subscribe(1)
	s.Push(1)
	s.Push(2)
	s.Cancel()
	for range ch {
		// Whether a buffered value was already handed over depends on
		// scheduling; the contract is that the channel closes.
	}
	if err := wait(); err != nil {
		t.Fatalf("cancel is not an error, got %v", err)
	}
	if _, ok := s.FindLastBuffered(func(int) bool { return true }); ok {
		t.Fatalf("Cancel must drop the backlog even under full replay")
	}
	s.Push(3)
	if got, _ := drainChannel(s.Subscribe(1)); len(got) != 0 {
		t.Fatalf("fresh subscriber after Cancel got %v", got)
	}
	if !s.IsComplete() {
		t.Fatalf("Cancel must be terminal")
	}
}

// A subscriber that stops reading and cancels must not leave its channel open
// or keep pinning the backlog, even though its pump is blocked on a send.
func TestReusableStreamStalledSubscriberCancelClosesAndReleases(t *testing.T) {
	s := NewReusableStreamWithReplay[int](StreamReplayActiveConsumers)
	ch, wait := s.Subscribe(1)
	for i := 0; i < 10; i++ {
		s.Push(i)
	}
	if got := <-ch; got != 0 {
		t.Fatalf("first value = %d", got)
	}
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	for range ch {
	}
	if got := s.Snapshot(); len(got) != 0 {
		t.Fatalf("cancelled subscriber still pins backlog: %v", got)
	}
	s.Complete(nil)
}

func TestReusableStreamFullReplaySurvivesSubscriberCancel(t *testing.T) {
	s := NewReusableStream[int]()
	ch, wait := s.Subscribe(1)
	s.Push(1)
	s.Push(2)
	<-ch
	_ = wait()
	s.Complete(nil)
	if got, _ := drainChannel(s.Subscribe(1)); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Fatalf("late subscriber under full replay = %v", got)
	}
}

func TestReusableStreamErrorReachesEveryConsumer(t *testing.T) {
	boom := errors.New("boom")
	for _, replay := range []StreamReplay{StreamReplayFull, StreamReplayActiveConsumers} {
		s := NewReusableStreamWithReplay[int](replay)
		var wg sync.WaitGroup
		results := make([][]int, 2)
		errs := make([]error, 2)
		for i := range results {
			ch, wait := s.Subscribe(1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i], errs[i] = drainChannel(ch, wait)
			}()
		}
		s.Push(1)
		s.Push(2)
		s.Complete(boom)
		wg.Wait()
		for i := range results {
			if !errors.Is(errs[i], boom) || !reflect.DeepEqual(results[i], []int{1, 2}) {
				t.Fatalf("%s consumer %d = %v, %v", replay, i, results[i], errs[i])
			}
		}
		late, err := drainChannel(s.Subscribe(1))
		if !errors.Is(err, boom) {
			t.Fatalf("%s: late subscriber err = %v", replay, err)
		}
		want := []int{1, 2}
		if replay == StreamReplayActiveConsumers {
			want = []int{}
		}
		if !reflect.DeepEqual(late, want) {
			t.Fatalf("%s: late subscriber = %v, want %v", replay, late, want)
		}
	}
}

func TestReusableStreamFindLastBuffered(t *testing.T) {
	s := streamOf(StreamReplayFull, 1, 2, 3, 4)
	if v, ok := s.FindLastBuffered(func(v int) bool { return v%2 == 1 }); !ok || v != 3 {
		t.Fatalf("FindLastBuffered = %v, %v; want 3", v, ok)
	}
	if _, ok := s.FindLastBuffered(func(v int) bool { return v > 10 }); ok {
		t.Fatalf("FindLastBuffered matched nothing but reported ok")
	}
}
