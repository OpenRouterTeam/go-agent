package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// DeferOptions configures ToolRunContext.Defer.
type DeferOptions struct {
	// PollAfterMs is a poll-interval hint surfaced in the placeholder.
	PollAfterMs *int64
	// ExpiresAt is Unix ms after which the task is considered expired.
	ExpiresAt *int64
	// Ack is a model-facing note merged into the placeholder (overrides the
	// tool-level Ack).
	Ack any
}

// DeferredHandle is returned by ToolRunContext.Defer. Returning it from a
// deferred tool's Run parks the call on a durable external task: the model
// gets a pending placeholder and the run pauses
// (ConversationStatusAwaitingAsyncTools) until the task is resolved via the
// tool's Resolve / Fail / Cancel methods or ResumeToolResults.
type DeferredHandle struct {
	TaskID      string
	PollAfterMs *int64
	ExpiresAt   *int64
	Ack         any
	deferred    bool
}

// IsDeferredHandle reports whether v is a DeferredHandle created by
// ToolRunContext.Defer.
func IsDeferredHandle(v any) bool {
	_, ok := asDeferredHandle(v)
	return ok
}

func asDeferredHandle(v any) (DeferredHandle, bool) {
	switch h := v.(type) {
	case DeferredHandle:
		return h, h.deferred
	case *DeferredHandle:
		if h == nil {
			return DeferredHandle{}, false
		}
		return *h, h.deferred
	}
	return DeferredHandle{}, false
}

// ToolRunContext is passed to a unified tool's Run: the execute context
// plus the async-task affordances (deferral, logging, the steering inbox).
type ToolRunContext struct {
	ToolExecuteContext
	lifecycle ToolLifecycle
	toolName  string
	log       func(any) error
	binding   *runBinding
	client    ResponseSender
}

// Defer parks this call on a durable external task. Only valid on
// ToolLifecycleDeferred tools.
func (rc ToolRunContext) Defer(taskID string, opts ...DeferOptions) (DeferredHandle, error) {
	if rc.lifecycle != ToolLifecycleDeferred {
		return DeferredHandle{}, fmt.Errorf("tool %q: ctx.defer() is only available on lifecycle: 'deferred' tools", rc.toolName)
	}
	h := DeferredHandle{TaskID: taskID, deferred: true}
	if len(opts) > 0 {
		h.PollAfterMs = opts[0].PollAfterMs
		h.ExpiresAt = opts[0].ExpiresAt
		h.Ack = opts[0].Ack
	}
	return h, nil
}

// Log appends a task log entry without returning — progress for Run
// bodies. Validated against the tool's EventSchema (structured entries
// only; plain strings are human-readable notes), appended to the task log,
// and surfaced as a tool.preliminary event.
func (rc ToolRunContext) Log(entry any) error {
	if rc.log == nil {
		return nil
	}
	return rc.log(entry)
}

// OnMessage registers the steering handler. Messages sent via
// ModelResult.SendToTask or a check call's task handle are delivered here
// (queued until registration).
func (rc ToolRunContext) OnMessage(handler func(message any)) {
	if rc.binding != nil {
		rc.binding.onMessage(handler)
	}
}

// TaskID returns the task id once the call has escaped the round ("" before).
func (rc ToolRunContext) TaskID() string {
	if rc.binding == nil {
		return ""
	}
	if t := rc.binding.task(); t != nil {
		return t.TaskID()
	}
	return ""
}

// Client returns the parent run's client (agent tools use it to start
// child runs). nil outside a CallModel run.
func (rc ToolRunContext) Client() ResponseSender { return rc.client }

// SetTranscriptSource attaches a live transcript source to this call's task
// (agent tools use it for check-in transcripts).
func (rc ToolRunContext) SetTranscriptSource(src TaskTranscriptSource) {
	if rc.binding != nil {
		rc.binding.setTranscriptSource(src)
	}
}

const (
	asyncModeBackground = "background"
	asyncModeDefer      = "defer"
)

