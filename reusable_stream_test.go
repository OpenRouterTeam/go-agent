package agent

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
)

func activeConsumersStream() *ReusableStream[int] {
	return NewReusableStream[int](WithStreamReplay(StreamReplayActiveConsumers))
}

func pushAll[T any](s *ReusableStream[T], values ...T) {
	for _, v := range values {
		s.Push(v)
	}
}

// drain reads ch until it closes.
func drain[T any](ch <-chan T) []T {
	out := []T{}
	for v := range ch {
		out = append(out, v)
	}
	return out
}

func wantValues[T comparable](t *testing.T, label string, got []T, want ...T) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

func wantNext[T comparable](t *testing.T, ch <-chan T, want T) {
	t.Helper()
	got, ok := <-ch
	if !ok || got != want {
		t.Fatalf("next = %v (open=%v), want %v", got, ok, want)
	}
}

func wantClosed[T any](t *testing.T, ch <-chan T) {
	t.Helper()
	if v, ok := <-ch; ok {
		t.Fatalf("channel yielded %v, want closed", v)
	}
}

func TestStreamReplayLiteralsMatchUpstream(t *testing.T) {
	if StreamReplayFull != "full" || StreamReplayActiveConsumers != "active-consumers" {
		t.Fatalf("literals = %q, %q", StreamReplayFull, StreamReplayActiveConsumers)
	}
}

func TestReusableStreamFullReplayForSequentialConsumers(t *testing.T) {
	for name, stream := range map[string]*ReusableStream[int]{
		"default":  NewReusableStream[int](),
		"explicit": NewReusableStream[int](WithStreamReplay(StreamReplayFull)),
	} {
		t.Run(name, func(t *testing.T) {
			pushAll(stream, 1, 2, 3)
			stream.Complete(nil)
			for range 2 {
				ch, stop := stream.Subscribe(0)
				wantValues(t, "replay", drain(ch), 1, 2, 3)
				if err := stop(); err != nil {
					t.Fatalf("err = %v", err)
				}
			}
			wantValues(t, "Snapshot", stream.Snapshot(), 1, 2, 3)
		})
	}
}

func TestReusableStreamActiveConsumersFollowsSlowest(t *testing.T) {
	stream := activeConsumersStream()
	fast, stopFast := stream.Subscribe(0)
	slow, stopSlow := stream.Subscribe(0)
	defer stopSlow()
	pushAll(stream, 1, 2)
	wantNext(t, fast, 1)
	wantNext(t, fast, 2)
	stopFast()

	wantValues(t, "retained for slow consumer", stream.Snapshot(), 1, 2)
	wantNext(t, slow, 1)
	wantNext(t, slow, 2)
	stream.Complete(nil)
	wantClosed(t, slow)
}

func TestReusableStreamActiveConsumersDropsBacklogWhenAllDepart(t *testing.T) {
	stream := activeConsumersStream()
	only, stop := stream.Subscribe(0)
	pushAll(stream, 1, 2)
	// Leave 2 unread: departure must release it too.
	wantNext(t, only, 1)
	stop()
	if v, ok := stream.FindLastBuffered(func(int) bool { return true }); ok {
		t.Fatalf("backlog still holds %d", v)
	}

	stream.Push(3)
	late, stopLate := stream.Subscribe(0)
	defer stopLate()
	wantNext(t, late, 3)
}

func TestReusableStreamActiveConsumersCaughtUpLeavesNothing(t *testing.T) {
	stream := activeConsumersStream()
	boom := errors.New("boom")
	pushAll(stream, 1, 2)
	stream.Complete(boom)

	// History pushed before the first consumer is catch-up history.
	first, _ := stream.Subscribe(0)
	wantValues(t, "first", drain(first), 1, 2)

	// The first consumer never called its stop function; reading to the end is
	// enough to release history. The terminal error is still reported.
	late, stop := stream.Subscribe(0)
	wantValues(t, "late", drain(late))
	if err := stop(); err != boom {
		t.Fatalf("late err = %v, want %v", err, boom)
	}
}

func TestReusableStreamActiveConsumersJoinsAtWatermark(t *testing.T) {
	stream := activeConsumersStream()
	pushAll(stream, 1, 2, 3)
	stream.Complete(nil)
	first, stopFirst := stream.Subscribe(0)
	defer stopFirst()
	wantNext(t, first, 1)
	second, stopSecond := stream.Subscribe(0)
	defer stopSecond()
	wantValues(t, "first", drain(first), 2, 3)
	wantValues(t, "second", drain(second), 2, 3)
}

func TestReusableStreamActiveConsumersThroughRepeatedCompaction(t *testing.T) {
	const total = 2500
	want := make([]int, total)
	for i := range want {
		want[i] = i
	}

	t.Run("backlog", func(t *testing.T) {
		stream := activeConsumersStream()
		pushAll(stream, want...)
		stream.Complete(nil)
		ch, stop := stream.Subscribe(1)
		defer stop()
		wantValues(t, "values", drain(ch), want...)
		late, stopLate := stream.Subscribe(1)
		defer stopLate()
		wantValues(t, "late", drain(late))
	})

	t.Run("lagging consumer bounds retention", func(t *testing.T) {
		const lag, buffer = 100, 4
		stream := activeConsumersStream()
		ch, stop := stream.Subscribe(buffer)
		defer stop()
		got := make([]int, 0, total)
		for i := range total {
			stream.Push(i)
			if i < lag {
				continue
			}
			got = append(got, <-ch)
			// One extra slot for a value whose hand-off is still being recorded.
			if n := len(stream.Snapshot()); n > lag+buffer+1 {
				t.Fatalf("after %d pushes %d values retained", i+1, n)
			}
		}
		stream.Complete(nil)
		wantValues(t, "values", append(got, drain(ch)...), want...)
	})
}

