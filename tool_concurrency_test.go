package agent

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
)

// semTestWaitFor spins (yielding, no sleeps) until cond holds.
func semTestWaitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; !cond(); i++ {
		if i > 50_000_000 {
			t.Fatal("condition never became true")
		}
		runtime.Gosched()
	}
}

func TestSemaphoreNilIsUnbounded(t *testing.T) {
	if NewSemaphore(0) != nil || NewSemaphore(-3) != nil {
		t.Fatal("non-positive limit must yield a nil (unbounded) semaphore")
	}
	var s *Semaphore
	for i := 0; i < 100; i++ {
		release, err := s.Acquire(context.Background())
		if err != nil || release == nil {
			t.Fatalf("nil semaphore acquire: %v", err)
		}
		release()
	}
	if s.Available() != -1 || s.Waiting() != 0 {
		t.Fatal("nil semaphore diagnostics")
	}
}

func TestSemaphoreBoundsHoldersAndReleaseIsIdempotent(t *testing.T) {
	s := NewSemaphore(2)
	r1, _ := s.Acquire(context.Background())
	r2, _ := s.Acquire(context.Background())
	if _, ok := s.TryAcquire(); ok {
		t.Fatal("third holder admitted past limit 2")
	}
	r1()
	r1() // idempotent: must not free two slots
	if got := s.Available(); got != 1 {
		t.Fatalf("available after double release = %d, want 1", got)
	}
	r3, ok := s.TryAcquire()
	if !ok {
		t.Fatal("slot should be free")
	}
	if _, ok := s.TryAcquire(); ok {
		t.Fatal("double release freed two slots")
	}
	r2()
	r3()
	if s.Available() != 2 {
		t.Fatalf("available = %d, want 2", s.Available())
	}
}

func TestSemaphoreFIFOWaiters(t *testing.T) {
	s := NewSemaphore(1)
	hold, _ := s.Acquire(context.Background())

	const n = 5
	order := make(chan int, n)
	releases := make(chan SemaphoreRelease, n)
	for i := 0; i < n; i++ {
		i := i
		go func() {
			r, err := s.Acquire(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			order <- i
			releases <- r
		}()
		semTestWaitFor(t, func() bool { return s.Waiting() == i+1 })
	}
	hold()
	for want := 0; want < n; want++ {
		got := <-order
		if got != want {
			t.Fatalf("waiter %d released out of FIFO order (want %d)", got, want)
		}
		(<-releases)()
	}
	if s.Available() != 1 {
		t.Fatalf("available = %d, want 1", s.Available())
	}
}

func TestSemaphoreAcquireContextCancel(t *testing.T) {
	s := NewSemaphore(1)
	hold, _ := s.Acquire(context.Background())

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := s.Acquire(ctx)
		errCh <- err
	}()
	semTestWaitFor(t, func() bool { return s.Waiting() == 1 })
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if s.Waiting() != 0 {
		t.Fatal("cancelled waiter still queued")
	}
	hold()
	if s.Available() != 1 {
		t.Fatalf("slot lost after cancelled waiter: available = %d", s.Available())
	}

	// Already-cancelled ctx with no free slot fails fast.
	hold, _ = s.Acquire(context.Background())
	if _, err := s.Acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled acquire err = %v", err)
	}
	hold()
}

func TestAcquireAllOrderAndReverseRelease(t *testing.T) {
	round := NewSemaphore(1)
	perTool := NewSemaphore(1)
	release, err := AcquireAll(context.Background(), round, nil, perTool)
	if err != nil {
		t.Fatal(err)
	}
	if round.Available() != 0 || perTool.Available() != 0 {
		t.Fatal("both gates should be held")
	}
	release()
	release() // idempotent
	if round.Available() != 1 || perTool.Available() != 1 {
		t.Fatal("gates not released")
	}
	// No gates at all is fine.
	release, err = AcquireAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	release()
}

func TestAcquireAllReleasesHeldGatesOnCancel(t *testing.T) {
	round := NewSemaphore(1)
	perTool := NewSemaphore(1)
	holdTool, _ := perTool.Acquire(context.Background())

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := AcquireAll(ctx, round, perTool)
		errCh <- err
	}()
	semTestWaitFor(t, func() bool { return perTool.Waiting() == 1 })
	if round.Available() != 0 {
		t.Fatal("round gate should be held while waiting on per-tool gate")
	}
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if round.Available() != 1 {
		t.Fatal("round gate leaked after cancelled AcquireAll")
	}
	holdTool()
}

func TestAcquireAllFixedOrderIsDeadlockFree(t *testing.T) {
	round := NewSemaphore(2)
	gates := []*Semaphore{NewSemaphore(1), NewSemaphore(1)}
	var wg sync.WaitGroup
	var mu sync.Mutex
	active := map[int]int{}
	for i := 0; i < 64; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			tool := i % 2
			release, err := AcquireAll(context.Background(), round, gates[tool])
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			active[tool]++
			if active[tool] > 1 {
				t.Errorf("per-tool gate %d exceeded", tool)
			}
			active[tool]--
			mu.Unlock()
			release()
		}()
	}
	wg.Wait()
	if round.Available() != 2 || gates[0].Available() != 1 || gates[1].Available() != 1 {
		t.Fatal("gates not fully released")
	}
}

func TestDefaultBackgroundToolConcurrency(t *testing.T) {
	if DefaultBackgroundToolConcurrency != 16 {
		t.Fatalf("default background pool = %d, want 16", DefaultBackgroundToolConcurrency)
	}
}