// asyncInvocation is a tool call whose work escapes the synchronous round.
type asyncInvocation struct {
	mode string
	// background
	run   func(ctx context.Context) (any, error)
	grace time.Duration
	// defer
	taskID      string
	pollAfterMs *int64
	expiresAt   *int64
	ack         any
}

// toolRunExtras are the engine-provided per-call affordances.
type toolRunExtras struct {
	binding *runBinding
	client  ResponseSender
}

// runBinding binds a call's run context to its ToolTask, which is created
// only once the call escapes the round. Logs before then are buffered and
// an inbox handler registered early is forwarded on bind.
type runBinding struct {
	mu                sync.Mutex
	bound             *ToolTask
	bufferedLogs      []any
	pendingHandler    func(any)
	pendingTranscript TaskTranscriptSource
}

func newRunBinding() *runBinding { return &runBinding{} }

func logKind(entry any) TaskLogKind {
	if _, ok := entry.(string); ok {
		return TaskLogKindText
	}
	return TaskLogKindEvent
}

func (b *runBinding) log(entry any) {
	b.mu.Lock()
	t := b.bound
	if t == nil {
		b.bufferedLogs = append(b.bufferedLogs, entry)
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	t.AppendLog(entry, logKind(entry))
}

func (b *runBinding) onMessage(handler func(any)) {
	b.mu.Lock()
	t := b.bound
	if t == nil {
		b.pendingHandler = handler
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	t.OnMessage(handler)
}

func (b *runBinding) setTranscriptSource(src TaskTranscriptSource) {
	b.mu.Lock()
	t := b.bound
	if t == nil {
		b.pendingTranscript = src
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	t.SetTranscriptSource(src)
}

func (b *runBinding) bind(t *ToolTask) {
	b.mu.Lock()
	b.bound = t
	logs := b.bufferedLogs
	b.bufferedLogs = nil
	handler := b.pendingHandler
	b.pendingHandler = nil
	src := b.pendingTranscript
	b.pendingTranscript = nil
	b.mu.Unlock()
	for _, e := range logs {
		t.AppendLog(e, logKind(e))
	}
	if handler != nil {
		t.OnMessage(handler)
	}
	if src != nil {
		t.SetTranscriptSource(src)
	}
}

func (b *runBinding) task() *ToolTask {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bound
}

// toolRuntime is the optional engine-facing surface a tool may implement
// (TypedTool does). Tools that implement only the public Tool interface run
// through ToolWithExecute with default behavior.
type toolRuntime interface {
	parseToolArgs(args any) (typed any, parsed map[string]any, err error)
	hasToolModelOutput() bool
	toolModelOutput(ctx context.Context, input any, output any) ([]ToolOutputContentItem, bool, error)
	hasNextTurnParams() bool
	runNextTurnParams(ctx context.Context, args any, working *NextTurnParamsContext, result map[string]any) error
	toolTimeout() time.Duration
	toolMaxConcurrency() int
	toolContextSchema() map[string]any
	approvalIsFunc() bool
	requireApprovalFlag() bool
	isAgentTool() bool
	toolCheck() *ToolCheckConfig
	toolLogLimits() *TaskLogLimits
	fingerprint() string
	invoke(ctx context.Context, raw json.RawMessage, execCtx ToolExecuteContext, rx *toolRunExtras) (ToolExecutionResult, *asyncInvocation, error)
}

func runtimeOf(t Tool) toolRuntime {
	if t == nil {
		return nil
	}
	rt, _ := unwrapTool(t).(toolRuntime)
	return rt
}

// errToolTimeout builds the tool_timeout error surfaced to the model.
type toolTimeoutError struct {
	toolName string
	timeout  time.Duration
}

func (e *toolTimeoutError) Error() string {
	return fmt.Sprintf("Tool %q timed out after %dms", e.toolName, e.timeout.Milliseconds())
}

// Code mirrors upstream's `code: 'tool_timeout'`.
func (e *toolTimeoutError) Code() string { return "tool_timeout" }

// IsToolTimeout reports whether err is a tool timeout.
func IsToolTimeout(err error) bool {
	var te *toolTimeoutError
	return errors.As(err, &te)
}