// Upstream's isTerminalValue cases: here the producer completes the stream after
// the terminal value, which is delivered last and followed by nothing.
func TestReusableStreamNothingFollowsTerminalValue(t *testing.T) {
	stream := NewReusableStream[int]()
	ch, stop := stream.Subscribe(0)
	defer stop()
	pushAll(stream, 1, 2)
	if stream.IsComplete() {
		t.Fatal("complete before Complete")
	}
	stream.Complete(nil)
	stream.Push(3)
	stream.Complete(errors.New("too late"))
	if !stream.IsComplete() {
		t.Fatal("not complete after Complete")
	}
	wantValues(t, "values", drain(ch), 1, 2)
	if err := stream.Err(); err != nil {
		t.Fatalf("second Complete replaced the outcome: %v", err)
	}
}

func TestReusableStreamStopWakesPendingReceive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := NewReusableStream[int]()
		ch, stop := stream.Subscribe(0)
		stream.Push(1)
		wantNext(t, ch, 1)
		pending := make(chan bool, 1)
		go func() {
			_, ok := <-ch
			pending <- ok
		}()
		synctest.Wait()
		stop()
		if <-pending {
			t.Fatal("pending receive yielded a value after stop")
		}
	})
}

// synctest.Test fails if any goroutine started inside it is still blocked when
// the test function returns, so these cases detect a leaked pump.
func TestReusableStreamStopReleasesBlockedPump(t *testing.T) {
	for _, replay := range []StreamReplay{StreamReplayFull, StreamReplayActiveConsumers} {
		t.Run(string(replay), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stream := NewReusableStream[int](WithStreamReplay(replay))
				ch, stop := stream.Subscribe(1)
				pushAll(stream, 1, 2, 3, 4)
				synctest.Wait() // the pump is now blocked on a full channel
				if err := stop(); err != nil {
					t.Fatalf("err = %v", err)
				}
				wantClosed(t, ch)
				boom := errors.New("boom")
				stream.Complete(boom)
				if err := stop(); err != boom {
					t.Fatalf("second stop err = %v, want %v", err, boom)
				}
			})
		})
	}
}

func TestReusableStreamCancelSettlesConsumersAndReleasesHistory(t *testing.T) {
	for _, replay := range []StreamReplay{StreamReplayFull, StreamReplayActiveConsumers} {
		t.Run(string(replay), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stream := NewReusableStream[int](WithStreamReplay(replay))
				blocked, stopBlocked := stream.Subscribe(1)
				pushAll(stream, 1, 2, 3)
				synctest.Wait()

				stream.Cancel()
				wantClosed(t, blocked)
				if v, ok := stream.FindLastBuffered(func(int) bool { return true }); ok {
					t.Fatalf("backlog still holds %d", v)
				}
				stream.Push(4)
				fresh, stopFresh := stream.Subscribe(0)
				wantClosed(t, fresh)
				if err := errors.Join(stopBlocked(), stopFresh()); err != nil {
					t.Fatalf("err = %v", err)
				}
				stream.Cancel()
			})
		})
	}
}

func TestReusableStreamCancelKeepsEarlierError(t *testing.T) {
	stream := NewReusableStream[int]()
	boom := errors.New("boom")
	stream.Push(1)
	stream.Complete(boom)
	stream.Cancel()
	ch, stop := stream.Subscribe(0)
	wantClosed(t, ch)
	if err := stop(); err != boom {
		t.Fatalf("err = %v, want %v", err, boom)
	}
}

func TestReusableStreamFindLastBuffered(t *testing.T) {
	stream := NewReusableStream[int]()
	pushAll(stream, 1, 2, 3, 4, 5)
	if v, ok := stream.FindLastBuffered(func(v int) bool { return v%2 == 0 }); !ok || v != 4 {
		t.Fatalf("last even = %d, %v; want 4", v, ok)
	}
	if v, ok := stream.FindLastBuffered(func(v int) bool { return v > 5 }); ok {
		t.Fatalf("unexpected match %d", v)
	}
}

func TestReusableStreamConcurrentConsumers(t *testing.T) {
	const total, readers = 3000, 6
	for _, replay := range []StreamReplay{StreamReplayFull, StreamReplayActiveConsumers} {
		t.Run(string(replay), func(t *testing.T) {
			stream := NewReusableStream[int](WithStreamReplay(replay))
			boom := errors.New("boom")
			var wg sync.WaitGroup
			for i := range readers {
				ch, stop := stream.Subscribe(i + 1)
				wg.Go(func() {
					want := 0
					for v := range ch {
						if v != want {
							t.Errorf("reader %d got %d, want %d", i, v, want)
							break
						}
						want++
					}
					if err := stop(); want == total && err != boom {
						t.Errorf("reader %d err = %v", i, err)
					}
					if want != total {
						t.Errorf("reader %d stopped at %d", i, want)
					}
				})
			}
			// Consumers that join late and leave early must see a gapless run.
			wg.Go(func() {
				for range 50 {
					ch, stop := stream.Subscribe(2)
					prev, ok := <-ch
					for range 5 {
						if !ok {
							break
						}
						var v int
						if v, ok = <-ch; ok && v != prev+1 {
							t.Errorf("gap: %d after %d", v, prev)
						}
						prev = v
					}
					stop()
				}
			})
			for i := range total {
				stream.Push(i)
			}
			stream.Complete(boom)
			wg.Wait()
		})
	}
}
