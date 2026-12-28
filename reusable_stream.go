package agent

import "sync"

// StreamReplay selects how much history a ReusableStream retains for consumers
// that attach after values have already been pushed.
type StreamReplay string

const (
	// StreamReplayFull retains the complete history, so every consumer sees
	// every value no matter when it subscribes. This is the default.
	StreamReplayFull StreamReplay = "full"
	// StreamReplayActiveConsumers retains only what an attached consumer still
	// has to read, bounding memory by the slowest consumer rather than by the
	// length of the stream. A consumer that subscribes late starts at the oldest
	// value still retained, which may be nothing at all.
	StreamReplayActiveConsumers StreamReplay = "active-consumers"
)

// bufferCompactionMinHead is the number of released slots that must accumulate
// at the front of the buffer before the live tail is copied to a new one.
const bufferCompactionMinHead = 1024

type reusableStreamConfig struct {
	replay StreamReplay
}

// ReusableStreamOption configures NewReusableStream and NewToolEventBroadcaster.
type ReusableStreamOption func(*reusableStreamConfig)

// WithStreamReplay selects the replay retention mode. The empty value means
// StreamReplayFull.
func WithStreamReplay(replay StreamReplay) ReusableStreamOption {
	return func(c *reusableStreamConfig) { c.replay = replay }
}

// ReusableStream is a fan-out broadcast of a sequence of values that supports
// multiple concurrent consumers, each reading at its own pace, plus a terminal
// error. It is the Go-idiomatic stand-in for the upstream
// ReusableReadableStream.
//
// Values live once in a shared buffer; each subscriber has a position in it and
// a goroutine that forwards values to its channel, so a slow consumer never
// blocks the producer.
type ReusableStream[T any] struct {
	mu     sync.Mutex
	replay StreamReplay

	// Subscriber positions are absolute. A value at absolute position p is at
	// buf[head+p-base]; everything before base has been released.
	buf  []T
	head int
	base int

	subs map[*subscriber[T]]struct{}
	done bool
	err  error
}

type subscriber[T any] struct {
	out    chan T
	wake   chan struct{} // capacity 1: new values or completion
	stop   chan struct{} // closed on cancellation
	exited chan struct{} // closed once pump has returned and out is closed

	// Guarded by ReusableStream.mu.
	pos     int // next absolute position to hand to out
	stopped bool
	drained bool // pump delivered everything to out after completion
}

func NewReusableStream[T any](opts ...ReusableStreamOption) *ReusableStream[T] {
	cfg := reusableStreamConfig{replay: StreamReplayFull}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return &ReusableStream[T]{replay: cfg.replay, subs: map[*subscriber[T]]struct{}{}}
}

// Push appends a value. It never blocks on consumers, and is a no-op once the
// stream has completed.
func (r *ReusableStream[T]) Push(v T) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return
	}
	r.trimConsumed()
	r.buf = append(r.buf, v)
	r.wakeAll()
}

// Complete ends the stream. Consumers still receive every value pushed before
// it, then their channel closes and err is reported by the function Subscribe
// returned. Only the first call has any effect.
func (r *ReusableStream[T]) Complete(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return
	}
	r.done = true
	r.err = err
	r.trimConsumed()
	r.wakeAll()
}

// Cancel terminates the stream, detaches every consumer, and releases all
// retained history in either replay mode. Values not yet read are discarded,
// and later subscribers receive an already closed channel. An error recorded by
// an earlier Complete is preserved.
func (r *ReusableStream[T]) Cancel() {
	r.mu.Lock()
	r.done = true
	subs := make([]*subscriber[T], 0, len(r.subs))
	for s := range r.subs {
		s.halt()
		subs = append(subs, s)
	}
	clear(r.subs)
	r.releaseAll()
	r.mu.Unlock()
	for _, s := range subs {
		s.discard()
	}
}

// Subscribe attaches a consumer and returns its channel plus a function that
// detaches it and reports the stream's terminal error (nil while the stream is
// still running). Call the function when done reading, including when stopping
// early: it releases the consumer's goroutine and closes the channel, and any
// values not yet received are discarded.
//
// With StreamReplayFull the consumer starts at the first value. With
// StreamReplayActiveConsumers it starts at the oldest value still retained; the
// terminal error is reported even when all history has been released.
func (r *ReusableStream[T]) Subscribe(buffer int) (<-chan T, func() error) {
	if buffer <= 0 {
		buffer = 16
	}
	s := &subscriber[T]{
		out:    make(chan T, buffer),
		wake:   make(chan struct{}, 1),
		stop:   make(chan struct{}),
		exited: make(chan struct{}),
	}

	r.mu.Lock()
	r.trimConsumed()
	s.pos = r.base
	r.subs[s] = struct{}{}
	r.mu.Unlock()

	go r.pump(s)

	return s.out, func() error {
		r.mu.Lock()
		s.halt()
		r.detach(s)
		err := r.err
		r.mu.Unlock()
		s.discard()
		return err
	}
}

