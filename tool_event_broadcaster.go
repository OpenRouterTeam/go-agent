package agent

// ToolEventBroadcaster is a push-based fan-out of tool stream events to
// multiple concurrent consumers (the analogue of upstream
// ToolEventBroadcaster). Full replay is the default; StreamReplayActiveConsumers
// compacts events once every attached consumer has read them.
type ToolEventBroadcaster struct {
	stream *ReusableStream[ToolStreamEvent]
}

// NewToolEventBroadcaster returns a broadcaster with the default
// StreamReplayFull policy.
func NewToolEventBroadcaster() *ToolEventBroadcaster {
	return NewToolEventBroadcasterWithReplay(StreamReplayFull)
}

// NewToolEventBroadcasterWithReplay returns a broadcaster using the given
// replay policy (the zero value selects StreamReplayFull).
func NewToolEventBroadcasterWithReplay(replay StreamReplay) *ToolEventBroadcaster {
	return &ToolEventBroadcaster{stream: NewReusableStreamWithReplay[ToolStreamEvent](replay)}
}

func (b *ToolEventBroadcaster) Push(event ToolStreamEvent) { b.stream.Push(event) }
func (b *ToolEventBroadcaster) Complete()                  { b.stream.Complete(nil) }
func (b *ToolEventBroadcaster) Error(err error)            { b.stream.Complete(err) }
func (b *ToolEventBroadcaster) Subscribe() (<-chan ToolStreamEvent, func() error) {
	return b.stream.Subscribe(32)
}
func (b *ToolEventBroadcaster) Snapshot() []ToolStreamEvent { return b.stream.Snapshot() }

// Replay reports the broadcaster's replay policy.
func (b *ToolEventBroadcaster) Replay() StreamReplay { return b.stream.Replay() }
