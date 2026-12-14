package agent

import "sync"

// StreamReplay selects how much history a ReusableStream (or
// ToolEventBroadcaster) retains for subscribers that attach later.
type StreamReplay string

const (
	// StreamReplayFull retains the entire history: every subscriber, no
	// matter when it attaches, replays everything from the first value.
	// This is the default.
	StreamReplayFull StreamReplay = "full"
	// StreamReplayActiveConsumers retains only values that have not yet been
	// delivered to every currently-attached subscriber. A subscriber that
	// attaches later starts at the current trim watermark (the position of
	// the slowest attached subscriber) instead of replaying from the start.
	// Before any subscriber has ever attached the full backlog is retained;
	// once every subscriber has departed the backlog is dropped.
	StreamReplayActiveConsumers StreamReplay = "active-consumers"
)

// ReusableStreamOptions configures NewReusableStreamWithOptions.
type ReusableStreamOptions struct {
	// Replay is the replay policy. Empty (or unknown) means StreamReplayFull.
	Replay StreamReplay
}

// bufferCompactionMinHead mirrors upstream BUFFER_COMPACTION_MIN_HEAD: the
// consumed prefix is physically sliced off only once it is at least this
// long and at least half the buffer, amortizing the copy.
const bufferCompactionMinHead = 1024

// ReusableStream is a fan-out broadcast of a sequence of values that supports
// multiple concurrent consumers, each of which sees every value (from its
// start position) plus the terminal error — the Go-idiomatic stand-in for the
// upstream ReusableReadableStream. In the default full-replay mode new
// subscribers replay the full history.
//
// Each subscriber gets its own pump goroutine that reads from the shared
// buffer at its own absolute position, so a slow consumer never blocks the
// producer and the producer never sends on a channel that is being closed
// concurrently (only the pump sends on / closes its output channel).
type ReusableStream[T any] struct {
	mu     sync.Mutex
	cond   *sync.Cond
	replay StreamReplay

	// buf[head:] holds retained values. Subscriber positions are absolute:
	// buffer index = head + pos - trimOffset.
	buf        []T
	head       int
	trimOffset int

	subs       map[*subscriber[T]]struct{}
	everSubbed bool
	done       bool
	err        error
}

type subscriber[T any] struct {
	pos      int  // absolute position of the next value to deliver
	closed   bool // unsubscribed/cancelled
	out      chan T
	stop     chan struct{}
	stopOnce sync.Once
}

// NewReusableStream returns a stream with full replay (StreamReplayFull).
func NewReusableStream[T any]() *ReusableStream[T] {
	return NewReusableStreamWithOptions[T](ReusableStreamOptions{})
}

// NewReusableStreamWithOptions returns a stream with the given replay policy.
func NewReusableStreamWithOptions[T any](opts ReusableStreamOptions) *ReusableStream[T] {
	replay := opts.Replay
	if replay != StreamReplayActiveConsumers {
		replay = StreamReplayFull
	}
	r := &ReusableStream[T]{replay: replay, subs: map[*subscriber[T]]struct{}{}}
	r.cond = sync.NewCond(&r.mu)
	return r
}

// Replay reports the stream's replay policy.
func (r *ReusableStream[T]) Replay() StreamReplay { return r.replay }

func (r *ReusableStream[T]) Push(v T) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return
	}
	r.buf = append(r.buf, v)
	r.cond.Broadcast()
}

func (r *ReusableStream[T]) Complete(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return
	}
	r.done = true
	r.err = err
	r.cond.Broadcast()
}

// Subscribe returns a channel of values plus a cancel/wait function that returns
// the terminal error after the stream completes (or the consumer stops early).
// Calling the returned function detaches the subscriber, closes its channel and
// (in active-consumers mode) releases any backlog only it was holding.
func (r *ReusableStream[T]) Subscribe(buffer int) (<-chan T, func() error) {
	if buffer <= 0 {
		buffer = 16
	}
	s := &subscriber[T]{out: make(chan T, buffer), stop: make(chan struct{})}

	r.mu.Lock()
	s.pos = r.trimOffset
	r.subs[s] = struct{}{}
	r.everSubbed = true
	r.mu.Unlock()

	go r.pump(s)

	return s.out, func() error {
		r.mu.Lock()
		s.closed = true
		r.detachLocked(s)
		err := r.err
		r.cond.Broadcast()
		r.mu.Unlock()
		s.stopOnce.Do(func() { close(s.stop) })
		return err
	}
}

