package agent

// ToolEventBroadcaster fans tool stream events out to multiple concurrent
// subscribers. Full replay is the default; active-consumers replay compacts
// events already delivered to every attached subscriber.
type ToolEventBroadcaster struct {
	stream *ReusableStream[ToolStreamEvent]
}

// ToolEventBroadcasterOptions configures NewToolEventBroadcasterWithOptions.
type ToolEventBroadcasterOptions struct {
	// Replay is the replay policy. Empty (or unknown) means StreamReplayFull.
	Replay StreamReplay
}

func NewToolEventBroadcaster() *ToolEventBroadcaster {
	return NewToolEventBroadcasterWithOptions(ToolEventBroadcasterOptions{})
}

func NewToolEventBroadcasterWithOptions(opts ToolEventBroadcasterOptions) *ToolEventBroadcaster {
	return &ToolEventBroadcaster{
		stream: NewReusableStreamWithOptions[ToolStreamEvent](ReusableStreamOptions(opts)),
	}
}
func (b *ToolEventBroadcaster) Push(event ToolStreamEvent) { b.stream.Push(event) }
func (b *ToolEventBroadcaster) Complete()                  { b.stream.Complete(nil) }
func (b *ToolEventBroadcaster) Error(err error)            { b.stream.Complete(err) }
func (b *ToolEventBroadcaster) Subscribe() (<-chan ToolStreamEvent, func() error) {
	return b.stream.Subscribe(32)
}
func (b *ToolEventBroadcaster) Snapshot() []ToolStreamEvent { return b.stream.Snapshot() }