// Snapshot returns a copy of the retained history: everything pushed with
// StreamReplayFull, only the unreleased tail with StreamReplayActiveConsumers.
func (r *ReusableStream[T]) Snapshot() []T {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.trimConsumed()
	return append([]T{}, r.buf[r.head:]...)
}

// FindLastBuffered returns the most recent retained value matching pred. pred
// must not call back into the stream.
func (r *ReusableStream[T]) FindLastBuffered(pred func(T) bool) (T, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.trimConsumed()
	for i := len(r.buf) - 1; i >= r.head; i-- {
		if pred(r.buf[i]) {
			return r.buf[i], true
		}
	}
	var zero T
	return zero, false
}

func (r *ReusableStream[T]) Err() error { r.mu.Lock(); defer r.mu.Unlock(); return r.err }

// IsComplete reports whether the stream has ended. A consumer created after
// this point replays whatever history is retained without waiting on a
// producer.
func (r *ReusableStream[T]) IsComplete() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.done
}

// end is the absolute position after the last buffered value.
func (r *ReusableStream[T]) end() int { return r.base + len(r.buf) - r.head }

func (r *ReusableStream[T]) wakeAll() {
	for s := range r.subs {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

func (r *ReusableStream[T]) detach(s *subscriber[T]) {
	if _, attached := r.subs[s]; !attached {
		return
	}
	delete(r.subs, s)
	r.afterDetach()
}

// afterDetach releases history no consumer can read again. It runs only when a
// consumer leaves: values pushed while nobody is attached are catch-up history
// for the next one, so they are kept.
func (r *ReusableStream[T]) afterDetach() {
	if r.replay != StreamReplayActiveConsumers {
		return
	}
	if len(r.subs) == 0 {
		r.releaseAll()
		return
	}
	r.trimConsumed()
}

// trimConsumed forgets consumers that have read everything and, in
// active-consumers mode, releases values every remaining consumer has read.
// Values sitting unread in a consumer's channel count as unread.
func (r *ReusableStream[T]) trimConsumed() {
	if len(r.subs) == 0 {
		return
	}
	low := r.end()
	for s := range r.subs {
		unread := len(s.out)
		if s.drained && unread == 0 {
			delete(r.subs, s)
			continue
		}
		low = min(low, s.pos-unread)
	}
	if r.replay != StreamReplayActiveConsumers || low <= r.base {
		return
	}

	next := r.head + low - r.base
	r.base = low
	clear(r.buf[r.head:next])
	r.head = next
	switch {
	case r.head == len(r.buf):
		r.resetBuffer()
	case r.head >= bufferCompactionMinHead && r.head*2 >= len(r.buf):
		// Copy only once the released prefix is at least as long as the live
		// tail, which keeps the cost amortised constant per value.
		r.buf = append([]T(nil), r.buf[r.head:]...)
		r.head = 0
	}
}

func (r *ReusableStream[T]) releaseAll() {
	r.base = r.end()
	clear(r.buf)
	r.resetBuffer()
}

// resetBuffer empties an already cleared buffer, keeping only a small backing
// array for reuse.
func (r *ReusableStream[T]) resetBuffer() {
	r.head = 0
	if cap(r.buf) > bufferCompactionMinHead {
		r.buf = nil
		return
	}
	r.buf = r.buf[:0]
}

// pump is the only goroutine that sends on or closes s.out.
func (r *ReusableStream[T]) pump(s *subscriber[T]) {
	defer close(s.exited)
	defer close(s.out)
	for {
		r.mu.Lock()
		if s.stopped {
			r.mu.Unlock()
			return
		}
		if s.pos == r.end() {
			if r.done {
				s.drained = true
				r.trimConsumed()
				r.mu.Unlock()
				return
			}
			r.mu.Unlock()
			select {
			case <-s.wake:
			case <-s.stop:
				return
			}
			continue
		}

		v := r.buf[r.head+s.pos-r.base]
		// Sending under the lock when there is room keeps pos exact, so a
		// consumer that has received a value observes it as read.
		select {
		case s.out <- v:
			s.pos++
			r.trimConsumed()
			r.mu.Unlock()
			continue
		default:
		}
		r.mu.Unlock()

		// The channel is full. Until pos is advanced below, a value may look
		// unread after it was received; that only delays its release.
		select {
		case s.out <- v:
			r.mu.Lock()
			s.pos++
			r.trimConsumed()
			r.mu.Unlock()
		case <-s.stop:
			return
		}
	}
}

// halt tells the pump to exit. The stream's mutex must be held.
func (s *subscriber[T]) halt() {
	if !s.stopped {
		s.stopped = true
		close(s.stop)
	}
}

// discard waits for a halted pump to exit and drops undelivered values, so the
// consumer observes a closed channel from here on.
func (s *subscriber[T]) discard() {
	<-s.exited
	for range s.out {
	}
}