// pump is the single goroutine that owns s.out; it is the only place that
// sends on or closes it, eliminating send-on-closed races.
func (r *ReusableStream[T]) pump(s *subscriber[T]) {
	defer close(s.out)
	for {
		r.mu.Lock()
		for !s.closed && !r.done && r.head+s.pos-r.trimOffset >= len(r.buf) {
			r.cond.Wait()
		}
		if s.closed {
			r.mu.Unlock()
			return
		}
		idx := r.head + s.pos - r.trimOffset
		if idx >= len(r.buf) { // done and drained
			r.detachLocked(s)
			r.mu.Unlock()
			return
		}
		v := r.buf[idx]
		// Advance before the send so that once the consumer has received a
		// value, the stream already accounts for it as delivered.
		s.pos++
		r.trimLocked()
		r.mu.Unlock()

		select {
		case s.out <- v:
		case <-s.stop:
			return
		}
	}
}

// detachLocked removes s from the active set and compacts. r.mu must be held.
func (r *ReusableStream[T]) detachLocked(s *subscriber[T]) {
	if _, ok := r.subs[s]; !ok {
		return
	}
	delete(r.subs, s)
	r.trimLocked()
}

// trimLocked drops values already delivered to every attached subscriber
// (active-consumers mode only). r.mu must be held.
func (r *ReusableStream[T]) trimLocked() {
	if r.replay != StreamReplayActiveConsumers {
		return
	}
	if len(r.subs) == 0 {
		r.dropUnreadBacklogLocked()
		return
	}
	minPos := -1
	for s := range r.subs {
		if minPos < 0 || s.pos < minPos {
			minPos = s.pos
		}
	}
	nextHead := r.head + minPos - r.trimOffset
	if nextHead <= r.head {
		return
	}
	r.trimOffset = minPos
	if nextHead == len(r.buf) {
		r.buf = nil
		r.head = 0
		return
	}
	var zero T
	for i := r.head; i < nextHead; i++ {
		r.buf[i] = zero // release references held by consumed slots
	}
	if nextHead >= bufferCompactionMinHead && nextHead*2 >= len(r.buf) {
		r.buf = append([]T(nil), r.buf[nextHead:]...)
		r.head = 0
		return
	}
	r.head = nextHead
}

// dropUnreadBacklogLocked drops the retained backlog once no subscriber can
// read it again. Before the first subscriber attaches the backlog is the
// catch-up history late joiners replay, so it is kept. r.mu must be held.
func (r *ReusableStream[T]) dropUnreadBacklogLocked() {
	if !r.everSubbed {
		return
	}
	dropped := len(r.buf) - r.head
	if dropped == 0 {
		return
	}
	r.trimOffset += dropped
	r.buf = nil
	r.head = 0
}

// Snapshot returns a copy of the retained history. In full-replay mode this
// is everything pushed; in active-consumers mode it is only the retained
// (not yet universally delivered) backlog.
func (r *ReusableStream[T]) Snapshot() []T {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]T{}, r.buf[r.head:]...)
}

// FindLastBuffered scans the retained buffer from the end and returns the
// last value matching pred.
func (r *ReusableStream[T]) FindLastBuffered(pred func(T) bool) (T, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.buf) - 1; i >= r.head; i-- {
		if pred(r.buf[i]) {
			return r.buf[i], true
		}
	}
	var zero T
	return zero, false
}

// retainedLen reports the number of retained values (for tests).
func (r *ReusableStream[T]) retainedLen() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.buf) - r.head
}

func (r *ReusableStream[T]) Err() error { r.mu.Lock(); defer r.mu.Unlock(); return r.err }

// IsComplete reports whether the source has been fully read into the
// buffer. A fresh consumer created after this point replays the retained
// buffer without waiting on a producer.
func (r *ReusableStream[T]) IsComplete() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.done
}
