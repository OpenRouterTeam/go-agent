package agent

// ToolEventBroadcaster fans tool execution events out to concurrent consumers.
// It has the replay semantics of ReusableStream.
type ToolEventBroadcaster struct {
	stream *ReusableStream[ToolStreamEvent]
}

// NewToolEventBroadcaster creates a broadcaster. It replays the full event
// history to late consumers unless WithStreamReplay says otherwise.
func NewToolEventBroadcaster(opts ...ReusableStreamOption) *ToolEventBroadcaster {
	return &ToolEventBroadcaster{stream: NewReusableStream[ToolStreamEvent](opts...)}
}
func (b *ToolEventBroadcaster) Push(event ToolStreamEvent) { b.stream.Push(event) }
func (b *ToolEventBroadcaster) Complete()                  { b.stream.Complete(nil) }
func (b *ToolEventBroadcaster) Error(err error)            { b.stream.Complete(err) }
func (b *ToolEventBroadcaster) Subscribe() (<-chan ToolStreamEvent, func() error) {
	return b.stream.Subscribe(32)
}
func (b *ToolEventBroadcaster) Snapshot() []ToolStreamEvent { return b.stream.Snapshot() }
