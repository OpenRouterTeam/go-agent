package agent

import "sync"

// StreamReplay controls how much history a ReusableStream (and a
// ToolEventBroadcaster) retains for consumers that attach later. It mirrors
// upstream's `StreamReplay` (`'full' | 'active-consumers'`).
type StreamReplay string

const (
	// StreamReplayFull retains the complete history so delayed and sequential
	// consumers always replay every value from the beginning. This is the
	// default.
	StreamReplayFull StreamReplay = "full"
	// StreamReplayActiveConsumers compacts history once every attached
	// consumer has advanced past it, bounding memory for long streams. A
	// consumer that attaches later starts at the current trim watermark
	// instead of replaying from the beginning, and once every consumer has
	// departed the unread backlog is released.
	StreamReplayActiveConsumers StreamReplay = "active-consumers"
)

// normalize maps the zero value (and any unrecognized policy) to the
// upstream default, StreamReplayFull.
func (p StreamReplay) normalize() StreamReplay {
	if p == StreamReplayActiveConsumers {
		return StreamReplayActiveConsumers
	}
	return StreamReplayFull
}

// bufferCompactionMinHead mirrors upstream BUFFER_COMPACTION_MIN_HEAD: the
// consumed prefix of the retained buffer is physically reallocated away once
// it is at least this long and makes up at least half of the buffer.
const bufferCompactionMinHead = 1024

// ReusableStream is a fan-out broadcast of a sequence of values that supports
// multiple concurrent consumers, each of which sees every retained value plus
// the terminal error — the Go-idiomatic stand-in for the upstream
// ReusableReadableStream.
//
// Under the default StreamReplayFull policy, new subscribers replay the full
// history. Under StreamReplayActiveConsumers, history already consumed by every
// attached subscriber is dropped and new subscribers start at that watermark.
//
// Each subscriber gets its own goroutine that owns its output channel, so a
// slow consumer never blocks the producer and the producer never sends on a
// channel that is being closed concurrently (which would panic).
type ReusableStream[T any] struct {
	mu     sync.Mutex
	replay StreamReplay
	// buf[head:] are the retained values; buf[head] is at absolute position
	// trimOffset. Consumer positions are absolute.
	buf        []T
	head       int
	trimOffset int
	consumers  map[*streamConsumer[T]]struct{}
	// everSubscribed is set once the first consumer attaches. Before that the
	// backlog IS the catch-up history late joiners replay and is never
	// dropped.
	everSubscribed bool
	done           bool
	err            error
	// wake is closed (and replaced) on every state change so blocked
	// consumers re-check; it is the channel analogue of upstream's
	// notifyAllConsumers.
	wake chan struct{}
}

// streamConsumer is a pull-based reader with an independent absolute read
// position — the analogue of upstream createConsumer(). Subscribe layers a
// channel on top of it.
type streamConsumer[T any] struct {
	r         *ReusableStream[T]
	pos       int  // guarded by r.mu
	cancelled bool // guarded by r.mu
}

// NewReusableStream returns a stream with the default StreamReplayFull policy.
func NewReusableStream[T any]() *ReusableStream[T] {
	return NewReusableStreamWithReplay[T](StreamReplayFull)
}

// NewReusableStreamWithReplay returns a stream using the given replay policy.
// The zero value (or an unrecognized policy) selects StreamReplayFull.
func NewReusableStreamWithReplay[T any](replay StreamReplay) *ReusableStream[T] {
	return &ReusableStream[T]{
		replay:    replay.normalize(),
		consumers: map[*streamConsumer[T]]struct{}{},
		wake:      make(chan struct{}),
	}
}

// Replay reports the stream's replay policy.
func (r *ReusableStream[T]) Replay() StreamReplay { return r.replay }

// notifyLocked wakes every blocked consumer. Caller holds r.mu.
func (r *ReusableStream[T]) notifyLocked() {
	close(r.wake)
	r.wake = make(chan struct{})
}

// Push appends a value and wakes consumers. Pushes after Complete or Cancel
// are ignored.
func (r *ReusableStream[T]) Push(v T) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return
	}
	r.buf = append(r.buf, v)
	r.notifyLocked()
}

// Complete marks the stream finished with err (nil for success). Every
// consumer — attached now or later — drains its remaining retained values and
// then observes err. Only the first Complete/Cancel takes effect.
func (r *ReusableStream[T]) Complete(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return
	}
	r.done = true
	r.err = err
	r.notifyLocked()
}

// Cancel terminates the stream and every consumer (mirrors upstream
// cancel()): attached subscribers stop and their channels close without
// delivering further values, subsequent pushes are ignored, and the retained
// backlog is released regardless of replay policy because nobody can read it
// anymore. Subscribers created afterwards end immediately. Err is unchanged.
func (r *ReusableStream[T]) Cancel() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for c := range r.consumers {
		c.cancelled = true
	}
	clear(r.consumers)
	r.done = true
	r.dropUnreadBacklogLocked()
	r.notifyLocked()
}

