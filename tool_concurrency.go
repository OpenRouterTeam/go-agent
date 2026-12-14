package agent

import (
	"container/list"
	"context"
	"sync"
)

// Minimal FIFO semaphore used to bound tool-execution concurrency.
//
// Three gates exist per run:
//   - the round gate (ToolConcurrency round) — bounds simultaneous tool
//     executions within a round;
//   - per-tool gates (a tool's MaxConcurrency) — bound simultaneous
//     executions of one tool across the run;
//   - the background pool (ToolConcurrency background) — bounds detached
//     background-tool work that escaped the round barrier.
//
// Waiters are released strictly FIFO so a burst of calls cannot starve an
// earlier one.

// DefaultBackgroundToolConcurrency is the background pool's cap when the
// caller does not configure one. Upstream: `concurrency.background ?? 16` —
// detached work has no round to bound it, so the pool is always capped.
const DefaultBackgroundToolConcurrency = 16

// SemaphoreRelease frees a slot acquired via Semaphore.Acquire. Idempotent:
// releasing twice does not free two slots. Safe for concurrent use.
type SemaphoreRelease func()

// Semaphore is a counting semaphore with FIFO waiters. A nil *Semaphore is
// valid and unbounded: Acquire succeeds immediately with a no-op release.
type Semaphore struct {
	mu        sync.Mutex
	available int
	waiters   *list.List // of *semaphoreWaiter
}

type semaphoreWaiter struct {
	ready   chan struct{}
	granted bool
}

// NewSemaphore returns a semaphore admitting at most limit concurrent
// holders. limit <= 0 means unbounded and returns nil (a no-op semaphore).
//
// Divergence: upstream throws on a non-positive limit; the Go port maps it
// to "no gate", which is how every engine call site treats an absent limit.
func NewSemaphore(limit int) *Semaphore {
	if limit <= 0 {
		return nil
	}
	return &Semaphore{available: limit, waiters: list.New()}
}

func noopSemaphoreRelease() {}

// Acquire takes one slot. It returns immediately when a slot is free,
// otherwise it queues FIFO until a slot is handed over or ctx is done. On
// ctx cancellation the waiter leaves the queue and ctx's error is returned
// (a slot granted concurrently with cancellation is passed on, never lost).
func (s *Semaphore) Acquire(ctx context.Context) (SemaphoreRelease, error) {
	if s == nil {
		return noopSemaphoreRelease, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.available > 0 && s.waiters.Len() == 0 {
		s.available--
		s.mu.Unlock()
		return s.makeRelease(), nil
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	w := &semaphoreWaiter{ready: make(chan struct{})}
	elem := s.waiters.PushBack(w)
	s.mu.Unlock()

	select {
	case <-w.ready:
		return s.makeRelease(), nil
	case <-ctx.Done():
		s.mu.Lock()
		if w.granted {
			// The slot was handed to us while we were giving up: pass it on.
			s.mu.Unlock()
			s.makeRelease()()
			return nil, ctx.Err()
		}
		s.waiters.Remove(elem)
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

// TryAcquire takes a slot only when one is free right now (no queueing).
func (s *Semaphore) TryAcquire() (SemaphoreRelease, bool) {
	if s == nil {
		return noopSemaphoreRelease, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.available > 0 && s.waiters.Len() == 0 {
		s.available--
		return s.makeRelease(), true
	}
	return nil, false
}

// Available reports the number of free slots (diagnostics/tests). A nil
// semaphore reports -1 (unbounded).
func (s *Semaphore) Available() int {
	if s == nil {
		return -1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.available
}

// Waiting reports the number of queued waiters (diagnostics/tests).
func (s *Semaphore) Waiting() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waiters.Len()
}

func (s *Semaphore) makeRelease() SemaphoreRelease {
	var once sync.Once
	return func() {
		once.Do(s.release)
	}
}

func (s *Semaphore) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if front := s.waiters.Front(); front != nil {
		// Hand the slot directly to the next waiter (no available++/-- churn).
		w := s.waiters.Remove(front).(*semaphoreWaiter)
		w.granted = true
		close(w.ready)
		return
	}
	s.available++
}

// AcquireAll acquires multiple gates in the given (fixed) order and returns a
// single release that frees them in reverse order. Nil gates are skipped.
// Callers MUST pass gates in a globally consistent order (round gate before
// per-tool gate) — fixed ordering is what makes multi-gate acquisition
// deadlock-free. When ctx ends mid-acquisition every gate already held is
// released (reverse order) and ctx's error is returned.
func AcquireAll(ctx context.Context, gates ...*Semaphore) (SemaphoreRelease, error) {
	releases := make([]SemaphoreRelease, 0, len(gates))
	releaseAll := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for _, gate := range gates {
		if gate == nil {
			continue
		}
		release, err := gate.Acquire(ctx)
		if err != nil {
			releaseAll()
			return nil, err
		}
		releases = append(releases, release)
	}
	var once sync.Once
	return func() { once.Do(releaseAll) }, nil
}