// newConsumer attaches a pull consumer. Full-replay consumers start at
// position 0; active-consumer replay starts at the current trim watermark.
func (r *ReusableStream[T]) newConsumer() *streamConsumer[T] {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := &streamConsumer[T]{r: r, pos: r.trimOffset}
	r.consumers[c] = struct{}{}
	r.everSubscribed = true
	return c
}

// next returns the consumer's next value. ok is false once the stream has
// ended (inspect r.Err for the terminal error), the consumer was cancelled, or
// stop was closed while waiting.
func (c *streamConsumer[T]) next(stop <-chan struct{}) (v T, ok bool) {
	r := c.r
	for {
		r.mu.Lock()
		if c.cancelled {
			r.mu.Unlock()
			return v, false
		}
		if idx := r.head + c.pos - r.trimOffset; idx < len(r.buf) {
			v = r.buf[idx]
			c.pos++
			r.trimConsumedLocked()
			r.mu.Unlock()
			return v, true
		}
		if r.done {
			r.mu.Unlock()
			return v, false
		}
		wake := r.wake
		r.mu.Unlock()
		select {
		case <-wake:
		case <-stop:
			return v, false
		}
	}
}

// cancel detaches the consumer (mirrors upstream consumer return()/throw()):
// a pending next wakes and reports done, and the consumer no longer pins any
// backlog. Idempotent.
func (c *streamConsumer[T]) cancel() {
	r := c.r
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.cancelled {
		return
	}
	c.cancelled = true
	if _, ok := r.consumers[c]; ok {
		delete(r.consumers, c)
		r.trimConsumedLocked()
	}
	r.notifyLocked()
}

// trimConsumedLocked drops history every attached consumer has read. It is a
// no-op under StreamReplayFull. Caller holds r.mu.
func (r *ReusableStream[T]) trimConsumedLocked() {
	if r.replay != StreamReplayActiveConsumers {
		return
	}
	if len(r.consumers) == 0 {
		r.dropUnreadBacklogLocked()
		return
	}
	minPos := -1
	for c := range r.consumers {
		if minPos < 0 || c.pos < minPos {
			minPos = c.pos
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
	// Zero the consumed slots so their referents can be collected even before
	// the backing array is reallocated.
	clear(r.buf[r.head:nextHead])
	if nextHead >= bufferCompactionMinHead && nextHead*2 >= len(r.buf) {
		r.buf = append([]T(nil), r.buf[nextHead:]...)
		r.head = 0
		return
	}
	r.head = nextHead
}

// dropUnreadBacklogLocked releases the retained backlog once no consumer can
// ever read it again. Before the first consumer attaches the backlog is kept
// for late joiners. Caller holds r.mu.
func (r *ReusableStream[T]) dropUnreadBacklogLocked() {
	if !r.everSubscribed {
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

// Subscribe returns a channel of values plus a cancel/wait function. The
// channel closes after the stream completes and every retained value has been
// delivered, or once the function is called. The function detaches the
// subscriber (releasing any backlog it pinned) and returns the stream's
// terminal error, or nil if the stream has not failed (yet).
//
// Under StreamReplayActiveConsumers, values handed to the subscriber's
// buffered channel count as consumed by it: the buffer is read-ahead.
func (r *ReusableStream[T]) Subscribe(buffer int) (<-chan T, func() error) {
	if buffer <= 0 {
		buffer = 16
	}
	c := r.newConsumer()
	out := make(chan T, buffer)
	stop := make(chan struct{})
	go func() {
		defer close(out)
		for {
			v, ok := c.next(stop)
			if !ok {
				// Natural end (or stop): detach so a finished subscriber does
				// not linger in the consumer set.
				c.cancel()
				return
			}
			select {
			case out <- v:
			case <-stop:
				return
			}
		}
	}()
	var once sync.Once
	return out, func() error {
		once.Do(func() {
			close(stop)
			c.cancel()
		})
		return r.Err()
	}
}

// Snapshot returns the currently retained values: the full history under
// StreamReplayFull, or the not-yet-compacted suffix under
// StreamReplayActiveConsumers.
func (r *ReusableStream[T]) Snapshot() []T {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]T{}, r.buf[r.head:]...)
}

// FindLastBuffered scans the retained values from the end and returns the
// last one matching pred (mirrors upstream findLastBuffered). It only sees
// what is still retained.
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

func (r *ReusableStream[T]) Err() error { r.mu.Lock(); defer r.mu.Unlock(); return r.err }

// IsComplete reports whether the stream has completed (or been cancelled). A
// fresh consumer created after this point replays the retained buffer without
// waiting on a producer.
func (r *ReusableStream[T]) IsComplete() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.done
}
